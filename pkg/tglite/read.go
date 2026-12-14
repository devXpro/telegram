package tglite

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tl"
)

// Invoker calls Telegram's API: *Client, or a scripted fake in tests.
type Invoker interface {
	InvokeCall(ctx context.Context, call Call, method string, args ...tl.Field) (tl.Value, error)
}

// Messenger reads a person's chats and messages and sends messages, over an Invoker and the person's Peers. Every
// answer's users and chats go to Peers. Safe for concurrent use.
//
// Errors are the Invoker's (ErrSessionRevoked, *FloodWaitError, ErrUnavailable… pass through as they are) plus the
// refusals this layer names: *RefusedError (errors.Is with ErrPeerInvalid, ErrNoAccess, ErrMessageInvalid,
// ErrReplyInvalid, ErrWriteForbidden, ErrContentRejected, ErrProtectedContent, ErrEditExpired, ErrNotAuthor,
// ErrNotModified, ErrReadDateHidden, ErrNotReadYet, ErrReadTooOld, ErrChatTooBig, ErrReactionInvalid,
// ErrReactionsTooMany, ErrDeleteForbidden, ErrNotForum, ErrTopicClosed), *UnknownPeerError, and Send's and
// Delete's own.
// Other Telegram refusals stay *tgerr.Error. No error carries a text, a name or a phone number.
type Messenger struct {
	inv   Invoker
	peers *Peers
	log   *zap.Logger
	now   func() time.Time

	protMu sync.Mutex
	prot   map[Peer]protection // ChatProtected's cache
}

// NewMessenger returns a Messenger; a nil peers keeps them in memory only, a nil log logs nothing.
func NewMessenger(inv Invoker, peers *Peers, log *zap.Logger) *Messenger {
	if peers == nil {
		peers = NewPeers(nil)
	}
	if log == nil {
		log = zap.NewNop()
	}
	return &Messenger{inv: inv, peers: peers, log: log, now: time.Now}
}

// SetClock makes the Messenger tell time by now (ChatProtected's cache) rather than by time.Now. Call it before the
// Messenger is used.
func (m *Messenger) SetClock(now func() time.Time) { m.now = now }

// Messenger returns a Messenger over c with the person's peers.
func (c *Client) Messenger(peers *Peers) *Messenger { return NewMessenger(c, peers, c.log) }

// Peers is the Messenger's peer cache.
func (m *Messenger) Peers() *Peers { return m.peers }

