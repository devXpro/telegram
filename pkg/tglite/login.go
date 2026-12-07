package tglite

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"time"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/crypto/srp"
	"github.com/gotd/td/tgerr"

	"github.com/devXpro/telegram/pkg/tl"
)

// Errors of the login steps. Each wraps Telegram's RPC error when one showed it (tgerr.As finds it). None of them,
// nor any other error of this file, carries the phone number, the code, the code hash, the password or a value of
// the password proof.
var (
	// ErrPasswordNeeded is SignIn's answer for an account with a cloud password (SESSION_PASSWORD_NEEDED): the code
	// was right, and CheckPassword is the next step.
	ErrPasswordNeeded = errors.New("tglite: the account has a cloud password")
	// ErrPasswordInvalid is a wrong cloud password (PASSWORD_HASH_INVALID).
	ErrPasswordInvalid = errors.New("tglite: wrong cloud password")
	// ErrCodeInvalid is a wrong or empty login code: the person may type it again.
	ErrCodeInvalid = errors.New("tglite: wrong login code")
	// ErrCodeExpired is a login code that expired (or a code hash Telegram no longer knows): only a new code helps.
	ErrCodeExpired = errors.New("tglite: the login code expired")
	// ErrPhoneInvalid is a phone number Telegram refuses (PHONE_NUMBER_INVALID).
	ErrPhoneInvalid = errors.New("tglite: Telegram refuses the phone number")
	// ErrPhoneBanned is a phone number banned from Telegram (PHONE_NUMBER_BANNED).
	ErrPhoneBanned = errors.New("tglite: the phone number is banned from Telegram")
	// ErrSignUpRequired is a phone number without a Telegram account. The client never signs up.
	ErrSignUpRequired = errors.New("tglite: the phone number has no Telegram account")
	// ErrLoginUnsupported is a login way this client cannot follow; the more specific errors below wrap it. The person
	// logs in once in an official Telegram app, then tries again.
	ErrLoginUnsupported = errors.New("tglite: Telegram asks for a login this client does not support")
	// ErrEmailSetupRequired: Telegram wants a login e-mail set up for the account before it sends a code
	// (auth.sentCodeTypeSetUpEmailRequired). Only an official app can do that.
	ErrEmailSetupRequired = fmt.Errorf("%w: a login e-mail must be set up first", ErrLoginUnsupported)
	// ErrPaymentRequired: Telegram asks for a payment (Telegram Premium) before it sends the code by SMS
	// (auth.sentCodePaymentRequired).
	ErrPaymentRequired = fmt.Errorf("%w: Telegram asks for a payment to send the code", ErrLoginUnsupported)
	// ErrPasswordAlgoUnsupported: the account's cloud password uses another algorithm than
	// passwordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow.
	ErrPasswordAlgoUnsupported = fmt.Errorf("%w: an unknown cloud password algorithm", ErrLoginUnsupported)
)

// loginErrors are the error types of the login steps that get a typed error. Flood waits, migrations and revoked
// sessions are the core's (InvokeCall); anything else stays Telegram's *tgerr.Error.
var loginErrors = []struct {
	err   error
	types []string
}{
	{ErrPasswordNeeded, []string{"SESSION_PASSWORD_NEEDED"}},
	{ErrPasswordInvalid, []string{"PASSWORD_HASH_INVALID"}},
	{ErrCodeInvalid, []string{"PHONE_CODE_INVALID", "PHONE_CODE_EMPTY", "EMAIL_CODE_INVALID", "CODE_INVALID"}},
	{ErrCodeExpired, []string{"PHONE_CODE_EXPIRED", "EMAIL_CODE_EXPIRED", "PHONE_CODE_HASH_EMPTY"}},
	{ErrPhoneInvalid, []string{"PHONE_NUMBER_INVALID"}},
	{ErrPhoneBanned, []string{"PHONE_NUMBER_BANNED"}},
	{ErrSignUpRequired, []string{"PHONE_NUMBER_UNOCCUPIED"}},
}

