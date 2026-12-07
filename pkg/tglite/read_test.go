package tglite

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// msgrStep is one scripted call: the method expected, a check of the request as Telegram would decode it, and the
// answer.
type msgrStep struct {
	method string
	check  func(t *testing.T, req *tl.Object)
	reply  tl.Value
	err    error
}

// msgrFake is a scripted Invoker: every request must encode under TDLib's schema and match the next step.
type msgrFake struct {
	t     *testing.T
	mu    sync.Mutex
	steps []msgrStep
	calls []Call
}

func newMsgrFake(t *testing.T, steps ...msgrStep) *msgrFake {
	f := &msgrFake{t: t, steps: steps}
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		require.Empty(t, f.steps, "steps left over")
	})
	return f
}

func (f *msgrFake) InvokeCall(_ context.Context, call Call, method string, args ...tl.Field) (tl.Value, error) {
	s := tdlib.Schema()
	req, err := s.Request(method, args...)
	require.NoError(f.t, err, method)
	var b bin.Buffer
	require.NoError(f.t, req.Encode(&b))
	got, err := s.DecodeRequest(&b, tl.DefaultLimits)
	require.NoError(f.t, err)
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(f.t, f.steps, "unexpected call of %s", method)
	st := f.steps[0]
	f.steps = f.steps[1:]
	f.calls = append(f.calls, call)
	require.Equal(f.t, st.method, method)
	if st.check != nil {
		st.check(f.t, got)
	}
	return st.reply, st.err
}

// field is a request field, failing the test when it is absent.
func field(t *testing.T, o *tl.Object, name string) tl.Value {
	t.Helper()
	v, ok := o.Get(name)
	require.True(t, ok, "no field %s in %s", name, o.Name)
	return v
}

// expect checks request fields: Go ints compare with the decoded int32, objects by name and fields.
func expect(want map[string]tl.Value) func(t *testing.T, req *tl.Object) {
	return func(t *testing.T, req *tl.Object) {
		t.Helper()
		for name, w := range want {
			if w == nil {
				_, ok := req.Get(name)
				require.False(t, ok, "field %s must be absent", name)
				continue
			}
			got := field(t, req, name)
			switch w := w.(type) {
			case int:
				require.Equal(t, int32(w), got, name) //nolint:gosec // G115: small test constants
			case *tl.Object:
				require.Equal(t, msgrDecoded(t, zeroObject(w.Name, w.Fields...)), got, name)
			default:
				require.Equal(t, w, got, name)
			}
		}
	}
}

func inUser(id, hash int64) *tl.Object {
	return tl.Obj("inputPeerUser", tl.F("user_id", id), tl.F("access_hash", hash))
}

func inChannel(id, hash int64) *tl.Object {
	return tl.Obj("inputPeerChannel", tl.F("channel_id", id), tl.F("access_hash", hash))
}

func tDialog(peer *tl.Object, top int, set ...tl.Field) *tl.Object {
	return z("dialog", append([]tl.Field{tl.F("peer", peer), tl.F("top_message", top),
		tl.F("notify_settings", z("peerNotifySettings"))}, set...)...)
}

func dialogsSlice(t *testing.T, count int, dialogs, msgs []*tl.Object) *tl.Object {
	return msgrDecoded(t, z("messages.dialogsSlice", tl.F("count", count), tl.F("dialogs", dialogs),
		tl.F("messages", msgs), tl.F("users", tUsers()), tl.F("chats", tChats())))
}

