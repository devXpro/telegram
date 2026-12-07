package core_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/family-hub/pkg/contract"
	"github.com/devXpro/family-hub/pkg/contract/sealed"

	"github.com/devXpro/telegram/internal/core"
	"github.com/devXpro/telegram/internal/store"
)

func TestSetupStartsAtThePhone(t *testing.T) {
	h := newHarness(t)
	st := h.get()
	require.Equal(t, core.StepPhone, st.Step)
	require.False(t, st.Configured)
	require.Nil(t, st.Key, "the phone step has no sealed field")
	require.Equal(t, map[string]bool{"phone": false, "code": false, "password": false}, st.Fields)
	require.Equal(t, st, h.put(map[string]string{}), "an empty PUT changes nothing")
	require.Empty(t, h.fake.Calls())
	require.Zero(t, h.dial.Dials())
}

func TestLoginWithoutPassword(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	st := h.put(map[string]string{core.FieldPhone: phone})
	require.Equal(t, core.StepCode, st.Step)
	require.Empty(t, st.Error)
	require.True(t, st.Fields[core.FieldPhone])
	require.NotNil(t, st.Key)
	require.Equal(t, sealed.Alg, st.Key.Alg)
	require.Equal(t, st.Key.KID, h.get().Key.KID, "a reload shows the same step and key")

	code := h.fake.Code(phone)
	st = h.put(map[string]string{core.FieldCode: code[:2] + " " + code[2:]})
	require.True(t, st.Configured, st.Error)
	require.Equal(t, core.StepPhone, st.Step)
	require.Nil(t, st.Key)
	require.Equal(t, 1, h.fake.Authorizations(a))

	rec, err := h.st.Get(h.ctx(), acc, sub)
	require.NoError(t, err)
	require.Equal(t, store.StateConnected, rec.State)
	require.NotEmpty(t, rec.Session)
	require.NotEmpty(t, rec.Self)

	_, err = h.svc.Chats(h.ctx(), h.c, core.ChatsQuery{})
	require.NoError(t, err)
	require.Equal(t, 1, h.dial.Dials(), "the login's client serves the tools")
	require.Equal(t, 1, h.fake.Called("auth.sendCode"))
	h.noSecrets("Anna")
	h.noNumbers(code, "9996620001", "99966 2 0001")
}

func TestLoginWithPassword(t *testing.T) {
	h := newHarness(t)
	const pw = "pw-marker-7f3a9c-correct" //nolint:gosec // G101: a test marker, not a credential
	a := h.fake.AddAccount(phone, "Anna", "Test", pw)
	require.Equal(t, core.StepCode, h.put(map[string]string{core.FieldPhone: phone}).Step)
	code := h.fake.Code(phone)

	st := h.put(map[string]string{core.FieldCode: code})
	require.Equal(t, core.ErrPasswordRequired, st.Error)
	require.Equal(t, core.StepCode, st.Step)
	require.NotNil(t, st.Key)
	require.Equal(t, core.ErrPasswordRequired, h.get().Error, "a reload says it again")

	st = h.put(map[string]string{core.FieldCode: code, core.FieldPassword: h.seal(st, "pw-marker-wrong")})
	require.Equal(t, core.ErrInvalidPassword, st.Error)
	require.Equal(t, core.StepCode, st.Step)

	st = h.put(map[string]string{core.FieldCode: code, core.FieldPassword: h.seal(st, pw)})
	require.True(t, st.Configured, st.Error)
	require.Equal(t, 1, h.fake.Called("auth.signIn"), "a code Telegram took is not sent again")
	require.Equal(t, 2, h.fake.Called("auth.checkPassword"))
	require.Equal(t, 1, h.fake.Authorizations(a))
	h.noSecrets(pw, "pw-marker-wrong")
	h.noNumbers(code)
}