// Refusals of Telegram that the module tells the person about, matched with errors.Is on a *RefusedError.
var (
	// ErrPeerInvalid: Telegram does not know the chat or user (PEER_ID_INVALID and its kin).
	ErrPeerInvalid = errors.New("tglite: Telegram does not know this chat")
	// ErrNoAccess: the chat is private to the person now: left, removed, banned (CHANNEL_PRIVATE).
	ErrNoAccess = errors.New("tglite: no access to this chat")
	// ErrMessageInvalid: no such message (MSG_ID_INVALID).
	ErrMessageInvalid = errors.New("tglite: no such message")
	// ErrReplyInvalid: the message replied to does not exist.
	ErrReplyInvalid = errors.New("tglite: the message replied to does not exist")
	// ErrWriteForbidden: the person may not send this here (CHAT_WRITE_FORBIDDEN, a ban, a block, a restriction).
	ErrWriteForbidden = errors.New("tglite: sending to this chat is not allowed")
	// ErrContentRejected: Telegram refused the text or the media (too long, empty, a bad file or URL).
	ErrContentRejected = errors.New("tglite: Telegram refused the content")
	// ErrProtectedContent: the content is protected (noforwards); also Send's own refusal to re-send it.
	ErrProtectedContent = errors.New("tglite: the content is protected from saving and forwarding")
	// ErrEditExpired: the time Telegram allows for editing this message is over (MESSAGE_EDIT_TIME_EXPIRED).
	ErrEditExpired = errors.New("tglite: the time to edit this message is over")
	// ErrNotAuthor: only the message's author may edit it (MESSAGE_AUTHOR_REQUIRED).
	ErrNotAuthor = errors.New("tglite: only the author may edit this message")
	// ErrNotModified: the edit or reaction changes nothing (MESSAGE_NOT_MODIFIED).
	ErrNotModified = errors.New("tglite: the message already is as the change would make it")
	// ErrReadDateHidden: the other user, or the person, hides read times (USER_PRIVACY_RESTRICTED,
	// YOUR_PRIVACY_RESTRICTED).
	ErrReadDateHidden = errors.New("tglite: the read time is hidden by privacy settings")
	// ErrNotReadYet: the message is not read yet (MESSAGE_NOT_READ_YET).
	ErrNotReadYet = errors.New("tglite: the message is not read yet")
	// ErrReadTooOld: Telegram keeps who read a message and when for 7 days only (MESSAGE_TOO_OLD, MSG_TOO_OLD).
	ErrReadTooOld = errors.New("tglite: the message is too old for its read receipts")
	// ErrChatTooBig: the group is too big for read receipts (CHAT_TOO_BIG).
	ErrChatTooBig = errors.New("tglite: the group is too big for read receipts")
	// ErrReactionInvalid: the chat does not allow this reaction, or it is not one (REACTION_INVALID, REACTION_EMPTY).
	ErrReactionInvalid = errors.New("tglite: the reaction is not allowed here")
	// ErrReactionsTooMany: the message has as many different reactions as it may (REACTIONS_TOO_MANY).
	ErrReactionsTooMany = errors.New("tglite: the message has too many different reactions")
	// ErrDeleteForbidden: the person may not delete this message, or not for everyone (MESSAGE_DELETE_FORBIDDEN).
	ErrDeleteForbidden = errors.New("tglite: deleting this message is not allowed")
	// ErrNotForum: the group has no topics (CHANNEL_FORUM_MISSING), or the topic is not one of it
	// (TOPIC_ID_INVALID).
	ErrNotForum = errors.New("tglite: no such forum topic")
	// ErrTopicClosed: the forum topic is closed (TOPIC_CLOSED).
	ErrTopicClosed = errors.New("tglite: the forum topic is closed")
)

