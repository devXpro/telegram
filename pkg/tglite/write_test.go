package tglite

import (
	"context"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
)

func TestSendText(t *testing.T) {
	ctx := context.Background()
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	f := newMsgrFake(t,
		msgrStep{method: "messages.sendMessage", check: expect(map[string]tl.Value{"peer": inUser(tAlice, 12),
			"message": "Dinner at seven", "random_id": int64(777), "no_webpage": true,
			"reply_to": tl.Obj("inputReplyToMessage", tl.F("reply_to_msg_id", 41))}),
			reply: msgrDecoded(t, z("updateShortSentMessage", tl.F("out", true), tl.F("id", 42),
				tl.F("date", 1765000042), tl.F("pts", 1), tl.F("pts_count", 1)))},
		msgrStep{method: "messages.sendMessage", check: func(t *testing.T, req *tl.Object) {
			expect(map[string]tl.Value{"no_webpage": nil, "reply_to": nil})(t, req)
			rid, _ := req.Long("random_id")
			require.NotZero(t, rid, "a random id is made when none is given")
		}, reply: msgrDecoded(t, z("updatesTooLong"))},
	)
	m := NewMessenger(f, nil, nil)
	s, err := m.Send(ctx, alice, Outgoing{Text: "Dinner at seven", ReplyTo: 41, NoPreview: true, RandomID: 777})
	require.NoError(t, err)
	require.Equal(t, Sent{ID: 42, Date: time.Unix(1765000042, 0).UTC(), RandomID: 777}, s)
	s, err = m.Send(ctx, alice, Outgoing{Text: "again"})
	require.NoError(t, err)
	require.Zero(t, s.ID, "updatesTooLong does not say")
	require.NotZero(t, s.RandomID)
	for _, c := range f.calls {
		require.Equal(t, Call{}, c, "repeatable: the random id makes a repeat safe")
	}
	_, err = m.Send(ctx, alice, Outgoing{})
	require.ErrorIs(t, err, ErrEmptyMessage)
	_, err = m.Send(ctx, Peer{Kind: PeerUser, ID: 4242}, Outgoing{Text: "x"})
	require.ErrorIs(t, err, ErrUnknownPeer)
}

// TestSentShapes reads the sent id and date from every Updates shape a send can answer with.
func TestSentShapes(t *testing.T) {
	const rid = int64(777)
	newMsg := func(kind string, id int, out bool) *tl.Object {
		return z(kind, tl.F("message", tMsg(id, tPeerChannel(tSuper), tl.F("out", out))), tl.F("pts", 1),
			tl.F("pts_count", 1))
	}
	msgID := func(id int, r int64) *tl.Object { return z("updateMessageID", tl.F("id", id), tl.F("random_id", r)) }
	updates := func(name string, ups ...*tl.Object) *tl.Object {
		return msgrDecoded(t, z(name, tl.F("updates", ups), tl.F("date", 1765009999), tl.F("users", tUsers()),
			tl.F("chats", tChats())))
	}
	for _, c := range []struct {
		name     string
		answer   *tl.Object
		id, date int
	}{
		{"short sent", msgrDecoded(t, z("updateShortSentMessage", tl.F("id", 42), tl.F("date", 1765000042))),
			42, 1765000042},
		{"short message", msgrDecoded(t, z("updateShortMessage", tl.F("out", true), tl.F("id", 43),
			tl.F("user_id", tAlice), tl.F("message", "x"), tl.F("date", 1765000043))), 43, 1765000043},
		{"short chat message", msgrDecoded(t, z("updateShortChatMessage", tl.F("out", true), tl.F("id", 44),
			tl.F("from_id", tSelf), tl.F("chat_id", tGroup), tl.F("message", "x"), tl.F("date", 1765000044))),
			44, 1765000044},
		{"updates: id and channel message", updates("updates", msgID(45, rid), newMsg("updateNewChannelMessage", 45,
			true)), 45, 1765000045},
		{"updates: another send's id is not ours", updates("updates", msgID(46, rid+1), msgID(47, rid),
			newMsg("updateNewMessage", 46, true), newMsg("updateNewMessage", 47, true)), 47, 1765000047},
		{"updates: id without the message", updates("updates", msgID(48, rid)), 48, 1765009999},
		{"updates combined", updates("updatesCombined", msgID(49, rid), newMsg("updateNewMessage", 49, true)),
			49, 1765000049},
		{"updates: no id, one outgoing message", updates("updates", newMsg("updateNewMessage", 50, false),
			newMsg("updateNewMessage", 51, true)), 51, 1765000051},
		{"updates: no id, two outgoing messages", updates("updates", newMsg("updateNewMessage", 52, true),
			newMsg("updateNewMessage", 53, true)), 0, 0},
		{"update short", msgrDecoded(t, z("updateShort", tl.F("update", msgID(54, rid)), tl.F("date", 1765000054))),
			54, 1765000054},
		{"too long", msgrDecoded(t, z("updatesTooLong")), 0, 0},
	} {
		id, date := sentOf(c.answer, rid)
		require.Equal(t, c.id, id, c.name)
		require.Equal(t, c.date, date, c.name)
	}
	id, date := sentOf(nil, rid)
	require.Zero(t, id+date)
	id, date = sentOf(true, rid)
	require.Zero(t, id+date)
}

