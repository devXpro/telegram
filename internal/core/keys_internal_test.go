package core

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/coretest"
)

func TestKeyRing(t *testing.T) {
	clk := coretest.NewClock(time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC))
	k := &keyRing{gen: coretest.SealKeys(), now: clk.Now, rotate: time.Hour, grace: 15 * time.Minute}
	require.Nil(t, k.find("anything"))

	first, err := k.current()
	require.NoError(t, err)
	again, err := k.current()
	require.NoError(t, err)
	require.Same(t, first, again, "one key per hour")
	require.Same(t, first, k.find(first.KID()))

	clk.Advance(time.Hour)
	second, err := k.current()
	require.NoError(t, err)
	require.NotEqual(t, first.KID(), second.KID())
	require.Same(t, first, k.find(first.KID()), "the previous key opens values for 15 minutes")
	clk.Advance(15 * time.Minute)
	require.Nil(t, k.find(first.KID()), "then it is gone")
	require.Same(t, second, k.find(second.KID()))

	// A key not replaced on time (no sweep, no setup call) still opens its values for the grace after its hour.
	clk.Advance(50 * time.Minute) // the second key is 65 minutes old
	require.Same(t, second, k.find(second.KID()))
	clk.Advance(10 * time.Minute)
	require.Nil(t, k.find(second.KID()))
}