func TestDialogsPages(t *testing.T) {
	ctx := context.Background()
	date := func(id int) int32 { return int32(1765000000 + id) } //nolint:gosec // G115: test dates
	f := newMsgrFake(t,
		msgrStep{method: "messages.getDialogs", check: expect(map[string]tl.Value{"offset_date": 0, "offset_id": 0,
			"offset_peer": tl.Obj("inputPeerEmpty"), "limit": 100, "hash": int64(0), "folder_id": nil,
			"exclude_pinned": nil}),
			reply: dialogsSlice(t, 6, []*tl.Object{
				tDialog(tPeerUser(tAlice), 50, tl.F("pinned", true), tl.F("unread_count", 2)),
				tDialog(tPeerGroup(), 40, tl.F("unread_mark", true)),
				tDialog(tPeerChannel(tChannel), 30, tl.F("read_inbox_max_id", 29)),
			}, []*tl.Object{
				tMsg(50, tPeerUser(tAlice), tl.F("message", "hi")),
				tMsg(40, tPeerGroup(), tl.F("from_id", tPeerUser(tBot))),
				tMsg(30, tPeerChannel(tChannel), tl.F("post", true)),
			})},
		msgrStep{method: "messages.getDialogs", check: expect(map[string]tl.Value{"offset_date": date(30),
			"offset_id": 30, "offset_peer": inChannel(tChannel, 31), "limit": 100}),
			reply: dialogsSlice(t, 6, []*tl.Object{
				z("dialogFolder", tl.F("folder", z("folder", tl.F("id", 1), tl.F("title", "Archive"))),
					tl.F("peer", tPeerChannel(tGone)), tl.F("top_message", 5)),
				tDialog(tPeerChannel(tChannel), 30), // the same chat again: listed once
				tDialog(tPeerChannel(tSuper), 20),
				tDialog(tPeerUser(tBot), 10),
			}, []*tl.Object{
				tMsg(30, tPeerChannel(tChannel)),
				tMsg(20, tPeerChannel(tSuper)),
				tMsg(10, tPeerUser(tBot)),
			})},
	)
	m := NewMessenger(f, nil, nil)
	list, err := m.ListDialogs(ctx, 500)
	require.NoError(t, err)
	require.False(t, list.More)
	require.Equal(t, 6, list.Count, "7 rows reached the count of 6: no third page")
	refs := make([]string, 0, len(list.Dialogs))
	for _, d := range list.Dialogs {
		refs = append(refs, d.Peer.Ref())
	}
	require.Equal(t, []string{"u1001", "g2001", "c3001", "c3002", "u1002"}, refs)
	alice := list.Dialogs[0]
	require.Equal(t, Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}, alice.Peer)
	require.True(t, alice.Pinned)
	require.Equal(t, 2, alice.UnreadCount)
	require.Equal(t, 50, alice.TopMessage)
	require.Equal(t, "hi", alice.Last.Text)
	require.True(t, list.Dialogs[1].UnreadMark)
	require.Equal(t, 29, list.Dialogs[2].ReadInboxMaxID)
	u, ok := list.Entities.User(tBot)
	require.True(t, ok)
	require.True(t, u.Bot)
	for _, c := range f.calls {
		require.Equal(t, Call{}, c, "reads are repeatable")
	}
	// The pages taught the cache.
	p, err := m.Peers().Resolve(ctx, "c3002")
	require.NoError(t, err)
	require.Equal(t, int64(32), p.AccessHash)
}

