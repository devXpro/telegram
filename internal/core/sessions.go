package core

import (
	"bytes"
	"context"
	"sync"

	"github.com/gotd/td/session"
)

// sessionStore is the session.Storage of one client: the session in memory, and, once the person is connected,
// written through to the store, sealed with the person's data key. gotd reads and writes it several times a run
// (after a key exchange, a DC change, the config); a pending login's session never leaves memory.
type sessionStore struct {
	mu      sync.Mutex
	data    []byte
	persist func(ctx context.Context, data []byte) error // nil while the login is pending
}

var _ session.Storage = (*sessionStore)(nil)

// LoadSession implements session.Storage.
func (s *sessionStore) LoadSession(context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.data) == 0 {
		return nil, session.ErrNotFound
	}
	return bytes.Clone(s.data), nil
}

// StoreSession implements session.Storage. Empty data (gotd's wipe after LogOut) removes the stored session.
func (s *sessionStore) StoreSession(ctx context.Context, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = bytes.Clone(data)
	if s.persist == nil {
		return nil
	}
	return s.persist(ctx, s.data)
}

// attach makes the store write through: first gets the session as it is now, under the lock, so no write of gotd
// slips in between; persist then takes every later write.
func (s *sessionStore) attach(first func(data []byte) error, persist func(ctx context.Context, data []byte) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := first(bytes.Clone(s.data)); err != nil {
		return err
	}
	s.persist = persist
	return nil
}
