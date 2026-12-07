package core_test

import (
	"testing"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/core"
	"github.com/devXpro/telegram/internal/store"
)

func allEmpty() map[string]string {
	return map[string]string{core.FieldPhone: "", core.FieldCode: "", core.FieldPassword: ""}
}

func TestDisconnect(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	h.connect(a, "")
	st := h.put(allEmpty())
	require.False(t, st.Configured)
	require.Equal(t, core.StepPhone, st.Step)
	require.Zero(t, h.fake.Authorizations(a), "the session is logged out in Telegram")
	_, err := h.st.Get(h.ctx(), acc, sub)
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Zero(t, h.dial.Open())
	_, err = h.svc.Chats(h.ctx(), h.c, core.ChatsQuery{})
	require.Equal(t, "not_connected", refusal(t, err))

	h.connect(a, "") // and connecting again works
	require.Equal(t, 1, h.fake.Authorizations(a))
}

func TestDisconnectWithoutARunningClient(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	h.connect(a, "")
	h.restart()
	h.put(allEmpty())
	require.Zero(t, h.fake.Authorizations(a), "a client with the stored session logs it out")
	require.Zero(t, h.dial.Open())
	_, err := h.st.Get(h.ctx(), acc, sub)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestDisconnectEndsAPendingLogin(t *testing.T) {
	h := newHarness(t)
	h.fake.AddAccount(phone, "Anna", "Test", "")
	h.put(map[string]string{core.FieldPhone: phone})
	require.Equal(t, 1, h.dial.Open())
	h.put(allEmpty())
	require.Zero(t, h.dial.Open())
	require.Equal(t, core.StepPhone, h.get().Step)
}

func TestDisconnectWhenTelegramDoesNotAnswer(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	h.connect(a, "")
	h.restart()
	h.fake.SetUnreachable(true)
	h.put(allEmpty())
	_, err := h.st.Get(h.ctx(), acc, sub)
	require.ErrorIs(t, err, store.ErrNotFound, "the person is forgotten even when the log out cannot happen")
}

func TestDeletePerson(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	bob := h.fake.AddUser("Bob", "Builder", false)
	h.fake.Say(a, bob.Peer(), bob, "hello")
	h.connect(a, "")
	_, err := h.svc.Chats(h.ctx(), h.c, core.ChatsQuery{})
	require.NoError(t, err)
	peers, err := h.st.Peers(h.ctx(), acc, sub)
	require.NoError(t, err)
	require.NotEmpty(t, peers, "the chat list's access hashes are kept, sealed")

	require.NoError(t, h.svc.DeletePerson(h.ctx(), acc, sub))
	require.Zero(t, h.fake.Authorizations(a))
	_, err = h.st.Get(h.ctx(), acc, sub)
	require.ErrorIs(t, err, store.ErrNotFound)
	require.Empty(t, h.st.Dump(), "nothing of the person is kept: no record, no peer cache")
	require.NoError(t, h.svc.DeletePerson(h.ctx(), acc, sub), "the hub may call it again")
	require.NoError(t, h.svc.DeletePerson(h.ctx(), acc, "per_never_seen"))
}

func TestDeleteAccount(t *testing.T) {
	h := newHarness(t)
	a1 := h.fake.AddAccount(phone, "Anna", "Test", "")
	a2 := h.fake.AddAccount("+99966 2 0002", "Olga", "Test", "pw")
	a3 := h.fake.AddAccount("+99966 2 0003", "Other", "Family", "")
	h.connect(a1, "")
	h.c = core.Caller{Acc: acc, Sub: "per_two"}
	h.connect(a2, "pw")
	h.c = core.Caller{Acc: "acc_other", Sub: "per_three"}
	h.connect(a3, "")
	h.c = core.Caller{Acc: acc, Sub: "per_pending"}
	h.put(map[string]string{core.FieldPhone: "+99966 2 0003"})

	require.NoError(t, h.svc.DeleteAccount(h.ctx(), acc))
	require.Zero(t, h.fake.Authorizations(a1))
	require.Zero(t, h.fake.Authorizations(a2))
	require.Equal(t, 1, h.fake.Authorizations(a3), "another family is untouched")
	people, err := h.st.People(h.ctx(), acc)
	require.NoError(t, err)
	require.Empty(t, people)
	_, err = h.st.Get(h.ctx(), "acc_other", "per_three")
	require.NoError(t, err)
	require.Equal(t, 1, h.dial.Open(), "only the other family's client runs")
	require.NoError(t, h.svc.DeleteAccount(h.ctx(), acc), "the hub may call it again")
}

func TestSessionEndedInTelegram(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	h.connect(a, "")
	h.fake.Revoke(a)

	_, err := h.svc.Chats(h.ctx(), h.c, core.ChatsQuery{})
	require.Equal(t, "session_ended", refusal(t, err))
	require.Contains(t, err.Error(), issuer+"/connect")
	rec, err := h.st.Get(h.ctx(), acc, sub)
	require.NoError(t, err)
	require.Equal(t, store.StateRevoked, rec.State)
	require.Empty(t, rec.Session, "the dead session is not kept")

	_, err = h.svc.Read(h.ctx(), h.c, "u1", 0, 0)
	require.Equal(t, "session_ended", refusal(t, err), "and the next call says so without Telegram")
	st := h.get()
	require.False(t, st.Configured)
	require.Equal(t, core.ErrSessionRevoked, st.Error)
	status := h.svc.Status(h.ctx(), h.c)
	require.False(t, status.Configured)
	require.False(t, status.Healthy)

	h.connect(a, "") // connecting again works
	_, err = h.svc.Chats(h.ctx(), h.c, core.ChatsQuery{})
	require.NoError(t, err)
}

func TestStatus(t *testing.T) {
	h := newHarness(t)
	a := h.fake.AddAccount(phone, "Anna", "Test", "")
	st := h.svc.Status(h.ctx(), h.c)
	require.False(t, st.Configured)
	require.True(t, st.Healthy)

	h.connect(a, "")
	st = h.svc.Status(h.ctx(), h.c)
	require.True(t, st.Configured)
	require.True(t, st.Healthy)

	h.restart()
	h.fake.SetUnreachable(true)
	_, err := h.svc.Chats(h.ctx(), h.c, core.ChatsQuery{})
	require.Equal(t, "unavailable", refusal(t, err))
	st = h.svc.Status(h.ctx(), h.c)
	require.True(t, st.Configured)
	require.False(t, st.Healthy)
	h.fake.SetUnreachable(false)
	_, err = h.svc.Chats(h.ctx(), h.c, core.ChatsQuery{})
	require.NoError(t, err)
	require.True(t, h.svc.Status(h.ctx(), h.c).Healthy)

	other := h.svc.Status(h.ctx(), core.Caller{Acc: acc, Sub: "per_other"})
	require.False(t, other.Configured, "each person sees their own connection")
}

// TestDeletePersonRacesThePhoneStep (SR-tglite L4): the hub deletes a person while that person's own phone step is
// in flight. Whichever runs first, nothing of the person outlives the deletion: no pending login, no running client
// that the module no longer reaches (Close stops every client it knows; one left open is an orphan).
func TestDeletePersonRacesThePhoneStep(t *testing.T) {
	for i := range 3 {
		h := newHarness(t)
		a := h.fake.AddAccount(phone, "Anna", "Test", "")
		h.connect(a, "")
		// The deletion holds the person's setup lock while Telegram answers its log out: the phone step comes then
		// and waits for the lock with the record it took.
		h.fake.Delay("auth.logOut", 300*time.Millisecond)
		deleted := make(chan error, 1)
		go func() { deleted <- h.svc.DeletePerson(h.ctx(), acc, sub) }()
		require.Eventually(t, func() bool { return h.fake.Called("auth.logOut") == 1 }, 20*time.Second,
			time.Millisecond, "run %d: the deletion logs out", i)
		put := make(chan contract.SetupState, 1)
		go func() {
			st, err := h.svc.Put(h.ctx(), h.c, map[string]string{core.FieldPhone: phone})
			assert.NoError(t, err)
			put <- st
		}()
		require.NoError(t, <-deleted)
		st := <-put
		_, err := h.st.Get(h.ctx(), acc, sub)
		require.ErrorIs(t, err, store.ErrNotFound, "run %d", i)
		// The invariant, whatever the scheduler did: every client still running is one the module reaches.
		h.svc.Close()
		require.Zero(t, h.dial.Open(), "run %d: a client outlived the deletion, out of the module's reach", i)
		if st.Error == core.ErrLoginExpired { // the usual order: the phone step took the record before the deletion
			require.Equal(t, core.StepPhone, st.Step, "run %d", i)
			require.Equal(t, 1, h.fake.Called("auth.sendCode"), "run %d: only the connect's code", i)
		} else {
			t.Logf("run %d: the phone step came after the deletion (%s, %q): a new record", i, st.Step, st.Error)
		}
	}
}