func TestDialogsStops(t *testing.T) {
	ctx := context.Background()
	page := func(count int) *tl.Object {
		return dialogsSlice(t, count, []*tl.Object{tDialog(tPeerUser(tAlice), 50), tDialog(tPeerUser(tBot), 40),
			tDialog(tPeerGroup(), 30)}, []*tl.Object{tMsg(50, tPeerUser(tAlice)), tMsg(40, tPeerUser(tBot)),
			tMsg(30, tPeerGroup())})
	}
	t.Run("max", func(t *testing.T) {
		m := NewMessenger(newMsgrFake(t, msgrStep{method: "messages.getDialogs", reply: page(900)}), nil, nil)
		list, err := m.ListDialogs(ctx, 2)
		require.NoError(t, err)
		require.True(t, list.More)
		require.Len(t, list.Dialogs, 2)
	})
	t.Run("max at the end of a page", func(t *testing.T) {
		m := NewMessenger(newMsgrFake(t, msgrStep{method: "messages.getDialogs", reply: page(900)}), nil, nil)
		list, err := m.ListDialogs(ctx, 3)
		require.NoError(t, err)
		require.True(t, list.More)
		require.Len(t, list.Dialogs, 3)
	})
	t.Run("the same page again", func(t *testing.T) {
		m := NewMessenger(newMsgrFake(t, msgrStep{method: "messages.getDialogs", reply: page(900)},
			msgrStep{method: "messages.getDialogs", reply: page(900)}), nil, nil)
		list, err := m.ListDialogs(ctx, 500)
		require.NoError(t, err)
		require.False(t, list.More)
		require.Len(t, list.Dialogs, 3)
	})
	t.Run("empty page", func(t *testing.T) {
		m := NewMessenger(newMsgrFake(t, msgrStep{method: "messages.getDialogs", reply: page(900)},
			msgrStep{method: "messages.getDialogs", reply: dialogsSlice(t, 900, nil, nil)}), nil, nil)
		list, err := m.ListDialogs(ctx, 500)
		require.NoError(t, err)
		require.Len(t, list.Dialogs, 3)
	})
	t.Run("full list", func(t *testing.T) {
		full := msgrDecoded(t, z("messages.dialogs", tl.F("dialogs", []*tl.Object{tDialog(tPeerUser(tAlice), 50)}),
			tl.F("messages", []*tl.Object{tMsg(50, tPeerUser(tAlice))}), tl.F("users", tUsers())))
		m := NewMessenger(newMsgrFake(t, msgrStep{method: "messages.getDialogs", reply: full}), nil, nil)
		list, err := m.ListDialogs(ctx, 500)
		require.NoError(t, err)
		require.Len(t, list.Dialogs, 1)
		require.Equal(t, 1, list.Count)
	})
	t.Run("not modified", func(t *testing.T) {
		m := NewMessenger(newMsgrFake(t, msgrStep{method: "messages.getDialogs",
			reply: msgrDecoded(t, z("messages.dialogsNotModified", tl.F("count", 4)))}), nil, nil)
		p, err := m.Dialogs(ctx, DialogQuery{})
		require.NoError(t, err)
		require.Equal(t, DialogPage{Count: 4}, p)
	})
	t.Run("archive", func(t *testing.T) {
		m := NewMessenger(newMsgrFake(t, msgrStep{method: "messages.getDialogs",
			check: expect(map[string]tl.Value{"folder_id": 1, "exclude_pinned": true, "limit": 20}),
			reply: dialogsSlice(t, 0, nil, nil)}), nil, nil)
		p, err := m.Dialogs(ctx, DialogQuery{Archived: true, ExcludePinned: true})
		require.NoError(t, err)
		require.Nil(t, p.Next)
	})
	t.Run("a dialog without its message keeps the last offset", func(t *testing.T) {
		pg, _ := dialogPage(dialogsSlice(t, 900, []*tl.Object{tDialog(tPeerUser(tAlice), 50),
			tDialog(tPeerUser(tBot), 40)}, []*tl.Object{tMsg(50, tPeerUser(tAlice))}), DialogCursor{})
		require.Equal(t, &DialogCursor{ID: 50, Date: 1765000050, Peer: Peer{Kind: PeerUser, ID: tBot,
			AccessHash: 13}}, pg.Next)
	})
}

func channelMessages(t *testing.T, count int, msgs ...*tl.Object) *tl.Object {
	return msgrDecoded(t, z("messages.channelMessages", tl.F("count", count), tl.F("messages", msgs),
		tl.F("users", tUsers()), tl.F("chats", tChats())))
}

func TestHistoryPages(t *testing.T) {
	ctx := context.Background()
	super := Peer{Kind: PeerChannel, ID: tSuper, AccessHash: 32}
	sup := tPeerChannel(tSuper)
	f := newMsgrFake(t,
		msgrStep{method: "messages.getHistory", check: expect(map[string]tl.Value{"peer": inChannel(tSuper, 32),
			"offset_id": 0, "limit": 3, "offset_date": 0, "add_offset": 0, "max_id": 0, "min_id": 0, "hash": int64(0)}),
			reply: channelMessages(t, 250, tMsg(30, sup), tMsg(29, sup), z("messageEmpty", tl.F("id", 28)))},
		msgrStep{method: "messages.getHistory", check: expect(map[string]tl.Value{"offset_id": 28}),
			reply: channelMessages(t, 250, tMsg(27, sup), tMsg(26, sup))},
		msgrStep{method: "messages.getHistory", check: expect(map[string]tl.Value{"offset_id": 26}),
			reply: channelMessages(t, 250)},
		msgrStep{method: "messages.getHistory", reply: channelMessages(t, 250, tMsg(27, sup), tMsg(26, sup))},
		msgrStep{method: "messages.getHistory", reply: msgrDecoded(t, z("messages.messages",
			tl.F("messages", []*tl.Object{tMsg(2, tPeerUser(tAlice)), tMsg(1, tPeerUser(tAlice))})))},
		msgrStep{method: "messages.getHistory", reply: channelMessages(t, 2, tMsg(2, sup), tMsg(1, sup))},
	)
	m := NewMessenger(f, nil, nil)
	p, err := m.History(ctx, super, HistoryQuery{Limit: 3})
	require.NoError(t, err)
	require.Len(t, p.Messages, 3)
	require.Equal(t, MessageEmpty, p.Messages[2].Kind)
	require.Equal(t, &Cursor{ID: 28}, p.Next, "an empty message still moves the offset")
	require.Equal(t, 250, p.Count)
	p, err = m.History(ctx, super, HistoryQuery{OffsetID: p.Next.ID, Limit: 3})
	require.NoError(t, err)
	require.Equal(t, &Cursor{ID: 26}, p.Next, "a short page is not the end")
	p, err = m.History(ctx, super, HistoryQuery{OffsetID: 26, Limit: 3})
	require.NoError(t, err)
	require.Nil(t, p.Next, "an empty page is")
	p, err = m.History(ctx, super, HistoryQuery{OffsetID: 26})
	require.NoError(t, err)
	require.Nil(t, p.Next, "an offset that does not move ends it")
	p, err = m.History(ctx, Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}, HistoryQuery{})
	require.NoError(t, err)
	require.Nil(t, p.Next, "messages.messages is the whole history")
	require.Equal(t, 2, p.Count)
	p, err = m.History(ctx, super, HistoryQuery{})
	require.NoError(t, err)
	require.Nil(t, p.Next, "the first page holds all the count")

	_, err = m.History(ctx, Peer{Kind: PeerUser, ID: 4242}, HistoryQuery{})
	require.ErrorIs(t, err, ErrUnknownPeer, "nothing is sent for an unknown peer")
}