func TestLoginWithPasswordInOneStep(t *testing.T) {
	h := newHarness(t)
	const pw = "one step"
	a := h.fake.AddAccount(phone, "Anna", "Test", pw)
	h.connect(a, pw)
	require.Equal(t, 1, h.fake.Called("auth.signIn"))
	require.Equal(t, 1, h.fake.Called("auth.checkPassword"))
}

func TestPhoneRefusals(t *testing.T) {
	h := newHarness(t)
	for _, p := range []string{"call me", "+99966 1", "00999", "+0 99966 2 0001", "99966-2-0001x", "+99966 2 0001 2345 6789",
		"99966 2 0001", "9996620001", "+0099966 2 0001"} {
		st := h.put(map[string]string{core.FieldPhone: p})
		require.Equal(t, core.ErrInvalidPhone, st.Error, p)
		require.Equal(t, core.StepPhone, st.Step)
	}
	require.Zero(t, h.dial.Dials(), "no Telegram call for a malformed number")

	st := h.put(map[string]string{core.FieldPhone: "+99966 2 9999"}) // Telegram refuses it
	require.Equal(t, core.ErrInvalidPhone, st.Error)
	require.Equal(t, core.StepPhone, st.Step)
	require.Zero(t, h.dial.Open(), "the client of a failed login stops")
}

func TestPhoneForms(t *testing.T) {
	h := newHarness(t)
	h.fake.AddAccount(phone, "Anna", "Test", "")
	for _, p := range []string{"+99966 2 0001", "0099966 (2) 0001", "+99966.2.0001"} {
		st := h.put(map[string]string{core.FieldPhone: p})
		require.Equal(t, core.StepCode, st.Step, "%s: %s", p, st.Error)
	}
	require.Equal(t, 1, h.dial.Open(), "a new code ends the earlier pending login")
}

func TestNoAccount(t *testing.T) {
	h := newHarness(t)
	h.fake.AddUnregistered(phone)
	require.Equal(t, core.StepCode, h.put(map[string]string{core.FieldPhone: phone}).Step)
	st := h.put(map[string]string{core.FieldCode: h.fake.Code(phone)})
	require.Equal(t, core.ErrNoAccount, st.Error)
	require.Equal(t, core.StepPhone, st.Step)
	require.Zero(t, h.dial.Open())
	require.Zero(t, h.fake.Called("auth.signUp"), "the module never signs up")
}

func TestWrongThenRightCode(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	h.put(map[string]string{core.FieldPhone: phone})
	code := h.fake.Code(phone)
	wrong := "1" + code[1:]
	if code[0] == '1' {
		wrong = "2" + code[1:]
	}
	st := h.put(map[string]string{core.FieldCode: wrong})
	require.Equal(t, core.ErrInvalidCode, st.Error)
	require.Equal(t, core.StepCode, st.Step)
	st = h.put(map[string]string{core.FieldCode: code})
	require.True(t, st.Configured, st.Error)
	require.Equal(t, 1, h.fake.Authorizations(a))
}

func TestExpiredCode(t *testing.T) {
	h := newHarness(t)
	h.fake.AddAccount(phone, "Anna", "Test", "")
	h.put(map[string]string{core.FieldPhone: phone})
	code := h.fake.Code(phone)
	h.fake.ExpireCodes()
	st := h.put(map[string]string{core.FieldCode: code})
	require.Equal(t, core.ErrCodeExpired, st.Error)
	require.Equal(t, core.StepPhone, st.Step)
	require.Zero(t, h.dial.Open())
}

func TestPendingLoginExpires(t *testing.T) {
	h := newHarness(t)
	h.fake.AddAccount(phone, "Anna", "Test", "")
	h.put(map[string]string{core.FieldPhone: phone})
	h.clk.Advance(core.DefaultLoginTTL + time.Second)
	h.svc.Sweep()
	require.Zero(t, h.dial.Open(), "the pending login's client stopped")
	require.Equal(t, core.StepPhone, h.get().Step)
	st := h.put(map[string]string{core.FieldCode: h.fake.Code(phone)})
	require.Equal(t, core.ErrLoginExpired, st.Error)
	require.Equal(t, core.StepPhone, st.Step)
}

