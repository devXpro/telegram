package store

import (
	"bytes"
	"context"
	"slices"
	"sync"
)

// Memory is a Store in memory, for tests.
type Memory struct {
	mu     sync.Mutex
	people map[[2]string]Person
}

var _ Store = (*Memory)(nil)

// NewMemory returns an empty memory store.
func NewMemory() *Memory { return &Memory{people: map[[2]string]Person{}} }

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
	m.people[[2]string{p.Account, p.Person}] = clonePerson(p)
	return nil
}

// SetSession implements Store.
func (m *Memory) SetSession(_ context.Context, account, person string, sealed []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{account, person}
	p, ok := m.people[k]
	if !ok || p.State != StateConnected {
		return nil
	}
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
	return nil
}

// Delete implements Store.
func (m *Memory) Delete(_ context.Context, account, person string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.people, [2]string{account, person})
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
		}
	}
	return nil
}

// Ping implements Store.
func (m *Memory) Ping(context.Context) error { return nil }

// Dump returns every byte the store holds, field by field, for tests that look for what must never be stored.
func (m *Memory) Dump() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out [][]byte
	for k, p := range m.people {
		out = append(out, []byte(k[0]), []byte(k[1]), []byte(p.Account), []byte(p.Person), []byte(p.State),
			bytes.Clone(p.Key), bytes.Clone(p.Session), bytes.Clone(p.Self))
	}
	return out
}
