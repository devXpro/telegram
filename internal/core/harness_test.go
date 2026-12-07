package core_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"
	"github.com/devXpro/family-hub/pkg/contract/sealed"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/core"
	"github.com/devXpro/telegram/internal/coretest"
	"github.com/devXpro/telegram/internal/store"
	"github.com/devXpro/telegram/internal/testlog"
	"github.com/devXpro/telegram/internal/tgfake"
)

const (
	acc    = "acc_test"
	sub    = "per_test"
	phone  = "+99966 2 0001" // Telegram's test numbers: +99966, the DC, 4 digits
	issuer = "https://hub.example.org"
)

// start is the tests' clock start: 2026-12-06 20:00 UTC, 21:00 in Warsaw.
var start = time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC)

type harness struct {
	t    *testing.T
	fake *tgfake.Telegram
	dial *tgfake.Dialer
	st   *store.Memory
	svc  *core.Service
	clk  *coretest.Clock
	logs *testlog.Buffer
	c    core.Caller
	kek  []byte
}

func newHarness(t *testing.T, mod ...func(*core.Config)) *harness {
	t.Helper()
	h := &harness{t: t, fake: tgfake.New(), st: store.NewMemory(), clk: coretest.NewClock(start),
		c: core.Caller{Acc: acc, Sub: sub}, kek: coretest.KEK()}
	h.fake.SetNow(h.clk.Now)
	h.dial = tgfake.NewDialer(h.fake)
	log, logs := testlog.New()
	h.logs = logs
	cfg := core.Config{Store: h.st, KEK: h.kek, Dialer: h.dial, Log: log, Module: "telegram", Issuer: issuer,
		Now: h.clk.Now, NewSealKey: coretest.SealKeys()}
	for _, m := range mod {
		m(&cfg)
	}
	svc, err := core.New(cfg)
	require.NoError(t, err)
	t.Cleanup(svc.Close)
	h.svc = svc
	return h
}

// restart is a new Service on the same store, KEK, Telegram and clock: the module restarted.
func (h *harness) restart() {
	h.svc.Close()
	log, logs := testlog.New()
	h.logs = logs
	svc, err := core.New(core.Config{Store: h.st, KEK: h.kek, Dialer: h.dial, Log: log, Module: "telegram",
		Issuer: issuer, Now: h.clk.Now, NewSealKey: coretest.SealKeys()})
	require.NoError(h.t, err)
	h.t.Cleanup(svc.Close)
	h.svc = svc
}

func (h *harness) ctx() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	h.t.Cleanup(cancel)
	return ctx
}

func (h *harness) get() contract.SetupState {
	h.t.Helper()
	st, err := h.svc.SetupState(h.ctx(), h.c)
	require.NoError(h.t, err)
	return st
}

func (h *harness) put(values map[string]string) contract.SetupState {
	h.t.Helper()
	st, err := h.svc.Put(h.ctx(), h.c, values)
	require.NoError(h.t, err)
	return st
}

// seal seals pw to the key of st, as the person's browser does.
func (h *harness) seal(st contract.SetupState, pw string) string {
	h.t.Helper()
	require.NotNil(h.t, st.Key, "the code step publishes a key")
	v, err := sealed.Seal(*st.Key, []byte(pw), "telegram", h.c.Acc, h.c.Sub, core.FieldPassword)
	require.NoError(h.t, err)
	return v
}

// connect logs the harness's person in to account a, with its cloud password when it has one.
func (h *harness) connect(a *tgfake.Account, password string) {
	h.t.Helper()
	st := h.put(map[string]string{core.FieldPhone: "+" + a.Phone})
	require.Equal(h.t, core.StepCode, st.Step, "error %q", st.Error)
	values := map[string]string{core.FieldCode: h.fake.Code(a.Phone)}
	if password != "" {
		values[core.FieldPassword] = h.seal(st, password)
	}
	st = h.put(values)
	require.True(h.t, st.Configured, "error %q", st.Error)
}

// refusal is the code of a tool's refusal.
func refusal(t *testing.T, err error) string {
	t.Helper()
	var e *core.Error
	require.ErrorAs(t, err, &e)
	return e.Code
}

// noSecrets checks that none of the values reached the logs or the store.
func (h *harness) noSecrets(values ...string) {
	h.t.Helper()
	logs := h.logs.String()
	dump := h.st.Dump()
	for _, v := range values {
		require.NotContains(h.t, logs, v)
		for _, b := range dump {
			require.NotContains(h.t, string(b), v)
		}
	}
}

// noNumbers checks that none of the short numeric secrets (a login code, the forms of a phone number) reached the
// logs or the store, as whole numbers (testlog.HasNumber).
func (h *harness) noNumbers(values ...string) {
	h.t.Helper()
	logs := h.logs.String()
	dump := h.st.Dump()
	for _, v := range values {
		require.False(h.t, testlog.HasNumber(logs, v), "%s in the logs", v)
		for _, b := range dump {
			require.False(h.t, testlog.HasNumber(string(b), v), "%s in the store", v)
		}
	}
}

func lines(s string) []string { return strings.Split(strings.TrimSpace(s), "\n") }
