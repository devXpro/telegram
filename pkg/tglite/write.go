package tglite

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"time"

	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tl"
)

// Outgoing is a message to send.
type Outgoing struct {
	// Text is the message, or the caption of Media. Sent as plain text: no entities, no markup.
	Text string
	// ReplyTo is the id of a message of the same chat to reply to; 0 for none.
	ReplyTo int
	// Topic is the forum topic to write into (its id, the message that opened it); 0 for none. Without ReplyTo the
	// message answers the topic itself, as Telegram's apps post into a topic.
	Topic int
	// NoPreview sends a text without a link preview (messages.sendMessage's no_webpage). It does not apply to Media.
	NoPreview bool
	// RandomID makes the send idempotent: Telegram refuses a second message with the same random id
	// (RANDOM_ID_DUPLICATE), so a send repeated after a lost answer is not doubled. Keep it with the draft and pass the
	// same one on every attempt; 0: Send makes one (returned in Sent).
	RandomID int64
	// Media is an InputMedia object made by the media builders (an uploaded file, a URL, a web page, or an existing
	// photo or document). Set: the message goes with messages.sendMedia, Text as its caption.
	Media *tl.Object
	// Source is the message media that Media re-sends. Required when Media references an existing photo or document
	// (inputPhoto, inputDocument anywhere in it, as in inputMediaPhoto and inputMediaDocument): that file must be
	// Source.Raw, and Source must not be Protected. Take it from the model (Message.Media, which carries Protected
	// from the message's and the chat's noforwards), fresh from Messenger.Messages when its file reference expired.
	Source *Media
}

// Sent is what a send made.
type Sent struct {
	// ID is the new message's id; 0 when Telegram's answer does not say (updatesTooLong) or AlreadySent.
	ID       int
	Date     time.Time
	RandomID int64
	// AlreadySent: Telegram already has a message with this random id (RANDOM_ID_DUPLICATE): an earlier attempt went
	// through. Nothing was sent now.
	AlreadySent bool
}

// Send's own refusals, before anything reaches Telegram.
var (
	// ErrEmptyMessage: neither text nor media.
	ErrEmptyMessage = errors.New("tglite: the message has no text and no media")
	// ErrResendSource: Media re-sends an existing photo or document, and Outgoing.Source is missing or is another file.
	ErrResendSource = errors.New("tglite: a re-send needs the media it re-sends as its source")
)

// Send sends a message to peer: text (messages.sendMessage) or media with a caption (messages.sendMedia). A
// re-send of protected content is refused with ErrProtectedContent before anything is sent: the source message, its
// group or channel, or its private chat restricts saving content (MediaProtected; one users.getFullUser a minute).
//
// The request may be repeated by the client after a failure whose outcome is unknown (Call semantics, not Once):
// the random id makes that safe, and a repeat that finds the first one delivered returns AlreadySent.
func (m *Messenger) Send(ctx context.Context, peer Peer, out Outgoing) (Sent, error) {
	if out.Text == "" && out.Media == nil {
		return Sent{}, ErrEmptyMessage
	}
	if out.Media != nil {
		if err := checkResend(out.Media, out.Source); err != nil {
			return Sent{}, err
		}
		if out.Source != nil { // a re-send: its private chat may restrict saving content too
			switch on, err := m.MediaProtected(ctx, out.Source); {
			case err != nil:
				return Sent{}, err
			case on:
				return Sent{}, ErrProtectedContent
			}
		}
	}
	in, err := m.peers.InputPeer(ctx, peer)
	if err != nil {
		return Sent{}, err
	}
	if out.RandomID == 0 {
		out.RandomID = newRandomID()
	}
	args := []tl.Field{tl.F("peer", in), tl.F("message", out.Text), tl.F("random_id", out.RandomID)}
	switch {
	case out.ReplyTo > 0 && out.Topic > 0:
		args = append(args, tl.F("reply_to", tl.Obj("inputReplyToMessage", tl.F("reply_to_msg_id", out.ReplyTo),
			tl.F("top_msg_id", out.Topic))))
	case out.ReplyTo > 0:
		args = append(args, tl.F("reply_to", tl.Obj("inputReplyToMessage", tl.F("reply_to_msg_id", out.ReplyTo))))
	case out.Topic > 0:
		args = append(args, tl.F("reply_to", tl.Obj("inputReplyToMessage", tl.F("reply_to_msg_id", out.Topic))))
	}
	method := "messages.sendMessage"
	if out.Media != nil {
		method = "messages.sendMedia"
		args = append(args, tl.F("media", out.Media))
	} else if out.NoPreview {
		args = append(args, tl.F("no_webpage", true))
	}
	v, err := m.call(ctx, method, args...)
	if tgerr.Is(err, "RANDOM_ID_DUPLICATE") {
		m.log.Info("send: already sent", zap.Bool("media", out.Media != nil))
		return Sent{RandomID: out.RandomID, AlreadySent: true}, nil
	}
	if err != nil {
		return Sent{}, err
	}
	id, date := sentOf(v, out.RandomID)
	if o, ok := v.(*tl.Object); ok {
		m.learn(ctx, entitiesOfAnswer(o), nil)
	}
	m.log.Debug("send: sent", zap.Bool("media", out.Media != nil), zap.Bool("id_known", id != 0))
	return Sent{ID: id, Date: unixTime(date), RandomID: out.RandomID}, nil
}

