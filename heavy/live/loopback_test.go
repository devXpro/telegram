package live

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// Synthetic secrets of the loopback runs: none of them may show in the report or in the Debug-level logs.
const (
	loopHash     = "fedcba9876543210fedcba9876543210"
	loopPassword = "synthetic-cloud-password-7c1e"
	loopPhoneA   = "9996610042"
	loopPhoneB   = "9996610077"
)

// lockedBuffer collects the report; the clients log from their own goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// logText is every log entry with all its fields, as text.
func logText(logs *observer.ObservedLogs) string {
	var sb strings.Builder
	for _, e := range logs.All() {
		fmt.Fprintf(&sb, "%s %s %v\n", e.Level, e.Message, e.ContextMap())
	}
	return sb.String()
}

func loopConfig(t *testing.T, dir string) Config {
	t.Helper()
	return Config{
		APIID: 4321, APIHash: loopHash, DC: 1, PhoneA: loopPhoneA, PhoneB: loopPhoneB, Dir: dir,
		ImageURL: "https://example.com/l0.jpg", LinkURL: "https://example.com/l0", Password: loopPassword,
	}
}

// runLoop runs a harness against f as subtests of t and returns its report.
func runLoop(t *testing.T, f *fakeTG, cfg Config, log *zap.Logger, out io.Writer) []StepResult {
	t.Helper()
	h, err := New(cfg, f.target(), out, log)
	require.NoError(t, err)
	h.Run(t)
	return h.Results()
}

// TestLoopback runs the whole harness twice against the fake Telegram on loopback: a first run on new accounts
// (sign-up, password set and removed, every flow), then a rerun on the kept sessions (log in again by code), which
// also removes the scratch directory. Every step must pass, and no secret may reach the report or the logs.
func TestLoopback(t *testing.T) {
	f := newFakeTG(t, 4321, loopHash, true)
	dir := filepath.Join(t.TempDir(), "l0")
	core, logs := observer.New(zapcore.DebugLevel)
	log := zap.New(core)
	out := &lockedBuffer{}
	report := io.MultiWriter(out, testWriter{t})

	var first []StepResult
	t.Run("first", func(t *testing.T) { first = runLoop(t, f, loopConfig(t, dir), log, report) })
	for _, r := range first {
		want := Pass
		if r.ID == "7.5" {
			want = Skip // the scratch directory is kept
		}
		require.Equal(t, want, r.Result, "%s %s: %s", r.ID, r.Name, r.Note)
	}
	require.Len(t, first, 43)

	a, b := f.userByPhone(loopPhoneA), f.userByPhone(loopPhoneB)
	require.NotNil(t, a)
	require.NotNil(t, b)
	require.Equal(t, 2, f.count("auth.signUp", 0), "both accounts signed up")
	require.Equal(t, 1, f.count("auth.checkPassword", 0), "the password step of 2.3: one proof")
	require.Nil(t, a.pw, "the password the run set is removed")
	require.Empty(t, f.unknown, "methods the fake does not know")
	// A's media sends: the link card, two photos, three files; the forged protected re-send never went out.
	require.Equal(t, 6, f.count("messages.sendMedia", a.id))
	require.Equal(t, 2, f.count("messages.sendMedia", b.id), "the re-send to A and the photo into the group")
	require.Positive(t, f.count("upload.saveBigFilePart", a.id))
	// The 512 KiB file was read with one request at offset 0: nothing asked past its declared end.
	f.mu.Lock()
	var doc512 int64
	for id, d := range f.docs {
		if len(d.data) == size512K {
			doc512 = id
		}
	}
	var gets512 []fGet
	for _, g := range f.gets {
		if g.file == doc512 {
			gets512 = append(gets512, g)
		}
		require.Equal(t, 1, g.dc, "files are read on their DC")
	}
	f.mu.Unlock()
	require.Equal(t, []fGet{{dc: 1, file: doc512, offset: 0, limit: size512K}}, gets512)

	text := out.String()
	for _, want := range []string{"signed up", "logged in by SRP", "home DC 1", "SHA-256 equal",
		"preview on: webpage article", "AlreadySent", "InputMediaPhoto and Send both refused", "accepted request message", "users.getFullUser says protected",
		"re-send: Send refused locally", "the chat is open again", "L0 done: 42 PASS"} {
		require.Contains(t, text, want)
	}
	keys := sessionKeys(t, dir)

	// The rerun: both accounts exist and are logged out; their sessions are in dir.
	cfg := loopConfig(t, dir)
	cfg.Clean = true
	var second []StepResult
	t.Run("rerun", func(t *testing.T) { second = runLoop(t, f, cfg, log, report) })
	for _, r := range second {
		require.Equal(t, Pass, r.Result, "rerun %s %s: %s", r.ID, r.Name, r.Note)
	}
	require.Equal(t, 2, f.count("auth.signUp", 0), "no new sign-up on the rerun")
	_, err := os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist, "the scratch directory is removed")

	// Nothing secret in the report or the logs: the api hash, the password, the login code, the phones, the auth
	// keys of the kept sessions.
	all := out.String() + logText(logs)
	for _, secret := range []string{loopHash, loopPassword, loopPhoneA, loopPhoneB} {
		require.NotContains(t, all, secret)
	}
	require.NotRegexp(t, regexp.MustCompile(`\b11111\b`), all, "the login code")
	for _, k := range keys {
		require.NotContains(t, all, hex.EncodeToString(k))
		require.NotContains(t, all, base64.StdEncoding.EncodeToString(k))
	}
}

