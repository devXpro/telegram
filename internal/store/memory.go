package store

import (
	"bytes"
	"context"
	"slices"
	"sync"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Memory is a Store in memory, for tests.
type Memory struct {
	mu     sync.Mutex
	people map[[2]string]Person
	peers  map[[2]string][]byte
}

var _ Store = (*Memory)(nil)

// NewMemory returns an empty memory store.
func NewMemory() *Memory {
	return &Memory{people: map[[2]string]Person{}, peers: map[[2]string][]byte{}}
}

func clonePerson(p Person) Person {
	p.Key = bytes.Clone(p.Key)
	p.Session = bytes.Clone(p.Session)
	p.Self = bytes.Clone(p.Self)
	return p
}

// Get implements Store.
func (m *Memory) Get(_ context.Context, account, person string) (Person, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.people[[2]string{account, person}]
	if !ok {
		return Person{}, ErrNotFound
	}
	return clonePerson(p), nil
}

// Put implements Store.
func (m *Memory) Put(_ context.Context, p Person) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{p.Account, p.Person}
	m.people[k] = clonePerson(p)
	delete(m.peers, k)
	return nil
}

// connected reports whether k is a connected person; call with m.mu held.
func (m *Memory) connected(k [2]string) bool {
	p, ok := m.people[k]
	return ok && p.State == StateConnected
}

// SetSession implements Store.
func (m *Memory) SetSession(_ context.Context, account, person string, sealed []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{account, person}
	if !m.connected(k) {
		return nil
	}
	p := m.people[k]
	p.Session = bytes.Clone(sealed)
	m.people[k] = p
	return nil
}

// Revoke implements Store.
func (m *Memory) Revoke(_ context.Context, account, person string, at int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{account, person}
	p, ok := m.people[k]
	if !ok {
		return nil
	}
	p.State, p.Since, p.Session = StateRevoked, at, nil
	m.people[k] = p
	delete(m.peers, k)
	return nil
}

// Peers implements Store.
func (m *Memory) Peers(_ context.Context, account, person string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{account, person}
	if !m.connected(k) {
		return nil, nil
	}
	return bytes.Clone(m.peers[k]), nil
}

// SetPeers implements Store.
func (m *Memory) SetPeers(_ context.Context, account, person string, sealed []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{account, person}
	switch {
	case !m.connected(k):
	case len(sealed) == 0:
		delete(m.peers, k)
	default:
		m.peers[k] = bytes.Clone(sealed)
	}
	return nil
}

// Delete implements Store.
func (m *Memory) Delete(_ context.Context, account, person string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{account, person}
	delete(m.people, k)
	delete(m.peers, k)
	return nil
}

// People implements Store.
func (m *Memory) People(_ context.Context, account string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.people {
		if k[0] == account {
			out = append(out, k[1])
		}
	}
	slices.Sort(out)
	return out, nil
}

// DeleteAccount implements Store.
func (m *Memory) DeleteAccount(_ context.Context, account string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.people {
		if k[0] == account {
			delete(m.people, k)
			delete(m.peers, k)
		}
	}
	return nil
}

// Ping implements Store.
func (m *Memory) Ping(context.Context) error { return nil }

// Usage implements Store: the BSON size of each person's record as Mongo keeps it, by account.
func (m *Memory) Usage(context.Context) (map[string]int64, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	accounts := map[string]int64{}
	var shared int64
	for k, p := range m.people {
		raw, err := bson.Marshal(record{ID: docID(p.Account, p.Person), Account: p.Account, Person: p.Person,
			Key: p.Key, Session: p.Session, Self: p.Self, State: p.State, Since: p.Since, Peers: m.peers[k]})
		if err != nil {
			return nil, 0, err
		}
		if p.Account == "" {
			shared += int64(len(raw))
		} else {
			accounts[p.Account] += int64(len(raw))
		}
	}
	return accounts, shared, nil
}

// Dump returns every byte the store holds, field by field, for tests that look for what must never be stored.
func (m *Memory) Dump() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out [][]byte
	for k, p := range m.people {
		out = append(out, []byte(k[0]), []byte(k[1]), []byte(p.Account), []byte(p.Person), []byte(p.State),
			bytes.Clone(p.Key), bytes.Clone(p.Session), bytes.Clone(p.Self))
	}
	for k, b := range m.peers {
		out = append(out, []byte(k[0]), []byte(k[1]), bytes.Clone(b))
	}
	return out
}