// Edit is a new text for a message the person sent.
type Edit struct {
	// Text is the message's new text, or the new caption of its media. Sent as plain text: no entities, no markup;
	// the old text's formatting is gone after the edit.
	Text string
	// NoPreview edits a text without a link preview (messages.editMessage's no_webpage). Leave it unset for a message
	// with media.
	NoPreview bool
	// InvertMedia keeps a link preview above the text (invert_media), as the message had it.
	InvertMedia bool
}

// Edit changes the text, or the caption, of message id in peer (messages.editMessage). Telegram decides whether the
// person may: ErrNotAuthor, ErrEditExpired, ErrNotModified, ErrMessageInvalid, ErrWriteForbidden and
// ErrContentRejected name its refusals. Repeating an edit is harmless: the second one is ErrNotModified.
func (m *Messenger) Edit(ctx context.Context, peer Peer, id int, e Edit) error {
	if id <= 0 {
		return &RefusedError{Kind: ErrMessageInvalid, Err: tgerr.New(400, "MESSAGE_ID_INVALID")}
	}
	in, err := m.peers.InputPeer(ctx, peer)
	if err != nil {
		return err
	}
	args := []tl.Field{tl.F("peer", in), tl.F("id", id), tl.F("message", e.Text)}
	if e.NoPreview {
		args = append(args, tl.F("no_webpage", true))
	}
	if e.InvertMedia {
		args = append(args, tl.F("invert_media", true))
	}
	v, err := m.call(ctx, "messages.editMessage", args...)
	if err != nil {
		return err
	}
	if o, ok := v.(*tl.Object); ok {
		m.learn(ctx, entitiesOfAnswer(o), nil)
	}
	m.log.Debug("edit: done")
	return nil
}

// newRandomID is 63 random bits, never zero.
func newRandomID() int64 {
	for {
		var b [8]byte
		_, _ = rand.Read(b[:])
		if id := int64(binary.LittleEndian.Uint64(b[:]) >> 1); id != 0 {
			return id
		}
	}
}

// checkResend refuses media that re-sends a file without its source, another file than its source, or protected
// content.
func checkResend(media *tl.Object, src *Media) error {
	var ids []int64
	existingFiles(media, &ids, 0)
	if len(ids) == 0 {
		return nil
	}
	if src == nil || src.Raw == nil {
		return ErrResendSource
	}
	if src.Protected {
		return ErrProtectedContent
	}
	want := longOf(src.Raw, "id")
	for _, id := range ids {
		if id != want {
			return ErrResendSource
		}
	}
	return nil
}

// existingFiles collects the ids of the inputPhoto and inputDocument objects in o (bounded depth).
func existingFiles(o *tl.Object, ids *[]int64, depth int) {
	if o == nil || depth > 16 {
		return
	}
	if o.Name == "inputPhoto" || o.Name == "inputDocument" {
		*ids = append(*ids, longOf(o, "id"))
		return
	}
	for _, f := range o.Fields {
		switch v := f.Value.(type) {
		case *tl.Object:
			existingFiles(v, ids, depth+1)
		case []tl.Value:
			for _, x := range v {
				if xo, ok := x.(*tl.Object); ok {
					existingFiles(xo, ids, depth+1)
				}
			}
		case []*tl.Object:
			for _, xo := range v {
				existingFiles(xo, ids, depth+1)
			}
		}
	}
}

// sentOf finds the id and date of the message a send made in its Updates answer: updateShortSentMessage; or
// updateMessageID with the random id, dated by the matching updateNewMessage / updateNewChannelMessage (else the
// answer's date); or, without updateMessageID, the one outgoing new message. 0, 0 when the answer does not say.
func sentOf(v tl.Value, randomID int64) (id, date int) {
	o, _ := v.(*tl.Object)
	switch {
	case o.Is("updateShortSentMessage"), o.Is("updateShortMessage"), o.Is("updateShortChatMessage"):
		return intOf(o, "id"), intOf(o, "date")
	case o.Is("updateShort"):
		return sentIn([]*tl.Object{objOf(o, "update")}, randomID, intOf(o, "date"))
	case o.Is("updates"), o.Is("updatesCombined"):
		return sentIn(objs(o, "updates"), randomID, intOf(o, "date"))
	}
	return 0, 0
}

func sentIn(updates []*tl.Object, randomID int64, answerDate int) (id, date int) {
	var news []*tl.Object
	for _, u := range updates {
		switch {
		case u.Is("updateMessageID") && longOf(u, "random_id") == randomID && id == 0:
			id = intOf(u, "id")
		case u.Is("updateNewMessage"), u.Is("updateNewChannelMessage"), u.Is("updateNewScheduledMessage"):
			if msg := objOf(u, "message"); msg != nil && msg.Name != "messageEmpty" {
				news = append(news, msg)
			}
		}
	}
	if id == 0 {
		var outs []*tl.Object
		for _, msg := range news {
			if flag(msg, "out") {
				outs = append(outs, msg)
			}
		}
		if len(outs) != 1 {
			return 0, 0
		}
		return intOf(outs[0], "id"), intOf(outs[0], "date")
	}
	for _, msg := range news {
		if intOf(msg, "id") == id {
			return id, intOf(msg, "date")
		}
	}
	return id, answerDate
}