// refusals maps Telegram's error types to the refusals above.
var refusals = map[string]error{
	"PEER_ID_INVALID":        ErrPeerInvalid,
	"CHAT_ID_INVALID":        ErrPeerInvalid,
	"USER_ID_INVALID":        ErrPeerInvalid,
	"CHANNEL_INVALID":        ErrPeerInvalid,
	"INPUT_USER_DEACTIVATED": ErrPeerInvalid,
	"CHAT_ID_EMPTY":          ErrPeerInvalid,

	"CHANNEL_PRIVATE":               ErrNoAccess,
	"CHANNEL_PUBLIC_GROUP_NA":       ErrNoAccess,
	"CHAT_FORBIDDEN":                ErrNoAccess,
	"CHANNEL_MONOFORUM_UNSUPPORTED": ErrNoAccess,

	"MSG_ID_INVALID":     ErrMessageInvalid,
	"MESSAGE_ID_INVALID": ErrMessageInvalid,
	"MESSAGE_IDS_EMPTY":  ErrMessageInvalid,

	"REPLY_MESSAGE_ID_INVALID": ErrReplyInvalid,
	"REPLY_TO_INVALID":         ErrReplyInvalid,

	"CHAT_WRITE_FORBIDDEN":            ErrWriteForbidden,
	"CHAT_ADMIN_REQUIRED":             ErrWriteForbidden,
	"CHAT_RESTRICTED":                 ErrWriteForbidden,
	"CHAT_GUEST_SEND_FORBIDDEN":       ErrWriteForbidden,
	"CHAT_SEND_PLAIN_FORBIDDEN":       ErrWriteForbidden,
	"CHAT_SEND_MEDIA_FORBIDDEN":       ErrWriteForbidden,
	"CHAT_SEND_PHOTOS_FORBIDDEN":      ErrWriteForbidden,
	"CHAT_SEND_DOCS_FORBIDDEN":        ErrWriteForbidden,
	"CHAT_SEND_VIDEOS_FORBIDDEN":      ErrWriteForbidden,
	"CHAT_SEND_AUDIOS_FORBIDDEN":      ErrWriteForbidden,
	"CHAT_SEND_VOICES_FORBIDDEN":      ErrWriteForbidden,
	"CHAT_SEND_ROUNDVIDEOS_FORBIDDEN": ErrWriteForbidden,
	"CHAT_SEND_STICKERS_FORBIDDEN":    ErrWriteForbidden,
	"CHAT_SEND_GIFS_FORBIDDEN":        ErrWriteForbidden,
	"CHAT_SEND_POLLS_FORBIDDEN":       ErrWriteForbidden,
	"CHAT_SEND_INLINE_FORBIDDEN":      ErrWriteForbidden,
	"USER_BANNED_IN_CHANNEL":          ErrWriteForbidden,
	"USER_IS_BLOCKED":                 ErrWriteForbidden,
	"YOU_BLOCKED_USER":                ErrWriteForbidden,
	"USER_IS_BOT":                     ErrWriteForbidden,
	"BOT_GROUPS_BLOCKED":              ErrWriteForbidden,
	"PRIVACY_PREMIUM_REQUIRED":        ErrWriteForbidden,
	"ALLOW_PAYMENT_REQUIRED":          ErrWriteForbidden,

	"MESSAGE_TOO_LONG":            ErrContentRejected,
	"MESSAGE_EMPTY":               ErrContentRejected,
	"MEDIA_EMPTY":                 ErrContentRejected,
	"MEDIA_INVALID":               ErrContentRejected,
	"MEDIA_CAPTION_TOO_LONG":      ErrContentRejected,
	"WEBPAGE_CURL_FAILED":         ErrContentRejected,
	"WEBPAGE_MEDIA_EMPTY":         ErrContentRejected,
	"PHOTO_INVALID_DIMENSIONS":    ErrContentRejected,
	"PHOTO_EXT_INVALID":           ErrContentRejected,
	"PHOTO_SAVE_FILE_INVALID":     ErrContentRejected,
	"FILE_PARTS_INVALID":          ErrContentRejected,
	"IMAGE_PROCESS_FAILED":        ErrContentRejected,
	"ENTITY_BOUNDS_INVALID":       ErrContentRejected,
	"ENTITY_MENTION_USER_INVALID": ErrContentRejected,

	"CHAT_FORWARDS_RESTRICTED": ErrProtectedContent,

	"MESSAGE_EDIT_TIME_EXPIRED": ErrEditExpired,
	"MESSAGE_AUTHOR_REQUIRED":   ErrNotAuthor,
	"MESSAGE_NOT_MODIFIED":      ErrNotModified,

	"USER_PRIVACY_RESTRICTED": ErrReadDateHidden,
	"YOUR_PRIVACY_RESTRICTED": ErrReadDateHidden,
	"MESSAGE_NOT_READ_YET":    ErrNotReadYet,
	"MESSAGE_TOO_OLD":         ErrReadTooOld,
	"MSG_TOO_OLD":             ErrReadTooOld,
	"CHAT_TOO_BIG":            ErrChatTooBig,
	"REACTION_INVALID":        ErrReactionInvalid,
	"REACTION_EMPTY":          ErrReactionInvalid,
	"REACTIONS_TOO_MANY":      ErrReactionsTooMany,

	"MESSAGE_DELETE_FORBIDDEN": ErrDeleteForbidden,
	"CHANNEL_FORUM_MISSING":    ErrNotForum,
	"TOPIC_ID_INVALID":         ErrNotForum,
	"TOPIC_CLOSED":             ErrTopicClosed,
	"PIN_RESTRICTED":           ErrWriteForbidden,
}

// RefusedError is a Telegram refusal this layer names: Kind is one of ErrPeerInvalid… ErrProtectedContent, Err the
// RPC error as Telegram sent it (tgerr.As still finds it).
type RefusedError struct {
	Kind error
	Err  *tgerr.Error
}

func (e *RefusedError) Error() string { return e.Kind.Error() + " (" + e.Err.Type + ")" }

// Is matches the refusal's kind.
func (e *RefusedError) Is(target error) bool { return target == e.Kind }