func TestSendDuplicate(t *testing.T) {
	m := NewMessenger(newMsgrFake(t,
		msgrStep{method: "messages.sendMessage", err: tgerr.New(500, "RANDOM_ID_DUPLICATE")},
		msgrStep{method: "messages.sendMessage", err: tgerr.New(403, "CHAT_WRITE_FORBIDDEN")},
	), nil, nil)
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	s, err := m.Send(context.Background(), alice, Outgoing{Text: "x", RandomID: 9})
	require.NoError(t, err)
	require.Equal(t, Sent{RandomID: 9, AlreadySent: true}, s)
	_, err = m.Send(context.Background(), alice, Outgoing{Text: "x", RandomID: 9})
	require.ErrorIs(t, err, ErrWriteForbidden)
}

func TestSendMedia(t *testing.T) {
	ctx := context.Background()
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	page := messagePage(channelMessages(t, 2,
		tMsg(6, tPeerChannel(tChannel), tl.F("media", z("messageMediaPhoto", tl.F("photo", tPhoto(70))))),
		tMsg(5, tPeerChannel(tProtected), tl.F("media", z("messageMediaDocument", tl.F("document", tDoc(71))))),
	))
	open, closed := page.Messages[0].Media, page.Messages[1].Media
	require.False(t, open.Protected)
	require.True(t, closed.Protected)
	inputPhoto := func(id int64) *tl.Object {
		return tl.Obj("inputMediaPhoto", tl.F("id", tl.Obj("inputPhoto", tl.F("id", id), tl.F("access_hash", id*10),
			tl.F("file_reference", []byte{9}))))
	}
	inputDoc := tl.Obj("inputMediaDocument", tl.F("id", tl.Obj("inputDocument", tl.F("id", int64(71)),
		tl.F("access_hash", int64(710)), tl.F("file_reference", []byte{1, 2, 3}))))
	url := tl.Obj("inputMediaPhotoExternal", tl.F("url", "https://example.com/p.jpg"))

	f := newMsgrFake(t,
		msgrStep{method: "messages.sendMedia", check: expect(map[string]tl.Value{"peer": inUser(tAlice, 12),
			"message": "look", "random_id": int64(5), "media": inputPhoto(70), "no_webpage": nil}),
			reply: msgrDecoded(t, z("updates", tl.F("updates", []*tl.Object{z("updateMessageID", tl.F("id", 60),
				tl.F("random_id", int64(5)))}), tl.F("date", 1765000060)))},
		msgrStep{method: "messages.sendMedia", check: expect(map[string]tl.Value{"media": url, "message": ""}),
			reply: msgrDecoded(t, z("updateShortSentMessage", tl.F("id", 61), tl.F("date", 1765000061)))},
	)
	m := NewMessenger(f, nil, nil)
	s, err := m.Send(ctx, alice, Outgoing{Text: "look", RandomID: 5, NoPreview: true, Media: inputPhoto(70),
		Source: open})
	require.NoError(t, err)
	require.Equal(t, 60, s.ID)
	s, err = m.Send(ctx, alice, Outgoing{Media: url})
	require.NoError(t, err, "a URL needs no source")
	require.Equal(t, 61, s.ID)

	// Refused before anything reaches Telegram.
	for name, c := range map[string]struct {
		out  Outgoing
		want error
	}{
		"protected document":     {Outgoing{Media: inputDoc, Source: closed}, ErrProtectedContent},
		"no source":              {Outgoing{Media: inputPhoto(70)}, ErrResendSource},
		"source without a file":  {Outgoing{Media: inputPhoto(70), Source: &Media{Kind: MediaPhoto}}, ErrResendSource},
		"another file":           {Outgoing{Media: inputPhoto(99), Source: open}, ErrResendSource},
		"a harmless source lent": {Outgoing{Media: inputDoc, Source: open}, ErrResendSource},
		"nested in paid media": {Outgoing{Media: tl.Obj("inputMediaPaidMedia", tl.F("stars_amount", int64(1)),
			tl.F("extended_media", []*tl.Object{inputDoc})), Source: closed}, ErrProtectedContent},
	} {
		_, err := m.Send(ctx, alice, c.out)
		require.ErrorIs(t, err, c.want, name)
	}
}

