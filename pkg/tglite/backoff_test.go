package tglite

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBackoffDefaults(t *testing.T) {
	require.Equal(t, Backoff{Min: time.Second, Max: 30 * time.Second}, Backoff{}.withDefaults())
	require.Equal(t, Backoff{Min: 5 * time.Second, Max: 5 * time.Second},
		Backoff{Min: 5 * time.Second, Max: time.Second}.withDefaults())
	require.Equal(t, Backoff{Min: time.Second, Max: 30 * time.Second},
		Backoff{Min: -1, Max: -1}.withDefaults())
}

func TestBackoffDelay(t *testing.T) {
	b := Backoff{Min: time.Second, Max: 30 * time.Second}
	top := func() float64 { return math.Nextafter(1, 0) }
	bottom := func() float64 { return 0 }

	// Without jitter's random part: half of min(Max, Min·2^(n-1)).
	for n, want := range map[int]time.Duration{
		0: 0, -3: 0,
		1: 500 * time.Millisecond, 2: time.Second, 3: 2 * time.Second, 4: 4 * time.Second, 5: 8 * time.Second,
		6: 15 * time.Second, 7: 15 * time.Second, 64: 15 * time.Second, math.MaxInt: 15 * time.Second,
	} {
		require.Equal(t, want, b.delay(n, bottom), "n=%d", n)
	}
	// With the largest random part: just under the full delay.
	for n, want := range map[int]time.Duration{1: time.Second, 3: 4 * time.Second, 6: 30 * time.Second, 1000: 30 * time.Second} {
		got := b.delay(n, top)
		require.LessOrEqual(t, got, want, "n=%d", n)
		require.Greater(t, got, want-time.Millisecond, "n=%d", n)
	}
	// A broken random source falls back to no random part.
	require.Equal(t, 500*time.Millisecond, b.delay(1, func() float64 { return 7 }))
	require.Equal(t, 500*time.Millisecond, b.delay(1, func() float64 { return -1 }))
}

func TestBackoffDelayHugeMax(t *testing.T) {
	// Doubling stops at Max without overflowing.
	b := Backoff{Min: time.Duration(math.MaxInt64 / 3), Max: time.Duration(math.MaxInt64)}
	got := b.delay(10, func() float64 { return 0 })
	require.Equal(t, time.Duration(math.MaxInt64)/2, got)
}

func TestBackoffDelaySpread(t *testing.T) {
	b := Backoff{Min: time.Second, Max: 30 * time.Second}
	seen := map[time.Duration]bool{}
	for i := range 100 {
		r := float64(i) / 100
		d := b.delay(3, func() float64 { return r })
		require.GreaterOrEqual(t, d, 2*time.Second)
		require.Less(t, d, 4*time.Second)
		seen[d] = true
	}
	require.Len(t, seen, 100)
}