// sessionKeys reads the auth keys of the sessions kept in dir (0600 files).
func sessionKeys(t *testing.T, dir string) [][]byte {
	t.Helper()
	var keys [][]byte
	for _, name := range []string{sessionA, sessionB} {
		path := filepath.Join(dir, name)
		st, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
		s, err := fileStore{path: path}.Load(context.Background())
		require.NoError(t, err)
		require.Zero(t, s.UserID, "logged out at the end")
		for _, a := range s.DCs {
			keys = append(keys, a.Key)
		}
	}
	require.NotEmpty(t, keys)
	return keys
}

// testWriter shows the report in go test -v.
type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Helper()
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// TestLoopbackRefusesProduction runs the harness against a fake that does not say test_mode: the first step fails,
// nothing is sent after it (no phone number, no login), the cleanup sends nothing either.
func TestLoopbackRefusesProduction(t *testing.T) {
	f := newFakeTG(t, 4321, loopHash, false)
	cfg := loopConfig(t, filepath.Join(t.TempDir(), "l0"))
	out := &lockedBuffer{}
	h, err := New(cfg, f.target(), out, nil)
	require.NoError(t, err)
	t.Cleanup(h.Close)
	h.Play(func(_, _ string, body func() StepResult) bool { return body().Result != Fail })
	res := h.Results()
	require.Equal(t, Fail, res[0].Result)
	require.Contains(t, res[0].Note, "test_mode")
	for _, r := range res[1:] {
		if strings.HasPrefix(r.ID, "7.") {
			require.Equal(t, Skip, r.Result, r.ID)
		} else {
			require.Equal(t, NotRun, r.Result, r.ID)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Empty(t, f.calls, "nothing but help.getConfig reached the server")
}

// TestLoopbackBrokenImageURL: Telegram cannot fetch the image URL. The step warns, and the photo steps go on with
// the uploaded photo; nothing else changes.
func TestLoopbackBrokenImageURL(t *testing.T) {
	f := newFakeTG(t, 4321, loopHash, true)
	cfg := loopConfig(t, filepath.Join(t.TempDir(), "l0"))
	cfg.ImageURL = "https://example.com/broken.jpg"
	res := runLoop(t, f, cfg, nil, &lockedBuffer{})
	for _, r := range res {
		want := Pass
		switch r.ID {
		case "3.7":
			want = Warn
			require.Contains(t, r.Note, "Telegram refused the image URL")
			require.NotContains(t, r.Note, "broken.jpg")
		case "4.6":
			require.Contains(t, r.Note, "photo-up x")
			require.NotContains(t, r.Note, "photo-url")
		case "7.5":
			want = Skip
		}
		require.Equal(t, want, r.Result, "%s %s: %s", r.ID, r.Name, r.Note)
	}
}

// TestLoopbackPrivateProtectionRefused: Telegram refuses content protection in a private chat. Its steps skip, with
// the reason, and so does their cleanup; everything else passes.
func TestLoopbackPrivateProtectionRefused(t *testing.T) {
	f := newFakeTG(t, 4321, loopHash, true)
	f.mu.Lock()
	f.refusePrivate = true
	f.mu.Unlock()
	res := runLoop(t, f, loopConfig(t, filepath.Join(t.TempDir(), "l0")), nil, &lockedBuffer{})
	for _, r := range res {
		want := Pass
		switch r.ID {
		case "6.4":
			want = Skip
			require.Contains(t, r.Note, "Telegram refused noforwards in a private chat")
		case "6.5", "6.6", "7.2", "7.5":
			want = Skip
		}
		require.Equal(t, want, r.Result, "%s %s: %s", r.ID, r.Name, r.Note)
	}
}
