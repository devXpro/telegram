package core

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tglite"
)

// maxEmojiRunes bounds a reaction: the longest standard emoji sequence is well below it.
const maxEmojiRunes = 16

// readMarks is the other side's read mark of ch (read_outbox_max_id), fresh, and the words that explain the read
// field of telegram_read; "" when ch has none to show (Saved Messages, a channel) or Telegram did not say. Only a
// session that ended is an error: the messages are worth more than their marks.
func (s *Service) readMarks(ctx context.Context, l *live, ch *chat) (int, string, error) {
	if ch.kind == KindChannel || isMe(ch.peer, l.self) {
		return 0, "", nil
	}
	d, err := l.msgr.PeerDialog(ctx, ch.peer)
	switch {
	case errors.Is(err, tglite.ErrSessionRevoked):
		return 0, "", err
	case err != nil:
		s.log.Info("a chat's read marks are not shown", zap.Error(err))
		return 0, "", nil
	case ch.kind == KindGroup:
		return d.ReadOutboxMaxID, "read on your messages: true once at least one member read it; " +
			"telegram_read_status says who and when", nil
	}
	return d.ReadOutboxMaxID, "read on your messages: true once the other side read it; telegram_read_status " +
		"says when", nil
}

// inChat reads message id of ch: refused when there is none there (deleted, or an id of another chat).
func (s *Service) inChat(ctx context.Context, l *live, ch *chat, id int) (tglite.Message, tglite.Entities, error) {
	page, err := l.msgr.Messages(ctx, ch.peer, []int{id})
	if err != nil {
		return tglite.Message{}, tglite.Entities{}, err
	}
	for _, m := range page.Messages {
		if m.ID == id && m.Kind != tglite.MessageEmpty && m.Peer.Key() == ch.peer.Key() {
			return m, page.Entities, nil
		}
	}
	return tglite.Message{}, tglite.Entities{}, &Error{Code: "no_message", Words: fmt.Sprintf("There is no message "+
		"#%d in chat %s: it was deleted, or its id is from another chat. Take the id from telegram_read of this "+
		"chat.", id, ch.ref)}
}

// readerOut is a member of a group who read the person's message.
type readerOut struct {
	Name string `json:"name"`
	Ref  string `json:"ref"`
	Time string `json:"time"`
}

// ReadStatus says whether the other side read one of the person's own messages: in a private chat when (if their
// privacy settings show it, for 7 days), in a small group who and when (up to 100 members, for 7 days).
func (s *Service) ReadStatus(ctx context.Context, c Caller, ref string, id int) (string, error) {
	if id <= 0 {
		return "", &Error{Code: "bad_message", Words: "message is the id of one of your own messages, from telegram_read."}
	}
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		ch, err := s.chat(ctx, p, l, ref)
		if err != nil {
			return "", err
		}
		switch {
		case isMe(ch.peer, l.self):
			return "", &Error{Code: "no_read_status", Words: "Saved Messages are yours alone: nobody else reads them."}
		case ch.kind == KindChannel:
			return "", &Error{Code: "no_read_status", Words: "A channel shows how many viewed a post, not who read it."}
		}
		m, _, err := s.inChat(ctx, l, ch, id)
		if err != nil {
			return "", err
		}
		if !m.Out || m.Kind != tglite.MessageRegular {
			return "", &Error{Code: "not_yours", Words: fmt.Sprintf("Message #%d is not yours: read status is "+
				"shown for your own messages only (from_me in telegram_read).", id)}
		}
		d, err := l.msgr.PeerDialog(ctx, ch.peer)
		if err != nil {
			return "", err
		}
		ans := struct {
			Chat    chatRef     `json:"chat"`
			Message int         `json:"message"`
			Sent    string      `json:"sent"`
			Read    bool        `json:"read"`
			ReadAt  string      `json:"read_at,omitempty"`
			Readers []readerOut `json:"readers,omitempty"`
			Note    string      `json:"note,omitempty"`
		}{Chat: chatRef{Ref: ch.ref, Kind: ch.kind, Title: ch.title}, Message: id, Sent: s.clock(m.Date),
			Read: id <= d.ReadOutboxMaxID}
		switch ch.kind {
		case KindGroup:
			readers, ent, err := l.msgr.ReadParticipants(ctx, ch.peer, id)
			switch {
			case errors.Is(err, tglite.ErrChatTooBig):
				ans.Note = "The group is too big for Telegram to say who read it (over 100 members): read says " +
					"whether anyone did."
			case errors.Is(err, tglite.ErrReadTooOld):
				ans.Note = "Telegram says who read a message for 7 days only: read says whether anyone did."
			case errors.Is(err, tglite.ErrSessionRevoked):
				return "", err
			case err != nil:
				s.log.Info("who read a message is not shown", zap.Error(err))
				ans.Note = "Telegram did not say who read it just now (try again later): read says whether anyone did."
			default:
				for _, r := range readers {
					ans.Readers = append(ans.Readers, readerOut{Name: peerName(ent, r.User, l.self),
						Ref: r.User.Ref(), Time: s.clock(r.Date)})
				}
				ans.Read = ans.Read || len(readers) > 0
				if len(readers) == 0 {
					ans.Note = "Nobody of the group read it yet, or those who did hide their read times."
				}
			}
		case KindPerson:
			if !ans.Read {
				break
			}
			at, err := l.msgr.OutboxReadDate(ctx, ch.peer, id)
			switch {
			case errors.Is(err, tglite.ErrReadDateHidden):
				ans.Note = "Read, but the time is hidden: they, or you, hide read times (Telegram: Privacy, Last " +
					"Seen; showing it may need Telegram Premium)."
			case errors.Is(err, tglite.ErrReadTooOld):
				ans.Note = "Read; Telegram keeps the read time for 7 days only."
			case errors.Is(err, tglite.ErrNotReadYet): // read since the mark was read? the fresher answer wins
				ans.Read = false
			case errors.Is(err, tglite.ErrSessionRevoked):
				return "", err
			case err != nil:
				s.log.Info("a read time is not shown", zap.Error(err))
				ans.Note = "Read; Telegram did not give the time just now (try again later)."
			default:
				ans.ReadAt = s.clock(at)
			}
		}
		return encode(ans), nil
	})
}

