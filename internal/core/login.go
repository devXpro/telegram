package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"
	"github.com/devXpro/family-hub/pkg/contract/sealed"
	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"

	"github.com/devXpro/telegram/internal/store"
	"github.com/devXpro/telegram/internal/tgclient"
	"github.com/devXpro/telegram/internal/vault"
	"github.com/devXpro/telegram/pkg/tglite"
)

// The setup form (hub-module.yaml): two steps, three fields.
const (
	StepPhone = "phone"
	StepCode  = "code"

	FieldPhone    = "phone"
	FieldCode     = "code"
	FieldPassword = "password" // sealed: encrypted in the person's browser

	fieldSession = "session" // vault fields
	fieldSelf    = "self"
)

// Setup error codes (setup_errors in hub-module.yaml has a text for each).
const (
	ErrInvalidPhone     = "invalid_phone"     // not a phone number, or Telegram refuses it
	ErrNoAccount        = "no_account"        // the number has no Telegram account (the module never signs up)
	ErrInvalidCode      = "invalid_code"      // a wrong login code: try again
	ErrCodeExpired      = "code_expired"      // the code expired, or WrongCodes wrong ones: back to the phone step
	ErrPasswordRequired = "password_required" // the code was right; the account has a cloud password
	ErrInvalidPassword  = "invalid_password"  // a wrong cloud password: try again
	ErrFloodWait        = "flood_wait"        // Telegram, or one of the module's code guards, asks to wait
	ErrLoginExpired     = "login_expired"     // the pending login is gone (it timed out, or the module restarted)
	ErrKeyExpired       = "key_expired"       // the password was sealed to a key the module no longer has
	ErrAlreadyConnected = "already_connected" // disconnect first
	ErrUnsupported      = "login_unsupported" // Telegram asks for a login way the module does not support
	ErrUnavailable      = "unavailable"       // Telegram is not set up on the hub, or did not answer
	ErrSessionRevoked   = "session_revoked"   // the session was ended in Telegram: connect again
	// ErrTooManyPasswords: PasswordsPerHour cloud password tries in the last hour; the pending login ends.
	ErrTooManyPasswords = "too_many_passwords"
)

var setupFields = []string{FieldPhone, FieldCode, FieldPassword}

// pending is a login waiting for its code: the client that asked for the code (Telegram binds the login to its auth
// key), the phone number and what Telegram said of the code (its hash and how it went out). In memory only; it ends
// after LoginTTL.
type pending struct {
	conn    tgclient.Conn
	sess    *sessionStore
	phone   string
	sent    tglite.SentCode
	needPwd bool // the code was right: the account wants its cloud password
	wrong   int  // wrong codes so far
	expires time.Time
	errCode string // the last error, shown again on GET
}

func (lg *pending) dead() bool {
	select {
	case <-lg.conn.Done():
		return true
	default:
		return false
	}
}

// self is the Telegram account a person connected, kept sealed: its id and display name.
type self struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// SetupState answers GET /hub/v1/setup for c.
func (s *Service) SetupState(ctx context.Context, c Caller) (contract.SetupState, error) {
	p := s.person(c)
	p.setup.Lock()
	defer p.setup.Unlock()
	return s.state(ctx, c, p, "")
}

// state is c's setup state now, with error code errCode.
func (s *Service) state(ctx context.Context, c Caller, p *person, errCode string) (contract.SetupState, error) {
	st := contract.SetupState{Fields: map[string]bool{}, Step: StepPhone, Error: errCode}
	for _, f := range setupFields {
		st.Fields[f] = false
	}
	p.mu.Lock()
	lg := p.login
	if lg != nil && s.now().Before(lg.expires) && errCode == "" {
		st.Error = lg.errCode
	}
	p.mu.Unlock()
	if lg != nil && s.now().Before(lg.expires) {
		key, err := s.keys.current()
		if err != nil {
			return contract.SetupState{}, err
		}
		pub := key.Public()
		st.Step, st.Key, st.Fields[FieldPhone] = StepCode, &pub, true
		return st, nil
	}
	rec, err := s.st.Get(ctx, c.Acc, c.Sub)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return contract.SetupState{}, err
	case rec.State == store.StateConnected:
		st.Configured = true
	case rec.State == store.StateRevoked && st.Error == "":
		st.Error = ErrSessionRevoked
	}
	return st, nil
}