// TestEdit: messages.editMessage carries the peer, the id and the new plain text, no_webpage and invert_media only
// when asked; Telegram's refusals of an edit have names.
func TestEdit(t *testing.T) {
	ctx := context.Background()
	bob := Peer{Kind: PeerUser, ID: 2002, AccessHash: 34}
	f := newMsgrFake(t,
		msgrStep{method: "messages.editMessage", check: expect(map[string]tl.Value{"peer": inUser(2002, 34),
			"id": 41, "message": "See you at 7", "no_webpage": true, "invert_media": nil, "entities": nil}),
			reply: msgrDecoded(t, z("updatesTooLong"))},
		msgrStep{method: "messages.editMessage", check: expect(map[string]tl.Value{"no_webpage": nil,
			"invert_media": true, "message": ""}), reply: msgrDecoded(t, z("updatesTooLong"))},
		msgrStep{method: "messages.editMessage", err: tgerr.New(400, "MESSAGE_EDIT_TIME_EXPIRED")},
		msgrStep{method: "messages.editMessage", err: tgerr.New(403, "MESSAGE_AUTHOR_REQUIRED")},
		msgrStep{method: "messages.editMessage", err: tgerr.New(400, "MESSAGE_NOT_MODIFIED")},
		msgrStep{method: "messages.editMessage", err: tgerr.New(400, "MESSAGE_ID_INVALID")},
	)
	m := NewMessenger(f, nil, nil)
	require.NoError(t, m.Edit(ctx, bob, 41, Edit{Text: "See you at 7", NoPreview: true}))
	require.NoError(t, m.Edit(ctx, bob, 42, Edit{InvertMedia: true}))
	for _, want := range []error{ErrEditExpired, ErrNotAuthor, ErrNotModified, ErrMessageInvalid} {
		require.ErrorIs(t, m.Edit(ctx, bob, 43, Edit{Text: "x"}), want)
	}
	require.ErrorIs(t, m.Edit(ctx, bob, 0, Edit{Text: "x"}), ErrMessageInvalid, "no request without an id")
	require.ErrorIs(t, m.Edit(ctx, Peer{Kind: PeerUser, ID: 4242}, 1, Edit{Text: "x"}), ErrUnknownPeer)
}
