package tglite

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
)

// failingPeerStore fails every call.
type failingPeerStore struct{ err error }

func (s failingPeerStore) LoadPeer(context.Context, Peer) (PeerRecord, bool, error) {
	return PeerRecord{}, false, s.err
}

func (s failingPeerStore) SavePeers(context.Context, []PeerRecord) error { return s.err }

func TestPeersLearnAndInput(t *testing.T) {
	ctx := context.Background()
	store := &MemoryPeerStore{}
	peers := NewPeers(store)
	ent := tEntities(t)
	super := Peer{Kind: PeerChannel, ID: tSuper, AccessHash: 32}
	msgs := []Message{
		{ID: 9, Peer: super, From: &Peer{Kind: PeerUser, ID: tMinUser}},
		{ID: 8, Peer: super, Forward: &Forward{From: &Peer{Kind: PeerChannel, ID: tMinChan}}},
		{ID: 7, Peer: super, From: &Peer{Kind: PeerUser, ID: tMinUser}}, // the first message stays the way
	}
	require.NoError(t, peers.Learn(ctx, ent, msgs))
	require.Equal(t, tSelf, peers.Self())
	// self, alice, bot; news, super, closed, gone; two min peers.
	require.Equal(t, 9, store.Len())

	in := func(p Peer) *tl.Object {
		t.Helper()
		o, err := peers.InputPeer(ctx, p)
		require.NoError(t, err)
		msgrDecoded(t, zeroObject(o.Name, o.Fields...)) // it encodes under the schema
		return o
	}
	require.Equal(t, tl.Obj("inputPeerSelf"), in(Peer{Kind: PeerUser, ID: tSelf}))
	require.Equal(t, tl.Obj("inputPeerUser", tl.F("user_id", tAlice), tl.F("access_hash", int64(12))),
		in(Peer{Kind: PeerUser, ID: tAlice}))
	require.Equal(t, tl.Obj("inputPeerChat", tl.F("chat_id", tGroup)), in(Peer{Kind: PeerChat, ID: tGroup}))
	require.Equal(t, tl.Obj("inputPeerChannel", tl.F("channel_id", tChannel), tl.F("access_hash", int64(31))),
		in(Peer{Kind: PeerChannel, ID: tChannel}))
	require.Equal(t, tl.Obj("inputPeerChannel", tl.F("channel_id", int64(5)), tl.F("access_hash", int64(6))),
		in(Peer{Kind: PeerChannel, ID: 5, AccessHash: 6}), "the peer's own hash")
	superIn := tl.Obj("inputPeerChannel", tl.F("channel_id", tSuper), tl.F("access_hash", int64(32)))
	require.Equal(t, tl.Obj("inputPeerUserFromMessage", tl.F("peer", superIn), tl.F("msg_id", 9),
		tl.F("user_id", tMinUser)), in(Peer{Kind: PeerUser, ID: tMinUser}))
	require.Equal(t, tl.Obj("inputPeerChannelFromMessage", tl.F("peer", superIn), tl.F("msg_id", 8),
		tl.F("channel_id", tMinChan)), in(Peer{Kind: PeerChannel, ID: tMinChan}))

	ch, err := peers.InputChannel(ctx, Peer{Kind: PeerChannel, ID: tSuper})
	require.NoError(t, err)
	require.Equal(t, &tl.Object{Name: "inputChannel", Fields: superIn.Fields}, ch)
	ch, err = peers.InputChannel(ctx, Peer{Kind: PeerChannel, ID: tMinChan})
	require.NoError(t, err)
	require.Equal(t, "inputChannelFromMessage", ch.Name)
	msgrDecoded(t, z("inputChannelFromMessage", ch.Fields...))
	_, err = peers.InputChannel(ctx, Peer{Kind: PeerChat, ID: tGroup})
	require.ErrorIs(t, err, ErrUnknownPeer)

	// A full object replaces a min record; a min object never replaces a full one.
	full := Entities{Users: map[int64]*User{tMinUser: {ID: tMinUser, AccessHash: 44}}}
	require.NoError(t, peers.Learn(ctx, full, nil))
	require.Equal(t, tl.Obj("inputPeerUser", tl.F("user_id", tMinUser), tl.F("access_hash", int64(44))),
		in(Peer{Kind: PeerUser, ID: tMinUser}))
	require.NoError(t, peers.Learn(ctx, ent, msgs))
	require.Equal(t, tl.Obj("inputPeerUser", tl.F("user_id", tMinUser), tl.F("access_hash", int64(44))),
		in(Peer{Kind: PeerUser, ID: tMinUser}))

	// A new cache over the same store knows everything.
	again := NewPeers(store)
	p, err := again.Resolve(ctx, "u1001")
	require.NoError(t, err)
	require.Equal(t, Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}, p)
	p, err = again.Resolve(ctx, "c3004")
	require.NoError(t, err)
	require.Equal(t, Peer{Kind: PeerChannel, ID: tMinChan}, p, "a min-only peer resolves without a hash")
	o, err := again.InputPeer(ctx, p)
	require.NoError(t, err)
	require.Equal(t, "inputPeerChannelFromMessage", o.Name)
	p, err = again.Resolve(ctx, "g2001")
	require.NoError(t, err)
	require.Equal(t, Peer{Kind: PeerChat, ID: tGroup}, p)
	again.SetSelf(tSelf)
	p, err = again.Resolve(ctx, "u1000")
	require.NoError(t, err)
	require.Equal(t, Peer{Kind: PeerUser, ID: tSelf}, p)
}