// React sets the person's reaction to a message of one of their chats, at once (their approval of the call is their
// yes): a standard emoji, replacing the reaction they had; "" takes it away.
func (s *Service) React(ctx context.Context, c Caller, ref string, id int, emoji string) (string, error) {
	emoji = strings.TrimSpace(emoji)
	switch {
	case id <= 0:
		return "", &Error{Code: "bad_message", Words: "message is a message id from telegram_read."}
	case utf8.RuneCountInString(emoji) > maxEmojiRunes || strings.IndexFunc(emoji, func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r)
	}) >= 0:
		return "", &Error{Code: "bad_reaction", Words: "A reaction is one emoji, such as 👍 or ❤️."}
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
			return "", &Error{Code: "not_reactable", Words: fmt.Sprintf("Message #%d is a service message: it takes "+
				"no reactions.", id)}
		}
		at, err := s.reactionTurn(p)
		if err != nil {
			return "", err
		}
		// Reactions keep the same per-chat gap as sends and edits: one change in a chat a second at most.
		if err := s.sendTurn(ctx, p, ch.peer); err != nil {
			p.giveBackReaction(at)
			return "", err
		}
		err = l.msgr.React(ctx, ch.peer, id, emoji)
		done := "reaction set"
		if emoji == "" {
			done = "reaction taken away"
		}
		if errors.Is(err, tglite.ErrNotModified) {
			p.giveBackReaction(at)
			done, err = "unchanged: the message already had this reaction of yours", nil
		}
		if err != nil {
			p.giveBackReaction(at)
			return "", reactRefusal(err, ch, id)
		}
		out, _ := s.message(m, ent, l.self)
		ans := struct {
			Done    string  `json:"done"`
			Emoji   string  `json:"emoji,omitempty"`
			Chat    chatRef `json:"chat"`
			Message int     `json:"message"`
			FromMe  bool    `json:"from_me,omitempty"`
			From    string  `json:"from,omitempty"`
			Text    string  `json:"text,omitempty"`
		}{Done: done, Emoji: emoji, Chat: chatRef{Ref: ch.ref, Kind: ch.kind, Title: ch.title}, Message: id,
			FromMe: out.FromMe, From: out.From, Text: clip(out.Text, previewRunes)}
		return encode(ans), nil
	})
}

// reactionTurn counts a reaction against the person's hourly limit, or refuses it; at is the count, for
// giveBackReaction.
func (s *Service) reactionTurn(p *person) (at time.Time, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := s.now()
	p.reactions = recent(p.reactions, now)
	if len(p.reactions) >= s.cfg.ReactionsPerHour {
		return at, &Error{Code: "reaction_limit", Words: fmt.Sprintf("%d reactions and pins were made through the "+
			"assistant in the last hour, the most it allows. The next one can go in %d minutes.", s.cfg.ReactionsPerHour,
			int((time.Hour-now.Sub(p.reactions[0])).Minutes())+1)}
	}
	p.reactions = append(p.reactions, now)
	return now, nil
}

// giveBackReaction un-counts the reaction counted at at: it changed nothing.
func (p *person) giveBackReaction(at time.Time) {
	p.mu.Lock()
	p.reactions = forget(p.reactions, at)
	p.mu.Unlock()
}

// reactRefusal names Telegram's refusals of a reaction in the words the person hears; other errors pass on.
func reactRefusal(err error, ch *chat, id int) error {
	n := "#" + strconv.Itoa(id)
	switch {
	case errors.Is(err, tglite.ErrReactionInvalid):
		return &Error{Code: "reaction_not_allowed", Words: "Telegram refused this reaction in chat " + ch.ref +
			": the chat does not allow it (each chat picks its reactions; only standard emoji work here). " +
			"Nothing changed."}
	case errors.Is(err, tglite.ErrReactionsTooMany):
		return &Error{Code: "too_many_reactions", Words: "Message " + n + " has as many different reactions as it " +
			"may: choose one that is already on it. Nothing changed."}
	case errors.Is(err, tglite.ErrMessageInvalid):
		return &Error{Code: "no_message", Words: "Telegram refused: message " + n + " no longer exists or takes no " +
			"reactions. Nothing changed."}
	case errors.Is(err, tglite.ErrWriteForbidden):
		return &Error{Code: "cannot_react", Words: "Telegram refused: you may not react in chat " + ch.ref +
			" now. Nothing changed."}
	}
	return err
}