func TestSearchPages(t *testing.T) {
	ctx := context.Background()
	slice := func(set ...tl.Field) *tl.Object {
		return msgrDecoded(t, z("messages.messagesSlice", append([]tl.Field{tl.F("users", tUsers()),
			tl.F("chats", tChats())}, set...)...))
	}
	f := newMsgrFake(t,
		msgrStep{method: "messages.searchGlobal", check: expect(map[string]tl.Value{"q": "cake",
			"filter": tl.Obj("inputMessagesFilterEmpty"), "offset_rate": 0, "offset_peer": tl.Obj("inputPeerEmpty"),
			"offset_id": 0, "limit": 2, "min_date": 0, "max_date": 0}),
			reply: slice(tl.F("count", 10), tl.F("next_rate", 555), tl.F("messages", []*tl.Object{
				tMsg(5, tPeerUser(tAlice)), tMsg(9, tPeerChannel(tChannel))}))},
		msgrStep{method: "messages.searchGlobal", check: expect(map[string]tl.Value{"offset_rate": 555,
			"offset_peer": inChannel(tChannel, 31), "offset_id": 9}),
			reply: slice(tl.F("count", 10), tl.F("messages", []*tl.Object{tMsg(3, tPeerGroup())}))},
		msgrStep{method: "messages.searchGlobal", check: expect(map[string]tl.Value{"offset_rate": 1765000003,
			"offset_peer": tl.Obj("inputPeerChat", tl.F("chat_id", tGroup)), "offset_id": 3}),
			reply: msgrDecoded(t, z("messages.messages"))},
		msgrStep{method: "messages.search", check: expect(map[string]tl.Value{"peer": inUser(tAlice, 12), "q": "cake",
			"filter": tl.Obj("inputMessagesFilterEmpty"), "offset_id": 0, "limit": 20, "add_offset": 0,
			"hash": int64(0)}),
			reply: slice(tl.F("count", 30), tl.F("messages", []*tl.Object{tMsg(8, tPeerUser(tAlice)),
				tMsg(4, tPeerUser(tAlice))}))},
	)
	m := NewMessenger(f, nil, nil)
	p, err := m.Search(ctx, SearchQuery{Query: "cake", Limit: 2})
	require.NoError(t, err)
	require.Equal(t, &Cursor{ID: 9, Rate: 555, Peer: Peer{Kind: PeerChannel, ID: tChannel, AccessHash: 31}}, p.Next)
	p, err = m.Search(ctx, SearchQuery{Query: "cake", Limit: 2, Offset: *p.Next})
	require.NoError(t, err)
	require.Equal(t, &Cursor{ID: 3, Rate: 1765000003, Peer: Peer{Kind: PeerChat, ID: tGroup}}, p.Next,
		"without next_rate: the message's date")
	p, err = m.Search(ctx, SearchQuery{Query: "cake", Limit: 2, Offset: *p.Next})
	require.NoError(t, err)
	require.Nil(t, p.Next)
	p, err = m.Search(ctx, SearchQuery{Query: "cake", Peer: Peer{Kind: PeerUser, ID: tAlice}})
	require.NoError(t, err)
	require.Equal(t, &Cursor{ID: 4}, p.Next)
}