func TestPeersUnknown(t *testing.T) {
	ctx := context.Background()
	peers := NewPeers(nil)
	_, err := peers.Resolve(ctx, "u42")
	var unknown *UnknownPeerError
	require.ErrorAs(t, err, &unknown)
	require.Equal(t, "u42", unknown.Ref)
	require.ErrorIs(t, err, ErrUnknownPeer)
	_, err = peers.Resolve(ctx, "x42")
	require.ErrorIs(t, err, ErrBadRef)
	_, err = peers.InputPeer(ctx, Peer{Kind: PeerChannel, ID: 42})
	require.ErrorIs(t, err, ErrUnknownPeer)
	_, err = peers.InputPeer(ctx, Peer{})
	require.ErrorIs(t, err, ErrUnknownPeer)

	// A min peer whose message is in a chat the cache cannot reach is unknown, not a chain of min peers.
	ent := Entities{Users: map[int64]*User{7: {ID: 7, Min: true}},
		Channels: map[int64]*Chat{8: {Kind: PeerChannel, ID: 8, Min: true}}}
	require.NoError(t, peers.Learn(ctx, ent, []Message{{ID: 3, Peer: Peer{Kind: PeerChannel, ID: 8},
		From: &Peer{Kind: PeerUser, ID: 7}}}))
	_, err = peers.InputPeer(ctx, Peer{Kind: PeerUser, ID: 7})
	require.ErrorIs(t, err, ErrUnknownPeer)

	// Offsets never fail: an unknown peer goes with a zero hash.
	require.Equal(t, tl.Obj("inputPeerChannel", tl.F("channel_id", int64(42)), tl.F("access_hash", int64(0))),
		peers.offsetPeer(ctx, Peer{Kind: PeerChannel, ID: 42}))
	require.Equal(t, tl.Obj("inputPeerUser", tl.F("user_id", int64(42)), tl.F("access_hash", int64(0))),
		peers.offsetPeer(ctx, Peer{Kind: PeerUser, ID: 42}))
	require.Equal(t, tl.Obj("inputPeerEmpty"), peers.offsetPeer(ctx, Peer{}))
}

func TestPeersStoreFailure(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("store down")
	peers := NewPeers(failingPeerStore{err: boom})
	err := peers.Learn(ctx, Entities{Users: map[int64]*User{5: {ID: 5, AccessHash: 6}}}, nil)
	require.ErrorIs(t, err, boom)
	p, err := peers.Resolve(ctx, "u5")
	require.NoError(t, err, "the memory keeps what the store could not")
	require.Equal(t, int64(6), p.AccessHash)
	_, err = peers.Resolve(ctx, "u6")
	require.ErrorIs(t, err, boom)
	require.NoError(t, peers.Learn(ctx, Entities{Users: map[int64]*User{5: {ID: 5, AccessHash: 6}}}, nil),
		"nothing changed, nothing saved")
}
