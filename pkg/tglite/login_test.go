package tglite

import (
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto/srp"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/rpc"
	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
	"github.com/devXpro/telegram/pkg/tl/tltest"
)

// Synthetic login secrets, distinctive enough to be searched for in logs and errors. The phone number has the form
// of Telegram's test numbers (99966XYYYY); none of them is real.
const (
	loginPhone    = "9996627413"
	loginCode     = "86413"
	loginHash     = "hash-7c1e5f0a9b"
	loginPassword = "pw-Qz7Kd2Vx9" //nolint:gosec // G101: a synthetic marker, no credential
	loginUserID   = int64(7_000_000_123)
)

// loginStep is one request a scripted login expects and what it answers: reply when set, else err, else answer.
type loginStep struct {
	method string
	check  func(t *testing.T, args *tl.Object)
	reply  func(args *tl.Object) (tl.Value, error)
	answer tl.Value
	err    error
}

// loginScript is a loginInvoker that expects the steps in order. It checks every request against TDLib's schema and
// passes every answer through the wire format, decoded as the method's result type.
type loginScript struct {
	t     *testing.T
	steps []loginStep
	calls []Call
	args  []*tl.Object
}

func newLoginScript(t *testing.T, steps ...loginStep) *loginScript {
	t.Helper()
	s := &loginScript{t: t, steps: steps}
	t.Cleanup(func() {
		if !t.Failed() {
			require.Empty(t, s.steps, "steps left over")
		}
	})
	return s
}

func (s *loginScript) InvokeCall(_ context.Context, call Call, method string, args ...tl.Field) (tl.Value, error) {
	t := s.t
	t.Helper()
	require.NotEmpty(t, s.steps, "unexpected request %s", method)
	step := s.steps[0]
	s.steps = s.steps[1:]
	require.Equal(t, step.method, method)
	sch := tdlib.Schema()
	req, err := sch.Request(method, args...)
	require.NoError(t, err)
	var b bin.Buffer
	require.NoError(t, req.Encode(&b))
	o, err := sch.DecodeRequest(&b, tl.DefaultLimits)
	require.NoError(t, err)
	s.calls = append(s.calls, call)
	s.args = append(s.args, o)
	if step.check != nil {
		step.check(t, o)
	}
	answer, err := step.answer, step.err
	if step.reply != nil {
		answer, err = step.reply(o)
	}
	if err != nil {
		return nil, err
	}
	return loginWire(t, req, answer), nil
}

// loginWire returns v as the client reads it as req's answer: encoded, then decoded as req's result type.
func loginWire(t *testing.T, req *tl.Request, v tl.Value) tl.Value {
	t.Helper()
	var b bin.Buffer
	if o, ok := v.(*tl.Object); ok {
		require.NoError(t, tdlib.Schema().Encode(&b, o))
	} else {
		require.NoError(t, tdlib.Schema().EncodeValue(&b, req.Result().String(), v))
	}
	resp := req.Response(tl.DefaultLimits)
	require.NoError(t, resp.Decode(&b))
	return resp.Value
}

// methods lists the methods the script was asked for.
func (s *loginScript) methods() []string {
	out := make([]string, 0, len(s.args))
	for _, a := range s.args {
		out = append(out, a.Name)
	}
	return out
}

// requireOnce checks that every request went as a login step does: at most once.
func (s *loginScript) requireOnce() {
	s.t.Helper()
	for i, c := range s.calls {
		require.Equal(s.t, Call{Once: true}, c, "request %d (%s)", i, s.args[i].Name)
	}
}

// sentCode is an auth.sentCode of the code type typ.
func sentCode(typ *tl.Object, extra ...tl.Field) *tl.Object {
	return tl.Obj("auth.sentCode", append([]tl.Field{tl.F("type", typ), tl.F("phone_code_hash", loginHash)},
		extra...)...)
}

// loginUser is the logged-in user as Telegram describes it.
func loginUser() *tl.Object {
	return tl.Obj("user", tl.F("self", true), tl.F("id", loginUserID), tl.F("first_name", "Ada"),
		tl.F("last_name", "Lovelace"), tl.F("username", "ada_test"), tl.F("phone", loginPhone))
}

func loginAuthorization() *tl.Object {
	return zeroObject("auth.authorization", tl.F("user", loginUser()))
}

var loginSelfWant = Self{ID: loginUserID, FirstName: "Ada", LastName: "Lovelace", Username: "ada_test"}

func floodWait(sec int) error {
	e := tgerr.New(420, fmt.Sprintf("FLOOD_WAIT_%d", sec))
	return &FloodWaitError{Wait: time.Duration(sec) * time.Second, Err: e}
}

func TestSendCodeTypes(t *testing.T) {
	for _, tc := range []struct {
		typ  *tl.Object
		want CodeType
		len  int
	}{
		{tl.Obj("auth.sentCodeTypeApp", tl.F("length", 5)), CodeApp, 5},
		{tl.Obj("auth.sentCodeTypeSms", tl.F("length", 6)), CodeSMS, 6},
		{tl.Obj("auth.sentCodeTypeCall", tl.F("length", 5)), CodeCall, 5},
		{tl.Obj("auth.sentCodeTypeMissedCall", tl.F("prefix", "+999"), tl.F("length", 4)), CodeMissedCall, 4},
		{tl.Obj("auth.sentCodeTypeEmailCode", tl.F("email_pattern", "a***@example.org"), tl.F("length", 6)),
			CodeEmail, 6},
		{tl.Obj("auth.sentCodeTypeFragmentSms", tl.F("url", "https://fragment.example/"), tl.F("length", 5)),
			CodeFragmentSMS, 5},
		{tl.Obj("auth.sentCodeTypeSmsWord"), CodeSMSWord, 0},
		{tl.Obj("auth.sentCodeTypeSmsPhrase", tl.F("beginning", "a")), CodeSMSPhrase, 0},
	} {
		t.Run(tc.typ.Name, func(t *testing.T) {
			s := newLoginScript(t, loginStep{
				method: "auth.sendCode",
				check: func(t *testing.T, args *tl.Object) {
					phone, _ := args.Str("phone_number")
					id, _ := args.Int("api_id")
					hash, _ := args.Str("api_hash")
					settings, _ := args.Obj("settings")
					require.Equal(t, loginPhone, phone)
					require.Equal(t, int32(42), id)
					require.Equal(t, "0123456789abcdef", hash)
					require.True(t, settings.Is("codeSettings"))
					require.Empty(t, settings.Fields, "default code settings: no flash or missed calls, no Firebase")
				},
				answer: sentCode(tc.typ),
			})
			got, err := loginSendCode(testCtx(t), s, 42, "0123456789abcdef", loginPhone)
			require.NoError(t, err)
			require.Equal(t, SentCode{Type: tc.want, Length: tc.len, Hash: loginHash}, got)
			s.requireOnce()
		})
	}
}

