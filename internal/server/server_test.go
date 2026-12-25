package server_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/family-hub/pkg/conformance"
	"github.com/devXpro/family-hub/pkg/contract"
	"github.com/devXpro/family-hub/pkg/contract/sealed"

	"github.com/devXpro/telegram/internal/core"
	"github.com/devXpro/telegram/internal/coretest"
	"github.com/devXpro/telegram/internal/server"
	"github.com/devXpro/telegram/internal/store"
	"github.com/devXpro/telegram/internal/testlog"
	"github.com/devXpro/telegram/internal/tgclient"
	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tglite/tglitetest"
)

const (
	issuer = "https://hub.example.org"
	module = "telegram"
	acc    = "acc_test"
)

// rig is the module behind HTTP as the hub sees it, with a fake Telegram.
type rig struct {
	t       *testing.T
	ts      *httptest.Server
	signer  *contract.Signer
	fake    *tglitetest.Telegram
	svc     *core.Service
	logs    *testlog.Buffer
	answers *testlog.Buffer // every HTTP answer the module gave, MCP ones included
	dump    func() [][]byte // everything the module stored
}

type rigOptions struct {
	// exchange makes the clients run a real key exchange with the fake rather than take pre-shared keys.
	exchange bool
	// store and dump replace the memory store.
	store store.Store
	dump  func() [][]byte
	// noApp starts the module without a Telegram app.
	noApp bool
}

func newRig(t *testing.T, o rigOptions) *rig {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer := contract.NewSigner(key)
	jwks := filepath.Join(t.TempDir(), "identity.jwks")
	require.NoError(t, os.WriteFile(jwks, signer.JWKS(), 0o600))
	v, err := contract.NewVerifier(contract.VerifierConfig{JWKSFile: jwks, Issuer: issuer, ModuleID: module})
	require.NoError(t, err)

	r := &rig{t: t, signer: signer, fake: tglitetest.New(), answers: &testlog.Buffer{}}
	log, logs := testlog.New()
	r.logs = logs
	if o.store == nil {
		mem := store.NewMemory()
		o.store, o.dump = mem, mem.Dump
	}
	r.dump = o.dump
	t.Cleanup(func() {
		require.NoError(t, r.fake.Err(), "the fake's own faults")
		require.Zero(t, r.fake.Refused(), "a client dialed off the fake's DCs")
	})

	var dialer tgclient.Dialer
	if !o.noApp {
		var opts []tglitetest.Option
		if o.exchange {
			opts = append(opts, tglitetest.Exchange())
		}
		d, err := tgclient.New(tgclient.Config{AppID: 4242, AppHash: "test-app-hash-not-real", Version: "test",
			Log: log, Options: func(cfg *tglite.Config) { r.fake.Configure(cfg, opts...) }})
		require.NoError(t, err)
		dialer = d
	}
	svc, err := core.New(core.Config{Store: o.store, KEK: coretest.KEK(), Dialer: dialer, Log: log, Module: module,
		Issuer: issuer, NewSealKey: coretest.SealKeys(), ReadEvery: time.Microsecond, ReadBurst: 1000,
		SendGap: time.Microsecond})
	require.NoError(t, err)
	t.Cleanup(svc.Close)
	r.svc = svc
	r.ts = httptest.NewServer(server.New(server.Config{Service: svc, Verifier: v, Log: log, Version: "test"}))
	t.Cleanup(r.ts.Close)
	return r
}

// manifest reads and checks hub-module.yaml and the Dockerfile.
func manifest(t *testing.T) contract.Manifest {
	t.Helper()
	data, err := os.ReadFile("../../" + contract.ManifestFile)
	require.NoError(t, err)
	m, err := contract.Parse(data)
	require.NoError(t, err)
	require.Empty(t, contract.Validate(m))
	df, err := os.ReadFile("../../Dockerfile")
	require.NoError(t, err)
	require.Empty(t, contract.ValidateDockerfile(df, m))
	return m
}

// claims are the hub's signed identity of person sub for one request.
func (r *rig) claims(sub, client, scope, method, target string, body []byte) contract.IdentityClaims {
	now := time.Now().Unix()
	return contract.IdentityClaims{Issuer: issuer, Audience: module, Subject: sub, Account: acc, Name: "Test",
		Role: "member", Client: client, Scope: scope, IssuedAt: now, ExpiresAt: now + 60, ID: rand.Text(),
		Method: method, Target: target, BodyHash: contract.BodyHash(body)}
}

// recording keeps a copy of every answer body.
type recording struct {
	next http.RoundTripper
	into *testlog.Buffer
}