// Put applies PUT /hub/v1/setup of c: the phone step, the code step, or every key "" (disconnect: log out and
// forget the person). It returns ErrInvalid for a request it refuses whole.
func (s *Service) Put(ctx context.Context, c Caller, values map[string]string) (contract.SetupState, error) {
	given := map[string]string{}
	for k, v := range values {
		switch k {
		case FieldPhone, FieldCode, FieldPassword:
		default:
			return contract.SetupState{}, ErrInvalid
		}
		if v != "" {
			given[k] = v
		}
	}
	if pw := given[FieldPassword]; pw != "" && !sealed.Valid(pw) {
		return contract.SetupState{}, ErrInvalid // never a password in clear
	}
	return s.setupStep(ctx, c, s.person(c), values, given)
}

// setupStep runs a setup step on p, the record of c that the request took. The hub may delete the person while the
// request waits for p.setup (DeletePerson): p is then no longer c's record, and nothing starts on it (a login on it
// would hold a client and the phone number that no sweep ever reaches).
func (s *Service) setupStep(ctx context.Context, c Caller, p *person, values, given map[string]string) (contract.SetupState, error) {
	p.setup.Lock()
	defer p.setup.Unlock()
	if !s.current(c, p) {
		return s.state(ctx, c, p, ErrLoginExpired)
	}
	switch {
	case len(values) == len(setupFields) && len(given) == 0:
		if err := s.erase(ctx, c, p); err != nil {
			return contract.SetupState{}, err
		}
		s.log.Info("a person disconnected their Telegram")
		return s.state(ctx, c, p, "")
	case len(given) == 0:
		return s.state(ctx, c, p, "")
	case given[FieldPhone] != "" && len(given) > 1:
		return contract.SetupState{}, ErrInvalid // the keys of two steps
	case given[FieldPhone] != "":
		return s.startLogin(ctx, c, p, given[FieldPhone])
	}
	return s.enterCode(ctx, c, p, given[FieldCode], given[FieldPassword])
}

// normalizePhone returns the number in international form (+ and 7 to 15 digits), allowing the spaces, dashes,
// dots and brackets people type, and 00 for +. A number without its country code (+ or 00) is refused: read in
// international form it would be someone else's number, and Telegram would send them a login code.
func normalizePhone(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	plus := strings.HasPrefix(raw, "+")
	var b strings.Builder
	for i, r := range raw {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '+' && i == 0, r == ' ', r == '-', r == '.', r == '(', r == ')':
		default:
			return "", false
		}
	}
	d := b.String()
	if !plus {
		var ok bool
		if d, ok = strings.CutPrefix(d, "00"); !ok {
			return "", false
		}
	}
	if len(d) < 7 || len(d) > 15 || d[0] == '0' {
		return "", false
	}
	return "+" + d, true
}