func TestSendCodeNextAndTimeout(t *testing.T) {
	for _, tc := range []struct {
		next string
		want CodeType
	}{
		{"auth.codeTypeSms", CodeSMS},
		{"auth.codeTypeCall", CodeCall},
		{"auth.codeTypeFlashCall", CodeFlashCall},
		{"auth.codeTypeMissedCall", CodeMissedCall},
		{"auth.codeTypeFragmentSms", CodeFragmentSMS},
	} {
		t.Run(tc.next, func(t *testing.T) {
			s := newLoginScript(t, loginStep{method: "auth.sendCode", answer: sentCode(
				tl.Obj("auth.sentCodeTypeApp", tl.F("length", 5)), tl.F("next_type", tl.Obj(tc.next)),
				tl.F("timeout", 60))})
			got, err := loginSendCode(testCtx(t), s, 1, "h", loginPhone)
			require.NoError(t, err)
			require.Equal(t, SentCode{Type: CodeApp, Length: 5, Next: tc.want, Timeout: time.Minute, Hash: loginHash}, got)
		})
	}
}

func TestSendCodeRefused(t *testing.T) {
	flood := floodWait(300)
	for _, tc := range []struct {
		name   string
		answer tl.Value
		err    error
		want   error // errors.Is
		rpc    string
	}{
		{name: "email setup required", answer: sentCode(tl.Obj("auth.sentCodeTypeSetUpEmailRequired")),
			want: ErrEmailSetupRequired},
		{name: "flash call", answer: sentCode(tl.Obj("auth.sentCodeTypeFlashCall", tl.F("pattern", "999*"))),
			want: ErrLoginUnsupported},
		{name: "firebase sms", answer: sentCode(tl.Obj("auth.sentCodeTypeFirebaseSms", tl.F("length", 5))),
			want: ErrLoginUnsupported},
		{name: "payment required", answer: zeroObject("auth.sentCodePaymentRequired",
			tl.F("phone_code_hash", loginHash)), want: ErrPaymentRequired},
		{name: "a success that asks for a sign-up", answer: tl.Obj("auth.sentCodeSuccess",
			tl.F("authorization", zeroObject("auth.authorizationSignUpRequired"))), want: ErrSignUpRequired},
		{name: "phone invalid", err: tgerr.New(400, "PHONE_NUMBER_INVALID"), want: ErrPhoneInvalid,
			rpc: "PHONE_NUMBER_INVALID"},
		{name: "phone banned", err: tgerr.New(400, "PHONE_NUMBER_BANNED"), want: ErrPhoneBanned,
			rpc: "PHONE_NUMBER_BANNED"},
		{name: "no account", err: tgerr.New(400, "PHONE_NUMBER_UNOCCUPIED"), want: ErrSignUpRequired,
			rpc: "PHONE_NUMBER_UNOCCUPIED"},
		{name: "too many codes", err: tgerr.New(400, "PHONE_NUMBER_FLOOD"), rpc: "PHONE_NUMBER_FLOOD"},
		{name: "bad app", err: tgerr.New(400, "API_ID_INVALID"), rpc: "API_ID_INVALID"},
		{name: "flood wait", err: flood, want: flood, rpc: "FLOOD_WAIT"},
		{name: "unavailable", err: unavailable(rpc.ErrEngineClosed), want: ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLoginScript(t, loginStep{method: "auth.sendCode", answer: tc.answer, err: tc.err})
			_, err := loginSendCode(testCtx(t), s, 1, "h", loginPhone)
			require.Error(t, err)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			if tc.rpc != "" {
				require.True(t, tgerr.Is(err, tc.rpc), "the RPC error stays in the chain")
			}
			if tc.err != nil && tc.want == nil {
				require.Same(t, tc.err, err, "other refusals as they are")
			}
			requireNoLoginSecrets(t, err.Error())
		})
	}
	t.Run("flood wait as the core's type", func(t *testing.T) {
		s := newLoginScript(t, loginStep{method: "auth.sendCode", err: flood})
		_, err := loginSendCode(testCtx(t), s, 1, "h", loginPhone)
		var fw *FloodWaitError
		require.ErrorAs(t, err, &fw)
		require.Equal(t, 300*time.Second, fw.Wait)
	})
}

func TestSendCodeSuccess(t *testing.T) {
	s := newLoginScript(t, loginStep{method: "auth.sendCode",
		answer: tl.Obj("auth.sentCodeSuccess", tl.F("authorization", loginAuthorization()))})
	got, err := loginSendCode(testCtx(t), s, 1, "h", loginPhone)
	require.NoError(t, err)
	require.NotNil(t, got.Self)
	require.Equal(t, loginSelfWant, *got.Self)
	require.Equal(t, SentCode{Self: got.Self}, got)
}

func TestSentCodeHidesHash(t *testing.T) {
	sc := SentCode{Type: CodeSMS, Length: 5, Next: CodeCall, Timeout: time.Minute, Hash: loginHash}
	for _, s := range []string{sc.String(), fmt.Sprint(sc), fmt.Sprintf("%v %+v %#v %s", sc, sc, sc, sc)} {
		require.NotContains(t, s, loginHash)
		require.Contains(t, s, "sms")
	}
	require.Equal(t, "CodeType(99)", CodeType(99).String())
	require.Equal(t, "none", CodeNone.String())
}

func TestSignIn(t *testing.T) {
	ctx := testCtx(t)
	t.Run("phone code", func(t *testing.T) {
		s := newLoginScript(t, loginStep{
			method: "auth.signIn",
			check: func(t *testing.T, args *tl.Object) {
				phone, _ := args.Str("phone_number")
				hash, _ := args.Str("phone_code_hash")
				code, _ := args.Str("phone_code")
				require.Equal(t, loginPhone, phone)
				require.Equal(t, loginHash, hash)
				require.Equal(t, loginCode, code)
				require.False(t, args.Has("email_verification"))
			},
			answer: loginAuthorization(),
		})
		me, err := loginSignIn(ctx, s, loginPhone, SentCode{Type: CodeSMS, Hash: loginHash}, loginCode)
		require.NoError(t, err)
		require.Equal(t, loginSelfWant, me)
		s.requireOnce()
	})
	t.Run("e-mail code", func(t *testing.T) {
		s := newLoginScript(t, loginStep{
			method: "auth.signIn",
			check: func(t *testing.T, args *tl.Object) {
				require.False(t, args.Has("phone_code"))
				ev, _ := args.Obj("email_verification")
				require.True(t, ev.Is("emailVerificationCode"))
				code, _ := ev.Str("code")
				require.Equal(t, loginCode, code)
			},
			answer: testAuthorization(loginUserID),
		})
		me, err := loginSignIn(ctx, s, loginPhone, SentCode{Type: CodeEmail, Hash: loginHash}, loginCode)
		require.NoError(t, err)
		require.Equal(t, Self{ID: loginUserID}, me, "a userEmpty gives the id alone")
	})
}