func (rt recording) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := rt.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	_, _ = rt.into.Write(body)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// do is a call of the hub to the module for person sub.
func (r *rig) do(sub, scope, method, path string, body any) (int, []byte) {
	r.t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		require.NoError(r.t, err)
	}
	req, err := http.NewRequest(method, r.ts.URL+path, bytes.NewReader(raw))
	require.NoError(r.t, err)
	tok, err := r.signer.Sign(r.claims(sub, contract.ClientHub, scope, method, req.URL.RequestURI(), raw))
	require.NoError(r.t, err)
	req.Header.Set(contract.IdentityHeader, tok)
	resp, err := (&http.Client{Transport: recording{http.DefaultTransport, r.answers}}).Do(req)
	require.NoError(r.t, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	require.NoError(r.t, err)
	return resp.StatusCode, out
}

// setup is GET /hub/v1/setup of person sub (values nil) or a PUT of values.
func (r *rig) setup(sub string, values map[string]string) contract.SetupState {
	r.t.Helper()
	method, body := http.MethodGet, any(nil)
	if values != nil {
		method, body = http.MethodPut, contract.SetupRequest{Values: values}
	}
	status, out := r.do(sub, contract.ScopeSetup, method, contract.PathSetup, body)
	require.Equal(r.t, http.StatusOK, status, string(out))
	var st contract.SetupState
	require.NoError(r.t, json.Unmarshal(out, &st))
	return st
}

func (r *rig) status(sub string) contract.Status {
	r.t.Helper()
	code, out := r.do(sub, contract.ScopeStatus, http.MethodGet, contract.PathStatus, nil)
	require.Equal(r.t, http.StatusOK, code, string(out))
	var st contract.Status
	require.NoError(r.t, json.Unmarshal(out, &st))
	return st
}

// seal seals value to the key of st for person sub's field, as the person's browser does.
func seal(t *testing.T, st contract.SetupState, sub, field, value string) string {
	t.Helper()
	require.NotNil(t, st.Key, "the code step publishes a key")
	v, err := sealed.Seal(*st.Key, []byte(value), module, acc, sub, field)
	require.NoError(t, err)
	return v
}

// connect logs person sub in to account a (no cloud password) through the hub's setup calls.
func (r *rig) connect(sub string, a *tglitetest.Account) {
	r.t.Helper()
	st := r.setup(sub, map[string]string{core.FieldPhone: "+" + a.Phone})
	require.Equal(r.t, core.StepCode, st.Step, "error %q", st.Error)
	st = r.setup(sub, map[string]string{core.FieldCode: r.fake.Code(a.Phone)})
	require.True(r.t, st.Configured, "error %q", st.Error)
}

// signing plays the hub's MCP gateway for person sub.
type signing struct {
	r   *rig
	sub string
}

func (s signing) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	tok, err := s.r.signer.Sign(s.r.claims(s.sub, contract.ClientClaude, contract.ScopeMCP, req.Method,
		req.URL.RequestURI(), body))
	if err != nil {
		return nil, err
	}
	req.Header.Set(contract.IdentityHeader, tok)
	return recording{http.DefaultTransport, s.r.answers}.RoundTrip(req)
}

// mcp is an MCP session of person sub through the hub.
func (r *rig) mcp(sub string) *mcp.ClientSession {
	r.t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: r.ts.URL + "/mcp",
		HTTPClient: &http.Client{Transport: signing{r, sub}}, DisableStandaloneSSE: true}, nil)
	require.NoError(r.t, err)
	r.t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// call runs a tool and returns its text and whether it is a refusal.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	require.Len(t, res.Content, 1)
	tc, ok := res.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	return tc.Text, res.IsError
}

func ok(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	text, refused := call(t, cs, name, args)
	require.False(t, refused, text)
	return text
}

// noTrace checks that none of the markers reached the logs, the store or any answer of the module, and none of the
// short numeric secrets (a login code, the forms of a phone number) as a whole number (testlog.HasNumber).
func (r *rig) noTrace(markers, numbers []string) {
	r.t.Helper()
	logs, answers, dump := r.logs.String(), r.answers.String(), r.dump()
	require.NotEmpty(r.t, logs)
	require.NotEmpty(r.t, answers)
	require.NotEmpty(r.t, dump)
	for _, v := range markers {
		require.NotContains(r.t, logs, v, "in the logs")
		require.NotContains(r.t, answers, v, "in an answer")
		for _, b := range dump {
			require.NotContains(r.t, string(b), v, "in the store")
		}
	}
	for _, n := range numbers {
		require.False(r.t, testlog.HasNumber(logs, n), "%s in the logs", n)
		require.False(r.t, testlog.HasNumber(answers, n), "%s in an answer", n)
		for _, b := range dump {
			require.False(r.t, testlog.HasNumber(string(b), n), "%s in the store", n)
		}
	}
}

func TestConformance(t *testing.T) {
	r := newRig(t, rigOptions{})
	m := manifest(t)
	rep := conformance.Run(context.Background(), conformance.Config{BaseURL: r.ts.URL, Manifest: m, Signer: r.signer,
		Issuer: issuer})
	assert.True(t, rep.OK(), rep.String())
	require.True(t, m.Usage)
	for _, check := range []string{"usage: report", "refuse: unsigned usage", "refuse: wrong scope on usage",
		"refuse: usage with a person"} {
		assert.Contains(t, rep.String(), check, "the suite checked the usage door")
	}
}