func TestPendingLoginEndsWithTheModule(t *testing.T) {
	h := newHarness(t)
	h.fake.AddAccount(phone, "Anna", "Test", "")
	h.put(map[string]string{core.FieldPhone: phone})
	h.restart()
	require.Zero(t, h.dial.Open())
	st := h.put(map[string]string{core.FieldCode: h.fake.Code(phone)})
	require.Equal(t, core.ErrLoginExpired, st.Error)
}

// testNumber is the i-th of Telegram's test numbers on DC 2: +99966 2 0001, +99966 2 0002, …
func testNumber(i int) string { return fmt.Sprintf("+99966 2 %04d", i+1) }

// caller is person sub of account.
func caller(account, sub string) core.Caller { return core.Caller{Acc: account, Sub: sub} }

// askCode puts the phone step for c.
func (h *harness) askCode(c core.Caller, number string) contract.SetupState {
	h.t.Helper()
	st, err := h.svc.Put(h.ctx(), c, map[string]string{core.FieldPhone: number})
	require.NoError(h.t, err)
	return st
}

func TestCodeRequestsAreLimitedPerPerson(t *testing.T) {
	h := newHarness(t)
	for i := range core.DefaultCodesPerHour + 1 {
		h.fake.AddAccount(testNumber(i), "Anna", "Test", "")
	}
	for i := range core.DefaultCodesPerHour {
		require.Equal(t, core.StepCode, h.put(map[string]string{core.FieldPhone: testNumber(i)}).Step)
	}
	st := h.put(map[string]string{core.FieldPhone: testNumber(core.DefaultCodesPerHour)})
	require.Equal(t, core.ErrFloodWait, st.Error)
	require.Equal(t, core.DefaultCodesPerHour, h.fake.Called("auth.sendCode"))
	require.Equal(t, core.StepCode, h.askCode(caller(acc, "per_other"), testNumber(core.DefaultCodesPerHour)).Step,
		"another person still can")
	h.clk.Advance(time.Hour)
	require.Equal(t, core.StepCode, h.put(map[string]string{core.FieldPhone: phone}).Step)
}

func TestCodeRequestsAreLimitedPerAccount(t *testing.T) {
	h := newHarness(t)
	for i := range core.DefaultCodesPerAccount + 1 {
		h.fake.AddAccount(testNumber(i), "Anna", "Test", "")
	}
	for i := range core.DefaultCodesPerAccount {
		st := h.askCode(caller(acc, fmt.Sprintf("per_%d", i)), testNumber(i))
		require.Equal(t, core.StepCode, st.Step, st.Error)
	}
	last := testNumber(core.DefaultCodesPerAccount)
	require.Equal(t, core.ErrFloodWait, h.askCode(caller(acc, "per_last"), last).Error, "the family's share is used")
	require.Equal(t, core.StepCode, h.askCode(caller("acc_other", "per_last"), last).Step,
		"another family has a share of its own")
	require.Equal(t, core.DefaultCodesPerAccount+1, h.fake.Called("auth.sendCode"))
	h.clk.Advance(time.Hour)
	require.Equal(t, core.StepCode, h.askCode(caller(acc, "per_last"), phone).Step)
}