// loginErr gives an error of a login step its typed error, keeping the RPC error in the chain.
func loginErr(err error) error {
	e, ok := tgerr.As(err)
	if !ok {
		return err
	}
	for _, le := range loginErrors {
		if e.IsOneOf(le.types...) {
			return fmt.Errorf("%w: %w", le.err, err)
		}
	}
	return err
}

// errUnexpected is an answer of a login step that does not fit what the method returns.
var errUnexpected = errors.New("unexpected answer")

func unexpected(method string) error {
	return fmt.Errorf("tglite: %s: %w", method, errUnexpected)
}

// CodeType is how Telegram sent a login code, or how it would send the next one.
type CodeType int

// Code types. Each names the TL constructor it stands for.
const (
	// CodeNone: no type given (SentCode.Next when Telegram has no other way to send the code).
	CodeNone CodeType = iota
	// CodeApp: a message from Telegram in the person's other logged-in apps (auth.sentCodeTypeApp).
	CodeApp
	// CodeSMS: an SMS (auth.sentCodeTypeSms, auth.codeTypeSms).
	CodeSMS
	// CodeCall: a phone call that dictates the code (auth.sentCodeTypeCall, auth.codeTypeCall).
	CodeCall
	// CodeFlashCall: a flash call the app must intercept (auth.codeTypeFlashCall). Only ever a next type: a code
	// sent this way is ErrLoginUnsupported.
	CodeFlashCall
	// CodeMissedCall: a missed call whose last SentCode.Length digits are the code (auth.sentCodeTypeMissedCall,
	// auth.codeTypeMissedCall).
	CodeMissedCall
	// CodeEmail: an e-mail to the account's login e-mail (auth.sentCodeTypeEmailCode). SignIn sends it back as an
	// e-mail verification.
	CodeEmail
	// CodeFragmentSMS: a code on fragment.com, for anonymous numbers (auth.sentCodeTypeFragmentSms,
	// auth.codeTypeFragmentSms).
	CodeFragmentSMS
	// CodeSMSWord: an SMS whose code is a word (auth.sentCodeTypeSmsWord).
	CodeSMSWord
	// CodeSMSPhrase: an SMS whose code is a phrase (auth.sentCodeTypeSmsPhrase).
	CodeSMSPhrase
)

var codeTypeNames = [...]string{
	CodeNone: "none", CodeApp: "app", CodeSMS: "sms", CodeCall: "call", CodeFlashCall: "flash_call",
	CodeMissedCall: "missed_call", CodeEmail: "email", CodeFragmentSMS: "fragment_sms", CodeSMSWord: "sms_word",
	CodeSMSPhrase: "sms_phrase",
}

func (t CodeType) String() string {
	if t >= 0 && int(t) < len(codeTypeNames) {
		return codeTypeNames[t]
	}
	return fmt.Sprintf("CodeType(%d)", int(t))
}

// sentCodeTypes maps the auth.SentCodeType constructors a person can type a code from. The others are
// ErrLoginUnsupported (sentCode).
var sentCodeTypes = map[string]CodeType{
	"auth.sentCodeTypeApp":         CodeApp,
	"auth.sentCodeTypeSms":         CodeSMS,
	"auth.sentCodeTypeCall":        CodeCall,
	"auth.sentCodeTypeMissedCall":  CodeMissedCall,
	"auth.sentCodeTypeEmailCode":   CodeEmail,
	"auth.sentCodeTypeFragmentSms": CodeFragmentSMS,
	"auth.sentCodeTypeSmsWord":     CodeSMSWord,
	"auth.sentCodeTypeSmsPhrase":   CodeSMSPhrase,
}

