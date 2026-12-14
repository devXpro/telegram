package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/devXpro/telegram/pkg/tglite"
)

// DeleteDraft is a deletion to prepare: telegram_prepare_delete.
type DeleteDraft struct {
	Chat    string // the chat's ref
	Message int    // the id of the person's own message, from telegram_read
	// ForEveryone deletes it for everyone in the chat; false only for the person (not in a supergroup or channel).
	ForEveryone bool
}

// DeleteConfirm is what telegram_delete_prepared takes: a deletion draft id and, copied verbatim from the draft's
// answer, what the person says yes to: the chat, the message, its text and for whom.
type DeleteConfirm struct {
	Draft   string `json:"draft"`
	Chat    string `json:"chat"`
	To      string `json:"to"`
	Message int    `json:"message"`
	// Text is the message's text as the draft shows it: what is deleted.
	Text        string `json:"text"`
	ForEveryone bool   `json:"for_everyone"`
}

// PrepareDelete makes a draft of the deletion of one of the person's own messages, for everyone or only for them.
// Nothing is deleted until telegram_delete_prepared with the person's yes.
func (s *Service) PrepareDelete(ctx context.Context, c Caller, in DeleteDraft) (string, error) {
	if in.Message <= 0 {
		return "", &Error{Code: "bad_message", Words: "message is the id of one of your own messages, from telegram_read."}
	}
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		ch, err := s.chat(ctx, p, l, in.Chat)
		if err != nil {
			return "", err
		}
		m, err := s.deletable(ctx, l, ch, in.Message)
		if err != nil {
			return "", err
		}
		saved := isMe(ch.peer, l.self)
		if !in.ForEveryone && ch.peer.Kind == tglite.PeerChannel {
			return "", &Error{Code: "only_for_everyone", Words: fmt.Sprintf("In chat %s (a supergroup or channel) "+
				"a message is deleted for everyone or not at all: prepare it with for_everyone true.", ch.ref)}
		}
		d := &draft{id: "x_" + strings.ToLower(rand.Text()[:10]), chat: ch, kind: kindDelete, msg: m.ID,
			old: m.Text, oldEdit: m.EditDate, everyone: in.ForEveryone || saved, made: s.now()}
		p.keepDraft(d)
		return s.deleteText(d, m, saved), nil
	})
}

// deletable reads message id of ch and refuses what the person cannot delete here: none there, a service message,
// someone else's.
func (s *Service) deletable(ctx context.Context, l *live, ch *chat, id int) (tglite.Message, error) {
	m, _, err := s.inChat(ctx, l, ch, id)
	if err != nil {
		return m, err
	}
	switch {
	case m.Kind != tglite.MessageRegular:
		return m, &Error{Code: "not_deletable", Words: fmt.Sprintf("Message #%d is a service message: only your "+
			"own messages are deleted here.", id)}
	case !m.Out:
		return m, &Error{Code: "not_yours", Words: fmt.Sprintf("Message #%d is not yours: only your own messages "+
			"(from_me in telegram_read) can be deleted.", id)}
	}
	return m, nil
}

// deleteConfirm is the DeleteConfirm that applies d.
func (d *draft) deleteConfirm() DeleteConfirm {
	return DeleteConfirm{Draft: d.id, Chat: d.chat.ref, To: reveal(d.chat.title), Message: d.msg, Text: reveal(d.old),
		ForEveryone: d.everyone}
}

