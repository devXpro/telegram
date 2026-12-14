package core

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/devXpro/telegram/pkg/tglite"
)

// maxTopics bounds telegram_topics: the most recently active topics of a forum.
const maxTopics = 100

// generalTopic is the id of a forum's General topic: its messages have no topic, and a message goes there without
// one.
const generalTopic = 1

// openTopic finds forum topic id of ch and returns its title: refused when ch is no forum, has no such topic, or the
// topic is closed.
func (s *Service) openTopic(ctx context.Context, l *live, ch *chat, id int) (string, error) {
	if id == generalTopic {
		return "", &Error{Code: "general_topic", Words: "Topic #1 is the General topic of the forum: write there " +
			"without a topic."}
	}
	topics, err := s.topics(ctx, l, ch)
	if err != nil {
		return "", err
	}
	for _, t := range topics {
		if t.ID != id {
			continue
		}
		if t.Closed {
			return "", &Error{Code: "topic_closed", Words: fmt.Sprintf("Topic #%d of chat %s is closed: nobody "+
				"can write in it.", id, ch.ref)}
		}
		return t.Title, nil
	}
	return "", &Error{Code: "no_topic", Words: fmt.Sprintf("Chat %s has no open topic #%d. List its topics with "+
		"telegram_topics.", ch.ref, id)}
}

// topics lists ch's forum topics; refused when ch is no forum group.
func (s *Service) topics(ctx context.Context, l *live, ch *chat) ([]tglite.Topic, error) {
	if ch.kind != KindGroup || ch.peer.Kind != tglite.PeerChannel {
		return nil, notForum(ch)
	}
	topics, err := l.msgr.Topics(ctx, ch.peer, maxTopics)
	if errors.Is(err, tglite.ErrNotForum) {
		return nil, notForum(ch)
	}
	return topics, err
}

func notForum(ch *chat) error {
	return &Error{Code: "not_forum", Words: "Chat " + ch.ref + " has no topics: it is not a forum group."}
}

// topicOut is a forum topic in the answer of telegram_topics. Its title is written by others.
type topicOut struct {
	ID      int    `json:"id"`
	Title   string `json:"title"`
	General bool   `json:"general,omitempty"` // written into without a topic
	Unread  int    `json:"unread,omitempty"`
	Closed  bool   `json:"closed,omitempty"`
	Pinned  bool   `json:"pinned,omitempty"`
}

// Topics lists the topics of a forum group: their ids are what telegram_prepare_message and
// telegram_prepare_forward take as topic.
func (s *Service) Topics(ctx context.Context, c Caller, ref string) (string, error) {
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		ch, err := s.chat(ctx, p, l, ref)
		if err != nil {
			return "", err
		}
		topics, err := s.topics(ctx, l, ch)
		if err != nil {
			return "", err
		}
		head := struct {
			Chat  chatRef `json:"chat"`
			Order string  `json:"order"`
			Note  string  `json:"note"`
		}{Chat: chatRef{Ref: ch.ref, Kind: ch.kind, Title: ch.title}, Order: "latest activity first",
			Note: "a topic's id is what telegram_prepare_message and telegram_prepare_forward take as topic; " +
				"a message's topic in telegram_read is the same id; the General topic is written into without one"}
		items := make([]topicOut, 0, len(topics))
		for _, t := range topics {
			items = append(items, topicOut{ID: t.ID, Title: oneLine(t.Title), General: t.ID == generalTopic,
				Unread: t.Unread, Closed: t.Closed, Pinned: t.Pinned})
		}
		return listing(head, "topics", items), nil
	})
}

// Pin pins a message of one of the person's chats for everyone in it, or unpins it, at once (their approval of the
// call is their yes); silently unless notify.
func (s *Service) Pin(ctx context.Context, c Caller, ref string, id int, unpin, notify bool) (string, error) {
	if id <= 0 {
		return "", &Error{Code: "bad_message", Words: "message is a message id from telegram_read."}
	}
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		ch, err := s.chat(ctx, p, l, ref)
		if err != nil {
			return "", err
		}
		m, ent, err := s.inChat(ctx, l, ch, id)
		if err != nil {
			return "", err
		}
		if m.Kind != tglite.MessageRegular {
			return "", &Error{Code: "not_pinnable", Words: fmt.Sprintf("Message #%d is a service message: it "+
				"cannot be pinned.", id)}
		}
		at, err := s.reactionTurn(p)
		if err != nil {
			return "", err
		}
		if err := s.sendTurn(ctx, p, ch.peer); err != nil {
			p.giveBackReaction(at)
			return "", err
		}
		done := "pinned"
		if unpin {
			done = "unpinned"
		}
		err = l.msgr.Pin(ctx, ch.peer, id, unpin, !notify)
		switch {
		case errors.Is(err, tglite.ErrNotModified):
			p.giveBackReaction(at)
			done = "unchanged: the message was already " + done
		case errors.Is(err, tglite.ErrWriteForbidden):
			p.giveBackReaction(at)
			return "", &Error{Code: "cannot_pin", Words: "Telegram refused: you may not pin messages in chat " +
				ch.ref + " (pinning needs that right in a group or channel). Nothing changed."}
		case errors.Is(err, tglite.ErrMessageInvalid):
			p.giveBackReaction(at)
			return "", &Error{Code: "no_message", Words: "Telegram refused: message #" + strconv.Itoa(id) +
				" no longer exists. Nothing changed."}
		case err != nil:
			return "", err
		}
		out, _ := s.message(m, ent, l.self)
		ans := struct {
			Done    string  `json:"done"`
			Notify  bool    `json:"notified"`
			Chat    chatRef `json:"chat"`
			Message int     `json:"message"`
			FromMe  bool    `json:"from_me,omitempty"`
			From    string  `json:"from,omitempty"`
			Text    string  `json:"text,omitempty"`
		}{Done: done, Notify: notify && !unpin, Chat: chatRef{Ref: ch.ref, Kind: ch.kind, Title: ch.title},
			Message: id, FromMe: out.FromMe, From: out.From, Text: clip(out.Text, previewRunes)}
		return encode(ans), nil
	})
}
