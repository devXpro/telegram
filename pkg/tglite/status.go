package tglite

import (
	"context"
	"time"

	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tl"
)

// PeerDialog reads the person's dialog with peer (messages.getPeerDialogs): its read marks, fresh. ErrPeerInvalid
// when the person has no such chat.
func (m *Messenger) PeerDialog(ctx context.Context, peer Peer) (Dialog, error) {
	in, err := m.peers.InputPeer(ctx, peer)
	if err != nil {
		return Dialog{}, err
	}
	v, err := m.call(ctx, "messages.getPeerDialogs",
		tl.F("peers", []*tl.Object{tl.Obj("inputDialogPeer", tl.F("peer", in))}))
	if err != nil {
		return Dialog{}, err
	}
	o, _ := v.(*tl.Object)
	if !o.Is("messages.peerDialogs") {
		return Dialog{}, unexpected("messages.getPeerDialogs")
	}
	ent := entitiesOfAnswer(o)
	m.learn(ctx, ent, nil)
	for _, d := range objs(o, "dialogs") {
		if dg, ok := dialogOf(d, ent); ok && dg.Peer.Key() == peer.Key() {
			return dg, nil
		}
	}
	return Dialog{}, &RefusedError{Kind: ErrPeerInvalid, Err: tgerr.New(400, "PEER_ID_INVALID")}
}

// OutboxReadDate is when the other user of a private chat read the person's message id
// (messages.getOutboxReadDate). ErrReadDateHidden, ErrNotReadYet and ErrReadTooOld name its refusals.
func (m *Messenger) OutboxReadDate(ctx context.Context, peer Peer, id int) (time.Time, error) {
	in, err := m.peers.InputPeer(ctx, peer)
	if err != nil {
		return time.Time{}, err
	}
	v, err := m.call(ctx, "messages.getOutboxReadDate", tl.F("peer", in), tl.F("msg_id", id))
	if err != nil {
		return time.Time{}, err
	}
	o, _ := v.(*tl.Object)
	if !o.Is("outboxReadDate") {
		return time.Time{}, unexpected("messages.getOutboxReadDate")
	}
	return unixTime(intOf(o, "date")), nil
}

// ReadBy is a member of a group who read a message, and when.
type ReadBy struct {
	User Peer
	Date time.Time
}

// ReadParticipants lists who of a small group read the person's message id, and when
// (messages.getMessageReadParticipants), with the users' names in Entities as far as Telegram gives them
// (users.getUsers for the users the person's peers know). ErrChatTooBig and ErrReadTooOld name its refusals.
func (m *Messenger) ReadParticipants(ctx context.Context, peer Peer, id int) ([]ReadBy, Entities, error) {
	in, err := m.peers.InputPeer(ctx, peer)
	if err != nil {
		return nil, Entities{}, err
	}
	v, err := m.call(ctx, "messages.getMessageReadParticipants", tl.F("peer", in), tl.F("msg_id", id))
	if err != nil {
		return nil, Entities{}, err
	}
	list, _ := v.([]tl.Value)
	var (
		out   []ReadBy
		users []*tl.Object
	)
	for _, x := range list {
		o, _ := x.(*tl.Object)
		if !o.Is("readParticipantDate") {
			continue
		}
		u := Peer{Kind: PeerUser, ID: longOf(o, "user_id")}
		out = append(out, ReadBy{User: u, Date: unixTime(intOf(o, "date"))})
		if iu, err := m.peers.InputUser(ctx, u); err == nil {
			users = append(users, iu)
		}
	}
	if len(users) == 0 {
		return out, Entities{}, nil
	}
	v, err = m.call(ctx, "users.getUsers", tl.F("id", users))
	if err != nil {
		return nil, Entities{}, err
	}
	got, _ := v.([]tl.Value)
	ent := entitiesOf(got, nil)
	m.learn(ctx, ent, nil)
	return out, ent, nil
}

// React sets the person's reaction to message id of peer to emoji (messages.sendReaction), replacing the one they
// had; "" takes their reaction away. ErrReactionInvalid, ErrReactionsTooMany and ErrMessageInvalid name its
// refusals; setting the reaction the message already has is ErrNotModified.
func (m *Messenger) React(ctx context.Context, peer Peer, id int, emoji string) error {
	if id <= 0 {
		return &RefusedError{Kind: ErrMessageInvalid, Err: tgerr.New(400, "MESSAGE_ID_INVALID")}
	}
	in, err := m.peers.InputPeer(ctx, peer)
	if err != nil {
		return err
	}
	reaction := []*tl.Object{}
	if emoji != "" {
		reaction = append(reaction, tl.Obj("reactionEmoji", tl.F("emoticon", emoji)))
	}
	v, err := m.call(ctx, "messages.sendReaction", tl.F("peer", in), tl.F("msg_id", id), tl.F("reaction", reaction))
	if err != nil {
		return err
	}
	if o, ok := v.(*tl.Object); ok {
		m.learn(ctx, entitiesOfAnswer(o), nil)
	}
	m.log.Debug("react: done", zap.Bool("removed", emoji == ""))
	return nil
}
