package tglite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
)

// userFull is users.getFullUser's answer for user id with the two noforwards flags of the private chat.
func userFull(t *testing.T, id int64, my, peer bool) *tl.Object {
	full := z("userFull", tl.F("id", id), tl.F("settings", z("peerSettings")),
		tl.F("notify_settings", z("peerNotifySettings")))
	if my {
		full.Fields = append(full.Fields, tl.F("noforwards_my_enabled", true))
	}
	if peer {
		full.Fields = append(full.Fields, tl.F("noforwards_peer_enabled", true))
	}
	return msgrDecoded(t, z("users.userFull", tl.F("full_user", full), tl.F("chats", []*tl.Object{}),
		tl.F("users", tUsers())))
}

func getFullUser(t *testing.T, id, hash int64, my, peer bool) msgrStep {
	return msgrStep{method: "users.getFullUser",
		check: expect(map[string]tl.Value{"id": tl.Obj("inputUser", tl.F("user_id", id), tl.F("access_hash", hash))}),
		reply: userFull(t, id, my, peer)}
}

// TestChatProtected (SR-tglite H1): a private chat is protected when either side restricted saving content in it
// (userFull's noforwards_my_enabled or noforwards_peer_enabled), read once a minute per peer.
func TestChatProtected(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct{ my, peer, want bool }{
		"neither":          {},
		"the person's":     {my: true, want: true},
		"the other side's": {peer: true, want: true},
		"both":             {my: true, peer: true, want: true},
	} {
		f := newMsgrFake(t, getFullUser(t, tAlice, 12, c.my, c.peer))
		m := NewMessenger(f, nil, nil)
		got, err := m.ChatProtected(ctx, Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12})
		require.NoError(t, err, name)
		require.Equal(t, c.want, got, name)
		_, ok, err := m.Peers().Lookup(ctx, Peer{Kind: PeerUser, ID: tBot})
		require.NoError(t, err)
		require.True(t, ok, "%s: the answer's users are learned", name)
	}
}

func TestChatProtectedCache(t *testing.T) {
	ctx := context.Background()
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	f := newMsgrFake(t, getFullUser(t, tAlice, 12, false, false), getFullUser(t, tAlice, 12, false, true))
	m := NewMessenger(f, nil, nil)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	m.SetClock(func() time.Time { return now })
	for range 3 {
		got, err := m.ChatProtected(ctx, alice)
		require.NoError(t, err)
		require.False(t, got)
	}
	now = now.Add(59 * time.Second)
	got, err := m.ChatProtected(ctx, Peer{Kind: PeerUser, ID: tAlice}) // the key, without the hash
	require.NoError(t, err)
	require.False(t, got, "still cached")
	now = now.Add(time.Second)
	got, err = m.ChatProtected(ctx, alice)
	require.NoError(t, err)
	require.True(t, got, "a minute later Telegram is asked again")
	require.Len(t, m.prot, 1)
}

// TestChatProtectedWithoutARequest: groups and channels carry their flag in every answer, and the person's own
// chat is never protected: no request for them.
func TestChatProtectedWithoutARequest(t *testing.T) {
	ctx := context.Background()
	m := NewMessenger(newMsgrFake(t), nil, nil)
	m.Peers().SetSelf(tSelf)
	for _, p := range []Peer{{Kind: PeerUser, ID: tSelf}, {Kind: PeerChat, ID: tGroup},
		{Kind: PeerChannel, ID: tProtected, AccessHash: 33}} {
		got, err := m.ChatProtected(ctx, p)
		require.NoError(t, err)
		require.False(t, got, p.Ref())
	}
}