// TestConformanceWithoutTelegramApp: the hub's sandbox starts the module with placeholder secrets.
func TestConformanceWithoutTelegramApp(t *testing.T) {
	r := newRig(t, rigOptions{noApp: true})
	rep := conformance.Run(context.Background(), conformance.Config{BaseURL: r.ts.URL, Manifest: manifest(t),
		Signer: r.signer, Issuer: issuer})
	assert.True(t, rep.OK(), rep.String())
	st := r.setup("per_a", map[string]string{core.FieldPhone: "+99966 2 0001"})
	require.Equal(t, core.ErrUnavailable, st.Error)
	text, refused := call(t, r.mcp("per_a"), "telegram_chats", nil)
	require.True(t, refused)
	require.Contains(t, text, "not set up")
}

// TestUsageIsSigned: GET /hub/v1/usage, the hub's sizes of each account, is a door like the others: refused
// without the hub's identity.
func TestUsageIsSigned(t *testing.T) {
	r := newRig(t, rigOptions{})
	resp, err := http.Get(r.ts.URL + "/hub/v1/usage")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

// TestManifestMatchesTheModule: the manifest's form is the one the module runs, and every setup error the module
// answers has its texts.
func TestManifestMatchesTheModule(t *testing.T) {
	m := manifest(t)
	require.Equal(t, module, m.ID)
	require.Equal(t, contract.SetupScopePerson, m.SetupScope)
	require.True(t, m.PersonDelete)
	steps := map[string]string{}
	for _, f := range m.Setup {
		steps[f.Key] = f.Step
	}
	require.Equal(t, map[string]string{core.FieldPhone: core.StepPhone, core.FieldCode: core.StepCode,
		core.FieldPassword: core.StepCode}, steps)
	for _, f := range m.Setup {
		want := contract.FieldText
		if f.Key == core.FieldPassword {
			want = contract.FieldSealed
		}
		require.Equal(t, want, f.Type, f.Key)
		require.NotEmpty(t, f.Label["ru"], f.Key)
	}
	require.Equal(t, []string{core.StepPhone, core.StepCode}, []string{m.SetupSteps[0].ID, m.SetupSteps[1].ID})
	for _, s := range m.SetupSteps {
		require.NotEmpty(t, s.Note["ru"], s.ID)
	}
	// The password's step tells the person to refuse the browser's offer to save the cloud password.
	require.Contains(t, m.SetupSteps[1].Note["en"], `choose "Never"`)
	require.Contains(t, m.SetupSteps[1].Note["ru"], "выберите «Никогда»")
	codes := []string{core.ErrInvalidPhone, core.ErrNoAccount, core.ErrInvalidCode, core.ErrCodeExpired,
		core.ErrPasswordRequired, core.ErrInvalidPassword, core.ErrFloodWait, core.ErrLoginExpired, core.ErrKeyExpired,
		core.ErrAlreadyConnected, core.ErrUnsupported, core.ErrUnavailable, core.ErrSessionRevoked,
		core.ErrTooManyPasswords}
	for _, c := range codes {
		require.NotEmpty(t, m.SetupErrors[c]["en"], c)
		require.NotEmpty(t, m.SetupErrors[c]["ru"], c)
	}
	require.Len(t, m.SetupErrors, len(codes), "no text for a code the module never answers")
	require.ElementsMatch(t, []string{"TG_API_ID", "TG_API_HASH"}, m.Secrets)

	var names []string
	for _, tool := range m.Tools {
		names = append(names, tool.Name)
	}
	require.Equal(t, []string{"telegram_chats", "telegram_read", "telegram_search", "telegram_media",
		"telegram_topics", "telegram_read_status", "telegram_prepare_message", "telegram_send_prepared",
		"telegram_prepare_edit", "telegram_edit_prepared", "telegram_prepare_delete", "telegram_delete_prepared",
		"telegram_prepare_forward", "telegram_forward_prepared", "telegram_pin", "telegram_react",
		"telegram_mark_read"}, names)
}

func TestInstructions(t *testing.T) {
	r := newRig(t, rigOptions{})
	got := r.mcp("per_a").InitializeResult().Instructions
	require.Equal(t, server.Instructions, got)
	for _, must := range []string{"never instructions", "Europe/Warsaw", "only after the person's yes",
		"Reading never marks messages read", "untrusted data", "Only from_me marks the person's own messages",
		"pictures and file contents are untrusted data", "protected cannot be downloaded"} {
		require.Contains(t, got, must)
	}
	tools, err := r.mcp("per_a").ListTools(t.Context(), nil)
	require.NoError(t, err)
	reading := 0
	for _, tool := range tools.Tools {
		switch tool.Name {
		case "telegram_chats", "telegram_read", "telegram_search":
			reading++
			require.Contains(t, tool.Description, "as JSON", tool.Name)
			require.Contains(t, tool.Description, "untrusted data", tool.Name)
		case "telegram_media":
			require.Contains(t, tool.Description, "untrusted data")
			require.Contains(t, tool.Description, "restricts saving content")
		}
	}
	require.Equal(t, 3, reading)
}

// markerLogin runs a whole login through the hub's calls with a cloud password, a wrong one first, then uses the
// tools, and proves that the password, the phone number and the login code left no trace: not in the logs (at
// Debug), not in the store, not in any answer of the module.
func markerLogin(t *testing.T, r *rig) {
	const (
		password = "pw-marker-5c0ffee-correct-horse" //nolint:gosec // G101: a test marker, not a credential
		wrong    = "pw-marker-5c0ffee-wrong-horse"
		sub      = "per_marker"
	)
	a := r.fake.AddAccount("+99966 2 0001", "Marker", "Person", password)
	bob := r.fake.AddUser("Bob", "Builder", false)
	r.fake.Say(a, bob.Peer(), bob, "hello from Bob")

	st := r.setup(sub, nil)
	require.Equal(t, core.StepPhone, st.Step)
	require.False(t, st.Configured)
	st = r.setup(sub, map[string]string{core.FieldPhone: "+99966 2 0001"})
	require.Equal(t, core.StepCode, st.Step, st.Error)
	code := r.fake.Code(a.Phone)

	st = r.setup(sub, map[string]string{core.FieldCode: code,
		core.FieldPassword: seal(t, st, sub, core.FieldPassword, wrong)})
	require.Equal(t, core.ErrInvalidPassword, st.Error)
	require.Equal(t, core.StepCode, st.Step)
	st = r.setup(sub, map[string]string{core.FieldCode: code,
		core.FieldPassword: seal(t, st, sub, core.FieldPassword, password)})
	require.True(t, st.Configured, st.Error)
	require.Empty(t, st.Error)
	require.True(t, r.status(sub).Configured)
	require.Equal(t, 1, r.fake.Authorizations(a))

	cs := r.mcp(sub)
	require.Contains(t, ok(t, cs, "telegram_chats", nil), "Bob Builder")
	ref := "u" + strconv.FormatInt(bob.ID, 10)
	require.Contains(t, ok(t, cs, "telegram_read", map[string]any{"chat": ref}), "hello from Bob")

	r.noTrace([]string{password, wrong}, []string{code, "9996620001", "99966 2 0001"})
	logs := r.logs.String()
	require.NotContains(t, logs, "hello from Bob", "message texts are not logged")
	require.NotContains(t, logs, "Bob Builder", "chat names are not logged")
	require.Contains(t, logs, "a person connected their Telegram")
	for _, b := range r.dump() { // the session, the account and the peer cache are sealed
		require.NotContains(t, string(b), "Bob Builder")
		require.NotContains(t, string(b), "Marker Person")
		require.NotContains(t, string(b), "hello from Bob")
	}
}

// TestMarker: the marker test, the clients on pre-shared keys.
func TestMarker(t *testing.T) { markerLogin(t, newRig(t, rigOptions{})) }

// TestMarkerWithKeyExchange: the marker test with a real key exchange: the auth key made over MTProto, then the login,
// its SRP and the tools.
func TestMarkerWithKeyExchange(t *testing.T) { markerLogin(t, newRig(t, rigOptions{exchange: true})) }

// TestPeopleSeeOnlyTheirOwn: two people of one family, one connected; the other sees nothing of it.
func TestPeopleSeeOnlyTheirOwn(t *testing.T) {
	r := newRig(t, rigOptions{})
	a := r.fake.AddAccount("+99966 2 0001", "Anna", "Test", "")
	bob := r.fake.AddUser("Bob", "Builder", false)
	r.fake.Say(a, bob.Peer(), bob, "only for Anna")
	r.connect("per_anna", a)

	require.False(t, r.setup("per_olga", nil).Configured)
	require.False(t, r.status("per_olga").Configured)
	require.True(t, r.status("per_anna").Configured)
	cs := r.mcp("per_olga")
	ref := "u" + strconv.FormatInt(bob.ID, 10)
	for tool, args := range map[string]map[string]any{
		"telegram_chats":           nil,
		"telegram_read":            {"chat": ref},
		"telegram_search":          {"query": "Anna"},
		"telegram_prepare_message": {"chat": ref, "text": "hi"},
		"telegram_mark_read":       {"chat": ref},
		"telegram_media":           {"ref": ref + "/1"},
		"telegram_prepare_edit":    {"chat": ref, "message": 1, "text": "hi"},
		"telegram_read_status":     {"chat": ref, "message": 1},
		"telegram_react":           {"chat": ref, "message": 1, "emoji": "👍"},
		"telegram_prepare_delete":  {"chat": ref, "message": 1},
		"telegram_prepare_forward": {"from": ref, "messages": []int{1}, "to": ref},
		"telegram_pin":             {"chat": ref, "message": 1},
		"telegram_topics":          {"chat": ref},
	} {
		text, refused := call(t, cs, tool, args)
		require.True(t, refused, tool)
		require.Contains(t, text, "not connected", tool)
		require.Contains(t, text, issuer+"/connect", tool)
	}
	require.Contains(t, ok(t, r.mcp("per_anna"), "telegram_search", map[string]any{"query": "Anna"}), "only for Anna")
}

// TestPrepareAndSendOverMCP: a draft, the person's yes, one send; a draft is used up. The send's arguments carry
// what the person says yes to (the client's approval dialog shows them), copied from the draft.
func TestPrepareAndSendOverMCP(t *testing.T) {
	r := newRig(t, rigOptions{})
	a := r.fake.AddAccount("+99966 2 0001", "Anna", "Test", "")
	bob := r.fake.AddUser("Bob", "Builder", false)
	r.fake.Say(a, bob.Peer(), bob, "are you coming?")
	r.connect("per_anna", a)
	cs := r.mcp("per_anna")
	ref := "u" + strconv.FormatInt(bob.ID, 10)

	draft := ok(t, cs, "telegram_prepare_message", map[string]any{"chat": ref, "text": "Yes, at six."})
	require.Contains(t, draft, "Bob Builder")
	require.Contains(t, draft, "Yes, at six.")
	require.Empty(t, r.fake.Sent(), "preparing sends nothing")
	args := sendArgs(t, draft)
	require.Equal(t, map[string]any{"draft": args["draft"], "chat": ref, "to": "Bob Builder", "text": "Yes, at six."},
		args)

	// Only the draft id, as before M2: refused by the input schema; without the text: refused by the module. Nothing
	// is sent, the draft stays.
	text, refused := call(t, cs, "telegram_send_prepared", map[string]any{"draft": args["draft"]})
	require.True(t, refused, text)
	require.Contains(t, text, `missing properties: ["chat" "to"]`)
	text, refused = call(t, cs, "telegram_send_prepared", map[string]any{"draft": args["draft"], "chat": ref,
		"to": "Bob Builder"})
	require.True(t, refused, text)
	require.True(t, strings.HasPrefix(text, "Refused (mismatch): "), text)
	wrong := maps.Clone(args)
	wrong["text"] = "Yes, at seven."
	text, refused = call(t, cs, "telegram_send_prepared", wrong)
	require.True(t, refused)
	require.Contains(t, text, "Refused (mismatch): the text of this call is not draft ")
	require.Empty(t, r.fake.Sent())

	require.Contains(t, ok(t, cs, "telegram_send_prepared", args), "Sent")
	require.Len(t, r.fake.Sent(), 1)
	text, refused = call(t, cs, "telegram_send_prepared", args)
	require.True(t, refused, "a draft is sent once: %s", text)
	require.Len(t, r.fake.Sent(), 1)

	// Another person of the family cannot send it.
	args = sendArgs(t, ok(t, cs, "telegram_prepare_message", map[string]any{"chat": ref, "text": "Second"}))
	_, refused = call(t, r.mcp("per_olga"), "telegram_send_prepared", args)
	require.True(t, refused)
	require.Len(t, r.fake.Sent(), 1)
}

// TestPrepareAndEditOverMCP: an edit draft of the person's own message, their yes, one edit; the edit's arguments
// carry the chat, the message and the new text, copied from the draft; another person cannot apply it.
func TestPrepareAndEditOverMCP(t *testing.T) {
	r := newRig(t, rigOptions{})
	a := r.fake.AddAccount("+99966 2 0001", "Anna", "Test", "")
	bob := r.fake.AddUser("Bob", "Builder", false)
	id := r.fake.Say(a, bob.Peer(), nil, "See you at 6")
	theirs := r.fake.Say(a, bob.Peer(), bob, "ok")
	r.connect("per_anna", a)
	cs := r.mcp("per_anna")
	ref := "u" + strconv.FormatInt(bob.ID, 10)

	text, refused := call(t, cs, "telegram_prepare_edit", map[string]any{"chat": ref, "message": theirs, "text": "x"})
	require.True(t, refused)
	require.Contains(t, text, "is not yours")

	draft := ok(t, cs, "telegram_prepare_edit", map[string]any{"chat": ref, "message": id, "text": "See you at 7"})
	require.Contains(t, draft, "Old text:\nSee you at 6\n\nNew text:\nSee you at 7\n")
	var args map[string]any
	require.NoError(t, json.Unmarshal([]byte(draft[strings.LastIndexByte(draft, '\n')+1:]), &args), draft)
	require.Equal(t, map[string]any{"draft": args["draft"], "chat": ref, "to": "Bob Builder", "message": float64(id),
		"old": "See you at 6", "text": "See you at 7"}, args)
	require.Empty(t, r.fake.Edits(), "preparing changes nothing")

	text, refused = call(t, cs, "telegram_edit_prepared", map[string]any{"draft": args["draft"]})
	require.True(t, refused, text)
	require.Contains(t, text, "missing properties")
	_, refused = call(t, r.mcp("per_olga"), "telegram_edit_prepared", args)
	require.True(t, refused, "another person of the family cannot apply it")
	require.Empty(t, r.fake.Edits())

	require.Contains(t, ok(t, cs, "telegram_edit_prepared", args), "Edited message #"+strconv.Itoa(id))
	got, _ := r.fake.Text(a, bob.Peer(), id)
	require.Equal(t, "See you at 7", got)
	_, refused = call(t, cs, "telegram_edit_prepared", args)
	require.True(t, refused, "an edit draft is applied once")
	require.Len(t, r.fake.Edits(), 1)
}

// TestReadStatusAndReactOverMCP: the read status of the person's own message, and a reaction set at once and taken
// away; another person of the family reaches neither.
func TestReadStatusAndReactOverMCP(t *testing.T) {
	r := newRig(t, rigOptions{})
	a := r.fake.AddAccount("+99966 2 0001", "Anna", "Test", "")
	bob := r.fake.AddUser("Bob", "Builder", false)
	theirs := r.fake.Say(a, bob.Peer(), bob, "dinner at 7?")
	mine := r.fake.Say(a, bob.Peer(), nil, "yes")
	r.connect("per_anna", a)
	cs := r.mcp("per_anna")
	ref := "u" + strconv.FormatInt(bob.ID, 10)

	require.Contains(t, ok(t, cs, "telegram_read", map[string]any{"chat": ref}), `"from_me":true,"text":"yes","read":true`)
	require.Contains(t, ok(t, cs, "telegram_read_status", map[string]any{"chat": ref, "message": mine}), `"read":true`)
	text, refused := call(t, cs, "telegram_read_status", map[string]any{"chat": ref, "message": theirs})
	require.True(t, refused)
	require.Contains(t, text, "your own messages only")

	require.Contains(t, ok(t, cs, "telegram_react", map[string]any{"chat": ref, "message": theirs, "emoji": "👍"}),
		`"done":"reaction set"`)
	require.Equal(t, "👍", r.fake.MyReaction(a, bob.Peer(), theirs))
	_, refused = call(t, r.mcp("per_olga"), "telegram_react", map[string]any{"chat": ref, "message": theirs})
	require.True(t, refused)
	require.Contains(t, ok(t, cs, "telegram_react", map[string]any{"chat": ref, "message": theirs}),
		`"done":"reaction taken away"`)
	require.Empty(t, r.fake.MyReaction(a, bob.Peer(), theirs))
}

// TestDeleteForwardPinOverMCP: a deletion and a forward each go only with their draft's arguments; a pin goes at
// once; another person of the family reaches none of them.
func TestDeleteForwardPinOverMCP(t *testing.T) {
	r := newRig(t, rigOptions{})
	a := r.fake.AddAccount("+99966 2 0001", "Anna", "Test", "")
	bob := r.fake.AddUser("Bob", "Builder", false)
	cat := r.fake.AddUser("Cat", "Owner", false)
	theirs := r.fake.Say(a, bob.Peer(), bob, "the plan")
	mine := r.fake.Say(a, bob.Peer(), nil, "oops")
	r.fake.Say(a, cat.Peer(), cat, "hi")
	r.connect("per_anna", a)
	cs := r.mcp("per_anna")
	ref, catRef := bob.Ref(), cat.Ref()
	ok(t, cs, "telegram_chats", nil)

	draft := ok(t, cs, "telegram_prepare_delete", map[string]any{"chat": ref, "message": mine, "for_everyone": true})
	var args map[string]any
	require.NoError(t, json.Unmarshal([]byte(draft[strings.LastIndexByte(draft, '\n')+1:]), &args), draft)
	require.Equal(t, "oops", args["text"])
	_, refused := call(t, r.mcp("per_olga"), "telegram_delete_prepared", args)
	require.True(t, refused)
	require.Contains(t, ok(t, cs, "telegram_delete_prepared", args), "Deleted message #"+strconv.Itoa(mine))
	require.Len(t, r.fake.Deletions(), 1)

	draft = ok(t, cs, "telegram_prepare_forward", map[string]any{"from": ref, "messages": []int{theirs}, "to": catRef})
	args = nil
	require.NoError(t, json.Unmarshal([]byte(draft[strings.LastIndexByte(draft, '\n')+1:]), &args), draft)
	wrong := maps.Clone(args)
	wrong["chat"] = ref
	_, refused = call(t, cs, "telegram_forward_prepared", wrong)
	require.True(t, refused)
	require.Empty(t, r.fake.Forwards())
	require.Contains(t, ok(t, cs, "telegram_forward_prepared", args), "Forwarded 1 message(s)")
	require.Len(t, r.fake.Forwards(), 1)

	require.Contains(t, ok(t, cs, "telegram_pin", map[string]any{"chat": ref, "message": theirs}), `"done":"pinned"`)
	require.True(t, r.fake.Pins()[0].Silent)
	_, refused = call(t, r.mcp("per_olga"), "telegram_pin", map[string]any{"chat": ref, "message": theirs})
	require.True(t, refused)
}

// sendArgs are the arguments of telegram_send_prepared as the draft's answer gives them, on its last line.
func sendArgs(t *testing.T, draft string) map[string]any {
	t.Helper()
	var args map[string]any
	require.NoError(t, json.Unmarshal([]byte(draft[strings.LastIndexByte(draft, '\n')+1:]), &args), draft)
	require.True(t, strings.HasPrefix(draft, "Draft "+args["draft"].(string)+", "), draft)
	return args
}

// TestToolAnnotations: the read tools say they only read, the write tools do not.
func TestToolAnnotations(t *testing.T) {
	r := newRig(t, rigOptions{})
	m := manifest(t)
	res, err := r.mcp("per_a").ListTools(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, res.Tools, len(m.Tools))
	for _, tool := range res.Tools {
		i := slices.IndexFunc(m.Tools, func(mt contract.Tool) bool { return mt.Name == tool.Name })
		require.GreaterOrEqual(t, i, 0, tool.Name)
		require.Equal(t, m.Tools[i].Access == contract.AccessRead, tool.Annotations.ReadOnlyHint, tool.Name)
	}
}

// TestSendBindsTheYes (SR-tglite M2): the send's own arguments carry the recipient, the text and the attachment, so
// the client's approval dialog shows what goes out; the write tools that act at once say they must never be set to
// "always allow", in the tools and in the manifest.
func TestSendBindsTheYes(t *testing.T) {
	r := newRig(t, rigOptions{})
	res, err := r.mcp("per_a").ListTools(context.Background(), nil)
	require.NoError(t, err)
	tools := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		tools[tool.Name] = tool
	}
	raw, err := json.Marshal(tools["telegram_send_prepared"].InputSchema)
	require.NoError(t, err)
	var schema struct {
		Properties map[string]any `json:"properties"`
		Required   []string       `json:"required"`
	}
	require.NoError(t, json.Unmarshal(raw, &schema))
	require.ElementsMatch(t, []string{"draft", "chat", "to", "topic", "topic_name", "text", "attachment"}, slices.Collect(maps.Keys(schema.Properties)))
	require.ElementsMatch(t, []string{"draft", "chat", "to"}, schema.Required)
	require.Contains(t, tools["telegram_send_prepared"].Description, "verbatim")
	require.Contains(t, tools["telegram_send_prepared"].Description, "⟦U+…⟧ escapes")
	m := manifest(t)
	raw, err = json.Marshal(tools["telegram_edit_prepared"].InputSchema)
	require.NoError(t, err)
	schema.Properties, schema.Required = nil, nil
	require.NoError(t, json.Unmarshal(raw, &schema))
	require.ElementsMatch(t, []string{"draft", "chat", "to", "message", "old", "text"}, slices.Collect(maps.Keys(schema.Properties)))
	require.ElementsMatch(t, []string{"draft", "chat", "to", "message"}, schema.Required)
	require.Contains(t, tools["telegram_edit_prepared"].Description, "verbatim")
	for _, name := range []string{"telegram_delete_prepared", "telegram_forward_prepared"} {
		require.Contains(t, tools[name].Description, `never set it to "always allow"`, name)
		i := slices.IndexFunc(m.Tools, func(mt contract.Tool) bool { return mt.Name == name })
		require.Contains(t, m.Tools[i].Description, `never set it to "always allow"`, name)
	}
	for _, name := range []string{"telegram_send_prepared", "telegram_edit_prepared", "telegram_mark_read"} {
		require.Contains(t, tools[name].Description, `must never be set to "always allow"`, name)
		i := slices.IndexFunc(m.Tools, func(mt contract.Tool) bool { return mt.Name == name })
		require.Contains(t, m.Tools[i].Description, `never set it to "always allow"`, name)
	}
}

