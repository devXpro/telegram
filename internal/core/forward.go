package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tglite"
)

// Limits of forwarding.
const (
	maxForward     = 10 // messages in one forward
	forwardPreview = 60 // characters of each message in the forward's arguments
)

// ForwardDraft is a forward to prepare: telegram_prepare_forward.
type ForwardDraft struct {
	From     string // the ref of the chat the messages are in
	Messages []int  // their ids, from telegram_read
	To       string // the ref of the chat to forward them into
	// DropAuthor forwards copies, without "Forwarded from".
	DropAuthor bool
	// Topic is the forum topic of To, 0 for none.
	Topic int
}

// ForwardConfirm is what telegram_forward_prepared takes: a forward draft id and, copied verbatim from the draft's
// answer, what the person says yes to: from where, which messages (with what each says), to where, how.
type ForwardConfirm struct {
	Draft    string `json:"draft"`
	From     string `json:"from"`
	FromName string `json:"from_name"`
	Chat     string `json:"chat"`
	To       string `json:"to"`
	Topic    int    `json:"topic,omitempty"`
	// TopicName is the topic's title as the draft shows it.
	TopicName string   `json:"topic_name,omitempty"`
	Messages  []int    `json:"messages"`
	What      []string `json:"what"`
	// DropAuthor is set when the copies go without "Forwarded from".
	DropAuthor bool `json:"drop_author,omitempty"`
}

// PrepareForward makes a draft of a forward of up to 10 messages of one of the person's chats into another (or the
// same) one. Nothing is forwarded until telegram_forward_prepared with the person's yes. Protected content is
// refused.
func (s *Service) PrepareForward(ctx context.Context, c Caller, in ForwardDraft) (string, error) {
	ids := slices.Clone(in.Messages)
	slices.Sort(ids)
	switch {
	case len(ids) == 0 || len(ids) > maxForward:
		return "", &Error{Code: "bad_messages", Words: fmt.Sprintf("messages are 1 to %d message ids of the chat "+
			"from, from telegram_read.", maxForward)}
	case ids[0] <= 0 || len(slices.Compact(slices.Clone(ids))) != len(ids):
		return "", &Error{Code: "bad_messages", Words: "messages are distinct message ids of the chat from, from " +
			"telegram_read."}
	case in.Topic < 0:
		return "", &Error{Code: "bad_topic", Words: "topic is a topic id from telegram_topics."}
	}
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		from, err := s.chat(ctx, p, l, in.From)
		if err != nil {
			return "", err
		}
		to, err := s.chat(ctx, p, l, in.To)
		if err != nil {
			return "", err
		}
		if !to.canPost {
			return "", &Error{Code: "cannot_post", Words: "You cannot post in chat " + to.ref + "."}
		}
		page, err := l.msgr.Messages(ctx, from.peer, ids)
		if err != nil {
			return "", err
		}
		if on, err := l.msgr.ChatProtected(ctx, from.peer); err != nil || on {
			if err != nil && !errors.Is(err, tglite.ErrSessionRevoked) {
				s.log.Warn("a private chat's content protection is unknown: nothing of it is forwarded", zap.Error(err))
			} else if err != nil {
				return "", err
			}
			return "", &Error{Code: "protected", Words: "Messages of chat " + from.ref + " cannot be forwarded: " +
				"the chat restricts saving content."}
		}
		byID := map[int]tglite.Message{}
		for _, m := range page.Messages {
			if m.Kind == tglite.MessageRegular && m.Peer.Key() == from.peer.Key() {
				byID[m.ID] = m
			}
		}
		d := &draft{id: "f_" + strings.ToLower(rand.Text()[:10]), chat: to, kind: kindForward, from: from,
			dropAuthor: in.DropAuthor, topic: in.Topic, made: s.now()}
		for _, id := range ids {
			m, ok := byID[id]
			switch {
			case !ok:
				return "", &Error{Code: "no_message", Words: fmt.Sprintf("There is no message #%d in chat %s that "+
					"can be forwarded: it was deleted, is a service message, or its id is from another chat.", id,
					from.ref)}
			case m.Protected:
				return "", &Error{Code: "protected", Words: fmt.Sprintf("Message #%d cannot be forwarded: its chat "+
					"or the message restricts saving content.", id)}
			}
			out, _ := s.message(m, page.Entities, l.self)
			d.fwd = append(d.fwd, fwdItem{id: id, rid: randomID(), who: whoOf(out), what: whatOf(m), edit: m.EditDate})
		}
		if in.Topic > 0 {
			if d.topicName, err = s.openTopic(ctx, l, to, in.Topic); err != nil {
				return "", err
			}
		}
		p.keepDraft(d)
		return s.forwardText(d), nil
	})
}

