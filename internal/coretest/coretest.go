// Package coretest holds what the module's tests share: a clock to move, a random KEK and sealing keys made once
// per test binary (an RSA 3072 key takes a while to make).
package coretest

import (
	"crypto/rand"
	"sync"
	"time"

	"github.com/devXpro/family-hub/pkg/contract/sealed"
)

// Clock is a clock a test moves by hand.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// NewClock returns a clock at t.
func NewClock(t time.Time) *Clock { return &Clock{t: t} }

// Now is the clock's time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock by d.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// KEK returns a random key-encryption key.
func KEK() []byte {
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	return k
}

var keys = sync.OnceValues(func() ([]*sealed.KeyPair, error) {
	out := make([]*sealed.KeyPair, 4)
	for i := range out {
		k, err := sealed.NewKeyPair()
		if err != nil {
			return nil, err
		}
		out[i] = k
	}
	return out, nil
})

// SealKeys returns a sealing key maker that hands out the binary's four keys in turn.
func SealKeys() func() (*sealed.KeyPair, error) {
	var (
		mu sync.Mutex
		i  int
	)
	return func() (*sealed.KeyPair, error) {
		ks, err := keys()
		if err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		k := ks[i%len(ks)]
		i++
		return k, nil
	}
}
