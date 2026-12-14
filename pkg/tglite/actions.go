package tglite

import (
	"context"
	"errors"
	"time"

	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tl"
)

// ErrOnlyForEveryone is Delete's own refusal, before anything reaches Telegram: in a supergroup or a channel a
// message is deleted for everyone or not at all.
var ErrOnlyForEveryone = errors.New("tglite: messages of a supergroup or channel are deleted for everyone only")

// Delete deletes messages ids of peer: for everyone (revoke), or only for the person. In a supergroup or a channel
// (channels.deleteMessages) it is always for everyone: forEveryone false is ErrOnlyForEveryone. Telegram refuses
// what the person may not delete (ErrDeleteForbidden); ids that are already gone are no error.
func (m *Messenger) Delete(ctx context.Context, peer Peer, ids []int, forEveryone bool) error {
	if len(ids) == 0 {
		return nil
	}
	if peer.Kind == PeerChannel {
		if !forEveryone {
			return ErrOnlyForEveryone
		}
		ch, err := m.peers.InputChannel(ctx, peer)
		if err != nil {
			return err
		}
		_, err = m.call(ctx, "channels.deleteMessages", tl.F("channel", ch), tl.F("id", ids))
		return err
	}
	args := []tl.Field{tl.F("id", ids)}
	if forEveryone {
		args = append(args, tl.F("revoke", true))
	}
	_, err := m.call(ctx, "messages.deleteMessages", args...)
	if err == nil {
		m.log.Debug("delete: done", zap.Int("messages", len(ids)), zap.Bool("for_everyone", forEveryone))
	}
	return err
}

// Forwarding is a forward of messages of one chat into another.
type Forwarding struct {
	From Peer
	IDs  []int
	To   Peer
	// RandomIDs make the forward idempotent, one per id, like Outgoing.RandomID; nil: Forward makes them.
	RandomIDs []int64
	// DropAuthor forwards the messages as copies, without "Forwarded from".
	DropAuthor bool
	// Topic is the forum topic of To to forward into; 0 for none.
	Topic int
}

// Forward forwards messages (messages.forwardMessages). Protected content is ErrProtectedContent; a repeat that
// finds the first one delivered (RANDOM_ID_DUPLICATE) is no error. It returns the random ids used.
func (m *Messenger) Forward(ctx context.Context, f Forwarding) ([]int64, error) {
	if len(f.IDs) == 0 {
		return nil, &RefusedError{Kind: ErrMessageInvalid, Err: tgerr.New(400, "MESSAGE_IDS_EMPTY")}
	}
	from, err := m.peers.InputPeer(ctx, f.From)
	if err != nil {
		return nil, err
	}
	to, err := m.peers.InputPeer(ctx, f.To)
	if err != nil {
		return nil, err
	}
	rids := f.RandomIDs
	if len(rids) != len(f.IDs) {
		rids = make([]int64, len(f.IDs))
		for i := range rids {
			rids[i] = newRandomID()
		}
	}
	args := []tl.Field{tl.F("from_peer", from), tl.F("id", f.IDs), tl.F("random_id", rids), tl.F("to_peer", to)}
	if f.DropAuthor {
		args = append(args, tl.F("drop_author", true))
	}
	if f.Topic > 0 {
		args = append(args, tl.F("top_msg_id", f.Topic))
	}
	v, err := m.call(ctx, "messages.forwardMessages", args...)
	if tgerr.Is(err, "RANDOM_ID_DUPLICATE") {
		return rids, nil
	}
	if err != nil {
		return nil, err
	}
	if o, ok := v.(*tl.Object); ok {
		m.learn(ctx, entitiesOfAnswer(o), nil)
	}
	m.log.Debug("forward: done", zap.Int("messages", len(f.IDs)))
	return rids, nil
}

// Pin pins message id of peer for everyone in the chat, or unpins it; silent pins without notifying the members.
// ErrWriteForbidden when the person may not pin there.
func (m *Messenger) Pin(ctx context.Context, peer Peer, id int, unpin, silent bool) error {
	in, err := m.peers.InputPeer(ctx, peer)
	if err != nil {
		return err
	}
	args := []tl.Field{tl.F("peer", in), tl.F("id", id)}
	if unpin {
		args = append(args, tl.F("unpin", true))
	}
	if silent {
		args = append(args, tl.F("silent", true))
	}
	v, err := m.call(ctx, "messages.updatePinnedMessage", args...)
	if err != nil {
		return err
	}
	if o, ok := v.(*tl.Object); ok {
		m.learn(ctx, entitiesOfAnswer(o), nil)
	}
	return nil
}

// Topic is a topic of a forum group (TL forumTopic). Its ID is the id of the message that opened it: the reply
// target of a message into the topic.
type Topic struct {
	ID      int
	Title   string
	Date    time.Time
	Unread  int
	Closed  bool
	Pinned  bool
	Hidden  bool // the General topic hidden from the list
	LastMsg int
}

// Topics lists the topics of a forum group (messages.getForumTopics), newest activity first, up to limit (at most
// 100). ErrNotForum when the group is no forum.
func (m *Messenger) Topics(ctx context.Context, peer Peer, limit int) ([]Topic, error) {
	in, err := m.peers.InputPeer(ctx, peer)
	if err != nil {
		return nil, err
	}
	v, err := m.call(ctx, "messages.getForumTopics", tl.F("peer", in), tl.F("offset_date", 0), tl.F("offset_id", 0),
		tl.F("offset_topic", 0), tl.F("limit", pageLimit(limit)))
	if err != nil {
		return nil, err
	}
	o, _ := v.(*tl.Object)
	if !o.Is("messages.forumTopics") {
		return nil, unexpected("messages.getForumTopics")
	}
	m.learn(ctx, entitiesOfAnswer(o), nil)
	var out []Topic
	for _, t := range objs(o, "topics") {
		if !t.Is("forumTopic") {
			continue
		}
		out = append(out, Topic{ID: intOf(t, "id"), Title: strOf(t, "title"), Date: unixTime(intOf(t, "date")),
			Unread: intOf(t, "unread_count"), Closed: flag(t, "closed"), Pinned: flag(t, "pinned"),
			Hidden: flag(t, "hidden"), LastMsg: intOf(t, "top_message")})
	}
	return out, nil
}
