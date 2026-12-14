package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/devXpro/telegram/pkg/tglite"
)

// editWindow is how long Telegram usually lets a message be edited (the config's edit_time_limit, 48 hours); Saved
// Messages have no limit. An older message only gets a warning in its draft: Telegram has the last word.
const editWindow = 48 * time.Hour

// EditDraft is an edit to prepare: telegram_prepare_edit.
type EditDraft struct {
	Chat    string // the chat's ref
	Message int    // the id of the person's own message, from telegram_read
	Text    string // its new text, or the new caption of its photo or file
}

// EditConfirm is what telegram_edit_prepared takes: an edit draft id and, copied verbatim from the draft's answer,
// what the person says yes to. The edit refuses unless they are the draft's.
type EditConfirm struct {
	Draft string `json:"draft"`
	// Chat is the chat's ref, To its name as the draft shows it.
	Chat string `json:"chat"`
	To   string `json:"to"`
	// Message is the id of the message edited, Old its text as the draft shows it: the approval dialog shows what is
	// overwritten.
	Message int    `json:"message"`
	Old     string `json:"old"`
	// Text is the new text as the draft shows it: an invisible character as ⟦U+…⟧, a literal ⟦ as ⟦U+27E6⟧.
	Text string `json:"text"`
}

// captioned are the media kinds whose caption the person may edit.
var captioned = map[tglite.MediaKind]bool{
	tglite.MediaPhoto: true, tglite.MediaVideo: true, tglite.MediaAudio: true, tglite.MediaVoice: true,
	tglite.MediaGIF: true, tglite.MediaFile: true,
}

// autoEntities are the entities Telegram finds in a plain text by itself: an edit keeps them.
var autoEntities = map[string]bool{
	"url": true, "email": true, "mention": true, "hashtag": true, "cashtag": true, "botCommand": true, "phone": true,
	"bankCard": true,
}

// PrepareEdit makes a draft of an edit of one of the person's own messages: its new text, or the new caption of its
// photo or file. Nothing changes until telegram_edit_prepared with the person's yes.
func (s *Service) PrepareEdit(ctx context.Context, c Caller, in EditDraft) (string, error) {
	switch {
	case in.Message <= 0:
		return "", &Error{Code: "bad_message", Words: "message is the id of one of your own messages, from telegram_read."}
	case hasTags(in.Text):
		return "", tagsRefused("The text")
	}
	text := strings.TrimSpace(in.Text) // Telegram trims a text's ends: the draft shows what it keeps
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		ch, err := s.chat(ctx, p, l, in.Chat)
		if err != nil {
			return "", err
		}
		m, err := s.ownMessage(ctx, l, ch, in.Message)
		if err != nil {
			return "", err
		}
		caption := m.Media != nil && m.Media.Kind != tglite.MediaWebPage
		limit, what := maxText, "A Telegram message"
		if caption {
			limit, what = maxCaption, "The caption of a photo or file"
		}
		switch {
		case !caption && text == "":
			return "", &Error{Code: "empty", Words: "The new text is empty. A text message cannot be emptied; to " +
				"take it back, delete it in Telegram."}
		case utf8.RuneCountInString(text) > limit:
			return "", &Error{Code: "too_long", Words: fmt.Sprintf("%s has at most %d characters.", what, limit)}
		case text == m.Text:
			return "", &Error{Code: "not_modified", Words: fmt.Sprintf("Message #%d already says exactly this: "+
				"there is nothing to edit.", m.ID)}
		}
		d := &draft{id: "e_" + strings.ToLower(rand.Text()[:10]), chat: ch, text: text, kind: kindEdit, msg: m.ID, old: m.Text,
			oldEdit: m.EditDate, noPreview: m.Media == nil, made: s.now()}
		if m.Raw != nil {
			d.invert, _ = m.Raw.Bool("invert_media")
		}
		p.keepDraft(d)
		saved := ch.peer.Kind == tglite.PeerUser && ch.peer.ID == l.self.ID
		return s.editText(d, m, saved), nil
	})
}

