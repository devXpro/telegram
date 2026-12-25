// Package storetest is the behaviour every Store must have, run against the memory and the Mongo stores.
package storetest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/store"
)

// Run runs the suite; open returns a fresh, empty store.
func Run(t *testing.T, open func(t *testing.T) store.Store) {
	ctx := context.Background()
	alice := store.Person{Account: "acc_a", Person: "per_1", Key: []byte("wrapped-1"), Session: []byte("sealed-session-1"),
		Self: []byte("sealed-self-1"), State: store.StateConnected, Since: 1000}

	t.Run("put and get", func(t *testing.T) {
		s := open(t)
		_, err := s.Get(ctx, "acc_a", "per_1")
		require.ErrorIs(t, err, store.ErrNotFound)
		require.NoError(t, s.Put(ctx, alice))
		got, err := s.Get(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Equal(t, alice, got)
		_, err = s.Get(ctx, "acc_a", "per_2")
		require.ErrorIs(t, err, store.ErrNotFound, "another person")
		_, err = s.Get(ctx, "acc_b", "per_1")
		require.ErrorIs(t, err, store.ErrNotFound, "the same person id in another account")

		again := alice
		again.Key, again.Session, again.Since = []byte("wrapped-2"), []byte("sealed-session-2"), 2000
		require.NoError(t, s.Put(ctx, again), "a new login replaces the record")
		got, err = s.Get(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Equal(t, again, got)
	})

	t.Run("session writes", func(t *testing.T) {
		s := open(t)
		require.NoError(t, s.SetSession(ctx, "acc_a", "per_1", []byte("x")))
		_, err := s.Get(ctx, "acc_a", "per_1")
		require.ErrorIs(t, err, store.ErrNotFound, "a session write never creates a person")

		require.NoError(t, s.Put(ctx, alice))
		require.NoError(t, s.SetSession(ctx, "acc_a", "per_1", []byte("sealed-session-9")))
		got, err := s.Get(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Equal(t, []byte("sealed-session-9"), got.Session)

		require.NoError(t, s.SetSession(ctx, "acc_a", "per_1", nil))
		got, err = s.Get(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Empty(t, got.Session, "nil removes the session (gotd's log out)")
		assert.Equal(t, alice.Key, got.Key)

		require.NoError(t, s.Revoke(ctx, "acc_a", "per_1", 5000))
		got, err = s.Get(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Equal(t, store.StateRevoked, got.State)
		assert.Equal(t, int64(5000), got.Since)
		assert.Empty(t, got.Session)
		require.NoError(t, s.SetSession(ctx, "acc_a", "per_1", []byte("late")))
		got, err = s.Get(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Empty(t, got.Session, "a revoked session is not written back by a client that still runs")
		require.NoError(t, s.Revoke(ctx, "acc_a", "per_9", 1), "revoking an unknown person is fine")
	})

	t.Run("peers", func(t *testing.T) {
		s := open(t)
		require.NoError(t, s.SetPeers(ctx, "acc_a", "per_1", []byte("sealed-peers-0")))
		got, err := s.Peers(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Empty(t, got, "a peer cache write never creates a person")

		require.NoError(t, s.Put(ctx, alice))
		got, err = s.Peers(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Empty(t, got)
		require.NoError(t, s.SetPeers(ctx, "acc_a", "per_1", []byte("sealed-peers-1")))
		got, err = s.Peers(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Equal(t, []byte("sealed-peers-1"), got)
		p, err := s.Get(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Equal(t, alice, p, "the record itself is unchanged")
		got, err = s.Peers(ctx, "acc_a", "per_2")
		require.NoError(t, err)
		assert.Empty(t, got, "another person's")

		require.NoError(t, s.Put(ctx, alice), "a new login")
		got, err = s.Peers(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Empty(t, got, "a new login starts with no peer cache")

		require.NoError(t, s.SetPeers(ctx, "acc_a", "per_1", []byte("sealed-peers-2")))
		require.NoError(t, s.Revoke(ctx, "acc_a", "per_1", 7000))
		got, err = s.Peers(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Empty(t, got, "a revoked session drops the cache")
		require.NoError(t, s.SetPeers(ctx, "acc_a", "per_1", []byte("late")))
		got, err = s.Peers(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Empty(t, got, "and a client that still runs does not write it back")

		require.NoError(t, s.Put(ctx, alice))
		require.NoError(t, s.SetPeers(ctx, "acc_a", "per_1", []byte("sealed-peers-3")))
		require.NoError(t, s.Delete(ctx, "acc_a", "per_1"))
		require.NoError(t, s.Put(ctx, alice))
		got, err = s.Peers(ctx, "acc_a", "per_1")
		require.NoError(t, err)
		assert.Empty(t, got, "an erased person's cache is gone")
	})

	t.Run("delete", func(t *testing.T) {
		s := open(t)
		bob := alice
		bob.Person = "per_2"
		other := alice
		other.Account = "acc_b"
		for _, p := range []store.Person{alice, bob, other} {
			require.NoError(t, s.Put(ctx, p))
		}
		ps, err := s.People(ctx, "acc_a")
		require.NoError(t, err)
		assert.Equal(t, []string{"per_1", "per_2"}, ps)

		require.NoError(t, s.Delete(ctx, "acc_a", "per_1"))
		require.NoError(t, s.Delete(ctx, "acc_a", "per_1"), "twice is fine")
		_, err = s.Get(ctx, "acc_a", "per_1")
		require.ErrorIs(t, err, store.ErrNotFound)
		_, err = s.Get(ctx, "acc_a", "per_2")
		require.NoError(t, err, "only that person")

		require.NoError(t, s.DeleteAccount(ctx, "acc_a"))
		ps, err = s.People(ctx, "acc_a")
		require.NoError(t, err)
		assert.Empty(t, ps)
		_, err = s.Get(ctx, "acc_b", "per_1")
		require.NoError(t, err, "another account keeps its people")
		require.NoError(t, s.DeleteAccount(ctx, "acc_a"), "twice is fine")
		require.NoError(t, s.Ping(ctx))
	})

	t.Run("usage", func(t *testing.T) {
		s := open(t)
		accounts, shared, err := s.Usage(ctx)
		require.NoError(t, err)
		assert.Empty(t, accounts, "an empty store")
		assert.Zero(t, shared)

		bob := alice
		bob.Person = "per_2"
		other := alice
		other.Account = "acc_b"
		for _, p := range []store.Person{alice, bob, other} {
			require.NoError(t, s.Put(ctx, p))
		}
		accounts, shared, err = s.Usage(ctx)
		require.NoError(t, err)
		require.Len(t, accounts, 2)
		a, b := accounts["acc_a"], accounts["acc_b"]
		assert.Positive(t, b)
		assert.Greater(t, a, b, "two people take more than one")
		assert.Less(t, a, 2*b+16, "about twice one record")
		assert.Zero(t, shared, "every record is an account's")

		peers := make([]byte, 1000)
		require.NoError(t, s.SetPeers(ctx, "acc_b", "per_1", peers))
		accounts, _, err = s.Usage(ctx)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, accounts["acc_b"], b+1000, "the peer cache counts")
		assert.Equal(t, a, accounts["acc_a"], "another account's peers do not")

		require.NoError(t, s.DeleteAccount(ctx, "acc_a"))
		accounts, _, err = s.Usage(ctx)
		require.NoError(t, err)
		assert.NotContains(t, accounts, "acc_a", "a deleted account keeps nothing")
	})
}