// Unwrap returns the RPC error.
func (e *RefusedError) Unwrap() error { return e.Err }

// refusal names the RPC errors of refusals; everything else, and the client's own errors, pass through.
func refusal(err error) error {
	if err == nil {
		return nil
	}
	var (
		flood   *FloodWaitError
		fileRef *FileReferenceError
	)
	if errors.Is(err, ErrSessionRevoked) || errors.Is(err, ErrUnavailable) || errors.As(err, &flood) ||
		errors.As(err, &fileRef) {
		return err
	}
	rpc, ok := tgerr.As(err)
	if !ok {
		return err
	}
	if kind := refusals[rpc.Type]; kind != nil {
		return &RefusedError{Kind: kind, Err: rpc}
	}
	return err
}

// call invokes a method on the home DC, repeatable (reads, and sends with a random id), and names its refusals.
func (m *Messenger) call(ctx context.Context, method string, args ...tl.Field) (tl.Value, error) {
	v, err := m.inv.InvokeCall(ctx, Call{}, method, args...)
	return v, refusal(err)
}

// learn feeds an answer's peers to the cache; a store failure is logged, never fatal to the read.
func (m *Messenger) learn(ctx context.Context, ent Entities, msgs []Message) {
	if err := m.peers.Learn(ctx, ent, msgs); err != nil {
		m.log.Warn("peer cache not saved", errField(err))
	}
}

// Page sizes: Telegram returns at most 100 dialogs or messages per call.
const (
	maxPage     = 100
	defaultPage = 20
)

func pageLimit(n int) int {
	switch {
	case n <= 0:
		return defaultPage
	case n > maxPage:
		return maxPage
	}
	return n
}

// ---- dialogs ----

// DialogCursor is a position in the chat list (messages.getDialogs' offset_date, offset_id, offset_peer); the zero
// cursor is the top.
type DialogCursor struct {
	Date int // unix seconds
	ID   int
	Peer Peer
}

// DialogQuery asks for one page of the chat list.
type DialogQuery struct {
	Offset        DialogCursor
	Limit         int  // ≤ 100; 0: 20
	Archived      bool // the archive (folder 1) rather than the main list
	ExcludePinned bool
}

// DialogPage is one page of the chat list, in Telegram's order: pinned first, then by the last message.
type DialogPage struct {
	Dialogs  []Dialog
	Entities Entities
	// Count is the number of dialogs in the list as Telegram reports it (the page's own count for a full list).
	Count int
	// Raw is the number of entries in the page, dialogFolder rows included; Folders counts those rows.
	Raw     int
	Folders int
	// Next is the cursor of the next page; nil at the end.
	Next *DialogCursor
}

// Dialogs reads one page of the chat list (messages.getDialogs).
func (m *Messenger) Dialogs(ctx context.Context, q DialogQuery) (DialogPage, error) {
	args := []tl.Field{
		tl.F("offset_date", q.Offset.Date), tl.F("offset_id", q.Offset.ID),
		tl.F("offset_peer", m.peers.offsetPeer(ctx, q.Offset.Peer)), tl.F("limit", pageLimit(q.Limit)),
		tl.F("hash", int64(0)),
	}
	if q.Archived {
		args = append(args, tl.F("folder_id", 1))
	}
	if q.ExcludePinned {
		args = append(args, tl.F("exclude_pinned", true))
	}
	v, err := m.call(ctx, "messages.getDialogs", args...)
	if err != nil {
		return DialogPage{}, err
	}
	page, msgs := dialogPage(v, q.Offset)
	m.learn(ctx, page.Entities, msgs)
	m.log.Debug("dialogs page", zap.Int("dialogs", len(page.Dialogs)), zap.Int("folders", page.Folders),
		zap.Bool("next", page.Next != nil))
	return page, nil
}