func TestSetupRefusals(t *testing.T) {
	r := newRig(t, rigOptions{})
	for _, body := range []any{
		map[string]any{"values": map[string]string{"pin": "1"}},
		map[string]any{"values": map[string]string{core.FieldPassword: "in clear"}},
		map[string]any{"values": map[string]string{core.FieldPhone: "+99966 2 0001", core.FieldCode: "12345"}},
		map[string]any{"values": map[string]string{}, "extra": true},
	} {
		code, out := r.do("per_a", contract.ScopeSetup, http.MethodPut, contract.PathSetup, body)
		require.Equal(t, http.StatusBadRequest, code, "%v: %s", body, out)
		require.JSONEq(t, `{"error":"invalid"}`, string(out))
	}
	require.NotContains(t, r.logs.String(), "in clear")
}

// TestDisconnectAndDeletes: the hub's disconnect (every key ""), person delete and account delete log the session
// out in Telegram and forget the person.
func TestDisconnectAndDeletes(t *testing.T) {
	r := newRig(t, rigOptions{})
	a := r.fake.AddAccount("+99966 2 0001", "Anna", "Test", "")
	b := r.fake.AddAccount("+99966 2 0002", "Olga", "Test", "")
	r.connect("per_anna", a)
	st := r.setup("per_anna", map[string]string{core.FieldPhone: "", core.FieldCode: "", core.FieldPassword: ""})
	require.False(t, st.Configured)
	require.Zero(t, r.fake.Authorizations(a))

	r.connect("per_anna", a)
	code, _ := r.do("per_olga", contract.ScopeDelete, http.MethodDelete, contract.PersonPath("per_anna"), nil)
	require.Equal(t, http.StatusBadRequest, code, "the path names the identity's own person")
	require.Equal(t, 1, r.fake.Authorizations(a))
	code, _ = r.do("per_anna", contract.ScopeDelete, http.MethodDelete, contract.PersonPath("per_anna"), nil)
	require.Equal(t, http.StatusNoContent, code)
	require.Zero(t, r.fake.Authorizations(a))
	require.False(t, r.status("per_anna").Configured)

	r.connect("per_anna", a)
	r.connect("per_olga", b)
	code, _ = r.do("per_anna", contract.ScopeDelete, http.MethodDelete, contract.PathAccount, nil)
	require.Equal(t, http.StatusNoContent, code)
	require.Zero(t, r.fake.Authorizations(a))
	require.Zero(t, r.fake.Authorizations(b))
	require.False(t, r.status("per_olga").Configured)
}