// nextCodeTypes maps the auth.CodeType constructors.
var nextCodeTypes = map[string]CodeType{
	"auth.codeTypeSms":         CodeSMS,
	"auth.codeTypeCall":        CodeCall,
	"auth.codeTypeFlashCall":   CodeFlashCall,
	"auth.codeTypeMissedCall":  CodeMissedCall,
	"auth.codeTypeFragmentSms": CodeFragmentSMS,
}

// SentCode is what SendCode tells about the login code it asked for.
type SentCode struct {
	// Type is how the code went out.
	Type CodeType
	// Length is the code's length when Telegram tells it, 0 otherwise.
	Length int
	// Next is how Telegram would send the code if asked again (auth.resendCode), CodeNone if it would not.
	Next CodeType
	// Timeout is how long Telegram waits before it may send the code the Next way; 0 when it does not say.
	Timeout time.Duration
	// Hash is the phone code hash, which SignIn sends back. It is a secret of the login: keep it out of logs.
	Hash string
	// Self is set when the login completed without a code (auth.sentCodeSuccess, which follows a future auth token
	// the client never sends): the person is logged in, and every other field is zero.
	Self *Self
}

// String describes the sent code without its hash.
func (s SentCode) String() string {
	return fmt.Sprintf("tglite.SentCode{type %s, length %d, next %s, timeout %s, logged in: %t}", s.Type, s.Length,
		s.Next, s.Timeout, s.Self != nil)
}

// GoString is String: %#v shows no hash either.
func (s SentCode) GoString() string { return s.String() }

// Self is the logged-in user.
type Self struct {
	ID        int64
	FirstName string
	LastName  string
	Username  string
}

// loginInvoker is what the login steps need of a Client; tests drive them with a scripted fake.
type loginInvoker interface {
	InvokeCall(ctx context.Context, call Call, method string, args ...tl.Field) (tl.Value, error)
}

// loginCall is how every login step goes: never sent again behind the person's back, since a repeated auth.sendCode
// may send a new code, and no flood wait waited out.
var loginCall = Call{Once: true}

// SendCode asks Telegram to send a login code to phone (auth.sendCode with this client's app and default code
// settings). The request goes at most once; a PHONE_MIGRATE_X moves the home DC first (the core).
//
// Errors: ErrPhoneInvalid, ErrPhoneBanned, ErrSignUpRequired, ErrEmailSetupRequired, ErrPaymentRequired and
// ErrLoginUnsupported (a code the person cannot type), the core's *FloodWaitError and ErrUnavailable, or Telegram's
// other refusals (PHONE_NUMBER_FLOOD, API_ID_INVALID, …) as *tgerr.Error.
func (c *Client) SendCode(ctx context.Context, phone string) (SentCode, error) {
	sent, err := loginSendCode(ctx, c, c.cfg.AppID, c.cfg.AppHash, phone)
	if err == nil && sent.Self != nil {
		// The core sees an auth.authorization only as a call's whole answer; this one comes inside
		// auth.sentCodeSuccess.
		c.setUser(ctx, sent.Self.ID)
	}
	return sent, err
}

// SignIn completes the login with the code Telegram sent the way sent says (sent is SendCode's answer for phone):
// a phone code, or an e-mail verification for CodeEmail. The core records the logged-in user.
//
// Errors: ErrPasswordNeeded (CheckPassword is next), ErrCodeInvalid, ErrCodeExpired, ErrSignUpRequired,
// ErrPhoneInvalid, ErrPhoneBanned, the core's *FloodWaitError and ErrUnavailable, or Telegram's other refusals as
// *tgerr.Error (AUTH_RESTART: start again from SendCode).
func (c *Client) SignIn(ctx context.Context, phone string, sent SentCode, code string) (Self, error) {
	return loginSignIn(ctx, c, phone, sent, code)
}

