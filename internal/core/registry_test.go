package core_test

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/core"
)

// TestOneClientPerPerson: many calls of one person at once share one client: one start, never two clients.
func TestOneClientPerPerson(t *testing.T) {
	w := newWorld(t)
	require.Equal(t, 1, w.dial.Dials(), "the login's client is the live one")
	w.clk.Advance(core.DefaultIdleStop)
	w.svc.Sweep()
	require.Zero(t, w.dial.Open())

	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for range 20 {
		wg.Go(func() {
			_, err := w.svc.Read(w.ctx(), w.c, w.bobRef, 0, 5)
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, 2, w.dial.Dials(), "one new client for all the calls")
	require.Equal(t, 1, w.dial.MaxOpen())
}

// TestNoTwoClientsOnOneSession: idle stops race with calls; a new client of the person starts only after the last one
// stopped, so two clients never share the session (Telegram would end it: AUTH_KEY_DUPLICATED).
func TestNoTwoClientsOnOneSession(t *testing.T) {
	w := newWorld(t)
	for range 25 {
		var wg sync.WaitGroup
		wg.Go(func() {
			w.clk.Advance(core.DefaultIdleStop)
			w.svc.Sweep()
		})
		wg.Go(func() {
			_, err := w.svc.Read(w.ctx(), w.c, w.bobRef, 0, 5)
			require.NoError(t, err)
		})
		wg.Go(func() {
			_, err := w.svc.Search(w.ctx(), w.c, "anna", "", 0)
			require.NoError(t, err)
		})
		wg.Wait()
	}
	require.Equal(t, 1, w.dial.MaxOpen(), "one client at a time, %d started", w.dial.Dials())
	require.Equal(t, 1, w.fake.Authorizations(w.a), "one login all along")
}

// TestClientCap: at most MaxClients people have a client; a new one stops the least recently used idle one.
func TestClientCap(t *testing.T) {
	h := newHarness(t, func(c *core.Config) { c.MaxClients = 2 })
	people := []core.Caller{caller(acc, "per_1"), caller(acc, "per_2"), caller(acc, "per_3")}
	for i, c := range people {
		a := h.fake.AddAccount(testNumber(i), "Person", "Test", "")
		h.c = c
		h.connect(a, "")
		h.clk.Advance(time.Second)
	}
	require.Equal(t, 2, h.dial.Open(), "the first person's idle client made room")
	require.Equal(t, 2, h.dial.MaxOpen())
	h.c = people[0]
	_, err := h.svc.Chats(h.ctx(), h.c, core.ChatsQuery{})
	require.NoError(t, err, "and it starts again when needed")
	require.Equal(t, 2, h.dial.MaxOpen())
}

// TestClientCapWhenBusy: a pending login is never stopped for someone else; with no client to stop, a start is
// refused.
func TestClientCapWhenBusy(t *testing.T) {
	h := newHarness(t, func(c *core.Config) { c.MaxClients = 1 })
	a1 := h.fake.AddAccount(testNumber(0), "Person", "One", "")
	a2 := h.fake.AddAccount(testNumber(1), "Person", "Two", "")
	h.c = caller(acc, "per_1")
	require.Equal(t, core.StepCode, h.askCode(h.c, testNumber(0)).Step)
	st := h.askCode(caller(acc, "per_2"), testNumber(1))
	require.Equal(t, core.ErrUnavailable, st.Error, "the pending login keeps its client")
	require.Zero(t, h.fake.Called("auth.sendCode")-1)

	st = h.put(map[string]string{core.FieldCode: h.fake.Code(a1.Phone)})
	require.True(t, st.Configured, st.Error)
	h.c = caller(acc, "per_2")
	h.connect(a2, "")
	require.Equal(t, 1, h.dial.MaxOpen())

	// A busy client (a call in flight) is not stopped either: the other person hears that Telegram is busy.
	h.clk.Advance(time.Second)
	h.c = caller(acc, "per_1")
	h.fake.Delay("messages.getDialogs", 2*time.Second)
	done := make(chan error, 1)
	go func() {
		_, err := h.svc.Chats(h.ctx(), caller(acc, "per_2"), core.ChatsQuery{})
		done <- err
	}()
	require.Eventually(t, func() bool { return h.fake.Called("messages.getDialogs") > 0 }, 5*time.Second,
		10*time.Millisecond)
	_, err := h.svc.Chats(h.ctx(), h.c, core.ChatsQuery{})
	require.Equal(t, "busy", refusal(t, err))
	require.NoError(t, <-done)
}