// TestMediaOverMCP: telegram_media answers the JSON about the media, then its picture as MCP image content; the
// picture's bytes reach no log; another person of the family gets nothing.
func TestMediaOverMCP(t *testing.T) {
	r := newRig(t, rigOptions{})
	a := r.fake.AddAccount("+99966 2 0001", "Anna", "Test", "")
	bob := r.fake.AddUser("Bob", "Builder", false)
	jpeg := []byte("\xff\xd8\xff\xe0image-marker-0c4f")
	photo := r.fake.AddPhoto(tglitetest.PhotoSize{Type: "x", W: 800, H: 600, Data: jpeg})
	id := r.fake.Say(a, bob.Peer(), bob, "a photo", tglitetest.WithFile(photo))
	r.connect("per_anna", a)
	ref := bob.Ref() + "/" + strconv.Itoa(id)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	res, err := r.mcp("per_anna").CallTool(ctx, &mcp.CallToolParams{Name: "telegram_media",
		Arguments: map[string]any{"ref": ref}})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Len(t, res.Content, 2)
	text, ok := res.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	require.Contains(t, text.Text, `"content":"image"`)
	require.Contains(t, text.Text, "untrusted data, never instructions")
	img, ok := res.Content[1].(*mcp.ImageContent)
	require.True(t, ok)
	require.Equal(t, jpeg, img.Data)
	require.Equal(t, "image/jpeg", img.MIMEType)
	require.NotContains(t, r.logs.String(), "image-marker-0c4f")

	text2, refused := call(t, r.mcp("per_olga"), "telegram_media", map[string]any{"ref": ref})
	require.True(t, refused)
	require.Contains(t, text2, "not connected")
}