// CheckPassword completes a login that SignIn answered with ErrPasswordNeeded: it fetches the account's password
// parameters (account.getPassword), proves the password by SRP and sends the proof (auth.checkPassword). It wipes
// password before it returns. A proof Telegram no longer accepts (SRP_ID_INVALID) is made again once with fresh
// parameters. The core records the logged-in user.
//
// Errors: ErrPasswordInvalid, ErrPasswordAlgoUnsupported, the core's *FloodWaitError and ErrUnavailable, Telegram's
// other refusals as *tgerr.Error (PASSWORD_HASH_INVALID aside), or an error for parameters that fail the checks of
// Telegram's SRP description (core.telegram.org/api/srp).
//
// The password's derivatives inside gotd's crypto/srp (the hashes, x, big integers) cannot be wiped; they are left
// to the garbage collector.
func (c *Client) CheckPassword(ctx context.Context, password []byte) (Self, error) {
	return loginCheckPassword(ctx, c, rand.Reader, password)
}

// LogOut ends the login on Telegram's side (auth.logOut); the core records it. A session Telegram already ended
// (ErrSessionRevoked) counts as logged out. Unlike the login steps, LogOut may be repeated after a failure: a
// repeat of a logout that went through finds the session ended.
func (c *Client) LogOut(ctx context.Context) error {
	err := loginLogOut(ctx, c)
	if errors.Is(err, errLoggedOutBefore) {
		// No auth.logOut answer for the core to see: the session is ended all the same.
		c.setUser(ctx, 0)
		return nil
	}
	return err
}

// Self asks Telegram who is logged in (users.getUsers with inputUserSelf). A session without a login gets
// ErrSessionRevoked (AUTH_KEY_UNREGISTERED): before a login that only means "not logged in".
func (c *Client) Self(ctx context.Context) (Self, error) {
	return loginSelf(ctx, c)
}

func loginSendCode(ctx context.Context, inv loginInvoker, appID int, appHash, phone string) (SentCode, error) {
	v, err := inv.InvokeCall(ctx, loginCall, "auth.sendCode", tl.F("phone_number", phone), tl.F("api_id", appID),
		tl.F("api_hash", appHash), tl.F("settings", tl.Obj("codeSettings")))
	if err != nil {
		return SentCode{}, loginErr(err)
	}
	return sentCodeOf(v)
}

// sentCodeOf reads an auth.SentCode.
func sentCodeOf(v tl.Value) (SentCode, error) {
	const method = "auth.sendCode"
	o, _ := v.(*tl.Object)
	switch {
	case o.Is("auth.sentCodeSuccess"):
		authz, _ := o.Obj("authorization")
		me, err := authorized(method, authz)
		if err != nil {
			return SentCode{}, err
		}
		return SentCode{Self: &me}, nil
	case o.Is("auth.sentCodePaymentRequired"):
		return SentCode{}, ErrPaymentRequired
	case !o.Is("auth.sentCode"):
		return SentCode{}, unexpected(method)
	}
	typ, _ := o.Obj("type")
	hash, okHash := o.Str("phone_code_hash")
	if typ == nil || !okHash {
		return SentCode{}, unexpected(method)
	}
	sent := SentCode{Hash: hash}
	switch t, ok := sentCodeTypes[typ.Name]; {
	case ok:
		sent.Type = t
	case typ.Is("auth.sentCodeTypeSetUpEmailRequired"):
		return SentCode{}, ErrEmailSetupRequired
	default:
		// A flash call the app must intercept, or a Firebase SMS that needs Google's or Apple's app checks.
		return SentCode{}, fmt.Errorf("%w (%s)", ErrLoginUnsupported, typ.Name)
	}
	if n, ok := typ.Int("length"); ok && n > 0 {
		sent.Length = int(n)
	}
	if next, ok := o.Obj("next_type"); ok {
		sent.Next = nextCodeTypes[next.Name]
	}
	if s, ok := o.Int("timeout"); ok && s > 0 {
		sent.Timeout = time.Duration(s) * time.Second
	}
	return sent, nil
}

