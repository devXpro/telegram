package core

import (
	"crypto/sha256"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/coretest"
	"github.com/devXpro/telegram/internal/store"
)

// TestCodeGuardsKeepHashesForAnHour: the per-number guard holds a SHA-256 of the number in international form, never
// the number; a release gives the shared counts back, and the person's only when asked; the sweep forgets every
// guard entry an hour later.
func TestCodeGuardsKeepHashesForAnHour(t *testing.T) {
	clk := coretest.NewClock(time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC))
	s, err := New(Config{Store: store.NewMemory(), KEK: coretest.KEK(), Now: clk.Now, NewSealKey: coretest.SealKeys()})
	require.NoError(t, err)
	c := Caller{Acc: "acc_test", Sub: "per_test"}
	p := s.person(c)
	phone, ok := normalizePhone("0099966 (2) 0001")
	require.True(t, ok)
	shared := func() {
		t.Helper()
		require.Empty(t, s.byNumber)
		require.Empty(t, s.byAccount)
		require.Empty(t, s.codes)
	}

	release := s.admitCode(c, p, phone, clk.Now())
	require.NotNil(t, release)
	release(false)
	shared()
	require.Len(t, p.codes, 1, "a refusal stays on the person's own count")
	release = s.admitCode(c, p, phone, clk.Now())
	require.NotNil(t, release)
	release(true)
	shared()
	require.Len(t, p.codes, 1, "a request that never reached Telegram costs the person nothing")

	require.NotNil(t, s.admitCode(c, p, phone, clk.Now()))
	require.True(t, s.admitPassword(p))
	require.Equal(t, [][sha256.Size]byte{sha256.Sum256([]byte("+9996620001"))}, slices.Collect(maps.Keys(s.byNumber)))
	require.Equal(t, []string{"acc_test"}, slices.Collect(maps.Keys(s.byAccount)))
	clk.Advance(time.Hour)
	s.Sweep()
	shared()
	require.Empty(t, p.codes)
	require.Empty(t, p.passwords)
}