// admitCode counts a login code about to be asked for phone (in international form) by c, or returns nil when a
// guard is full: CodesPerHour for the person, CodesPerAccount for their family, CodesPerNumber for the number and
// CodesPerModule for the module, each in the last hour. The number guard counts whoever asks, on purpose: it keeps
// the number's owner from code spam through the hub's api_id. The number is counted by its SHA-256 only. The release
// it returns gives the shared counts (account, number, module) back for a request that sent no code, and the
// person's own count too when person is set.
func (s *Service) admitCode(c Caller, p *person, phone string, now time.Time) (release func(person bool)) {
	num := sha256.Sum256([]byte(phone))
	s.guard.Lock()
	defer s.guard.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.codes, s.codes = recent(p.codes, now), recent(s.codes, now)
	byAcc, byNum := recent(s.byAccount[c.Acc], now), recent(s.byNumber[num], now)
	full := ""
	switch {
	case len(p.codes) >= s.cfg.CodesPerHour:
		full = "person"
	case len(byAcc) >= s.cfg.CodesPerAccount:
		full = "account"
	case len(byNum) >= s.cfg.CodesPerNumber:
		full = "number"
	case len(s.codes) >= s.cfg.CodesPerModule:
		full = "module"
	default:
		p.codes, s.codes = append(p.codes, now), append(s.codes, now)
		byAcc, byNum = append(byAcc, now), append(byNum, now)
	}
	keep(s.byAccount, c.Acc, byAcc)
	keep(s.byNumber, num, byNum)
	if full != "" {
		s.log.Info("a login code was refused by the module's guard", zap.String("guard", full))
		return nil
	}
	return func(person bool) {
		s.guard.Lock()
		defer s.guard.Unlock()
		p.mu.Lock()
		defer p.mu.Unlock()
		if person {
			p.codes = forget(p.codes, now)
		}
		s.codes = forget(s.codes, now)
		keep(s.byAccount, c.Acc, forget(s.byAccount[c.Acc], now))
		keep(s.byNumber, num, forget(s.byNumber[num], now))
	}
}

// admitPassword counts a cloud password try of p, or reports false when p had PasswordsPerHour of them in the last
// hour.
func (s *Service) admitPassword(p *person) bool {
	now := s.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.passwords = recent(p.passwords, now)
	if len(p.passwords) >= s.cfg.PasswordsPerHour {
		return false
	}
	p.passwords = append(p.passwords, now)
	return true
}

// codeOf is the login code as Telegram takes it: a code that is a word or a phrase (sent by SMS as such) as typed,
// trimmed; any other with the spaces and dashes people type dropped.
func codeOf(raw string, typ tglite.CodeType) string {
	raw = strings.TrimSpace(raw)
	if typ == tglite.CodeSMSWord || typ == tglite.CodeSMSPhrase {
		return raw
	}
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, raw)
}

// startLogin asks Telegram for a login code, once, on a new client that then waits for the code.
func (s *Service) startLogin(ctx context.Context, c Caller, p *person, raw string) (contract.SetupState, error) {
	fail := func(code string) (contract.SetupState, error) { return s.state(ctx, c, p, code) }
	if s.cfg.Dialer == nil {
		return fail(ErrUnavailable)
	}
	phone, ok := normalizePhone(raw)
	if !ok {
		return fail(ErrInvalidPhone)
	}
	rec, err := s.st.Get(ctx, c.Acc, c.Sub)
	switch {
	case err == nil && rec.State == store.StateConnected:
		return fail(ErrAlreadyConnected)
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return contract.SetupState{}, err
	}
	s.dropLogin(p) // a new number, or a new code: the earlier login ends
	now := s.now()
	release := s.admitCode(c, p, phone, now)
	if release == nil {
		return fail(ErrFloodWait)
	}

	sctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	sess := &sessionStore{} // memory only until the login completes
	p.start.Lock()
	conn, err := s.startClient(sctx, p, sess)
	p.start.Unlock()
	if err != nil {
		release(true) // Telegram was not reached: not the person's doing
		s.log.Warn("a client for a login did not start", zap.Error(err))
		return fail(ErrUnavailable)
	}
	sent, err := conn.SendCode(sctx, phone)
	if err != nil {
		conn.Close()
		errCode := s.sendCodeErr(err)
		_, refused := tgerr.As(err)
		switch {
		case errors.Is(err, tgclient.ErrNotReached):
			release(true) // no connection came up: nothing went out
		case refused && errCode != ErrFloodWait:
			// Telegram refused the request, so no code went out: the shared counts go back. The person's own stays,
			// so one person's made-up numbers reach Telegram at most CodesPerHour times an hour. A flood wait keeps
			// every count.
			release(false)
		}
		return fail(errCode)
	}
	lg := &pending{conn: conn, sess: sess, phone: phone, sent: sent, expires: now.Add(s.cfg.LoginTTL)}
	if sent.Self != nil { // logged in without a code
		return s.complete(ctx, c, p, lg, *sent.Self)
	}
	p.mu.Lock()
	p.login = lg
	p.mu.Unlock()
	s.log.Info("a login code was asked for", zap.String("code_type", sent.Type.String()))
	return s.state(ctx, c, p, "")
}

