package tglite

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/gotd/td/crypto"
	"go.uber.org/zap/zapcore"
)

// Session is one person's MTProto state: the home DC (where the account lives), the logged-in user, and an auth key
// per DC. It holds secrets: the store keeps it encrypted, and its String, GoString and zap forms show no key, key id
// or salt. Its JSON form is complete, for the store.
type Session struct {
	// HomeDC is the DC of the account; requests go there unless they name another DC.
	HomeDC int `json:"home_dc"`
	// UserID is the logged-in user, 0 before a login completes.
	UserID int64 `json:"user_id,omitempty"`
	// DCs holds the auth key of every DC the client has talked to.
	DCs map[int]DCAuth `json:"dcs,omitempty"`
}

// DCAuth is the auth key of one DC with what goes with it.
type DCAuth struct {
	// Key is the 2048-bit auth key: 256 bytes.
	Key []byte `json:"key"`
	// KeyID is the key's id as MTProto computes it (the low 64 bits of its SHA-1, little-endian). It is checked
	// against Key when a session is loaded.
	KeyID int64 `json:"key_id"`
	// Salt is the last server salt seen; a stale one costs one round trip, not an error.
	Salt int64 `json:"salt"`
	// Imported marks that the home DC's authorization was imported to this DC (auth.importAuthorization), so it is not
	// done again for the same key.
	Imported bool `json:"imported,omitempty"`
}

// SessionStore keeps a person's session between runs: the module's implementation encrypts it per person.
type SessionStore interface {
	// Load returns the stored session, ErrNoSession when there is none.
	Load(ctx context.Context) (Session, error)
	// Save replaces the stored session. The client calls it when a key, a salt, the home DC or the user changes,
	// never concurrently, newest last.
	Save(ctx context.Context, s Session) error
}

// keySize is the size of an auth key.
const keySize = len(crypto.Key{})

// authKeyOf makes gotd's auth key of a, the zero key when a has none.
func authKeyOf(a DCAuth) crypto.AuthKey {
	if len(a.Key) != keySize {
		return crypto.AuthKey{}
	}
	var k crypto.Key
	copy(k[:], a.Key)
	return k.WithID()
}

// dcAuthOf makes the DCAuth of gotd's auth key and salt.
func dcAuthOf(k crypto.AuthKey, salt int64) DCAuth {
	return DCAuth{Key: append([]byte(nil), k.Value[:]...), KeyID: k.IntID(), Salt: salt}
}

// keyIDOf is the MTProto id of key.
func keyIDOf(key []byte) int64 {
	var k crypto.Key
	copy(k[:], key)
	id := k.ID()
	return int64(binary.LittleEndian.Uint64(id[:])) //nolint:gosec // the id is 8 raw bytes, read as MTProto does
}

// validate checks a loaded session: a home DC, and keys of the right size whose ids match.
func (s Session) validate() error {
	if s.HomeDC <= 0 {
		return fmt.Errorf("tglite: the session has no home DC (%d)", s.HomeDC)
	}
	for dc, a := range s.DCs {
		if dc <= 0 {
			return fmt.Errorf("tglite: the session has a key for DC %d", dc)
		}
		if len(a.Key) != keySize {
			return fmt.Errorf("tglite: the session's key for DC %d has %d bytes, want %d", dc, len(a.Key), keySize)
		}
		if keyIDOf(a.Key) != a.KeyID {
			return fmt.Errorf("tglite: the session's key for DC %d does not match its id", dc)
		}
	}
	return nil
}

// Clone returns a deep copy.
func (s Session) Clone() Session {
	out := s
	if s.DCs != nil {
		out.DCs = make(map[int]DCAuth, len(s.DCs))
		for dc, a := range s.DCs {
			out.DCs[dc] = a.clone()
		}
	}
	return out
}

func (a DCAuth) clone() DCAuth {
	a.Key = append([]byte(nil), a.Key...)
	return a
}

// equal reports whether two DCAuths hold the same key, salt and mark.
func (a DCAuth) equal(b DCAuth) bool {
	return subtle.ConstantTimeCompare(a.Key, b.Key) == 1 && a.KeyID == b.KeyID && a.Salt == b.Salt &&
		a.Imported == b.Imported
}

// dcList is the sorted list of DCs with a key.
func (s Session) dcList() []int {
	return slices.Sorted(maps.Keys(s.DCs))
}

// String shows the shape of the session, never its secrets.
func (s Session) String() string {
	dcs := make([]string, 0, len(s.DCs))
	for _, dc := range s.dcList() {
		dcs = append(dcs, fmt.Sprint(dc))
	}
	return fmt.Sprintf("tglite.Session{home DC %d, logged in: %t, keys for DCs [%s]}", s.HomeDC, s.UserID != 0,
		strings.Join(dcs, " "))
}

// GoString is String: %#v shows no secrets either.
func (s Session) GoString() string { return s.String() }

// MarshalLogObject logs the shape of the session, never its secrets.
func (s Session) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	enc.AddInt("home_dc", s.HomeDC)
	enc.AddBool("logged_in", s.UserID != 0)
	return enc.AddArray("dcs", zapcore.ArrayMarshalerFunc(func(arr zapcore.ArrayEncoder) error {
		for _, dc := range s.dcList() {
			arr.AppendInt(dc)
		}
		return nil
	}))
}

// String shows whether there is a key, never the key, its id or the salt.
func (a DCAuth) String() string {
	return fmt.Sprintf("tglite.DCAuth{key: %t, imported: %t}", len(a.Key) == keySize, a.Imported)
}

// GoString is String.
func (a DCAuth) GoString() string { return a.String() }

// MarshalLogObject logs whether there is a key, never the key, its id or the salt.
func (a DCAuth) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	enc.AddBool("key", len(a.Key) == keySize)
	enc.AddBool("imported", a.Imported)
	return nil
}

// MemoryStore is a SessionStore in memory: for tests, and for a login that is not finished yet. The zero value is
// an empty store.
type MemoryStore struct {
	mu    sync.Mutex
	s     *Session
	saves int
}

// NewMemoryStore returns a store holding a copy of s.
func NewMemoryStore(s Session) *MemoryStore {
	c := s.Clone()
	return &MemoryStore{s: &c}
}

// Load implements SessionStore.
func (m *MemoryStore) Load(context.Context) (Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.s == nil {
		return Session{}, ErrNoSession
	}
	return m.s.Clone(), nil
}

// Save implements SessionStore.
func (m *MemoryStore) Save(_ context.Context, s Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := s.Clone()
	m.s = &c
	m.saves++
	return nil
}

// Saves is how many times Save was called.
func (m *MemoryStore) Saves() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.saves
}

// loadSession reads the session from store, a new one at homeDC when there is none.
func loadSession(ctx context.Context, store SessionStore, homeDC int) (Session, error) {
	s, err := store.Load(ctx)
	switch {
	case errors.Is(err, ErrNoSession):
		return Session{HomeDC: homeDC}, nil
	case err != nil:
		return Session{}, fmt.Errorf("tglite: load the session: %w", err)
	}
	if err := s.validate(); err != nil {
		return Session{}, err
	}
	return s.Clone(), nil
}