// dialogPage maps a messages.Dialogs answer requested at offset, with the messages it carried.
func dialogPage(v tl.Value, offset DialogCursor) (DialogPage, []Message) {
	o, _ := v.(*tl.Object)
	var page DialogPage
	if !o.Is("messages.dialogs") && !o.Is("messages.dialogsSlice") {
		page.Count = intOf(o, "count") // messages.dialogsNotModified: nothing new
		return page, nil
	}
	page.Entities = entitiesOfAnswer(o)
	msgList := objs(o, "messages")
	msgs := make([]Message, 0, len(msgList))
	byPeer := make(map[Peer]int, len(msgList))
	for _, mo := range msgList {
		msg := messageOf(mo, page.Entities)
		msgs = append(msgs, msg)
		if !msg.Peer.IsZero() {
			byPeer[msg.Peer.Key()] = len(msgs) - 1
		}
	}
	raw := objs(o, "dialogs")
	page.Raw = len(raw)
	next := offset
	var lastPeer Peer
	for _, d := range raw {
		peer := peerOf(objOf(d, "peer"))
		if !peer.IsZero() {
			lastPeer = peer
			if i, ok := byPeer[peer.Key()]; ok {
				next.ID, next.Date = msgs[i].ID, int(msgs[i].Date.Unix())
				if msgs[i].Date.IsZero() {
					next.Date = 0
				}
			}
		}
		dlg, ok := dialogOf(d, page.Entities)
		if !ok {
			page.Folders++
			continue
		}
		if i, ok := byPeer[dlg.Peer.Key()]; ok && msgs[i].Kind != MessageEmpty {
			last := msgs[i]
			dlg.Last = &last
		}
		page.Dialogs = append(page.Dialogs, dlg)
	}
	if o.Is("messages.dialogs") {
		page.Count = len(raw)
		return page, msgs
	}
	page.Count = intOf(o, "count")
	if len(raw) == 0 || lastPeer.IsZero() {
		return page, msgs
	}
	next.Peer = page.Entities.withHash(lastPeer)
	if next.ID == offset.ID && next.Date == offset.Date && next.Peer.Key() == offset.Peer.Key() {
		return page, msgs // the offset did not move: the same page again
	}
	page.Next = &next
	return page, msgs
}

// DialogList is the head of the chat list, read page by page.
type DialogList struct {
	Dialogs  []Dialog // each chat once, in Telegram's order
	Entities Entities // of all pages
	Count    int      // Telegram's count of the whole list
	More     bool     // the list goes on beyond max
}

// ListDialogs reads the main chat list from the top, 100 at a time, up to max chats (each chat once). It stops at
// the end of the list: a page that is empty, the last one, one that reaches Telegram's count, or one whose offset
// does not move.
func (m *Messenger) ListDialogs(ctx context.Context, maxChats int) (DialogList, error) {
	var (
		list     DialogList
		seen     = map[Peer]bool{}
		q        = DialogQuery{Limit: maxPage}
		received int
	)
	if maxChats <= 0 {
		return list, nil
	}
	for pages := 0; pages < maxChats/maxPage+10; pages++ {
		page, err := m.Dialogs(ctx, q)
		if err != nil {
			return DialogList{}, err
		}
		list.Entities.merge(page.Entities)
		list.Count = page.Count
		received += page.Raw
		for _, d := range page.Dialogs {
			if seen[d.Peer.Key()] {
				continue
			}
			if len(list.Dialogs) == maxChats {
				list.More = true
				return list, nil
			}
			seen[d.Peer.Key()] = true
			list.Dialogs = append(list.Dialogs, d)
		}
		if page.Next == nil || page.Count > 0 && received >= page.Count {
			return list, nil
		}
		if len(list.Dialogs) == maxChats {
			list.More = true
			return list, nil
		}
		q.Offset = *page.Next
	}
	list.More = true
	return list, nil
}

// ---- messages ----

// Cursor is a position in a message list: ID for a chat's history or search (offset_id); with Rate and Peer for a
// search of all chats (offset_id, offset_rate, offset_peer). The zero Cursor is the newest end.
type Cursor struct {
	ID   int
	Rate int
	Peer Peer
}

// MessagePage is one page of messages, in Telegram's order (newest first), every kind included (empty messages
// too: a deleted id still counts for the paging).
type MessagePage struct {
	Messages []Message
	Entities Entities
	Count    int  // Telegram's count of all matching messages (the page's own for a full list)
	Inexact  bool // Count is approximate
	// Next is the cursor of the next, older page; nil at the end.
	Next *Cursor
}

