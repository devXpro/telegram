package tglite

import (
	"context"
	"testing"

	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
)

// TestDelete: messages.deleteMessages with revoke for everyone; channels.deleteMessages in a supergroup, which
// refuses "only for me" before any request; the refusal has a name.
func TestDelete(t *testing.T) {
	ctx := context.Background()
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	super := Peer{Kind: PeerChannel, ID: tSuper, AccessHash: 32}
	affected := msgrDecoded(t, z("messages.affectedMessages", tl.F("pts", 1), tl.F("pts_count", 1)))
	m := NewMessenger(newMsgrFake(t,
		msgrStep{method: "messages.deleteMessages", check: expect(map[string]tl.Value{"revoke": true,
			"id": []tl.Value{int32(5)}}), reply: affected},
		msgrStep{method: "messages.deleteMessages", check: expect(map[string]tl.Value{"revoke": nil}), reply: affected},
		msgrStep{method: "channels.deleteMessages", check: expect(map[string]tl.Value{"id": []tl.Value{int32(7)}}),
			reply: affected},
		msgrStep{method: "messages.deleteMessages", err: tgerr.New(403, "MESSAGE_DELETE_FORBIDDEN")},
	), nil, nil)
	require.NoError(t, m.Delete(ctx, alice, []int{5}, true))
	require.NoError(t, m.Delete(ctx, alice, []int{5}, false))
	require.ErrorIs(t, m.Delete(ctx, super, []int{7}, false), ErrOnlyForEveryone)
	require.NoError(t, m.Delete(ctx, super, []int{7}, true))
	require.ErrorIs(t, m.Delete(ctx, alice, []int{5}, true), ErrDeleteForbidden)
}

// TestForward: messages.forwardMessages with the ids, one random id each, drop_author and top_msg_id when asked; a
// repeat that finds them delivered is no error; protected content has a name.
func TestForward(t *testing.T) {
	ctx := context.Background()
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	super := Peer{Kind: PeerChannel, ID: tSuper, AccessHash: 32}
	m := NewMessenger(newMsgrFake(t,
		msgrStep{method: "messages.forwardMessages", check: expect(map[string]tl.Value{"from_peer": inUser(tAlice, 12),
			"to_peer": inChannel(tSuper, 32), "id": []tl.Value{int32(3), int32(4)},
			"random_id": []tl.Value{int64(11), int64(12)}, "drop_author": true, "top_msg_id": 9}),
			reply: msgrDecoded(t, z("updatesTooLong"))},
		msgrStep{method: "messages.forwardMessages", check: expect(map[string]tl.Value{"drop_author": nil,
			"top_msg_id": nil}), err: tgerr.New(400, "RANDOM_ID_DUPLICATE")},
		msgrStep{method: "messages.forwardMessages", err: tgerr.New(400, "CHAT_FORWARDS_RESTRICTED")},
	), nil, nil)
	rids, err := m.Forward(ctx, Forwarding{From: alice, To: super, IDs: []int{3, 4}, RandomIDs: []int64{11, 12},
		DropAuthor: true, Topic: 9})
	require.NoError(t, err)
	require.Equal(t, []int64{11, 12}, rids)
	rids, err = m.Forward(ctx, Forwarding{From: alice, To: super, IDs: []int{3}})
	require.NoError(t, err)
	require.Len(t, rids, 1)
	require.NotZero(t, rids[0], "made when none are given")
	_, err = m.Forward(ctx, Forwarding{From: alice, To: super, IDs: []int{3}})
	require.ErrorIs(t, err, ErrProtectedContent)
	_, err = m.Forward(ctx, Forwarding{From: alice, To: super})
	require.ErrorIs(t, err, ErrMessageInvalid)
}