func TestMessagesByID(t *testing.T) {
	ctx := context.Background()
	ids := []*tl.Object{tl.Obj("inputMessageID", tl.F("id", 5)), tl.Obj("inputMessageID", tl.F("id", 6))}
	idList := func(t *testing.T, req *tl.Object) {
		l := field(t, req, "id").([]tl.Value)
		require.Len(t, l, 2)
		for i, v := range l {
			require.Equal(t, msgrDecoded(t, ids[i]), v)
		}
	}
	f := newMsgrFake(t,
		msgrStep{method: "channels.getMessages", check: func(t *testing.T, req *tl.Object) {
			expect(map[string]tl.Value{"channel": tl.Obj("inputChannel", tl.F("channel_id", tSuper),
				tl.F("access_hash", int64(32)))})(t, req)
			idList(t, req)
		}, reply: channelMessages(t, 2, tMsg(5, tPeerChannel(tSuper)), z("messageEmpty", tl.F("id", 6)))},
		msgrStep{method: "messages.getMessages", check: idList,
			reply: msgrDecoded(t, z("messages.messages", tl.F("messages", []*tl.Object{tMsg(5, tPeerUser(tAlice))})))},
	)
	m := NewMessenger(f, nil, nil)
	p, err := m.Messages(ctx, Peer{Kind: PeerChannel, ID: tSuper, AccessHash: 32}, []int{5, 6})
	require.NoError(t, err)
	require.Len(t, p.Messages, 2)
	require.Nil(t, p.Next)
	_, err = m.Messages(ctx, Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}, []int{5, 6})
	require.NoError(t, err)
	p, err = m.Messages(ctx, Peer{Kind: PeerUser, ID: tAlice}, nil)
	require.NoError(t, err)
	require.Empty(t, p.Messages)
	_, err = m.Messages(ctx, Peer{Kind: PeerUser, ID: tAlice}, make([]int, 101))
	require.Error(t, err)
}

func TestMarkRead(t *testing.T) {
	ctx := context.Background()
	f := newMsgrFake(t,
		msgrStep{method: "channels.readHistory", check: expect(map[string]tl.Value{"max_id": 30,
			"channel": tl.Obj("inputChannel", tl.F("channel_id", tSuper), tl.F("access_hash", int64(32)))}),
			reply: true},
		msgrStep{method: "messages.readHistory", check: expect(map[string]tl.Value{"max_id": 0,
			"peer": tl.Obj("inputPeerChat", tl.F("chat_id", tGroup))}),
			reply: msgrDecoded(t, z("messages.affectedMessages", tl.F("pts", 1), tl.F("pts_count", 1)))},
		msgrStep{method: "messages.readHistory", err: tgerr.New(400, "PEER_ID_INVALID")},
	)
	m := NewMessenger(f, nil, nil)
	require.NoError(t, m.MarkRead(ctx, Peer{Kind: PeerChannel, ID: tSuper, AccessHash: 32}, 30))
	require.NoError(t, m.MarkRead(ctx, Peer{Kind: PeerChat, ID: tGroup}, 0))
	err := m.MarkRead(ctx, Peer{Kind: PeerUser, ID: 9, AccessHash: 1}, 0)
	require.ErrorIs(t, err, ErrPeerInvalid)
	require.ErrorIs(t, m.MarkRead(ctx, Peer{Kind: PeerChannel, ID: 4242}, 1), ErrUnknownPeer)
}