// HistoryQuery asks for a page of a chat's history: the newest Limit messages, or the Limit before OffsetID.
type HistoryQuery struct {
	OffsetID int
	Limit    int // ≤ 100; 0: 20
}

// History reads one page of a chat's messages (messages.getHistory). Reading marks nothing read.
func (m *Messenger) History(ctx context.Context, peer Peer, q HistoryQuery) (MessagePage, error) {
	in, err := m.peers.InputPeer(ctx, peer)
	if err != nil {
		return MessagePage{}, err
	}
	v, err := m.call(ctx, "messages.getHistory", tl.F("peer", in), tl.F("offset_id", q.OffsetID),
		tl.F("offset_date", 0), tl.F("add_offset", 0), tl.F("limit", pageLimit(q.Limit)), tl.F("max_id", 0),
		tl.F("min_id", 0), tl.F("hash", int64(0)))
	if err != nil {
		return MessagePage{}, err
	}
	page := messagePage(v)
	page.Next = olderPage(v, page, Cursor{ID: q.OffsetID})
	m.learn(ctx, page.Entities, page.Messages)
	return page, nil
}

// SearchQuery asks for messages with Query: in one chat (Peer set; messages.search) or in all the person's chats
// (Peer zero; messages.searchGlobal).
type SearchQuery struct {
	Peer   Peer
	Query  string
	Limit  int // ≤ 100; 0: 20
	Offset Cursor
}

// Search reads one page of a search, newest first.
func (m *Messenger) Search(ctx context.Context, q SearchQuery) (MessagePage, error) {
	filter := tl.Obj("inputMessagesFilterEmpty")
	limit := pageLimit(q.Limit)
	if q.Peer.IsZero() {
		v, err := m.call(ctx, "messages.searchGlobal", tl.F("q", q.Query), tl.F("filter", filter),
			tl.F("min_date", 0), tl.F("max_date", 0), tl.F("offset_rate", q.Offset.Rate),
			tl.F("offset_peer", m.peers.offsetPeer(ctx, q.Offset.Peer)), tl.F("offset_id", q.Offset.ID),
			tl.F("limit", limit))
		if err != nil {
			return MessagePage{}, err
		}
		page := messagePage(v)
		page.Next = globalNext(v, page, q.Offset)
		m.learn(ctx, page.Entities, page.Messages)
		return page, nil
	}
	in, err := m.peers.InputPeer(ctx, q.Peer)
	if err != nil {
		return MessagePage{}, err
	}
	v, err := m.call(ctx, "messages.search", tl.F("peer", in), tl.F("q", q.Query), tl.F("filter", filter),
		tl.F("min_date", 0), tl.F("max_date", 0), tl.F("offset_id", q.Offset.ID), tl.F("add_offset", 0),
		tl.F("limit", limit), tl.F("max_id", 0), tl.F("min_id", 0), tl.F("hash", int64(0)))
	if err != nil {
		return MessagePage{}, err
	}
	page := messagePage(v)
	page.Next = olderPage(v, page, Cursor{ID: q.Offset.ID})
	m.learn(ctx, page.Entities, page.Messages)
	return page, nil
}

// maxIDs bounds Messages: Telegram takes about 100 ids per call.
const maxIDs = 100

// Messages reads messages of a chat by id (channels.getMessages for a channel or supergroup, else
// messages.getMessages): the way to fresh file references. An id that does not exist comes back as an empty message.
func (m *Messenger) Messages(ctx context.Context, peer Peer, ids []int) (MessagePage, error) {
	if len(ids) == 0 {
		return MessagePage{}, nil
	}
	if len(ids) > maxIDs {
		return MessagePage{}, fmt.Errorf("tglite: at most %d message ids per call", maxIDs)
	}
	list := make([]*tl.Object, 0, len(ids))
	for _, id := range ids {
		list = append(list, tl.Obj("inputMessageID", tl.F("id", id)))
	}
	var (
		v   tl.Value
		err error
	)
	if peer.Kind == PeerChannel {
		ch, cerr := m.peers.InputChannel(ctx, peer)
		if cerr != nil {
			return MessagePage{}, cerr
		}
		v, err = m.call(ctx, "channels.getMessages", tl.F("channel", ch), tl.F("id", list))
	} else {
		v, err = m.call(ctx, "messages.getMessages", tl.F("id", list))
	}
	if err != nil {
		return MessagePage{}, err
	}
	page := messagePage(v)
	m.learn(ctx, page.Entities, page.Messages)
	return page, nil
}