func TestCodeRequestsAreLimitedPerNumber(t *testing.T) {
	h := newHarness(t)
	h.fake.AddAccount(phone, "Anna", "Test", "")
	h.fake.AddAccount(testNumber(1), "Bob", "Test", "")
	forms := []string{"+99966 2 0001", "0099966 (2) 0001", "+99966.2.0001", "+9996620001"}
	require.Len(t, forms, core.DefaultCodesPerNumber+1)
	for i, number := range forms[:core.DefaultCodesPerNumber] {
		st := h.askCode(caller(fmt.Sprintf("acc_%d", i), "per_test"), number)
		require.Equal(t, core.StepCode, st.Step, st.Error)
	}
	st := h.askCode(caller(acc, "per_last"), forms[core.DefaultCodesPerNumber])
	require.Equal(t, core.ErrFloodWait, st.Error, "one more code for the number, whoever asks, in any form")
	require.Equal(t, core.DefaultCodesPerNumber, h.fake.Called("auth.sendCode"))
	require.Equal(t, core.StepCode, h.askCode(caller(acc, "per_last"), testNumber(1)).Step, "another number still can")
	h.clk.Advance(time.Hour)
	require.Equal(t, core.StepCode, h.askCode(caller(acc, "per_last"), phone).Step)
	h.noNumbers("9996620001", "99966 2 0001")
}

func TestCodeRequestsAreLimitedForTheModule(t *testing.T) {
	h := newHarness(t)
	for i := range core.DefaultCodesPerModule + 1 {
		h.fake.AddAccount(testNumber(i), "Anna", "Test", "")
	}
	for i := range core.DefaultCodesPerModule { // the families' shares fill the module's budget
		c := caller(fmt.Sprintf("acc_%d", i/core.DefaultCodesPerAccount), fmt.Sprintf("per_%d", i))
		st := h.askCode(c, testNumber(i))
		require.Equal(t, core.StepCode, st.Step, st.Error)
	}
	last, c := testNumber(core.DefaultCodesPerModule), caller("acc_new", "per_new")
	require.Equal(t, core.ErrFloodWait, h.askCode(c, last).Error, "one api_id for every family")
	require.Equal(t, core.DefaultCodesPerModule, h.fake.Called("auth.sendCode"))
	h.clk.Advance(time.Hour)
	h.svc.Sweep()
	require.Equal(t, core.StepCode, h.askCode(c, last).Step)
}

// TestRefusedRequestsCostOnlyThePerson: a request Telegram refuses (a number it does not know, no account) sent no
// code, so the shared guards (the family's, the number's, the module's) get their counts back, while the person's own
// count stays: one person's made-up numbers reach Telegram at most 5 times an hour. A request that never reached
// Telegram (no client) costs nobody anything.
func TestRefusedRequestsCostOnlyThePerson(t *testing.T) {
	h := newHarness(t)
	for i := range core.DefaultCodesPerHour {
		h.fake.AddAccount(testNumber(i), "Anna", "Test", "")
	}
	unknown := "+99966 2 9999"
	people := 5 // 25 refusals: more than the number's 3, the family's 10 and the module's 20
	for i := range people {
		c := caller(acc, fmt.Sprintf("per_%d", i))
		for range core.DefaultCodesPerHour {
			require.Equal(t, core.ErrInvalidPhone, h.askCode(c, unknown).Error)
		}
		require.Equal(t, core.ErrFloodWait, h.askCode(c, unknown).Error, "the person's own 5 are used")
	}
	require.Equal(t, people*core.DefaultCodesPerHour, h.fake.Called("auth.sendCode"))

	c := caller(acc, "per_last")
	h.fake.Fail("auth.sendCode", tgerr.New(400, "PHONE_NUMBER_UNOCCUPIED"))
	require.Equal(t, core.ErrNoAccount, h.askCode(c, phone).Error)
	h.unreachable(func() { require.Equal(t, core.ErrUnavailable, h.askCode(c, phone).Error) })
	// The person's count holds the refusal, not the failed dial; the shared guards are whole.
	for i := range core.DefaultCodesPerHour - 1 {
		require.Equal(t, core.StepCode, h.askCode(c, testNumber(i)).Step)
	}
	require.Equal(t, core.ErrFloodWait, h.askCode(c, testNumber(core.DefaultCodesPerHour-1)).Error)
}

