// Package coretest holds what the module's tests share: a clock to move, a random KEK, sealing keys made once per
// test binary (an RSA 3072 key takes a while to make), and a Dialer that counts the Telegram clients.
package coretest

import (
	"context"
	"crypto/rand"
	"sync"
	"time"

	"github.com/devXpro/family-hub/pkg/contract/sealed"

	"github.com/devXpro/telegram/internal/tgclient"
	"github.com/devXpro/telegram/pkg/tglite"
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

// Dialer counts the clients a tgclient.Dialer starts and how many of them run at once.
type Dialer struct {
	Next tgclient.Dialer

	mu      sync.Mutex
	dials   int
	conns   []tgclient.Conn
	maxOpen int
}

var _ tgclient.Dialer = (*Dialer)(nil)

// Dial implements tgclient.Dialer.
func (d *Dialer) Dial(ctx context.Context, store tglite.SessionStore) (tgclient.Conn, error) {
	d.mu.Lock()
	next := d.Next
	d.mu.Unlock()
	c, err := next.Dial(ctx, store)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dials++
	d.conns = append(d.conns, c)
	d.maxOpen = max(d.maxOpen, d.openLocked())
	return c, nil
}

func (d *Dialer) openLocked() int {
	n := 0
	for _, c := range d.conns {
		select {
		case <-c.Done():
		default:
			n++
		}
	}
	return n
}

// Dials counts the clients started so far.
func (d *Dialer) Dials() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dials
}

// Open counts the clients that run now.
func (d *Dialer) Open() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.openLocked()
}

// MaxOpen is the most clients that ran at once.
func (d *Dialer) MaxOpen() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.maxOpen
}

// SetNext replaces the dialer behind d (a restarted module's), keeping the counts.
func (d *Dialer) SetNext(next tgclient.Dialer) {
	d.mu.Lock()
	d.Next = next
	d.mu.Unlock()
}
