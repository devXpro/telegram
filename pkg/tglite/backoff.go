package tglite

import "time"

// Backoff paces reconnects and repeated requests: exponential, capped, with jitter.
type Backoff struct {
	// Min is the base delay, before jitter, of the first repeat. Default 1 s.
	Min time.Duration
	// Max caps the delay before jitter. Default 30 s.
	Max time.Duration
}

// Defaults of a Backoff.
const (
	DefaultMinBackoff = time.Second
	DefaultMaxBackoff = 30 * time.Second
)

func (b Backoff) withDefaults() Backoff {
	if b.Min <= 0 {
		b.Min = DefaultMinBackoff
	}
	if b.Max <= 0 {
		b.Max = DefaultMaxBackoff
	}
	if b.Max < b.Min {
		b.Max = b.Min
	}
	return b
}

// delay is the wait before repeat n (1 for the first): d = min(Max, Min·2^(n-1)), then "equal jitter": d/2 plus a
// random part of d/2, so the waits of many clients spread out while each still waits at least d/2. rnd returns a
// number in [0, 1). n ≤ 0 waits nothing.
func (b Backoff) delay(n int, rnd func() float64) time.Duration {
	if n <= 0 {
		return 0
	}
	// Min·2^(n-1) without overflow: doubling stops at Max.
	d := b.Min
	for i := 1; i < n && d < b.Max; i++ {
		if d > b.Max/2 {
			d = b.Max
			break
		}
		d *= 2
	}
	d = min(d, b.Max)
	half := d / 2
	r := rnd()
	if r < 0 || r >= 1 {
		r = 0
	}
	return half + time.Duration(float64(d-half)*r)
}