// ownMessage reads message id of ch and refuses what the person cannot edit: another chat's message or none, a
// service message, someone else's, a forwarded one, media without a caption.
func (s *Service) ownMessage(ctx context.Context, l *live, ch *chat, id int) (tglite.Message, error) {
	page, err := l.msgr.Messages(ctx, ch.peer, []int{id})
	if err != nil {
		return tglite.Message{}, err
	}
	for _, m := range page.Messages {
		if m.ID != id || m.Kind == tglite.MessageEmpty || m.Peer.Key() != ch.peer.Key() {
			continue
		}
		switch {
		case m.Kind == tglite.MessageService:
			return m, &Error{Code: "not_editable", Words: fmt.Sprintf("Message #%d is a service message (someone "+
				"joined, a title changed…): it has no text to edit.", id)}
		case !m.Out:
			return m, &Error{Code: "not_yours", Words: fmt.Sprintf("Message #%d is not yours: only your own "+
				"messages (from_me in telegram_read) can be edited.", id)}
		case m.Forward != nil:
			return m, &Error{Code: "not_editable", Words: fmt.Sprintf("Message #%d is forwarded: Telegram does not "+
				"let forwarded messages be edited.", id)}
		case m.Media != nil && m.Media.Kind != tglite.MediaWebPage && !captioned[m.Media.Kind]:
			return m, &Error{Code: "not_editable", Words: fmt.Sprintf("Message #%d is a %s: only a text, or the "+
				"caption of a photo, video, audio, voice message, GIF or file, can be edited here.", id,
				strings.ReplaceAll(string(m.Media.Kind), "_", " "))}
		}
		return m, nil
	}
	return tglite.Message{}, &Error{Code: "no_message", Words: fmt.Sprintf("There is no message #%d in chat %s: it "+
		"was deleted, or its id is from another chat. Take the id from telegram_read of this chat.", id, ch.ref)}
}

// editConfirm is the EditConfirm that applies d.
func (d *draft) editConfirm() EditConfirm {
	return EditConfirm{Draft: d.id, Chat: d.chat.ref, To: reveal(d.chat.title), Message: d.msg, Old: reveal(d.old),
		Text: reveal(d.text)}
}

// editMismatch refuses an edit whose arguments are not d's. Nil when they all match.
func (d *draft) editMismatch(in EditConfirm) error {
	want := d.editConfirm()
	var bad []string
	if in.Chat != want.Chat {
		bad = append(bad, "chat")
	}
	if in.To != want.To {
		bad = append(bad, "to")
	}
	if in.Message != want.Message {
		bad = append(bad, "message")
	}
	if in.Old != want.Old {
		bad = append(bad, "old")
	}
	if in.Text != want.Text {
		bad = append(bad, "text")
	}
	if len(bad) == 0 {
		return nil
	}
	verb := "is"
	if len(bad) > 1 {
		verb = "are"
	}
	words := fmt.Sprintf("Refused (mismatch): the %s of this call %s not edit draft %s's, so nothing was changed; "+
		"the draft stays. Copy chat, to, message, old and text verbatim from the edit arguments at the end of the draft's "+
		"answer, and apply only what the person said yes to.", strings.Join(bad, ", "), verb, d.id)
	if in.Text != want.Text && in.Text == d.text {
		words += " The text was given with its raw characters: give it as the draft shows it, with its ⟦U+…⟧ escapes."
	}
	return &Error{Code: "mismatch", Words: words}
}

// editText shows the person an edit draft: the chat, the message, its old and new text exactly, what the edit loses,
// and the arguments of telegram_edit_prepared.
func (s *Service) editText(d *draft, m tglite.Message, saved bool) string {
	ch := d.chat
	var b strings.Builder
	fmt.Fprintf(&b, "Edit draft %s, not applied.\nChat: %s (%s, %s)\n", d.id, reveal(ch.title), ch.kind, ch.ref)
	b.WriteString(hiddenWarning("the chat's name", ch.title))
	what := "text"
	if m.Media == nil || m.Media.Kind == tglite.MediaWebPage {
		fmt.Fprintf(&b, "Message #%d, sent %s\n", m.ID, s.clock(m.Date))
	} else {
		what = "caption"
		fmt.Fprintf(&b, "Message #%d (a %s), sent %s: its caption is edited, the %s stays\n", m.ID,
			strings.ReplaceAll(string(m.Media.Kind), "_", " "), s.clock(m.Date), m.Media.Kind)
	}
	if !saved && ch.kind != KindChannel && s.now().Sub(m.Date) > editWindow {
		b.WriteString("Warning: the message is older than 48 hours. Telegram usually allows edits for 48 hours " +
			"only, so it may refuse this one.\n")
	}
	if n := formatted(m.Entities); n > 0 {
		fmt.Fprintf(&b, "Warning: the old %s has formatting (%d span(s): bold, links, quotes…). The new %s goes out "+
			"as plain text, so that formatting is lost.\n", what, n, what)
	}
	switch {
	case d.noPreview:
		b.WriteString("Link preview: none, as the message has none now: a link in the new text gets none either\n")
	case m.Media != nil && m.Media.Kind == tglite.MediaWebPage:
		b.WriteString("Link preview: Telegram makes it again from the first link of the new text\n")
	}
	if m.Text == "" {
		b.WriteString("Old " + what + ": none\n")
	} else {
		b.WriteString(hiddenWarning("the old "+what, m.Text))
		b.WriteString("Old " + what + ":\n" + reveal(m.Text) + "\n")
	}
	if d.text == "" {
		b.WriteString("\nNew " + what + ": none, the caption is removed\n\n")
	} else {
		b.WriteString(hiddenWarning("the new "+what, d.text))
		b.WriteString("\nNew " + what + ":\n" + reveal(d.text) + "\n\n")
	}
	fmt.Fprintf(&b, "Show the person this chat, message, old and new %s exactly. Only after their yes, call "+
		"telegram_edit_prepared with these arguments, copied verbatim (the text as shown here, with its ⟦U+…⟧ "+
		"escapes); the draft expires in %d minutes:\n%s", what, int(s.cfg.DraftTTL.Minutes()), editArgs(d))
	return b.String()
}

