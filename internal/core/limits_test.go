package core_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/core"
)

// TestReadsArePaced: a person's reads go about one per ReadEvery after a burst, the pages of the chat list
// included.
func TestReadsArePaced(t *testing.T) {
	const every = 40 * time.Millisecond
	w := newWorld(t, func(c *core.Config) { c.ReadEvery, c.ReadBurst = every, 1 })
	begin := time.Now()
	for range 3 {
		_, err := w.svc.Read(w.ctx(), w.c, w.bobRef, 0, 0)
		require.NoError(t, err)
	}
	// The chat list (one page) and three histories: four reads, the first of them free.
	require.GreaterOrEqual(t, time.Since(begin), 3*every-5*time.Millisecond)
	require.Equal(t, 1, w.fake.Called("messages.getDialogs"))
	require.Equal(t, 3, w.fake.Called("messages.getHistory"))
}

// TestSendsArePacedPerChat: two sends into one chat go at least SendGap apart; a send into another chat does not
// wait for them.
func TestSendsArePacedPerChat(t *testing.T) {
	const gap = 300 * time.Millisecond
	w := newWorld(t, func(c *core.Config) { c.SendGap = gap })
	send := func(ref, text string) time.Duration {
		out, err := w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: ref, Text: text})
		require.NoError(t, err)
		begin := time.Now()
		_, err = w.svc.Send(w.ctx(), w.c, draftID(t, out))
		require.NoError(t, err)
		return time.Since(begin)
	}
	send(w.bobRef, "one")
	require.Less(t, send(w.famRef, "elsewhere"), gap, "another chat does not wait")
	require.GreaterOrEqual(t, send(w.bobRef, "two"), gap/2, "the same chat waits")
	require.Len(t, w.fake.Sent(), 3)
}