func TestSignInRefused(t *testing.T) {
	flood := floodWait(45)
	for _, tc := range []struct {
		name   string
		answer tl.Value
		err    error
		want   error
		rpc    string
	}{
		{name: "password needed", err: tgerr.New(401, "SESSION_PASSWORD_NEEDED"), want: ErrPasswordNeeded,
			rpc: "SESSION_PASSWORD_NEEDED"},
		{name: "wrong code", err: tgerr.New(400, "PHONE_CODE_INVALID"), want: ErrCodeInvalid, rpc: "PHONE_CODE_INVALID"},
		{name: "empty code", err: tgerr.New(400, "PHONE_CODE_EMPTY"), want: ErrCodeInvalid},
		{name: "wrong e-mail code", err: tgerr.New(400, "EMAIL_CODE_INVALID"), want: ErrCodeInvalid},
		{name: "expired code", err: tgerr.New(400, "PHONE_CODE_EXPIRED"), want: ErrCodeExpired,
			rpc: "PHONE_CODE_EXPIRED"},
		{name: "expired e-mail code", err: tgerr.New(400, "EMAIL_CODE_EXPIRED"), want: ErrCodeExpired},
		{name: "no hash", err: tgerr.New(400, "PHONE_CODE_HASH_EMPTY"), want: ErrCodeExpired},
		{name: "sign up required", answer: zeroObject("auth.authorizationSignUpRequired"), want: ErrSignUpRequired},
		{name: "unoccupied", err: tgerr.New(400, "PHONE_NUMBER_UNOCCUPIED"), want: ErrSignUpRequired},
		{name: "phone invalid", err: tgerr.New(400, "PHONE_NUMBER_INVALID"), want: ErrPhoneInvalid},
		{name: "restart", err: tgerr.New(500, "AUTH_RESTART"), rpc: "AUTH_RESTART"},
		{name: "flood wait", err: flood, want: flood},
		{name: "unexpected answer", answer: zeroObject("auth.authorization", tl.F("user",
			tl.Obj("userEmpty", tl.F("id", int64(0))))), want: errUnexpected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLoginScript(t, loginStep{method: "auth.signIn", answer: tc.answer, err: tc.err})
			_, err := loginSignIn(testCtx(t), s, loginPhone, SentCode{Type: CodeSMS, Hash: loginHash}, loginCode)
			require.Error(t, err)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			if tc.rpc != "" {
				require.True(t, tgerr.Is(err, tc.rpc))
			}
			requireNoLoginSecrets(t, err.Error())
		})
	}
}