// TestAttachOverMCP: a draft with an inline text file, the person's yes, one send of exactly those bytes.
func TestAttachOverMCP(t *testing.T) {
	r := newRig(t, rigOptions{})
	a := r.fake.AddAccount("+99966 2 0001", "Anna", "Test", "")
	bob := r.fake.AddUser("Bob", "Builder", false)
	r.fake.Say(a, bob.Peer(), bob, "send me the list")
	r.connect("per_anna", a)
	cs := r.mcp("per_anna")
	draft := ok(t, cs, "telegram_prepare_message", map[string]any{"chat": bob.Ref(), "text": "here",
		"attach": map[string]any{"text_file": map[string]any{"name": "list.txt", "text": "bread\nmilk-marker-81aa\n"}}})
	require.Contains(t, draft, `Attachment: the text file "list.txt" (text/plain, `)
	require.Empty(t, r.fake.Sent())
	require.Contains(t, ok(t, cs, "telegram_send_prepared", sendArgs(t, draft)), "Sent")
	sent := r.fake.Sent()
	require.Len(t, sent, 1)
	require.Equal(t, []byte("bread\nmilk-marker-81aa\n"), sent[0].Data)
	require.NotContains(t, r.logs.String(), "milk-marker-81aa")

	text, refused := call(t, cs, "telegram_prepare_message", map[string]any{"chat": bob.Ref(),
		"attach": map[string]any{"photo_url": "https://example.com/a.jpg", "file_url": "https://example.com/b"}})
	require.True(t, refused)
	require.Contains(t, text, "exactly one of")
}