func loginSignIn(ctx context.Context, inv loginInvoker, phone string, sent SentCode, code string) (Self, error) {
	const method = "auth.signIn"
	args := []tl.Field{tl.F("phone_number", phone), tl.F("phone_code_hash", sent.Hash)}
	if sent.Type == CodeEmail {
		args = append(args, tl.F("email_verification", tl.Obj("emailVerificationCode", tl.F("code", code))))
	} else {
		args = append(args, tl.F("phone_code", code))
	}
	v, err := inv.InvokeCall(ctx, loginCall, method, args...)
	if err != nil {
		return Self{}, loginErr(err)
	}
	o, _ := v.(*tl.Object)
	return authorized(method, o)
}

// authorized reads an auth.Authorization.
func authorized(method string, o *tl.Object) (Self, error) {
	switch {
	case o.Is("auth.authorizationSignUpRequired"):
		return Self{}, ErrSignUpRequired
	case !o.Is("auth.authorization"):
		return Self{}, unexpected(method)
	}
	u, _ := o.Obj("user")
	me, ok := selfOf(u)
	if !ok {
		return Self{}, unexpected(method)
	}
	return me, nil
}

// selfOf reads the logged-in user from a User.
func selfOf(u *tl.Object) (Self, bool) {
	if !u.Is("user") && !u.Is("userEmpty") {
		return Self{}, false
	}
	id, ok := u.Long("id")
	if !ok || id == 0 {
		return Self{}, false
	}
	me := Self{ID: id}
	me.FirstName, _ = u.Str("first_name")
	me.LastName, _ = u.Str("last_name")
	me.Username, _ = u.Str("username")
	return me, true
}

func loginCheckPassword(ctx context.Context, inv loginInvoker, rnd io.Reader, password []byte) (Self, error) {
	const method = "auth.checkPassword"
	defer clear(password)
	for retried := false; ; retried = true {
		v, err := inv.InvokeCall(ctx, loginCall, "account.getPassword")
		if err != nil {
			return Self{}, loginErr(err)
		}
		params, err := srpParamsOf(v)
		if err != nil {
			return Self{}, err
		}
		a, m1, err := srpProof(rnd, password, params)
		if err != nil {
			return Self{}, err
		}
		v, err = inv.InvokeCall(ctx, loginCall, method, tl.F("password", tl.Obj("inputCheckPasswordSRP",
			tl.F("srp_id", params.id), tl.F("A", a), tl.F("M1", m1))))
		clear(a)
		clear(m1)
		switch {
		case err == nil:
			o, _ := v.(*tl.Object)
			return authorized(method, o)
		case !retried && tgerr.Is(err, "SRP_ID_INVALID"):
			// The parameters expired between the two requests: fetch new ones.
			continue
		}
		return Self{}, loginErr(err)
	}
}

// errLoggedOutBefore marks a logout that found the session already ended.
var errLoggedOutBefore = errors.New("tglite: the session was already ended")

func loginLogOut(ctx context.Context, inv loginInvoker) error {
	const method = "auth.logOut"
	v, err := inv.InvokeCall(ctx, Call{}, method)
	switch {
	case errors.Is(err, ErrSessionRevoked):
		return fmt.Errorf("%w: %w", errLoggedOutBefore, err)
	case err != nil:
		return err
	}
	// auth.loggedOut may carry a future auth token, which would skip the code at the next login; it is not kept.
	if o, _ := v.(*tl.Object); !o.Is("auth.loggedOut") {
		return unexpected(method)
	}
	return nil
}

func loginSelf(ctx context.Context, inv loginInvoker) (Self, error) {
	const method = "users.getUsers"
	v, err := inv.InvokeCall(ctx, Call{}, method, tl.F("id", []*tl.Object{tl.Obj("inputUserSelf")}))
	if err != nil {
		return Self{}, err
	}
	users, _ := v.([]tl.Value)
	if len(users) != 1 {
		return Self{}, unexpected(method)
	}
	u, _ := users[0].(*tl.Object)
	if !u.Is("user") {
		return Self{}, unexpected(method)
	}
	me, ok := selfOf(u)
	if !ok {
		return Self{}, unexpected(method)
	}
	return me, nil
}

