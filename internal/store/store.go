// Package store keeps what the module must remember of a person between requests: their wrapped data key, their
// sealed MTProto session, their sealed account id and display name, their sealed peer cache (the access hashes of
// the users and chats they met), the connection state and its time. Everything is keyed by (account, person);
// nothing else of a person is ever written: no phone number, login code, password, message, chat list or draft.
package store

import (
	"context"
	"errors"
)

// States of a person's connection.
const (
	StateConnected = "connected" // the session works, as far as the module knows
	StateRevoked   = "revoked"   // Telegram ended the session (e.g. from its Devices list): connect again
)

// ErrNotFound is returned for a person the store does not know.
var ErrNotFound = errors.New("store: not found")

// Person is one person's record.
type Person struct {
	Account string
	Person  string
	Key     []byte // the data key, wrapped by the KEK (vault.Wrap)
	Session []byte // the MTProto session, sealed with the data key; nil once revoked
	Self    []byte // the account's id and display name, sealed with the data key
	State   string // StateConnected or StateRevoked
	// Since is when the state was entered, in Unix milliseconds.
	Since int64
}

// Store is the module's persistence.
type Store interface {
	// Get returns a person's record, ErrNotFound when there is none.
	Get(ctx context.Context, account, person string) (Person, error)
	// Put writes a person's whole record, replacing any earlier one: a finished login.
	Put(ctx context.Context, p Person) error
	// SetSession replaces the sealed session of a connected person; nil removes it. A person without a record, or
	// whose session was revoked, is left as is: a client that outlives its person never brings the record back.
	SetSession(ctx context.Context, account, person string, sealed []byte) error
	// Revoke marks a person's session as ended at time at (Unix ms) and removes the sealed session and peer cache.
	Revoke(ctx context.Context, account, person string, at int64) error
	// Peers returns the sealed peer cache of a connected person; nil when there is none (also for a person without a
	// record, or revoked). Put, Revoke and Delete drop it.
	Peers(ctx context.Context, account, person string) ([]byte, error)
	// SetPeers replaces the sealed peer cache of a connected person; a person without a record, or revoked, is left
	// as is, like SetSession.
	SetPeers(ctx context.Context, account, person string, sealed []byte) error
	// Delete removes a person's record; a person without one is fine.
	Delete(ctx context.Context, account, person string) error
	// People lists the persons of an account that have a record.
	People(ctx context.Context, account string) ([]string, error)
	// DeleteAccount removes every record of an account.
	DeleteAccount(ctx context.Context, account string) error
	// Ping checks that the store answers.
	Ping(ctx context.Context) error
	// Usage is the bytes the store keeps for each account (the BSON size of its records) and the bytes that belong
	// to no account (shared): sizes only, for the hub's GET /hub/v1/usage. An account with nothing kept is absent.
	Usage(ctx context.Context) (accounts map[string]int64, shared int64, err error)
}