// enterCode signs in with the code and, when the account has one, the cloud password sealed in the browser.
func (s *Service) enterCode(ctx context.Context, c Caller, p *person, code, sealedPw string) (contract.SetupState, error) {
	p.mu.Lock()
	lg := p.login
	p.mu.Unlock()
	if lg == nil || !s.now().Before(lg.expires) || lg.dead() {
		s.dropLogin(p)
		return s.state(ctx, c, p, ErrLoginExpired)
	}
	stay := func(code string) (contract.SetupState, error) {
		p.mu.Lock()
		lg.errCode = code
		p.mu.Unlock()
		return s.state(ctx, c, p, code)
	}
	back := func(code string) (contract.SetupState, error) {
		s.dropLogin(p)
		return s.state(ctx, c, p, code)
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	if !lg.needPwd {
		code = codeOf(code, lg.sent.Type)
		if code == "" {
			return stay(ErrInvalidCode)
		}
		me, err := lg.conn.SignIn(cctx, lg.phone, lg.sent, code)
		switch {
		case err == nil:
			return s.complete(ctx, c, p, lg, me)
		case errors.Is(err, tglite.ErrPasswordNeeded):
			lg.needPwd = true
		default:
			errCode, toPhone := s.signInErr(lg, err)
			if errCode == ErrInvalidCode {
				if lg.wrong++; lg.wrong >= s.cfg.WrongCodes {
					s.log.Info("a pending login ended after too many wrong codes")
					return back(ErrCodeExpired)
				}
			}
			if toPhone {
				return back(errCode)
			}
			return stay(errCode)
		}
	}
	if sealedPw == "" {
		return stay(ErrPasswordRequired)
	}
	kid, _, err := sealed.ParseValue(sealedPw)
	if err != nil {
		return contract.SetupState{}, ErrInvalid
	}
	kp := s.keys.find(kid)
	if kp == nil {
		return stay(ErrKeyExpired)
	}
	if !s.admitPassword(p) {
		s.log.Info("a pending login ended after too many cloud password tries")
		return back(ErrTooManyPasswords)
	}
	pw, err := sealed.Open(kp, sealedPw, s.cfg.Module, c.Acc, c.Sub, FieldPassword)
	if err != nil {
		return stay(ErrKeyExpired) // sealed for another person, field or key: the browser seals again
	}
	// The password exists in clear only here, for this one request: the client turns it into the SRP proof and
	// wipes it (and so does this function). It is never stored, logged or put into an error.
	me, err := lg.conn.CheckPassword(cctx, pw)
	clear(pw)
	switch {
	case err == nil:
		return s.complete(ctx, c, p, lg, me)
	case errors.Is(err, tglite.ErrPasswordInvalid):
		return stay(ErrInvalidPassword)
	}
	errCode, toPhone := s.signInErr(lg, err)
	if toPhone {
		return back(errCode)
	}
	return stay(errCode)
}

// sendCodeErr is the setup error of a failed auth.sendCode.
func (s *Service) sendCodeErr(err error) string {
	var flood *tglite.FloodWaitError
	switch {
	case errors.As(err, &flood):
		return ErrFloodWait
	case errors.Is(err, tglite.ErrPhoneInvalid), errors.Is(err, tglite.ErrPhoneBanned):
		return ErrInvalidPhone
	case errors.Is(err, tglite.ErrSignUpRequired):
		return ErrNoAccount
	case errors.Is(err, tglite.ErrLoginUnsupported):
		// A login e-mail to set up first, a payment for the SMS, a flash call or an app check.
		return ErrUnsupported
	case tgerr.Is(err, "PHONE_NUMBER_FLOOD", "PHONE_PASSWORD_FLOOD"):
		return ErrFloodWait
	case tgerr.Is(err, "API_ID_INVALID", "API_ID_PUBLISHED_FLOOD"):
		s.log.Error("Telegram refuses the module's app (TG_API_ID, TG_API_HASH)", zap.Error(err))
		return ErrUnavailable
	}
	s.log.Warn("a login code could not be asked for", zap.Error(err))
	return ErrUnavailable
}

// signInErr is the setup error of a failed sign-in step, and whether the login must start again from the phone.
func (s *Service) signInErr(lg *pending, err error) (code string, toPhone bool) {
	var flood *tglite.FloodWaitError
	switch {
	case errors.As(err, &flood):
		return ErrFloodWait, false
	case errors.Is(err, tglite.ErrSignUpRequired):
		return ErrNoAccount, true
	case errors.Is(err, tglite.ErrCodeInvalid):
		return ErrInvalidCode, false
	case errors.Is(err, tglite.ErrCodeExpired):
		return ErrCodeExpired, true
	case errors.Is(err, tglite.ErrPhoneInvalid), errors.Is(err, tglite.ErrPhoneBanned):
		return ErrInvalidPhone, true
	case tgerr.Is(err, "PHONE_PASSWORD_FLOOD"):
		return ErrFloodWait, false
	case errors.Is(err, tglite.ErrPasswordInvalid):
		return ErrInvalidPassword, false
	case errors.Is(err, tglite.ErrLoginUnsupported):
		return ErrUnsupported, true
	case tgerr.Is(err, "AUTH_RESTART"), lg.dead():
		return ErrLoginExpired, true
	}
	s.log.Warn("a login step failed", zap.Error(err))
	return ErrUnavailable, false
}

// selfOf is the account a login connected: its id and display name.
func selfOf(me tglite.Self) self {
	return self{ID: me.ID, Name: userName(&tglite.User{ID: me.ID, FirstName: me.FirstName, LastName: me.LastName,
		Username: me.Username})}
}

// complete keeps a finished login: a new data key for the person, their session and account sealed with it, and
// the login's client becomes the person's live client, its session written through from now on.
func (s *Service) complete(ctx context.Context, c Caller, p *person, lg *pending, authorized tglite.Self) (contract.SetupState, error) {
	me := selfOf(authorized)
	selfJSON, err := json.Marshal(me)
	if err != nil {
		return contract.SetupState{}, err
	}
	dataKey := vault.NewDataKey()
	wrapped, err := vault.Wrap(s.cfg.KEK, dataKey, c.Acc, c.Sub)
	if err != nil {
		return contract.SetupState{}, err
	}
	box, err := vault.NewBox(dataKey, c.Acc, c.Sub)
	if err != nil {
		return contract.SetupState{}, err
	}
	err = lg.sess.attach(func(data []byte) error {
		return s.st.Put(ctx, store.Person{Account: c.Acc, Person: c.Sub, Key: wrapped,
			Session: box.Seal(data, fieldSession), Self: box.Seal(selfJSON, fieldSelf), State: store.StateConnected,
			Since: s.now().UnixMilli()})
	}, s.writeThrough(c, box))
	if err != nil {
		// Telegram logged the person in, but the module cannot keep it: end it on Telegram's side too.
		s.log.Error("a finished login could not be stored", zap.Error(err))
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logoutTimeout)
		defer cancel()
		_ = lg.conn.LogOut(lctx)
		s.dropLogin(p)
		lg.conn.Close()
		return s.state(ctx, c, p, ErrUnavailable)
	}
	l := s.newLive(c, p, lg.conn, box, me)
	p.mu.Lock()
	p.login = nil
	old := p.live
	p.live = l
	p.drafts = map[string]*draft{}
	p.fail = ""
	p.mu.Unlock()
	if old != nil {
		old.conn.Close()
	}
	s.log.Info("a person connected their Telegram")
	return s.state(ctx, c, p, "")
}

// dropLogin ends a pending login of p, if any.
func (s *Service) dropLogin(p *person) {
	p.mu.Lock()
	lg := p.login
	p.login = nil
	p.mu.Unlock()
	if lg != nil {
		lg.conn.Close()
	}
}