// srpAlgo is the one cloud password algorithm Telegram uses and the client supports.
const srpAlgo = "passwordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow"

// srpParams are the password parameters of an account.password.
type srpParams struct {
	id int64
	b  []byte // srp_B, the server's public value
	in srp.Input
}

// errNoPassword is an account.password without a password, after SignIn said there is one.
var errNoPassword = errors.New("tglite: account.getPassword: the account has no cloud password")

// srpParamsOf reads an account.password.
func srpParamsOf(v tl.Value) (srpParams, error) {
	const method = "account.getPassword"
	o, _ := v.(*tl.Object)
	if !o.Is("account.password") {
		return srpParams{}, unexpected(method)
	}
	if has, _ := o.Bool("has_password"); !has {
		return srpParams{}, errNoPassword
	}
	algo, _ := o.Obj("current_algo")
	if !algo.Is(srpAlgo) {
		return srpParams{}, ErrPasswordAlgoUnsupported
	}
	var (
		p                          srpParams
		okID, okB, okS1, okS2, okP bool
	)
	p.id, okID = o.Long("srp_id")
	p.b, okB = o.Bytes("srp_B")
	p.in.Salt1, okS1 = algo.Bytes("salt1")
	p.in.Salt2, okS2 = algo.Bytes("salt2")
	p.in.P, okP = algo.Bytes("p")
	g, okG := algo.Int("g")
	if !okID || !okB || !okS1 || !okS2 || !okP || !okG {
		return srpParams{}, unexpected(method)
	}
	p.in.G = int(g)
	return p, nil
}

// srpBits is the size of p, and of the random exponent a.
const srpBits = 2048

// srpTries bounds the draws of a for a public value g^a in the safe range; one fails with odds of about 2^-64.
const srpTries = 3

// errSRPParams is a cloud password parameter that fails Telegram's checks.
var errSRPParams = errors.New("tglite: the cloud password parameters fail the checks")

// srpProof computes the SRP answer (A, M1) for the password, after the checks of core.telegram.org/api/srp: p a
// safe 2048-bit prime, g a generator of its prime-order subgroup (crypto.CheckDH), and g_b, and our g_a, between
// 2^(2048-64) and p - 2^(2048-64). a is our own random number (gotd's telegram/auth uses the server's secure_random
// for it; TDLib and Telethon draw their own).
func srpProof(rnd io.Reader, password []byte, params srpParams) (a, m1 []byte, err error) {
	p := new(big.Int).SetBytes(params.in.P)
	if err := crypto.CheckDH(params.in.G, p); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errSRPParams, err)
	}
	if !srpInRange(new(big.Int).SetBytes(params.b), p) {
		return nil, nil, fmt.Errorf("%w: srp_B out of range", errSRPParams)
	}
	random := make([]byte, srpBits/8)
	defer clear(random)
	for range srpTries {
		if _, err := io.ReadFull(rnd, random); err != nil {
			return nil, nil, fmt.Errorf("tglite: random for the cloud password proof: %w", err)
		}
		ans, err := srp.NewSRP(rnd).Hash(password, params.b, random, params.in)
		if err != nil {
			return nil, nil, fmt.Errorf("tglite: the cloud password proof: %w", err)
		}
		if srpInRange(new(big.Int).SetBytes(ans.A), p) {
			return ans.A, ans.M1, nil
		}
		clear(ans.M1)
	}
	return nil, nil, errors.New("tglite: the cloud password proof: no random number gave a safe g_a")
}

// srpInRange reports whether 2^(2048-64) < x < p - 2^(2048-64), Telegram's recommended range for g_a and g_b.
func srpInRange(x, p *big.Int) bool {
	low := new(big.Int).Lsh(big.NewInt(1), srpBits-64)
	return crypto.InRange(x, low, new(big.Int).Sub(p, low))
}