func TestRefusals(t *testing.T) {
	for typ, kind := range map[string]error{
		"PEER_ID_INVALID":          ErrPeerInvalid,
		"CHANNEL_PRIVATE":          ErrNoAccess,
		"MSG_ID_INVALID":           ErrMessageInvalid,
		"REPLY_MESSAGE_ID_INVALID": ErrReplyInvalid,
		"CHAT_WRITE_FORBIDDEN":     ErrWriteForbidden,
		"ALLOW_PAYMENT_REQUIRED_5": ErrWriteForbidden,
		"MESSAGE_TOO_LONG":         ErrContentRejected,
		"CHAT_FORWARDS_RESTRICTED": ErrProtectedContent,
	} {
		err := refusal(fmt.Errorf("wrapped: %w", tgerr.New(400, typ)))
		require.ErrorIs(t, err, kind, typ)
		var re *RefusedError
		require.ErrorAs(t, err, &re)
		rpc, ok := tgerr.As(err)
		require.True(t, ok)
		require.Equal(t, 400, rpc.Code)
		require.Contains(t, err.Error(), rpc.Type)
	}
	other := tgerr.New(400, "SOMETHING_NEW")
	require.Same(t, other, refusal(other))
	flood := &FloodWaitError{Err: tgerr.New(420, "FLOOD_WAIT_60")}
	require.Same(t, flood, refusal(flood))
	revoked := fmt.Errorf("%w: %w", ErrSessionRevoked, tgerr.New(401, "CHANNEL_PRIVATE"))
	require.Same(t, revoked, refusal(revoked), "the core's meanings win")
	fileRef := &FileReferenceError{Err: tgerr.New(400, "FILE_REFERENCE_EXPIRED")}
	require.Same(t, fileRef, refusal(fileRef))
	plain := errors.New("x")
	require.Same(t, plain, refusal(plain))
	require.NoError(t, refusal(nil))
}

// TestMessengerLogs runs every Messenger call, with failures, over answers full of marker texts, names, usernames,
// titles, file names and phone numbers: none reaches a log line (Debug included) or an error.
func TestMessengerLogs(t *testing.T) {
	ctx := context.Background()
	markers := []string{"MarkerText93", "MarkerFirst93", "MarkerLast93", "markeruser93", "MarkerTitle93",
		"marker93.pdf", "99966417093", "MarkerCaption93", "MarkerQuery93"}
	users := []*tl.Object{z("user", tl.F("id", tAlice), tl.F("access_hash", int64(12)), tl.F("first_name", markers[1]),
		tl.F("last_name", markers[2]), tl.F("username", markers[3]), tl.F("phone", markers[6]))}
	chats := []*tl.Object{z("channel", tl.F("id", tSuper), tl.F("access_hash", int64(32)), tl.F("title", markers[4]),
		tl.F("photo", z("chatPhotoEmpty")), tl.F("megagroup", true))}
	msgs := []*tl.Object{
		tMsg(10, tPeerUser(tAlice), tl.F("message", markers[0])),
		tMsg(11, tPeerChannel(tSuper), tl.F("from_id", tPeerUser(tAlice)), tl.F("message", markers[7]),
			tl.F("media", z("messageMediaDocument", tl.F("document", tDoc(1, attrs(z("documentAttributeFilename",
				tl.F("file_name", markers[5])))))))),
		tMsg(12, tPeerChannel(tSuper), tl.F("media", z("messageMediaContact", tl.F("first_name", markers[1]),
			tl.F("phone_number", markers[6])))),
	}
	answer := func(name string, set ...tl.Field) *tl.Object {
		return msgrDecoded(t, z(name, append([]tl.Field{tl.F("users", users), tl.F("chats", chats)}, set...)...))
	}
	f := newMsgrFake(t,
		msgrStep{method: "messages.getDialogs", reply: answer("messages.dialogsSlice", tl.F("count", 2),
			tl.F("dialogs", []*tl.Object{tDialog(tPeerUser(tAlice), 10), tDialog(tPeerChannel(tSuper), 12)}),
			tl.F("messages", msgs))},
		msgrStep{method: "messages.getHistory", reply: answer("messages.channelMessages", tl.F("count", 9),
			tl.F("messages", msgs[1:]))},
		msgrStep{method: "messages.searchGlobal", reply: answer("messages.messagesSlice", tl.F("count", 9),
			tl.F("messages", msgs))},
		msgrStep{method: "channels.getMessages", reply: answer("messages.channelMessages", tl.F("messages", msgs[1:]))},
		msgrStep{method: "messages.sendMessage", reply: answer("updates", tl.F("date", 1),
			tl.F("updates", []*tl.Object{z("updateNewMessage", tl.F("message", msgs[0]), tl.F("pts", 1),
				tl.F("pts_count", 1))}))},
		msgrStep{method: "messages.sendMessage", err: tgerr.New(400, "RANDOM_ID_DUPLICATE")},
		msgrStep{method: "messages.sendMessage", err: tgerr.New(400, "MESSAGE_TOO_LONG")},
		msgrStep{method: "messages.search", err: tgerr.New(400, "CHANNEL_PRIVATE")},
		msgrStep{method: "channels.readHistory", err: tgerr.New(400, "SOMETHING_NEW")},
	)
	log, logs := observed(zapcore.DebugLevel)
	m := NewMessenger(f, NewPeers(failingPeerStore{err: errors.New("store down")}), log)
	super := Peer{Kind: PeerChannel, ID: tSuper, AccessHash: 32}
	alice := Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	var errs []error
	keep := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	_, err := m.ListDialogs(ctx, 10)
	keep(err)
	_, err = m.History(ctx, super, HistoryQuery{})
	keep(err)
	_, err = m.Search(ctx, SearchQuery{Query: markers[8]})
	keep(err)
	_, err = m.Messages(ctx, super, []int{11, 12})
	keep(err)
	for range 3 {
		_, err = m.Send(ctx, alice, Outgoing{Text: markers[0], RandomID: 3})
		keep(err)
	}
	_, err = m.Search(ctx, SearchQuery{Query: markers[8], Peer: super})
	keep(err)
	keep(m.MarkRead(ctx, super, 12))
	_, err = m.Send(ctx, alice, Outgoing{Text: markers[7], Media: tl.Obj("inputMediaDocument",
		tl.F("id", tl.Obj("inputDocument", tl.F("id", int64(1)), tl.F("access_hash", int64(2)),
			tl.F("file_reference", []byte{3}))))})
	keep(err)
	_, err = m.Peers().Resolve(ctx, "u77")
	keep(err)
	require.Len(t, errs, 5)
	require.NotEmpty(t, logs.All())

	var all []string
	for _, e := range logs.All() {
		all = append(all, e.Message, fmt.Sprint(e.ContextMap()))
	}
	for _, err := range errs {
		all = append(all, err.Error(), fmt.Sprintf("%+v", err))
	}
	for _, s := range all {
		for _, mk := range markers {
			require.NotContains(t, s, mk)
		}
	}
}