func TestChatProtectedErrors(t *testing.T) {
	ctx := context.Background()
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}

	_, err := NewMessenger(newMsgrFake(t), nil, nil).ChatProtected(ctx, Peer{Kind: PeerUser, ID: tAlice})
	require.ErrorIs(t, err, ErrUnknownPeer, "no access hash: no request")

	f := newMsgrFake(t, msgrStep{method: "users.getFullUser", err: tgerr.New(400, "USER_ID_INVALID")},
		msgrStep{method: "users.getFullUser", reply: msgrDecoded(t, z("users.users", tl.F("users", tUsers())))},
		getFullUser(t, tAlice, 12, true, false))
	m := NewMessenger(f, nil, nil)
	_, err = m.ChatProtected(ctx, alice)
	require.ErrorIs(t, err, ErrPeerInvalid)
	_, err = m.ChatProtected(ctx, alice)
	require.ErrorContains(t, err, "no userFull")
	got, err := m.ChatProtected(ctx, alice)
	require.NoError(t, err)
	require.True(t, got, "errors are not cached")
	require.False(t, errors.Is(err, ErrProtectedContent))
}

// TestInputUser: the InputUser of the person, a user with a hash, and a min user seen in a message.
func TestInputUser(t *testing.T) {
	ctx := context.Background()
	p := NewPeers(nil)
	p.SetSelf(tSelf)
	in, err := p.InputUser(ctx, Peer{Kind: PeerUser, ID: tSelf})
	require.NoError(t, err)
	require.Equal(t, "inputUserSelf", in.Name)
	in, err = p.InputUser(ctx, Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12})
	require.NoError(t, err)
	require.Equal(t, tl.Obj("inputUser", tl.F("user_id", tAlice), tl.F("access_hash", int64(12))), in)
	require.NoError(t, p.Learn(ctx, tEntities(t), []Message{{Kind: MessageRegular,
		ID: 7, Peer: Peer{Kind: PeerChannel, ID: tSuper, AccessHash: 32}, From: &Peer{Kind: PeerUser, ID: tMinUser}}}))
	in, err = p.InputUser(ctx, Peer{Kind: PeerUser, ID: tMinUser})
	require.NoError(t, err)
	require.Equal(t, "inputUserFromMessage", in.Name)
	_, err = p.InputUser(ctx, Peer{Kind: PeerChannel, ID: tSuper})
	require.ErrorIs(t, err, ErrUnknownPeer)
}

// TestSendRefusesAProtectedPrivateChat: a re-send of media from a private chat that restricts saving content is
// refused before anything is sent, though neither the message nor the media says so; from an open one it goes.
func TestSendRefusesAProtectedPrivateChat(t *testing.T) {
	ctx := context.Background()
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	page := messagePage(msgrDecoded(t, z("messages.messages", tl.F("messages", []*tl.Object{
		tMsg(8, z("peerUser", tl.F("user_id", tAlice)), tl.F("media", z("messageMediaPhoto", tl.F("photo", tPhoto(70))))),
	}), tl.F("chats", tChats()), tl.F("users", tUsers()))))
	src := page.Messages[0].Media
	require.False(t, src.Protected)
	require.Equal(t, PeerUser, src.Peer.Kind)
	media, err := InputMediaPhoto(src.Raw, src.Protected)
	require.NoError(t, err)

	f := newMsgrFake(t, getFullUser(t, tAlice, 12, false, true),
		getFullUser(t, tAlice, 12, false, false),
		msgrStep{method: "messages.sendMedia", reply: msgrDecoded(t, z("updateShortSentMessage", tl.F("id", 61),
			tl.F("date", 1765000061)))})
	m := NewMessenger(f, nil, nil)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	m.SetClock(func() time.Time { return now })
	_, err = m.Send(ctx, alice, Outgoing{Media: media, Source: src})
	require.ErrorIs(t, err, ErrProtectedContent)
	on, err := m.MediaProtected(ctx, src)
	require.NoError(t, err)
	require.True(t, on, "cached")

	now = now.Add(time.Minute) // the other side turned it off
	s, err := m.Send(ctx, alice, Outgoing{Media: media, Source: src})
	require.NoError(t, err)
	require.Equal(t, 61, s.ID)
}
