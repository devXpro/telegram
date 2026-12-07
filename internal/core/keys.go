package core

import (
	"sync"
	"time"

	"github.com/devXpro/family-hub/pkg/contract/sealed"
)

// keyRing is the module's sealing key for sealed setup fields (the cloud password): in memory only, replaced every
// rotate, the previous one still opening values for grace after it was replaced. A value sealed to any other key
// gets key_expired: the person's browser fetches the current key and seals again.
type keyRing struct {
	gen           func() (*sealed.KeyPair, error)
	now           func() time.Time
	rotate, grace time.Duration

	mu        sync.Mutex
	cur       *sealed.KeyPair
	curMade   time.Time
	prev      *sealed.KeyPair
	prevUntil time.Time
}

// current returns the key to publish, replacing it when it is due.
func (k *keyRing) current() (*sealed.KeyPair, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	if k.cur != nil && now.Sub(k.curMade) < k.rotate {
		return k.cur, nil
	}
	next, err := k.gen()
	if err != nil {
		return nil, err
	}
	if k.cur != nil {
		k.prev, k.prevUntil = k.cur, now.Add(k.grace)
	}
	k.cur, k.curMade = next, now
	return k.cur, nil
}

// find returns the key with id kid: the current one, or the previous one within its grace; nil for any other.
func (k *keyRing) find(kid string) *sealed.KeyPair {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	switch {
	case k.cur != nil && k.cur.KID() == kid && now.Sub(k.curMade) < k.rotate+k.grace:
		return k.cur
	case k.prev != nil && k.prev.KID() == kid && now.Before(k.prevUntil):
		return k.prev
	}
	return nil
}
