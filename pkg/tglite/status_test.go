package tglite

import (
	"context"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
)

// TestPeerDialog reads one dialog's read marks (messages.getPeerDialogs); a chat the answer lacks is ErrPeerInvalid.
func TestPeerDialog(t *testing.T) {
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	answer := func(peer *tl.Object) *tl.Object {
		return msgrDecoded(t, z("messages.peerDialogs", tl.F("dialogs", []*tl.Object{tDialog(peer, 9,
			tl.F("read_outbox_max_id", 7), tl.F("read_inbox_max_id", 9))}), tl.F("messages", []*tl.Object{}),
			tl.F("chats", tChats()), tl.F("users", tUsers()), tl.F("state", z("updates.state"))))
	}
	m := NewMessenger(newMsgrFake(t,
		msgrStep{method: "messages.getPeerDialogs", check: expect(map[string]tl.Value{"peers": []tl.Value{
			norm(t, tl.Obj("inputDialogPeer", tl.F("peer", inUser(tAlice, 12))))}}), reply: answer(tPeerUser(tAlice))},
		msgrStep{method: "messages.getPeerDialogs", reply: answer(tPeerUser(tBot))},
	), nil, nil)
	d, err := m.PeerDialog(context.Background(), alice)
	require.NoError(t, err)
	require.Equal(t, 7, d.ReadOutboxMaxID)
	_, err = m.PeerDialog(context.Background(), alice)
	require.ErrorIs(t, err, ErrPeerInvalid)
}

// TestReadReceipts: the read time of a private chat's message and who of a group read one, with their names; the
// refusals have names.
func TestReadReceipts(t *testing.T) {
	ctx := context.Background()
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	group := Peer{Kind: PeerChat, ID: tGroup}
	m := NewMessenger(newMsgrFake(t,
		msgrStep{method: "messages.getOutboxReadDate", check: expect(map[string]tl.Value{"msg_id": 5}),
			reply: msgrDecoded(t, z("outboxReadDate", tl.F("date", 1765000100)))},
		msgrStep{method: "messages.getOutboxReadDate", err: tgerr.New(403, "USER_PRIVACY_RESTRICTED")},
		msgrStep{method: "messages.getOutboxReadDate", err: tgerr.New(400, "MESSAGE_NOT_READ_YET")},
		msgrStep{method: "messages.getOutboxReadDate", err: tgerr.New(400, "MESSAGE_TOO_OLD")},
		msgrStep{method: "messages.getMessageReadParticipants", reply: []tl.Value{
			z("readParticipantDate", tl.F("user_id", tAlice), tl.F("date", 1765000200)),
			z("readParticipantDate", tl.F("user_id", int64(4444)), tl.F("date", 1765000300)),
		}},
		msgrStep{method: "users.getUsers", check: expect(map[string]tl.Value{"id": []tl.Value{
			norm(t, tl.Obj("inputUser", tl.F("user_id", tAlice), tl.F("access_hash", int64(12))))}}),
			reply: []tl.Value{tUsers()[1]}},
		msgrStep{method: "messages.getMessageReadParticipants", err: tgerr.New(400, "CHAT_TOO_BIG")},
	), nil, nil)
	users := make([]tl.Value, 0, len(tUsers()))
	for _, u := range tUsers() {
		users = append(users, msgrDecoded(t, u))
	}
	require.NoError(t, m.peers.Learn(ctx, entitiesOf(users, nil), nil))
	at, err := m.OutboxReadDate(ctx, alice, 5)
	require.NoError(t, err)
	require.Equal(t, time.Unix(1765000100, 0).UTC(), at)
	for _, want := range []error{ErrReadDateHidden, ErrNotReadYet, ErrReadTooOld} {
		_, err = m.OutboxReadDate(ctx, alice, 5)
		require.ErrorIs(t, err, want)
	}
	readers, ent, err := m.ReadParticipants(ctx, group, 6)
	require.NoError(t, err)
	require.Len(t, readers, 2)
	require.Equal(t, Peer{Kind: PeerUser, ID: tAlice}, readers[0].User)
	u, ok := ent.User(tAlice)
	require.True(t, ok)
	require.Equal(t, "Alice", u.FirstName)
	_, ok = ent.User(4444)
	require.False(t, ok, "a user the person's peers do not know has no name")
	_, _, err = m.ReadParticipants(ctx, group, 6)
	require.ErrorIs(t, err, ErrChatTooBig)
}

// TestReact: messages.sendReaction with one reactionEmoji, or none to take it away; the refusals have names.
func TestReact(t *testing.T) {
	ctx := context.Background()
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	m := NewMessenger(newMsgrFake(t,
		msgrStep{method: "messages.sendReaction", check: expect(map[string]tl.Value{"msg_id": 5,
			"reaction": []tl.Value{norm(t, tl.Obj("reactionEmoji", tl.F("emoticon", "👍")))}, "big": nil}),
			reply: msgrDecoded(t, z("updatesTooLong"))},
		msgrStep{method: "messages.sendReaction", check: expect(map[string]tl.Value{"reaction": []tl.Value{}}),
			reply: msgrDecoded(t, z("updatesTooLong"))},
		msgrStep{method: "messages.sendReaction", err: tgerr.New(400, "REACTION_INVALID")},
		msgrStep{method: "messages.sendReaction", err: tgerr.New(400, "REACTIONS_TOO_MANY")},
		msgrStep{method: "messages.sendReaction", err: tgerr.New(400, "MESSAGE_NOT_MODIFIED")},
	), nil, nil)
	require.NoError(t, m.React(ctx, alice, 5, "👍"))
	require.NoError(t, m.React(ctx, alice, 5, ""))
	for _, want := range []error{ErrReactionInvalid, ErrReactionsTooMany, ErrNotModified} {
		require.ErrorIs(t, m.React(ctx, alice, 5, "🤡"), want)
	}
	require.ErrorIs(t, m.React(ctx, alice, 0, "👍"), ErrMessageInvalid)
}

// TestReactionsOf maps a message's reactions: emoji, custom and paid ones, counts, and the person's own.
func TestReactionsOf(t *testing.T) {
	o := msgrDecoded(t, tMsg(5, tPeerUser(tAlice), tl.F("reactions", z("messageReactions", tl.F("results",
		[]*tl.Object{
			z("reactionCount", tl.F("reaction", z("reactionEmoji", tl.F("emoticon", "👍"))), tl.F("count", 3),
				tl.F("chosen_order", 1)),
			z("reactionCount", tl.F("reaction", z("reactionCustomEmoji", tl.F("document_id", int64(7)))),
				tl.F("count", 1)),
			z("reactionCount", tl.F("reaction", z("reactionPaid")), tl.F("count", 2)),
		})))))
	require.Equal(t, []Reaction{{Emoji: "👍", Kind: "emoji", Count: 3, Mine: true}, {Kind: "custom", Count: 1},
		{Kind: "paid", Count: 2}}, messageOf(o, Entities{}).Reactions)
	require.Nil(t, messageOf(msgrDecoded(t, tMsg(6, tPeerUser(tAlice))), Entities{}).Reactions)
}

// norm is o as a request carries it after encoding and decoding, for a vector's element in expect.
func norm(t *testing.T, o *tl.Object) tl.Value {
	return msgrDecoded(t, zeroObject(o.Name, o.Fields...))
}