// TestWrongCodesEndTheLogin is the reviewer's brute force: wrong codes on one pending login. The fifth ends it, so
// the right code is no use after them; a new code starts a new count.
func TestWrongCodesEndTheLogin(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	h.put(map[string]string{core.FieldPhone: phone})
	code := h.fake.Code(phone)
	var wrong []string
	for i := 0; len(wrong) < core.DefaultWrongCodes; i++ {
		if w := fmt.Sprintf("%05d", i); w != code {
			wrong = append(wrong, w)
		}
	}
	for _, w := range wrong[:core.DefaultWrongCodes-1] {
		st := h.put(map[string]string{core.FieldCode: w})
		require.Equal(t, core.ErrInvalidCode, st.Error)
		require.Equal(t, core.StepCode, st.Step)
	}
	st := h.put(map[string]string{core.FieldCode: wrong[core.DefaultWrongCodes-1]})
	require.Equal(t, core.ErrCodeExpired, st.Error)
	require.Equal(t, core.StepPhone, st.Step)
	require.Zero(t, h.dial.Open(), "the pending login's client stopped")
	require.Equal(t, core.ErrLoginExpired, h.put(map[string]string{core.FieldCode: code}).Error)
	require.Equal(t, core.DefaultWrongCodes, h.fake.Called("auth.signIn"))
	require.Zero(t, h.fake.Authorizations(a))

	h.put(map[string]string{core.FieldPhone: phone})
	for _, w := range wrong[:core.DefaultWrongCodes-1] {
		require.Equal(t, core.ErrInvalidCode, h.put(map[string]string{core.FieldCode: w}).Error)
	}
	st = h.put(map[string]string{core.FieldCode: h.fake.Code(phone)})
	require.True(t, st.Configured, st.Error)
	require.Equal(t, 1, h.fake.Authorizations(a))
}

func TestPasswordTriesAreLimited(t *testing.T) {
	h := newHarness(t)
	const (
		pw    = "pw-marker-41c7d2-correct" //nolint:gosec // G101: a test marker, not a credential
		wrong = "pw-marker-41c7d2-wrong"
	)
	a := h.fake.AddAccount(phone, "Anna", "Test", pw)
	st := h.put(map[string]string{core.FieldPhone: phone})
	code := h.fake.Code(phone)
	for range core.DefaultPasswordsPerHour {
		st = h.put(map[string]string{core.FieldCode: code, core.FieldPassword: h.seal(st, wrong)})
		require.Equal(t, core.ErrInvalidPassword, st.Error)
		require.Equal(t, core.StepCode, st.Step)
	}
	st = h.put(map[string]string{core.FieldCode: code, core.FieldPassword: h.seal(st, pw)})
	require.Equal(t, core.ErrTooManyPasswords, st.Error, "not even the right one now")
	require.Equal(t, core.StepPhone, st.Step, "the pending login ends")
	require.Zero(t, h.dial.Open())
	require.Equal(t, core.DefaultPasswordsPerHour, h.fake.Called("auth.checkPassword"))

	st = h.put(map[string]string{core.FieldPhone: phone})
	st = h.put(map[string]string{core.FieldCode: h.fake.Code(phone), core.FieldPassword: h.seal(st, pw)})
	require.Equal(t, core.ErrTooManyPasswords, st.Error, "a new login in the same hour")
	require.Equal(t, core.DefaultPasswordsPerHour, h.fake.Called("auth.checkPassword"))
	require.Zero(t, h.fake.Authorizations(a))

	h.clk.Advance(time.Hour)
	h.connect(a, pw)
	require.Equal(t, 1, h.fake.Authorizations(a))
	h.noSecrets(pw, wrong)
}