func TestLogOut(t *testing.T) {
	ctx := testCtx(t)
	s := newLoginScript(t, loginStep{method: "auth.logOut", answer: tl.Obj("auth.loggedOut",
		tl.F("future_auth_token", []byte("token")))})
	require.NoError(t, loginLogOut(ctx, s))
	require.Equal(t, []Call{{}}, s.calls, "a logout may be repeated")

	gone := revoked(tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
	s = newLoginScript(t, loginStep{method: "auth.logOut", err: gone})
	err := loginLogOut(ctx, s)
	require.ErrorIs(t, err, errLoggedOutBefore)
	require.ErrorIs(t, err, ErrSessionRevoked)

	down := unavailable(rpc.ErrEngineClosed)
	s = newLoginScript(t, loginStep{method: "auth.logOut", err: down})
	require.Same(t, down, loginLogOut(ctx, s))
}

func TestSelf(t *testing.T) {
	ctx := testCtx(t)
	s := newLoginScript(t, loginStep{
		method: "users.getUsers",
		check: func(t *testing.T, args *tl.Object) {
			ids, _ := args.List("id")
			require.Len(t, ids, 1)
			require.True(t, ids[0].(*tl.Object).Is("inputUserSelf"))
		},
		answer: []tl.Value{loginUser()},
	})
	me, err := loginSelf(ctx, s)
	require.NoError(t, err)
	require.Equal(t, loginSelfWant, me)
	require.Equal(t, []Call{{}}, s.calls)

	gone := revoked(tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
	for _, tc := range []struct {
		name   string
		answer tl.Value
		err    error
		want   error
	}{
		{name: "not logged in", err: gone, want: ErrSessionRevoked},
		{name: "no user", answer: []tl.Value{}, want: errUnexpected},
		{name: "two users", answer: []tl.Value{loginUser(), loginUser()}, want: errUnexpected},
		{name: "empty user", answer: []tl.Value{tl.Obj("userEmpty", tl.F("id", loginUserID))}, want: errUnexpected},
		{name: "zero id", answer: []tl.Value{tl.Obj("user", tl.F("id", int64(0)))}, want: errUnexpected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLoginScript(t, loginStep{method: "users.getUsers", answer: tc.answer, err: tc.err})
			_, err := loginSelf(ctx, s)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

// ---- SRP ----

// srpTestP is a safe 2048-bit prime with g = 3, from gotd's crypto/srp test vector (Telegram's published dh_prime).
const srpTestP = "C71CAEB9C6B1C9048E6C522F70F13F73980D40238E3E21C14934D037563D930F" +
	"48198A0AA7C14058229493D22530F4DBFA336F6E0AC925139543AED44CCE7C37" +
	"20FD51F69458705AC68CD4FE6B6B13ABDC9746512969328454F18FAF8C595F64" +
	"2477FE96BB2A941D5BCD1D4AC8CC49880708FA9B378E3C4F3A9060BEE67CF9A4" +
	"A4A695811051907E162753B56B0F6B410DBA74D8A84B2A14B3144E0EF1284754" +
	"FD17ED950D5965B4B9DD46582DB1178D169C6BC465B0D6FF9CA3928FEF5B9AE4" +
	"E418FC15E83EBEA0F87FA9FF5EED70050DED2849F47BF959D956850CE929851F" +
	"0D8115F635B105EE2E4E15D04B2454BF6F4FADF034B10403119CD8E3B92FCC5B"

func mustHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

// The SRP of core.telegram.org/api/srp, written here from that description alone, for both sides.

func srpH(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

// srpSH is SH(data, salt) = H(salt | data | salt).
func srpSH(data, salt []byte) []byte { return srpH(salt, data, salt) }

// srpX is x = PH2(password, salt1, salt2) as a number.
func srpX(t testing.TB, password, salt1, salt2 []byte) *big.Int {
	t.Helper()
	ph1 := srpSH(srpSH(password, salt1), salt2)
	k, err := pbkdf2.Key(sha512.New, string(ph1), salt1, 100000, 64)
	require.NoError(t, err)
	return new(big.Int).SetBytes(srpSH(k, salt2))
}

// srpPad is x as 256 big-endian bytes.
func srpPad(x *big.Int) []byte { return x.FillBytes(make([]byte, 256)) }

// srpK is k = H(p | g).
func srpK(p *big.Int, g int) *big.Int {
	return new(big.Int).SetBytes(srpH(srpPad(p), srpPad(big.NewInt(int64(g)))))
}

// srpM1 is M1 = H(H(p) xor H(g) | H(salt1) | H(salt2) | g_a | g_b | k_a).
func srpM1(p *big.Int, g int, salt1, salt2 []byte, ga, gb *big.Int, ka []byte) []byte {
	hp, hg := srpH(srpPad(p)), srpH(srpPad(big.NewInt(int64(g))))
	x := make([]byte, len(hp))
	for i := range x {
		x[i] = hp[i] ^ hg[i]
	}
	return srpH(x, srpH(salt1), srpH(salt2), srpPad(ga), srpPad(gb), ka)
}

// srpClientRef is the client side: g_a and M1 for the random a.
func srpClientRef(t testing.TB, password, salt1, salt2 []byte, g int, p, a, gb *big.Int) (ga *big.Int, m1 []byte) {
	t.Helper()
	gBig := big.NewInt(int64(g))
	ga = new(big.Int).Exp(gBig, a, p)
	u := new(big.Int).SetBytes(srpH(srpPad(ga), srpPad(gb)))
	x := srpX(t, password, salt1, salt2)
	v := new(big.Int).Exp(gBig, x, p)
	kv := new(big.Int).Mod(new(big.Int).Mul(srpK(p, g), v), p)
	base := new(big.Int).Mod(new(big.Int).Sub(gb, kv), p)
	sa := new(big.Int).Exp(base, new(big.Int).Add(a, new(big.Int).Mul(u, x)), p)
	return ga, srpM1(p, g, salt1, salt2, ga, gb, srpH(srpPad(sa)))
}

// srpServer is the server side: it keeps the verifier v = g^x of a password and checks a client's A and M1.
type srpServer struct {
	g            int
	p            *big.Int
	salt1, salt2 []byte
	v, b, gb     *big.Int
	id           int64
}

func newSRPServer(t testing.TB, id int64) *srpServer {
	t.Helper()
	s := &srpServer{g: 3, p: new(big.Int).SetBytes(mustHex(t, srpTestP)), id: id,
		salt1: make([]byte, 40), salt2: make([]byte, 16)}
	_, _ = rand.Read(s.salt1)
	_, _ = rand.Read(s.salt2)
	x := srpX(t, []byte(loginPassword), s.salt1, s.salt2)
	gBig := big.NewInt(int64(s.g))
	s.v = new(big.Int).Exp(gBig, x, s.p)
	b := make([]byte, 256)
	_, _ = rand.Read(b)
	s.b = new(big.Int).SetBytes(b)
	// g_b = (k*v + g^b) mod p
	s.gb = new(big.Int).Mod(new(big.Int).Add(new(big.Int).Mul(srpK(s.p, s.g), s.v), new(big.Int).Exp(gBig, s.b, s.p)),
		s.p)
	return s
}

// accountPassword is the server's account.password.
func (s *srpServer) accountPassword() *tl.Object {
	return s.accountPasswordWith(tl.Obj(srpAlgo, tl.F("salt1", s.salt1), tl.F("salt2", s.salt2),
		tl.F("g", s.g), tl.F("p", srpPad(s.p))), srpPad(s.gb))
}

func (s *srpServer) accountPasswordWith(algo *tl.Object, gb []byte) *tl.Object {
	return tl.Obj("account.password", tl.F("has_password", true), tl.F("current_algo", algo), tl.F("srp_B", gb),
		tl.F("srp_id", s.id), tl.F("hint", "test hint"), tl.F("new_algo", tl.Obj("passwordKdfAlgoUnknown")),
		tl.F("new_secure_algo", tl.Obj("securePasswordKdfAlgoUnknown")), tl.F("secure_random", make([]byte, 256)))
}

// check verifies an inputCheckPasswordSRP as Telegram would: S = (A * v^u)^b, K = H(S), M1.
func (s *srpServer) check(in *tl.Object) bool {
	id, _ := in.Long("srp_id")
	aBytes, _ := in.Bytes("A")
	m1, _ := in.Bytes("M1")
	if !in.Is("inputCheckPasswordSRP") || id != s.id || len(aBytes) != 256 {
		return false
	}
	ga := new(big.Int).SetBytes(aBytes)
	if new(big.Int).Mod(ga, s.p).Sign() == 0 {
		return false
	}
	u := new(big.Int).SetBytes(srpH(srpPad(ga), srpPad(s.gb)))
	base := new(big.Int).Mod(new(big.Int).Mul(ga, new(big.Int).Exp(s.v, u, s.p)), s.p)
	sb := new(big.Int).Exp(base, s.b, s.p)
	return bytes.Equal(m1, srpM1(s.p, s.g, s.salt1, s.salt2, ga, s.gb, srpH(srpPad(sb))))
}

// answer answers auth.checkPassword: an authorization for a right proof, PASSWORD_HASH_INVALID for a wrong one.
func (s *srpServer) answer(args *tl.Object) (tl.Value, error) {
	in, _ := args.Obj("password")
	if !s.check(in) {
		return nil, tgerr.New(400, "PASSWORD_HASH_INVALID")
	}
	return loginAuthorization(), nil
}

// TestSRPReferenceAgainstGotdVector checks the test's own SRP against gotd's vector: a = 1, so g_a = 3, and M1.
func TestSRPReferenceAgainstGotdVector(t *testing.T) {
	gb := new(big.Int).SetBytes(mustHex(t, "9C52401A6A8084EC82F01C3725D3FB448BD2F0C909F9D97726EAC4B7A74172D9"+
		"52F02466BE6734FA274D2B7429E27397F10372D66B400B80A5C5AE3F28B17BF3"+
		"105D7A2D2A885998CDC2DEFC208AEC217AB58859A9ABC2374AD93DC285F4B3FB"+
		"CAFF4143D7888F2425BD2FB711B25609CEB21757D935B1EF2F042173AD0CE2FE"+
		"0E474DAC53914BD25A8A9AED4AEA8953D55CB88621DB37B871EA0D04393AC098"+
		"7F68094CCC9DE8239251375D8FFFD263316CD528C097B7BC9FB919FBEDB76C52"+
		"5DF3413C374EE076D97A1E6D352BB7CC80FD13651B04B32E2E48C5268150842C"+
		"FD07CF855958B1B5EA9C36FDAD697FE3AEC8DCC6B1EFEC36874AF226204676CF"))
	salt1 := mustHex(t, "4D11FB6BEC38F9D2546BB0F61E4F1C99A1BC0DB8F0D5F35B1291B37B213123D7ED48F3C6794D495B")
	salt2 := mustHex(t, "A1B181AAFE88188680AE32860D60BB01")
	p := new(big.Int).SetBytes(mustHex(t, srpTestP))
	password := []byte("123123")

	ga, m1 := srpClientRef(t, password, salt1, salt2, 3, p, big.NewInt(1), gb)
	require.Equal(t, int64(3), ga.Int64())
	require.Equal(t, "999DF906BDA2C6CBB52F503406EBA2D0D0503ACE0CC302C38F13EE5010AD4051", strings.ToUpper(hex.EncodeToString(m1)))

	// Our proof refuses that a: g_a = 3 is far below the safe range.
	params := srpParams{id: 1, b: srpPad(gb), in: srp.Input{Salt1: salt1, Salt2: salt2, G: 3, P: srpPad(p)}}
	one := make([]byte, 256)
	one[255] = 1
	_, _, err := srpProof(bytes.NewReader(bytes.Repeat(one, srpTries)), password, params)
	require.ErrorContains(t, err, "no random number gave a safe g_a")
}

// TestSRPProofMatchesReference checks our proof against the reference client for the same a, and against the
// reference server.
func TestSRPProofMatchesReference(t *testing.T) {
	srv := newSRPServer(t, 77)
	params, err := srpParamsOf(loginWire(t, mustRequest(t, "account.getPassword"), srv.accountPassword()))
	require.NoError(t, err)
	aBytes := make([]byte, 256)
	_, _ = rand.Read(aBytes)
	a, m1, err := srpProof(bytes.NewReader(aBytes), []byte(loginPassword), params)
	require.NoError(t, err)

	refA, refM1 := srpClientRef(t, []byte(loginPassword), srv.salt1, srv.salt2, srv.g, srv.p,
		new(big.Int).SetBytes(aBytes), srv.gb)
	require.Equal(t, srpPad(refA), a)
	require.Equal(t, refM1, m1)
	in := tl.Obj("inputCheckPasswordSRP", tl.F("srp_id", int64(77)), tl.F("A", a), tl.F("M1", m1))
	require.True(t, srv.check(in))
	_, wrongM1, err := srpProof(rand.Reader, []byte("another password"), params)
	require.NoError(t, err)
	require.False(t, srv.check(tl.Obj("inputCheckPasswordSRP", tl.F("srp_id", int64(77)), tl.F("A", a),
		tl.F("M1", wrongM1))))
}

func mustRequest(t *testing.T, method string, args ...tl.Field) *tl.Request {
	t.Helper()
	r, err := tdlib.Schema().Request(method, args...)
	require.NoError(t, err)
	return r
}

func TestCheckPassword(t *testing.T) {
	ctx := testCtx(t)
	srv := newSRPServer(t, 77)

	t.Run("right", func(t *testing.T) {
		pw := []byte(loginPassword)
		s := newLoginScript(t,
			loginStep{method: "account.getPassword", answer: srv.accountPassword()},
			loginStep{method: "auth.checkPassword", reply: srv.answer})
		me, err := loginCheckPassword(ctx, s, rand.Reader, pw)
		require.NoError(t, err)
		require.Equal(t, loginSelfWant, me)
		require.Equal(t, make([]byte, len(loginPassword)), pw, "the password is wiped")
		s.requireOnce()
	})
	t.Run("wrong", func(t *testing.T) {
		pw := []byte("not the password")
		s := newLoginScript(t,
			loginStep{method: "account.getPassword", answer: srv.accountPassword()},
			loginStep{method: "auth.checkPassword", reply: srv.answer})
		_, err := loginCheckPassword(ctx, s, rand.Reader, pw)
		require.ErrorIs(t, err, ErrPasswordInvalid)
		require.True(t, tgerr.Is(err, "PASSWORD_HASH_INVALID"))
		require.Equal(t, make([]byte, len(pw)), pw, "wiped on failure too")
	})
	t.Run("SRP_ID_INVALID once", func(t *testing.T) {
		fresh := newSRPServer(t, 78)
		s := newLoginScript(t,
			loginStep{method: "account.getPassword", answer: srv.accountPassword()},
			loginStep{method: "auth.checkPassword", err: tgerr.New(400, "SRP_ID_INVALID")},
			loginStep{method: "account.getPassword", answer: fresh.accountPassword()},
			loginStep{method: "auth.checkPassword", reply: fresh.answer})
		me, err := loginCheckPassword(ctx, s, rand.Reader, []byte(loginPassword))
		require.NoError(t, err)
		require.Equal(t, loginSelfWant, me)
		s.requireOnce()
	})
	t.Run("SRP_ID_INVALID twice", func(t *testing.T) {
		s := newLoginScript(t,
			loginStep{method: "account.getPassword", answer: srv.accountPassword()},
			loginStep{method: "auth.checkPassword", err: tgerr.New(400, "SRP_ID_INVALID")},
			loginStep{method: "account.getPassword", answer: srv.accountPassword()},
			loginStep{method: "auth.checkPassword", err: tgerr.New(400, "SRP_ID_INVALID")})
		_, err := loginCheckPassword(ctx, s, rand.Reader, []byte(loginPassword))
		require.True(t, tgerr.Is(err, "SRP_ID_INVALID"))
	})
	t.Run("flood wait", func(t *testing.T) {
		flood := floodWait(60)
		s := newLoginScript(t,
			loginStep{method: "account.getPassword", answer: srv.accountPassword()},
			loginStep{method: "auth.checkPassword", err: flood})
		_, err := loginCheckPassword(ctx, s, rand.Reader, []byte(loginPassword))
		require.ErrorIs(t, err, flood)
		s = newLoginScript(t, loginStep{method: "account.getPassword", err: flood})
		_, err = loginCheckPassword(ctx, s, rand.Reader, []byte(loginPassword))
		require.ErrorIs(t, err, flood)
	})
}

func TestCheckPasswordRefusesParameters(t *testing.T) {
	ctx := testCtx(t)
	srv := newSRPServer(t, 77)
	algo := func(g int, p []byte) *tl.Object {
		return tl.Obj(srpAlgo, tl.F("salt1", srv.salt1), tl.F("salt2", srv.salt2), tl.F("g", g), tl.F("p", p))
	}
	p := srpPad(srv.p)
	notPrime := srpPad(new(big.Int).Add(srv.p, big.NewInt(2)))
	low := new(big.Int).Lsh(big.NewInt(1), srpBits-64)
	// Without has_password, and so without current_algo, srp_B and srp_id (flags.2 too).
	noPassword := tl.Obj("account.password", tl.F("new_algo", tl.Obj("passwordKdfAlgoUnknown")),
		tl.F("new_secure_algo", tl.Obj("securePasswordKdfAlgoUnknown")), tl.F("secure_random", []byte{}))
	for _, tc := range []struct {
		name   string
		answer *tl.Object
		want   error
	}{
		{"unknown algorithm", srv.accountPasswordWith(tl.Obj("passwordKdfAlgoUnknown"), srpPad(srv.gb)),
			ErrPasswordAlgoUnsupported},
		{"no password", noPassword, errNoPassword},
		{"g not a generator", srv.accountPasswordWith(algo(9, p), srpPad(srv.gb)), errSRPParams},
		{"g not a residue", srv.accountPasswordWith(algo(2, p), srpPad(srv.gb)), errSRPParams},
		{"p not prime", srv.accountPasswordWith(algo(3, notPrime), srpPad(srv.gb)), errSRPParams},
		{"p too short", srv.accountPasswordWith(algo(3, p[1:]), srpPad(srv.gb)), errSRPParams},
		{"g_b zero", srv.accountPasswordWith(algo(3, p), []byte{0}), errSRPParams},
		{"g_b one", srv.accountPasswordWith(algo(3, p), []byte{1}), errSRPParams},
		{"g_b below the safe range", srv.accountPasswordWith(algo(3, p), srpPad(low)), errSRPParams},
		{"g_b p-1", srv.accountPasswordWith(algo(3, p), srpPad(new(big.Int).Sub(srv.p, big.NewInt(1)))),
			errSRPParams},
		{"g_b p", srv.accountPasswordWith(algo(3, p), p), errSRPParams},
		{"g_b too long", srv.accountPasswordWith(algo(3, p), append([]byte{1}, srpPad(srv.gb)...)), errSRPParams},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pw := []byte(loginPassword)
			s := newLoginScript(t, loginStep{method: "account.getPassword", answer: tc.answer})
			_, err := loginCheckPassword(ctx, s, rand.Reader, pw)
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, []string{"account.getPassword"}, s.methods(), "no proof sent")
			require.Equal(t, make([]byte, len(pw)), pw)
			requireNoLoginSecrets(t, err.Error())
		})
	}
	t.Run("random fails", func(t *testing.T) {
		s := newLoginScript(t, loginStep{method: "account.getPassword", answer: srv.accountPassword()})
		_, err := loginCheckPassword(ctx, s, iotest.ErrReader(io.ErrUnexpectedEOF), []byte(loginPassword))
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	})
}

// ---- through the client ----

// loginNet answers the login requests of a fake network like Telegram would: DC 2 sends the number to DC 4, which
// asks for the cloud password and checks it by SRP.
type loginNet struct {
	srv *srpServer

	mu     sync.Mutex
	proofs [][]byte                                  // the A and M1 values the client sent
	extra  func(fc *fakeConn, call *tl.Object) error // first say on a request; nil: none
}

func (ln *loginNet) answer(_ context.Context, fc *fakeConn, in bin.Encoder, out bin.Decoder) error {
	call := tlCall(in)
	if call == nil {
		return echo(in, out)
	}
	if ln.extra != nil {
		if err := ln.extra(fc, call); err != nil {
			return err
		}
	}
	if fc.dc == 2 && call.Name == "auth.sendCode" {
		return tgerr.New(303, "PHONE_MIGRATE_4")
	}
	if fc.dc != 4 {
		return tgerr.New(400, "UNEXPECTED_DC")
	}
	switch call.Name {
	case "auth.sendCode":
		return reply(out, sentCode(tl.Obj("auth.sentCodeTypeApp", tl.F("length", 5))))
	case "auth.signIn":
		if code, _ := call.Str("phone_code"); code != loginCode {
			return tgerr.New(400, "PHONE_CODE_INVALID")
		}
		return tgerr.New(401, "SESSION_PASSWORD_NEEDED")
	case "account.getPassword":
		return reply(out, ln.srv.accountPassword())
	case "auth.checkPassword":
		in, _ := call.Obj("password")
		a, _ := in.Bytes("A")
		m1, _ := in.Bytes("M1")
		ln.mu.Lock()
		ln.proofs = append(ln.proofs, bytes.Clone(a), bytes.Clone(m1))
		ln.mu.Unlock()
		v, err := ln.srv.answer(call)
		if err != nil {
			return err
		}
		return reply(out, v.(*tl.Object))
	case "users.getUsers":
		var b bin.Buffer
		if err := tdlib.Schema().EncodeValue(&b, "Vector<User>", []tl.Value{loginUser()}); err != nil {
			return err
		}
		return out.Decode(&b)
	case "auth.logOut":
		return reply(out, tl.Obj("auth.loggedOut"))
	}
	return tgerr.New(400, "METHOD_NOT_EXPECTED")
}

// loginMethods lists the TL methods the fake network got, with their DCs.
func loginMethods(reqs []sentReq) []string {
	var out []string
	for _, r := range reqs {
		if r.method != "" {
			out = append(out, fmt.Sprintf("%d:%s", r.dc, r.method))
		}
	}
	return out
}

func TestLoginThroughClient(t *testing.T) {
	ctx := testCtx(t)
	ln := &loginNet{srv: newSRPServer(t, 91)}
	fn := newFakeNet()
	fn.answer = ln.answer
	store := &MemoryStore{}
	tc := newTestClient(t, fn, store, Config{})
	tc.start(t)

	sent, err := tc.SendCode(ctx, loginPhone)
	require.NoError(t, err)
	require.Equal(t, SentCode{Type: CodeApp, Length: 5, Hash: loginHash}, sent)
	require.Equal(t, 4, tc.Session().HomeDC, "PHONE_MIGRATE followed before the login")

	var errs []error
	_, err = tc.SignIn(ctx, loginPhone, sent, "00000")
	require.ErrorIs(t, err, ErrCodeInvalid)
	errs = append(errs, err)
	_, err = tc.SignIn(ctx, loginPhone, sent, loginCode)
	require.ErrorIs(t, err, ErrPasswordNeeded)
	errs = append(errs, err)
	_, err = tc.CheckPassword(ctx, []byte("wrong password"))
	require.ErrorIs(t, err, ErrPasswordInvalid)
	errs = append(errs, err)
	require.Zero(t, tc.Session().UserID)

	pw := []byte(loginPassword)
	me, err := tc.CheckPassword(ctx, pw)
	require.NoError(t, err)
	require.Equal(t, loginSelfWant, me)
	require.Equal(t, make([]byte, len(pw)), pw)
	require.Equal(t, loginUserID, tc.Session().UserID, "the core recorded the login")
	saved, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, loginUserID, saved.UserID)

	me, err = tc.Self(ctx)
	require.NoError(t, err)
	require.Equal(t, loginSelfWant, me)

	require.NoError(t, tc.LogOut(ctx))
	require.Zero(t, tc.Session().UserID)

	require.Equal(t, []string{
		"2:auth.sendCode", "4:auth.sendCode", "4:auth.signIn", "4:auth.signIn",
		"4:account.getPassword", "4:auth.checkPassword", "4:account.getPassword", "4:auth.checkPassword",
		"4:users.getUsers", "4:auth.logOut",
	}, loginMethods(fn.requests()))
	require.Empty(t, tc.waits.all())

	// No secret of the login in the logs (Debug level) or the errors.
	texts := []string{tc.logs.String()}
	for _, err := range errs {
		texts = append(texts, err.Error(), fmt.Sprintf("%+v", err))
	}
	ln.mu.Lock()
	proofs := ln.proofs
	ln.mu.Unlock()
	require.Len(t, proofs, 4)
	requireNoLoginSecrets(t, texts, proofs...)
}

func TestLoginStepsGoOnce(t *testing.T) {
	ctx := testCtx(t)
	ln := &loginNet{srv: newSRPServer(t, 92)}
	fn := newFakeNet()
	fn.answer = ln.answer
	tc := newTestClient(t, fn, NewMemoryStore(Session{HomeDC: 4}), Config{MaxRetries: 5})
	tc.start(t)

	for _, tt := range []struct {
		name string
		fail error
		want error
		step func() error
	}{
		{"send code, connection lost", fmt.Errorf("fake: %w", rpc.ErrEngineClosed), ErrUnavailable, func() error {
			_, err := tc.SendCode(ctx, loginPhone)
			return err
		}},
		{"sign in, internal error", tgerr.New(500, "INTERNAL"), ErrUnavailable, func() error {
			_, err := tc.SignIn(ctx, loginPhone, SentCode{Type: CodeSMS, Hash: loginHash}, loginCode)
			return err
		}},
		{"sign in, flood wait", tgerr.New(420, "FLOOD_WAIT_2"), &FloodWaitError{}, func() error {
			_, err := tc.SignIn(ctx, loginPhone, SentCode{Type: CodeSMS, Hash: loginHash}, loginCode)
			return err
		}},
		{"password, connection lost", fmt.Errorf("fake: %w", rpc.ErrResultLost), ErrUnavailable, func() error {
			_, err := tc.CheckPassword(ctx, []byte(loginPassword))
			return err
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fn.mu.Lock()
			fn.sent = nil
			fn.mu.Unlock()
			ln.extra = func(*fakeConn, *tl.Object) error { return tt.fail }
			err := tt.step()
			var fw *FloodWaitError
			if errors.As(tt.want, &fw) {
				require.ErrorAs(t, err, &fw)
				require.Equal(t, 2*time.Second, fw.Wait)
			} else {
				require.ErrorIs(t, err, tt.want)
			}
			require.Len(t, loginMethods(fn.requests()), 1, "sent once, never again")
			require.Empty(t, tc.waits.all(), "no backoff, no flood wait waited out")
		})
	}
}

func TestLoginRecordsCodelessSuccess(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = func(_ context.Context, _ *fakeConn, in bin.Encoder, out bin.Decoder) error {
		if call := tlCall(in); call != nil && call.Name == "auth.sendCode" {
			return reply(out, tl.Obj("auth.sentCodeSuccess", tl.F("authorization", loginAuthorization())))
		}
		return echo(in, out)
	}
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)
	sent, err := tc.SendCode(ctx, loginPhone)
	require.NoError(t, err)
	require.Equal(t, &loginSelfWant, sent.Self)
	require.Equal(t, loginUserID, tc.Session().UserID)
}

func TestLogOutOfAnEndedSession(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = func(context.Context, *fakeConn, bin.Encoder, bin.Decoder) error {
		return tgerr.New(401, "AUTH_KEY_UNREGISTERED")
	}
	tc := newTestClient(t, fn, NewMemoryStore(Session{HomeDC: 2, UserID: loginUserID}), Config{})
	tc.start(t)
	require.NoError(t, tc.LogOut(ctx))
	require.Zero(t, tc.Session().UserID)
	require.Equal(t, []string{"2:auth.logOut"}, loginMethods(fn.requests()))

	_, err := tc.Self(ctx)
	require.ErrorIs(t, err, ErrSessionRevoked)
}

// requireNoLoginSecrets checks that no login secret, nor any of the given SRP values in hex or base64, is in texts.
func requireNoLoginSecrets(t *testing.T, texts any, values ...[]byte) {
	t.Helper()
	var all []string
	switch v := texts.(type) {
	case string:
		all = []string{v}
	case []string:
		all = v
	}
	secrets := []string{loginPhone, loginCode, loginHash, loginPassword}
	for _, v := range values {
		secrets = append(secrets, hex.EncodeToString(v), strings.ToUpper(hex.EncodeToString(v)),
			base64.StdEncoding.EncodeToString(v)[:40], base64.RawURLEncoding.EncodeToString(v)[:40])
	}
	for _, text := range all {
		for _, s := range secrets {
			require.NotContains(t, text, s)
		}
	}
}

// ---- random answers ----

var (
	loginGenOnce sync.Once
	loginGen     *tltest.Generator
	loginGenMu   sync.Mutex
)

// loginAnswerTypes are the result types of the login methods.
var loginAnswerTypes = []string{"auth.SentCode", "auth.Authorization", "account.Password", "Vector<User>",
	"auth.LoggedOut"}

// parseRandomAnswers feeds random values of the login result types, made from seed, to every parser.
func parseRandomAnswers(t testing.TB, seed uint64) {
	loginGenOnce.Do(func() { loginGen = tltest.New(tdlib.Schema(), 0, tltest.Options{MaxDepth: 4}) })
	loginGenMu.Lock()
	defer loginGenMu.Unlock()
	loginGen.Seed(seed)
	for _, name := range loginAnswerTypes {
		typ, err := tdlib.Schema().Type(name)
		require.NoError(t, err)
		v, err := loginGen.Value(typ)
		require.NoError(t, err)
		o, _ := v.(*tl.Object)
		_, _ = sentCodeOf(v)
		_, _ = authorized("test", o)
		_, _ = selfOf(o)
		if params, err := srpParamsOf(v); err == nil {
			_, _, _ = srpProof(rand.Reader, []byte(loginPassword), params)
		}
		_, _ = loginSelf(context.Background(), loginValue{v})
		_ = loginLogOut(context.Background(), loginValue{v})
		if list, ok := v.([]tl.Value); ok {
			for _, u := range list {
				uo, _ := u.(*tl.Object)
				_, _ = selfOf(uo)
			}
		}
	}
}

// loginValue answers every request with v.
type loginValue struct{ v tl.Value }

func (l loginValue) InvokeCall(context.Context, Call, string, ...tl.Field) (tl.Value, error) {
	return l.v, nil
}

func TestLoginRandomAnswers(t *testing.T) {
	for seed := range uint64(3000) {
		parseRandomAnswers(t, seed)
	}
	// Answers of the wrong shape altogether.
	for _, v := range []tl.Value{nil, int32(1), []tl.Value{nil, int32(1)}, (*tl.Object)(nil), tl.Obj("boolTrue")} {
		_, err := sentCodeOf(v)
		require.ErrorIs(t, err, errUnexpected)
		_, err = srpParamsOf(v)
		require.ErrorIs(t, err, errUnexpected)
		_, err = loginSelf(context.Background(), loginValue{v})
		require.ErrorIs(t, err, errUnexpected)
		require.ErrorIs(t, loginLogOut(context.Background(), loginValue{v}), errUnexpected)
	}
}

func FuzzLoginAnswers(f *testing.F) {
	for _, seed := range []uint64{0, 1, 42, 1 << 40} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) { parseRandomAnswers(t, seed) })
}