// TestMessengerOverClient: the Client is an Invoker; outside Run its calls end with ErrNotRunning.
func TestMessengerOverClient(t *testing.T) {
	c, err := New(Config{AppID: 1, AppHash: "0123456789abcdef0123456789abcdef", Store: &MemoryStore{}})
	require.NoError(t, err)
	m := c.Messenger(nil)
	_, err = m.History(context.Background(), Peer{Kind: PeerChat, ID: tGroup}, HistoryQuery{})
	require.ErrorIs(t, err, ErrNotRunning)
}

func TestMessengerSmallParts(t *testing.T) {
	require.Equal(t, 20, pageLimit(0))
	require.Equal(t, 100, pageLimit(500))
	require.Equal(t, 7, pageLimit(7))
	require.Equal(t, "tglite: unknown peer u5", (&UnknownPeerError{Ref: "u5"}).Error())
	_, ok := Entities{}.ChatOf(Peer{Kind: PeerUser, ID: 1})
	require.False(t, ok)
	require.Equal(t, &Poll{}, pollOf(nil))

	// A decoded input (vectors as []tl.Value) is checked the same way.
	paid := msgrDecoded(t, z("inputMediaPaidMedia", tl.F("stars_amount", int64(1)), tl.F("extended_media",
		[]*tl.Object{z("inputMediaDocument", tl.F("id", z("inputDocument", tl.F("id", int64(4)),
			tl.F("access_hash", int64(5)), tl.F("file_reference", []byte{6}))))})))
	require.ErrorIs(t, checkResend(paid, nil), ErrResendSource)
	require.NoError(t, checkResend(paid, &Media{Raw: z("document", tl.F("id", int64(4)))}))

	// A list that never ends stops after a bounded number of pages.
	steps := make([]msgrStep, 0, 11)
	for i := range 11 {
		steps = append(steps, msgrStep{method: "messages.getDialogs", reply: dialogsSlice(t, 100000,
			[]*tl.Object{tDialog(tPeerUser(int64(5000+i)), 100-i)}, []*tl.Object{tMsg(100-i, tPeerUser(int64(5000+i)))})})
	}
	m := NewMessenger(newMsgrFake(t, steps...), nil, nil)
	list, err := m.ListDialogs(context.Background(), 100)
	require.NoError(t, err)
	require.True(t, list.More)
	require.Len(t, list.Dialogs, 11)
	list, err = m.ListDialogs(context.Background(), 0)
	require.NoError(t, err)
	require.Empty(t, list.Dialogs)
}