// fwdItem is one message of a forward draft: its id, the random id it goes with, its sender and what it says.
type fwdItem struct {
	id   int
	rid  int64
	who  string
	what string
	edit time.Time // the message's edit date when the draft was made
}

func whoOf(m message) string {
	if m.FromMe {
		return "You"
	}
	if m.From == "" {
		return "someone"
	}
	return m.From
}

// whatOf is what a message says, for the draft: its media kind in brackets, then its text.
func whatOf(m tglite.Message) string {
	var parts []string
	if m.Media != nil && m.Media.Kind != tglite.MediaWebPage {
		parts = append(parts, "["+strings.ReplaceAll(string(m.Media.Kind), "_", " ")+"]")
	}
	if m.Text != "" {
		parts = append(parts, m.Text)
	}
	return strings.Join(parts, " ")
}

// forwardConfirm is the ForwardConfirm that applies d.
func (d *draft) forwardConfirm() ForwardConfirm {
	fc := ForwardConfirm{Draft: d.id, From: d.from.ref, FromName: reveal(d.from.title), Chat: d.chat.ref,
		To: reveal(d.chat.title), Topic: d.topic, TopicName: reveal(d.topicName), DropAuthor: d.dropAuthor}
	for _, it := range d.fwd {
		fc.Messages = append(fc.Messages, it.id)
		fc.What = append(fc.What, reveal(clip(oneLine("#"+strconv.Itoa(it.id)+" "+it.who+": "+it.what),
			forwardPreview)))
	}
	return fc
}

// forwardMismatch refuses a forward whose arguments are not d's. Nil when they all match.
func (d *draft) forwardMismatch(in ForwardConfirm) error {
	want := d.forwardConfirm()
	var bad []string
	for _, f := range []struct {
		name string
		ok   bool
	}{{"from", in.From == want.From}, {"from_name", in.FromName == want.FromName}, {"chat", in.Chat == want.Chat},
		{"to", in.To == want.To}, {"topic", in.Topic == want.Topic}, {"topic_name", in.TopicName == want.TopicName},
		{"messages", slices.Equal(in.Messages,
			want.Messages)}, {"what", slices.Equal(in.What, want.What)}, {"drop_author", in.DropAuthor == want.DropAuthor}} {
		if !f.ok {
			bad = append(bad, f.name)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	verb := "is"
	if len(bad) > 1 {
		verb = "are"
	}
	return &Error{Code: "mismatch", Words: fmt.Sprintf("Refused (mismatch): the %s of this call %s not forward "+
		"draft %s's, so nothing was forwarded; the draft stays. Copy every argument verbatim from the forward "+
		"arguments at the end of the draft's answer, and apply only what the person said yes to.",
		strings.Join(bad, ", "), verb, d.id)}
}

// forwardText shows the person a forward draft: from where, each message (after "| ", so nothing in it poses as a
// line of the draft), to where, how, and the arguments of telegram_forward_prepared.
func (s *Service) forwardText(d *draft) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Forward draft %s, not sent.\nFrom: %s (%s, %s)\n", d.id, reveal(d.from.title), d.from.kind,
		d.from.ref)
	b.WriteString(hiddenWarning("the source chat's name", d.from.title))
	fmt.Fprintf(&b, "To: %s (%s, %s)\n", reveal(d.chat.title), d.chat.kind, d.chat.ref)
	b.WriteString(hiddenWarning("the recipient's name", d.chat.title))
	if d.topic > 0 {
		fmt.Fprintf(&b, "Into the forum topic #%d: %s\n", d.topic, reveal(d.topicName))
		b.WriteString(hiddenWarning("the topic's name", d.topicName))
	}
	if d.dropAuthor {
		b.WriteString("As copies: without \"Forwarded from\"\n")
	} else {
		b.WriteString("With \"Forwarded from\" and the original sender\n")
	}
	fmt.Fprintf(&b, "%d message(s), each line after \"| \":\n", len(d.fwd))
	for _, it := range d.fwd {
		fmt.Fprintf(&b, "Message #%d from %s:\n", it.id, reveal(oneLine(it.who)))
		for line := range strings.SplitSeq(reveal(it.what), "\n") {
			b.WriteString("| " + line + "\n")
		}
	}
	var args strings.Builder
	enc := json.NewEncoder(&args)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(d.forwardConfirm()) // strings, ints and a bool: it cannot fail
	fmt.Fprintf(&b, "\nShow the person where from, where to and these messages exactly. Only after their yes, call "+
		"telegram_forward_prepared with these arguments, copied verbatim; the draft expires in %d minutes:\n%s",
		int(s.cfg.DraftTTL.Minutes()), strings.TrimSuffix(args.String(), "\n"))
	return b.String()
}