func TestTelegramFloodWaitOnTheCode(t *testing.T) {
	h := newHarness(t)
	h.fake.AddAccount(phone, "Anna", "Test", "")
	h.fake.Fail("auth.sendCode", tgerr.New(420, "FLOOD_WAIT_600"), tgerr.New(400, "PHONE_NUMBER_FLOOD"))
	for range 2 {
		st := h.put(map[string]string{core.FieldPhone: phone})
		require.Equal(t, core.ErrFloodWait, st.Error)
		require.Equal(t, core.StepPhone, st.Step)
	}
	require.Equal(t, 2, h.fake.Called("auth.sendCode"))
	require.Equal(t, core.StepCode, h.put(map[string]string{core.FieldPhone: phone}).Step)
	require.Equal(t, core.ErrFloodWait, h.put(map[string]string{core.FieldPhone: phone}).Error,
		"a flood wait keeps its count: the number's 3 are used")
	require.Equal(t, 3, h.fake.Called("auth.sendCode"))
}

func TestLoginWaysTheModuleDoesNotSupport(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	h.fake.SetCodeType(a, "setup_email")
	st := h.put(map[string]string{core.FieldPhone: phone})
	require.Equal(t, core.ErrUnsupported, st.Error)
	require.Equal(t, core.StepPhone, st.Step)
	require.Zero(t, h.dial.Open())
}

func TestCodeByEmail(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	h.fake.SetCodeType(a, "email")
	h.connect(a, "")
	require.Equal(t, 1, h.fake.Authorizations(a))
}

func TestLoginFollowsTheAccountToItsDC(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	h.fake.SetDC(a, 1)
	h.connect(a, "")
	h.restart()
	_, err := h.svc.Chats(h.ctx(), h.c, core.ChatsQuery{})
	require.NoError(t, err, "the stored session is the one on the account's DC")
}

func TestNoTelegramApp(t *testing.T) {
	h := newHarness(t, func(c *core.Config) { c.Dialer = nil })
	require.False(t, h.svc.Configured())
	st := h.put(map[string]string{core.FieldPhone: phone})
	require.Equal(t, core.ErrUnavailable, st.Error)
	_, err := h.svc.Chats(h.ctx(), h.c, core.ChatsQuery{})
	require.Equal(t, "not_set_up", refusal(t, err))
	status := h.svc.Status(h.ctx(), h.c)
	require.False(t, status.Healthy)
	require.NotEmpty(t, status.Detail)
}

func TestTelegramUnreachableAtLogin(t *testing.T) {
	h := newHarness(t)
	h.fake.AddAccount(phone, "Anna", "Test", "")
	h.fake.SetUnreachable(true)
	st := h.put(map[string]string{core.FieldPhone: phone})
	require.Equal(t, core.ErrUnavailable, st.Error)
	require.Zero(t, h.fake.Called("auth.sendCode"))
}

func TestAlreadyConnected(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	h.connect(a, "")
	st := h.put(map[string]string{core.FieldPhone: phone})
	require.Equal(t, core.ErrAlreadyConnected, st.Error)
	require.True(t, st.Configured)
	require.Equal(t, 1, h.fake.Called("auth.sendCode"))
}

func TestSealingKeyRotation(t *testing.T) {
	h := newHarness(t, func(c *core.Config) {
		c.KeyRotate, c.KeyGrace, c.LoginTTL = 2*time.Minute, time.Minute, time.Hour
	})
	const pw = "rotating"
	a := h.fake.AddAccount(phone, "Anna", "Test", pw)
	st := h.put(map[string]string{core.FieldPhone: phone})
	code := h.fake.Code(phone)
	first := h.seal(st, pw)

	h.clk.Advance(2 * time.Minute)
	h.svc.Sweep() // a new key; the first one still opens values for a minute
	require.NotEqual(t, st.Key.KID, h.get().Key.KID)
	h.clk.Advance(2 * time.Minute)
	h.svc.Sweep() // and again: the first key is gone
	st = h.put(map[string]string{core.FieldCode: code, core.FieldPassword: first})
	require.Equal(t, core.ErrKeyExpired, st.Error)
	require.Equal(t, core.StepCode, st.Step)
	require.Zero(t, h.fake.Called("auth.checkPassword"), "nothing reaches Telegram")

	st = h.put(map[string]string{core.FieldCode: code, core.FieldPassword: h.seal(st, pw)})
	require.True(t, st.Configured, st.Error)
	require.Equal(t, 1, h.fake.Authorizations(a))
}