// deleteMismatch refuses a deletion whose arguments are not d's. Nil when they all match.
func (d *draft) deleteMismatch(in DeleteConfirm) error {
	want := d.deleteConfirm()
	var bad []string
	for _, f := range []struct {
		name string
		ok   bool
	}{{"chat", in.Chat == want.Chat}, {"to", in.To == want.To}, {"message", in.Message == want.Message},
		{"text", in.Text == want.Text}, {"for_everyone", in.ForEveryone == want.ForEveryone}} {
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
	return &Error{Code: "mismatch", Words: fmt.Sprintf("Refused (mismatch): the %s of this call %s not deletion "+
		"draft %s's, so nothing was deleted; the draft stays. Copy chat, to, message, text and for_everyone "+
		"verbatim from the deletion arguments at the end of the draft's answer, and apply only what the person said "+
		"yes to.", strings.Join(bad, ", "), verb, d.id)}
}

// deleteText shows the person a deletion draft: the chat, the message, its text, for whom, and the arguments of
// telegram_delete_prepared.
func (s *Service) deleteText(d *draft, m tglite.Message, saved bool) string {
	ch := d.chat
	var b strings.Builder
	fmt.Fprintf(&b, "Deletion draft %s, not applied.\nChat: %s (%s, %s)\n", d.id, reveal(ch.title), ch.kind, ch.ref)
	b.WriteString(hiddenWarning("the chat's name", ch.title))
	fmt.Fprintf(&b, "Message #%d, sent %s", m.ID, s.clock(m.Date))
	if m.Media != nil && m.Media.Kind != tglite.MediaWebPage {
		fmt.Fprintf(&b, ", with a %s", strings.ReplaceAll(string(m.Media.Kind), "_", " "))
	}
	b.WriteString("\n")
	switch {
	case saved:
		b.WriteString("Deleted from your Saved Messages, for good.\n")
	case d.everyone:
		b.WriteString("Deleted for everyone: nobody in the chat sees it any more. It cannot be undone.\n")
		if ch.peer.Kind == tglite.PeerChat && s.now().Sub(m.Date) > editWindow {
			b.WriteString("Warning: the message is older than 48 hours. In a basic group Telegram may then delete it " +
				"only for you, or refuse.\n")
		}
	default:
		b.WriteString("Deleted only for you: the others in the chat still see it. It cannot be undone.\n")
	}
	if m.Text == "" {
		b.WriteString("Text: none\n\n")
	} else {
		b.WriteString(hiddenWarning("the text", m.Text))
		b.WriteString("Text:\n" + reveal(m.Text) + "\n\n")
	}
	var args strings.Builder
	enc := json.NewEncoder(&args)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(d.deleteConfirm()) // strings, an int and a bool: it cannot fail
	fmt.Fprintf(&b, "Show the person this chat, message, text and for whom exactly. Only after their yes, call "+
		"telegram_delete_prepared with these arguments, copied verbatim (the text as shown here, with its ⟦U+…⟧ "+
		"escapes); the draft expires in %d minutes:\n%s", int(s.cfg.DraftTTL.Minutes()),
		strings.TrimSuffix(args.String(), "\n"))
	return b.String()
}

// ApplyDelete deletes a message the person said yes to, once, only when the call's arguments are the draft's. The
// message is read again first: one changed since the draft is not deleted; one already gone counts as done.
func (s *Service) ApplyDelete(ctx context.Context, c Caller, in DeleteConfirm) (string, error) {
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		d, at, err := s.take(p, in.Draft, kindDelete, func(d *draft) error { return d.deleteMismatch(in) })
		if err != nil {
			return "", err
		}
		n := "#" + strconv.Itoa(d.msg)
		m, err := s.deletable(ctx, l, d.chat, d.msg)
		var refused *Error
		switch {
		case errors.As(err, &refused) && refused.Code == "no_message":
			p.refund(at)
			p.dropDraft(d.id)
			return "Message " + n + " in chat " + d.chat.ref + " is already gone: nothing to delete.", nil
		case err != nil:
			p.refund(at)
			if errors.As(err, &refused) {
				p.dropDraft(d.id)
			}
			return "", err
		case m.Text != d.old || !m.EditDate.Equal(d.oldEdit):
			p.refund(at)
			p.dropDraft(d.id)
			return "", &Error{Code: "changed", Words: "Message " + n + " was edited since deletion draft " + d.id +
				" was made, so nothing was deleted: the person did not see it as it is. Prepare the deletion again " +
				"with telegram_prepare_delete."}
		}
		if err := s.sendTurn(ctx, p, d.chat.peer); err != nil {
			return "", err
		}
		err = l.msgr.Delete(ctx, d.chat.peer, []int{d.msg}, d.everyone)
		switch {
		case errors.Is(err, tglite.ErrDeleteForbidden):
			p.dropDraft(d.id)
			return "", &Error{Code: "cannot_delete", Words: "Telegram refused to delete message " + n + " for " +
				"everyone: it does not allow it now (in a group the time to delete for everyone may be over). " +
				"Nothing was deleted; deleting it only for you may still work."}
		case err != nil:
			if final(err) {
				p.dropDraft(d.id)
			}
			return "", err
		}
		p.dropDraft(d.id)
		whom := "only for you"
		if d.everyone {
			whom = "for everyone"
		}
		return "Deleted message " + n + " in chat " + d.chat.ref + " " + whom + ".", nil
	})
}
