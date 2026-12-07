package core

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"

	"github.com/devXpro/telegram/pkg/tglite"
)

// sessionStore is the tglite.SessionStore of one client: the session (its JSON, with the auth keys) in memory, and,
// once the person is connected, written through to the store, sealed with the person's data key. The client saves it
// when a key, a salt, the home DC or the login changes; a pending login's session never leaves memory.
type sessionStore struct {
	mu      sync.Mutex
	data    []byte
	persist func(ctx context.Context, data []byte) error // nil while the login is pending
}

var _ tglite.SessionStore = (*sessionStore)(nil)

// Load implements tglite.SessionStore.
func (s *sessionStore) Load(context.Context) (tglite.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.data) == 0 {
		return tglite.Session{}, tglite.ErrNoSession
	}
	var sess tglite.Session
	if err := json.Unmarshal(s.data, &sess); err != nil {
		return tglite.Session{}, err
	}
	return sess, nil
}

// Save implements tglite.SessionStore.
func (s *sessionStore) Save(ctx context.Context, sess tglite.Session) error {
	data, err := json.Marshal(sess)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = data
	if s.persist == nil {
		return nil
	}
	return s.persist(ctx, bytes.Clone(data))
}

// attach makes the store write through: first gets the session as it is now, under the lock, so no save of the
// client slips in between; persist then takes every later save.
func (s *sessionStore) attach(first func(data []byte) error, persist func(ctx context.Context, data []byte) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := first(bytes.Clone(s.data)); err != nil {
		return err
	}
	s.persist = persist
	return nil
}