func TestPreviousKeyStillOpens(t *testing.T) {
	h := newHarness(t, func(c *core.Config) {
		c.KeyRotate, c.KeyGrace, c.LoginTTL = 2*time.Minute, time.Minute, time.Hour
	})
	const pw = "grace"
	h.fake.AddAccount(phone, "Anna", "Test", pw)
	st := h.put(map[string]string{core.FieldPhone: phone})
	sealedPw := h.seal(st, pw)
	h.clk.Advance(2 * time.Minute)
	h.svc.Sweep()
	h.clk.Advance(30 * time.Second)
	st = h.put(map[string]string{core.FieldCode: h.fake.Code(phone), core.FieldPassword: sealedPw})
	require.True(t, st.Configured, st.Error)
}

func TestPasswordSealedForSomeoneElse(t *testing.T) {
	h := newHarness(t)
	const pw = "elsewhere"
	h.fake.AddAccount(phone, "Anna", "Test", pw)
	st := h.put(map[string]string{core.FieldPhone: phone})
	other, err := sealed.Seal(*st.Key, []byte(pw), "telegram", acc, "per_other", core.FieldPassword)
	require.NoError(t, err)
	st = h.put(map[string]string{core.FieldCode: h.fake.Code(phone), core.FieldPassword: other})
	require.Equal(t, core.ErrKeyExpired, st.Error)
	require.Zero(t, h.fake.Called("auth.checkPassword"))
}

func TestRefusedPuts(t *testing.T) {
	h := newHarness(t)
	h.fake.AddAccount(phone, "Anna", "Test", "")
	for name, values := range map[string]map[string]string{
		"unknown key":        {"pin": "1234"},
		"two steps":          {core.FieldPhone: phone, core.FieldCode: "12345"},
		"password in clear":  {core.FieldCode: "12345", core.FieldPassword: "hunter2"},
		"phone and password": {core.FieldPhone: phone, core.FieldPassword: "sealed.v1.x.y"},
	} {
		_, err := h.svc.Put(h.ctx(), h.c, values)
		require.ErrorIs(t, err, core.ErrInvalid, name)
	}
	require.Empty(t, h.fake.Calls())
}

func TestCodeWithoutLogin(t *testing.T) {
	h := newHarness(t)
	st := h.put(map[string]string{core.FieldCode: "12345"})
	require.Equal(t, core.ErrLoginExpired, st.Error)
	require.Equal(t, core.StepPhone, st.Step)
}

func TestPeopleLogInApart(t *testing.T) {
	h := newHarness(t)
	h.fake.AddAccount(phone, "Anna", "Test", "")
	h.put(map[string]string{core.FieldPhone: phone})
	other := core.Caller{Acc: acc, Sub: "per_other"}
	st, err := h.svc.SetupState(h.ctx(), other)
	require.NoError(t, err)
	require.Equal(t, core.StepPhone, st.Step, "another person of the family sees only their own setup")
	st, err = h.svc.Put(h.ctx(), other, map[string]string{core.FieldCode: h.fake.Code(phone)})
	require.NoError(t, err)
	require.Equal(t, core.ErrLoginExpired, st.Error, "nobody finishes someone else's login")
	require.Equal(t, core.StepCode, h.get().Step)
}

// TestCodeIsAWord: a code Telegram sends as a word (or a phrase) is taken as typed, trimmed; its spaces stay.
func TestCodeIsAWord(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	h.fake.SetCodeType(a, "sms_word")
	require.Equal(t, core.StepCode, h.put(map[string]string{core.FieldPhone: phone}).Step)
	code := h.fake.Code(phone)
	require.Contains(t, code, " ")
	st := h.put(map[string]string{core.FieldCode: "  " + code + "\n"})
	require.True(t, st.Configured, st.Error)
	h.noSecrets(code)
}