// TestPin: messages.updatePinnedMessage with silent and unpin as asked; a pin without the right has a name.
func TestPin(t *testing.T) {
	ctx := context.Background()
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	m := NewMessenger(newMsgrFake(t,
		msgrStep{method: "messages.updatePinnedMessage", check: expect(map[string]tl.Value{"id": 5, "silent": true,
			"unpin": nil}), reply: msgrDecoded(t, z("updatesTooLong"))},
		msgrStep{method: "messages.updatePinnedMessage", check: expect(map[string]tl.Value{"silent": nil,
			"unpin": true}), reply: msgrDecoded(t, z("updatesTooLong"))},
		msgrStep{method: "messages.updatePinnedMessage", err: tgerr.New(400, "CHAT_ADMIN_REQUIRED")},
	), nil, nil)
	require.NoError(t, m.Pin(ctx, alice, 5, false, true))
	require.NoError(t, m.Pin(ctx, alice, 5, true, false))
	require.ErrorIs(t, m.Pin(ctx, alice, 5, false, true), ErrWriteForbidden)
}

// TestTopics maps messages.forumTopics; a group without topics has a name.
func TestTopics(t *testing.T) {
	super := Peer{Kind: PeerChannel, ID: tSuper, AccessHash: 32}
	m := NewMessenger(newMsgrFake(t,
		msgrStep{method: "messages.getForumTopics", check: expect(map[string]tl.Value{"peer": inChannel(tSuper, 32),
			"limit": 100}), reply: msgrDecoded(t, z("messages.forumTopics", tl.F("topics", []*tl.Object{
			z("forumTopic", tl.F("id", 9), tl.F("title", "Zoo"), tl.F("closed", true), tl.F("unread_count", 2),
				tl.F("peer", tPeerChannel(tSuper)), tl.F("from_id", tPeerUser(tAlice)),
				tl.F("notify_settings", z("peerNotifySettings"))),
			z("forumTopicDeleted", tl.F("id", 10)),
		}), tl.F("messages", []*tl.Object{}), tl.F("chats", tChats()), tl.F("users", tUsers())))},
		msgrStep{method: "messages.getForumTopics", err: tgerr.New(400, "CHANNEL_FORUM_MISSING")},
	), nil, nil)
	topics, err := m.Topics(context.Background(), super, 100)
	require.NoError(t, err)
	require.Len(t, topics, 1)
	require.Equal(t, 9, topics[0].ID)
	require.Equal(t, "Zoo", topics[0].Title)
	require.True(t, topics[0].Closed)
	require.Equal(t, 2, topics[0].Unread)
	_, err = m.Topics(context.Background(), super, 100)
	require.ErrorIs(t, err, ErrNotForum)
}

// TestSendIntoTopic: a message into a topic answers the topic; a reply inside it carries top_msg_id.
func TestSendIntoTopic(t *testing.T) {
	super := Peer{Kind: PeerChannel, ID: tSuper, AccessHash: 32}
	m := NewMessenger(newMsgrFake(t,
		msgrStep{method: "messages.sendMessage", check: expect(map[string]tl.Value{
			"reply_to": tl.Obj("inputReplyToMessage", tl.F("reply_to_msg_id", 9))}),
			reply: msgrDecoded(t, z("updatesTooLong"))},
		msgrStep{method: "messages.sendMessage", check: expect(map[string]tl.Value{
			"reply_to": tl.Obj("inputReplyToMessage", tl.F("reply_to_msg_id", 12), tl.F("top_msg_id", 9))}),
			reply: msgrDecoded(t, z("updatesTooLong"))},
	), nil, nil)
	_, err := m.Send(context.Background(), super, Outgoing{Text: "hi", Topic: 9})
	require.NoError(t, err)
	_, err = m.Send(context.Background(), super, Outgoing{Text: "hi", Topic: 9, ReplyTo: 12})
	require.NoError(t, err)
}

// TestTopicID reads a message's topic from its reply header.
func TestTopicID(t *testing.T) {
	for _, c := range []struct {
		reply *ReplyTo
		want  int
	}{
		{nil, 0},
		{&ReplyTo{MsgID: 5}, 0},
		{&ReplyTo{MsgID: 9, ForumTopic: true}, 9},
		{&ReplyTo{MsgID: 12, TopID: 9, ForumTopic: true}, 9},
	} {
		require.Equal(t, c.want, Message{ReplyTo: c.reply}.TopicID())
	}
}