// ---- over the real MTProto stack ----

// loginVector is a Vector<User> as an answer of the loopback server.
type loginVector struct{ users []tl.Value }

func (v loginVector) Encode(b *bin.Buffer) error {
	return tdlib.Schema().EncodeValue(b, "Vector<User>", v.users)
}

// TestE2ELogin runs the whole login through the copied mtproto, the transport and two loopback DCs: DC 2 sends the
// number to DC 4. No secret of it reaches the Debug-level logs.
func TestE2ELogin(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newSRPServer(t, 93)
	home := newMTServer(t, 2)
	other := newMTServer(t, 4)
	rpcErr := func(code int, msg string) bin.Encoder { return &mt.RPCError{ErrorCode: code, ErrorMessage: msg} }
	home.setHook(func(ctx context.Context, sc *srvConn, msgID int64, method string) bool {
		switch method {
		case "auth.sendCode":
			_ = sc.result(ctx, msgID, rpcErr(303, "PHONE_MIGRATE_4"))
		case "users.getUsers":
			_ = sc.result(ctx, msgID, rpcErr(401, "AUTH_KEY_UNREGISTERED"))
		default:
			return false
		}
		return true
	})
	other.setHook(func(ctx context.Context, sc *srvConn, msgID int64, method string) bool {
		var res bin.Encoder
		switch method {
		case "auth.sendCode":
			res = tlAnswer{sentCode(tl.Obj("auth.sentCodeTypeSms", tl.F("length", 5)),
				tl.F("next_type", tl.Obj("auth.codeTypeCall")), tl.F("timeout", 120))}
		case "auth.signIn":
			res = rpcErr(401, "SESSION_PASSWORD_NEEDED")
		case "account.getPassword":
			res = tlAnswer{srv.accountPassword()}
		case "auth.checkPassword":
			// The proof itself is checked in TestCheckPassword and TestLoginThroughClient.
			res = tlAnswer{loginAuthorization()}
		case "users.getUsers":
			res = loginVector{[]tl.Value{loginUser()}}
		case "auth.logOut":
			res = tlAnswer{tl.Obj("auth.loggedOut")}
		default:
			return false
		}
		_ = sc.result(ctx, msgID, res)
		return true
	})
	store := sharedStore(home, other) // keys both DCs know: the test is the login, not the key exchange
	c := e2eClient(t, logs, store, Production, home, other)
	stop := startClient(t, c)

	_, err := c.Self(ctx)
	require.ErrorIs(t, err, ErrSessionRevoked, "before a login: not logged in")
	sent, err := c.SendCode(ctx, loginPhone)
	require.NoError(t, err)
	require.Equal(t, SentCode{Type: CodeSMS, Length: 5, Next: CodeCall, Timeout: 2 * time.Minute, Hash: loginHash}, sent)
	_, err = c.SignIn(ctx, loginPhone, sent, loginCode)
	require.ErrorIs(t, err, ErrPasswordNeeded)
	me, err := c.CheckPassword(ctx, []byte(loginPassword))
	require.NoError(t, err)
	require.Equal(t, loginSelfWant, me)
	me, err = c.Self(ctx)
	require.NoError(t, err)
	require.Equal(t, loginSelfWant, me)
	s, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, 4, s.HomeDC)
	require.Equal(t, loginUserID, s.UserID)
	require.NoError(t, c.LogOut(ctx))
	require.NoError(t, stop())

	var methods []string
	for _, srvr := range []*mtServer{home, other} {
		for _, call := range srvr.received() {
			if call.method != "help.getConfig" {
				methods = append(methods, fmt.Sprintf("%d:%s", srvr.dc, call.method))
			}
		}
	}
	require.Equal(t, []string{"2:users.getUsers", "2:auth.sendCode", "4:auth.sendCode", "4:auth.signIn",
		"4:account.getPassword", "4:auth.checkPassword", "4:users.getUsers", "4:auth.logOut"}, methods)
	s, err = store.Load(ctx)
	require.NoError(t, err)
	require.Zero(t, s.UserID)
	requireNoSecrets(t, logs, s)
	requireNoLoginSecrets(t, []string{logs.String()})
}