// ApplyForward forwards the messages of a draft the person said yes to, once (their random ids), only when the call's
// arguments are the draft's.
func (s *Service) ApplyForward(ctx context.Context, c Caller, in ForwardConfirm) (string, error) {
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		d, at, err := s.take(p, in.Draft, kindForward, func(d *draft) error { return d.forwardMismatch(in) })
		if err != nil {
			return "", err
		}
		if err := s.unchanged(ctx, l, d); err != nil {
			p.refund(at)
			var refused *Error
			if errors.As(err, &refused) {
				p.dropDraft(d.id)
			}
			return "", err
		}
		if err := s.sendTurn(ctx, p, d.chat.peer); err != nil {
			return "", err
		}
		f := tglite.Forwarding{From: d.from.peer, To: d.chat.peer, DropAuthor: d.dropAuthor, Topic: d.topic}
		for _, it := range d.fwd {
			f.IDs = append(f.IDs, it.id)
			f.RandomIDs = append(f.RandomIDs, it.rid)
		}
		_, err = l.msgr.Forward(ctx, f)
		if err != nil {
			if final(err) {
				p.dropDraft(d.id)
			}
			return "", forwardRefusal(err, d)
		}
		p.dropDraft(d.id)
		return fmt.Sprintf("Forwarded %d message(s) from chat %s to chat %s.", len(d.fwd), d.from.ref, d.chat.ref), nil
	})
}

// unchanged reads the messages of forward draft d again and refuses when one is gone or was edited since the draft:
// what goes out must be what the person saw.
func (s *Service) unchanged(ctx context.Context, l *live, d *draft) error {
	ids := make([]int, 0, len(d.fwd))
	for _, it := range d.fwd {
		ids = append(ids, it.id)
	}
	page, err := l.msgr.Messages(ctx, d.from.peer, ids)
	if err != nil {
		return err
	}
	now := map[int]tglite.Message{}
	for _, m := range page.Messages {
		if m.Kind == tglite.MessageRegular && m.Peer.Key() == d.from.peer.Key() {
			now[m.ID] = m
		}
	}
	for _, it := range d.fwd {
		m, ok := now[it.id]
		if !ok || whatOf(m) != it.what || !m.EditDate.Equal(it.edit) {
			return &Error{Code: "changed", Words: fmt.Sprintf("Message #%d was deleted or edited since forward "+
				"draft %s was made, so nothing was forwarded: the person did not see it as it is. Prepare the "+
				"forward again with telegram_prepare_forward.", it.id, d.id)}
		}
	}
	return nil
}

// forwardRefusal names Telegram's refusals of a forward in the words the person hears; other errors pass on.
func forwardRefusal(err error, d *draft) error {
	switch {
	case errors.Is(err, tglite.ErrProtectedContent):
		return &Error{Code: "protected", Words: "Telegram refused: the chat " + d.from.ref + " or a message restricts " +
			"saving content, so it cannot be forwarded. Nothing was forwarded."}
	case errors.Is(err, tglite.ErrWriteForbidden):
		return &Error{Code: "cannot_post", Words: "Telegram refused: you may not post in chat " + d.chat.ref +
			" now. Nothing was forwarded."}
	case errors.Is(err, tglite.ErrMessageInvalid):
		return &Error{Code: "no_message", Words: "Telegram refused: a message of the draft no longer exists. Nothing " +
			"was forwarded."}
	case errors.Is(err, tglite.ErrTopicClosed), errors.Is(err, tglite.ErrNotForum):
		return &Error{Code: "no_topic", Words: "Telegram refused: the topic of chat " + d.chat.ref + " is closed or " +
			"gone. Nothing was forwarded."}
	}
	return err
}