// MarkRead marks a chat's messages read up to maxID (0: all) for the person; the senders see the read ticks
// (channels.readHistory for a channel or supergroup, else messages.readHistory).
func (m *Messenger) MarkRead(ctx context.Context, peer Peer, maxID int) error {
	if peer.Kind == PeerChannel {
		ch, err := m.peers.InputChannel(ctx, peer)
		if err != nil {
			return err
		}
		_, err = m.call(ctx, "channels.readHistory", tl.F("channel", ch), tl.F("max_id", maxID))
		return err
	}
	in, err := m.peers.InputPeer(ctx, peer)
	if err != nil {
		return err
	}
	_, err = m.call(ctx, "messages.readHistory", tl.F("peer", in), tl.F("max_id", maxID))
	return err
}

// messagePage maps a messages.Messages answer (Next is the caller's).
func messagePage(v tl.Value) MessagePage {
	o, _ := v.(*tl.Object)
	var page MessagePage
	switch {
	case o.Is("messages.messages"), o.Is("messages.messagesSlice"), o.Is("messages.channelMessages"):
	default: // messages.messagesNotModified
		page.Count = intOf(o, "count")
		return page
	}
	page.Entities = entitiesOfAnswer(o)
	list := objs(o, "messages")
	page.Messages = make([]Message, 0, len(list))
	for _, mo := range list {
		page.Messages = append(page.Messages, messageOf(mo, page.Entities))
	}
	page.Inexact = flag(o, "inexact")
	page.Count = intOf(o, "count")
	if o.Is("messages.messages") {
		page.Count = len(list)
	}
	return page
}

// partial reports whether a messages.Messages answer may have more pages: a slice that is not empty and does not
// already hold all Count messages from the newest end.
func partial(v tl.Value, page MessagePage, offset Cursor) bool {
	o, _ := v.(*tl.Object)
	if !o.Is("messages.messagesSlice") && !o.Is("messages.channelMessages") || len(page.Messages) == 0 {
		return false
	}
	return offset != (Cursor{}) || page.Count == 0 || len(page.Messages) < page.Count
}

// olderPage is the cursor after a page of one chat: its smallest id, if that moves the offset.
func olderPage(v tl.Value, page MessagePage, offset Cursor) *Cursor {
	if !partial(v, page, offset) {
		return nil
	}
	low := 0
	for _, msg := range page.Messages {
		if msg.ID > 0 && (low == 0 || msg.ID < low) {
			low = msg.ID
		}
	}
	if low <= 1 || offset.ID != 0 && low >= offset.ID {
		return nil
	}
	return &Cursor{ID: low}
}

// globalNext is the cursor after a page of a search of all chats: the last message in Telegram's order, its chat,
// and next_rate (else, as TDLib does, the message's date).
func globalNext(v tl.Value, page MessagePage, offset Cursor) *Cursor {
	if !partial(v, page, offset) {
		return nil
	}
	var last *Message
	for i := len(page.Messages) - 1; i >= 0; i-- {
		if page.Messages[i].ID > 0 && page.Messages[i].Kind != MessageEmpty {
			last = &page.Messages[i]
			break
		}
	}
	if last == nil {
		return nil
	}
	next := Cursor{ID: last.ID, Peer: last.Peer}
	if !last.Date.IsZero() {
		next.Rate = int(last.Date.Unix())
	}
	if rate, ok := v.(*tl.Object).Int("next_rate"); ok {
		next.Rate = int(rate)
	}
	if next.ID == offset.ID && next.Rate == offset.Rate && next.Peer.Key() == offset.Peer.Key() {
		return nil
	}
	return &next
}