// formatted counts the spans of ents an edit in plain text loses: all but those Telegram finds by itself.
func formatted(ents []tglite.Entity) int {
	n := 0
	for _, e := range ents {
		if !autoEntities[e.Type] {
			n++
		}
	}
	return n
}

// editArgs is d's EditConfirm as one line of JSON, the arguments of telegram_edit_prepared.
func editArgs(d *draft) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(d.editConfirm()) // strings and an int only: it cannot fail
	return strings.TrimSuffix(b.String(), "\n")
}

// ApplyEdit applies an edit draft the person said yes to, once, and only when the call's chat, message and text are
// the draft's. The message is read again first: an edit made elsewhere since the draft is never overwritten.
func (s *Service) ApplyEdit(ctx context.Context, c Caller, in EditConfirm) (string, error) {
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		d, at, err := s.take(p, in.Draft, kindEdit, func(d *draft) error { return d.editMismatch(in) })
		if err != nil {
			return "", err
		}
		m, err := s.ownMessage(ctx, l, d.chat, d.msg)
		if err != nil {
			p.refund(at)
			var refused *Error
			if errors.As(err, &refused) {
				p.dropDraft(d.id) // the message is gone, or no longer the person's to edit
			}
			return "", err
		}
		switch {
		case m.Text == d.text:
			p.refund(at)
			p.dropDraft(d.id)
			return fmt.Sprintf("Message #%d in chat %s already says this: edit draft %s was applied before.", d.msg,
				d.chat.ref, d.id), nil
		case m.Text != d.old || !m.EditDate.Equal(d.oldEdit):
			p.refund(at)
			p.dropDraft(d.id)
			return "", &Error{Code: "changed", Words: fmt.Sprintf("Message #%d was changed since edit draft %s was "+
				"made (edited in another app?), so nothing was changed now: the person did not see it as it is. "+
				"Prepare the edit again with telegram_prepare_edit.", d.msg, d.id)}
		}
		// Telegram has no conditional edit: a change made between this read and the edit is overwritten.
		if err := s.sendTurn(ctx, p, d.chat.peer); err != nil {
			return "", err
		}
		err = l.msgr.Edit(ctx, d.chat.peer, d.msg, tglite.Edit{Text: d.text, NoPreview: d.noPreview,
			InvertMedia: d.invert})
		if errors.Is(err, tglite.ErrNotModified) {
			err = nil
		}
		if err != nil {
			if final(err) {
				p.dropDraft(d.id)
			}
			return "", editRefusal(err, d)
		}
		p.dropDraft(d.id)
		return "Edited message #" + strconv.Itoa(d.msg) + " in chat " + d.chat.ref + ".", nil
	})
}

// editRefusal names Telegram's refusals of an edit in the words the person hears; other errors pass on.
func editRefusal(err error, d *draft) error {
	n := "#" + strconv.Itoa(d.msg)
	var words, code string
	switch {
	case errors.Is(err, tglite.ErrEditExpired):
		code, words = "edit_expired", "Telegram refused: the time to edit message "+n+" is over (Telegram allows "+
			"edits for 48 hours, except in Saved Messages). Nothing was changed; send a new message instead."
	case errors.Is(err, tglite.ErrNotAuthor):
		code, words = "not_yours", "Telegram refused: message "+n+" is not yours to edit. Nothing was changed."
	case errors.Is(err, tglite.ErrMessageInvalid):
		code, words = "no_message", "Telegram refused: message "+n+" no longer exists or cannot be edited. Nothing "+
			"was changed."
	case errors.Is(err, tglite.ErrWriteForbidden):
		code, words = "cannot_edit", "Telegram refused: you may not edit messages in chat "+d.chat.ref+" now (the "+
			"chat restricts you, or you left it). Nothing was changed."
	case errors.Is(err, tglite.ErrContentRejected):
		code, words = "content_rejected", "Telegram refused the new text of message "+n+" (too long or empty for "+
			"it). Nothing was changed."
	default:
		return err
	}
	return &Error{Code: code, Words: words}
}
