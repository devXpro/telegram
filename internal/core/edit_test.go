package core_test

// Tests of editing the person's own sent messages: telegram_prepare_edit makes a draft that shows the old and the
// new text, telegram_edit_prepared applies it once, with the draft's own arguments, after the person's yes.

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/core"
	"github.com/devXpro/telegram/pkg/tglite/tglitetest"
	"github.com/devXpro/telegram/pkg/tl"
)

// prepareEdit makes an edit draft of message id of chat and returns its answer.
func (w *world) prepareEdit(chat string, id int, text string) string {
	w.t.Helper()
	out, err := w.svc.PrepareEdit(w.ctx(), w.c, core.EditDraft{Chat: chat, Message: id, Text: text})
	require.NoError(w.t, err)
	return out
}

// editRefused is the refusal code of an edit draft that is not made.
func (w *world) editRefused(chat string, id int, text string) (string, string) {
	w.t.Helper()
	_, err := w.svc.PrepareEdit(w.ctx(), w.c, core.EditDraft{Chat: chat, Message: id, Text: text})
	return refusal(w.t, err), err.Error()
}

func (w *world) applyEdit(draft string) string {
	w.t.Helper()
	out, err := w.svc.ApplyEdit(w.ctx(), w.c, editConfirm(w.t, draft))
	require.NoError(w.t, err)
	return out
}

// editConfirm is what the assistant passes to telegram_edit_prepared: the edit arguments on the last line of the
// edit draft's answer, copied as they are.
func editConfirm(t *testing.T, out string) core.EditConfirm {
	t.Helper()
	f := strings.Fields(out)
	require.GreaterOrEqual(t, len(f), 3)
	require.Equal(t, "Edit", f[0])
	var in core.EditConfirm
	require.NoError(t, json.Unmarshal([]byte(out[strings.LastIndexByte(out, '\n')+1:]), &in))
	require.Equal(t, strings.TrimSuffix(f[2], ","), in.Draft)
	return in
}

// own says text in the person's chat with Bob as the person, now.
func (w *world) own(text string, opts ...tglitetest.Msg) int {
	return w.fake.Say(w.a, w.bob.Peer(), nil, text, opts...)
}

// TestEditOwnMessage: the draft shows the chat, the message, its old and new text and the arguments; nothing changes
// until the edit is applied; then exactly the new text goes, as plain text, once.
func TestEditOwnMessage(t *testing.T) {
	w := newWorld(t)
	id := w.own("See you at 6")
	draft := w.prepareEdit(w.bobRef, id, "See you at 7")
	n := strconv.Itoa(id)
	require.True(t, strings.HasPrefix(draft, "Edit draft e_"), draft)
	require.Contains(t, draft, "not applied.\nChat: Bob Builder (person, "+w.bobRef+")\nMessage #"+n+", sent ")
	require.Contains(t, draft, "Old text:\nSee you at 6\n\nNew text:\nSee you at 7\n\n")
	require.NotContains(t, draft, "Warning")
	in := editConfirm(t, draft)
	require.Equal(t, core.EditConfirm{Draft: in.Draft, Chat: w.bobRef, To: "Bob Builder", Message: id,
		Old: "See you at 6", Text: "See you at 7"}, in)
	require.Contains(t, draft, "Link preview: none, as the message has none now")
	require.Empty(t, w.fake.Edits(), "a draft changes nothing")

	require.Equal(t, "Edited message #"+n+" in Bob Builder ("+w.bobRef+").", w.applyEdit(draft))
	edits := w.fake.Edits()
	require.Len(t, edits, 1)
	require.Equal(t, "See you at 7", edits[0].Text)
	require.True(t, edits[0].NoWebpage, "a text without a preview stays without one")
	text, _ := w.fake.Text(w.a, w.bob.Peer(), id)
	require.Equal(t, "See you at 7", text)
	require.Empty(t, w.fake.Sent(), "an edit sends no new message")

	_, err := w.svc.ApplyEdit(w.ctx(), w.c, in)
	require.Equal(t, "no_draft", refusal(t, err), "a draft is used up")
	require.Contains(t, err.Error(), "telegram_prepare_edit")
	require.Len(t, w.fake.Edits(), 1)

	// Saved Messages work alike.
	self := w.a.Peer()
	note := w.fake.Say(w.a, self, nil, "buy milk")
	w.applyEdit(w.prepareEdit(self.Ref(), note, "buy oat milk"))
	text, _ = w.fake.Text(w.a, self, note)
	require.Equal(t, "buy oat milk", text)
}

// TestEditRefusals: only the person's own text, or the caption of their photo or file, can be edited; each refusal
// says why in plain words, and nothing reaches Telegram's edit.
func TestEditRefusals(t *testing.T) {
	w := newWorld(t)
	mine := w.own("mine")
	fwd := w.own("a forward", tglitetest.Forwarded("City Hall"))
	contact := w.own("", tglitetest.Media(tglitetest.Object("messageMediaContact")))
	sticker := w.own("", tglitetest.Media(tglitetest.Object("messageMediaDice", tl.F("emoticon", "🎲"))))
	service := w.fake.Say(w.a, w.family.Peer(), nil, "", tglitetest.Service(tglitetest.Object("messageActionChatEditTitle",
		tl.F("title", "Family"))))

	for name, c := range map[string]struct {
		chat  string
		id    int
		text  string
		code  string
		words string
	}{
		"someone else's":  {w.bobRef, w.first, "Hi!", "not_yours", "is not yours: only your own messages (from_me"},
		"forwarded":       {w.bobRef, fwd, "x", "not_editable", "is forwarded: Telegram does not let forwarded"},
		"a contact":       {w.bobRef, contact, "x", "not_editable", "is a contact: only a text, or the caption"},
		"a dice":          {w.bobRef, sticker, "x", "not_editable", "is a dice: only a text"},
		"service":         {w.famRef, service, "x", "not_editable", "is a service message"},
		"no such message": {w.bobRef, 9999, "x", "no_message", "There is no message #9999 in Bob Builder"},
		"another chat's":  {w.famRef, mine, "x", "no_message", "its id is from another chat"},
		"the same text":   {w.bobRef, mine, "mine", "not_modified", "already says exactly this"},
		"an empty text":   {w.bobRef, mine, "  ", "empty", "A text message cannot be emptied"},
		"too long":        {w.bobRef, mine, strings.Repeat("a", 4097), "too_long", "at most 4096 characters"},
		"no id":           {w.bobRef, 0, "x", "bad_message", "message is the id of one of your own messages"},
		"an unknown chat": {"u777", mine, "x", "unknown_chat", "There is no chat u777"},
		"invisible tags":  {w.bobRef, mine, "hi\U000E0041", "invisible_text", "Unicode tag characters"},
	} {
		code, words := w.editRefused(c.chat, c.id, c.text)
		require.Equal(t, c.code, code, name)
		require.Contains(t, words, c.words, name)
	}
	require.Zero(t, w.fake.Called("messages.editMessage"))
}

// TestEditCaption: a photo's caption is edited (its limit is 1024), or removed; the media stays; the link preview
// flag is not sent for media.
func TestEditCaption(t *testing.T) {
	w := newWorld(t)
	photo := w.own("our house", tglitetest.Media(noFilePhoto))
	code, words := w.editRefused(w.bobRef, photo, strings.Repeat("a", 1025))
	require.Equal(t, "too_long", code)
	require.Contains(t, words, "The caption of a photo or file has at most 1024 characters.")

	draft := w.prepareEdit(w.bobRef, photo, "our new house")
	require.Contains(t, draft, "(a photo), sent ")
	require.Contains(t, draft, ": its caption is edited, the photo stays\n")
	require.Contains(t, draft, "Old caption:\nour house\n\nNew caption:\nour new house\n\n")
	w.applyEdit(draft)

	draft = w.prepareEdit(w.bobRef, photo, "")
	require.Contains(t, draft, "New caption: none, the caption is removed\n")
	w.applyEdit(draft)
	edits := w.fake.Edits()
	require.Len(t, edits, 2)
	require.Equal(t, []string{"our new house", ""}, []string{edits[0].Text, edits[1].Text})
	require.False(t, edits[0].NoWebpage)
}

// TestEditArgumentsMustMatch: an edit whose chat, to, message or text is not the draft's is refused with mismatch;
// nothing changes and the draft stays; a draft of a new message is no edit, and an edit draft sends nothing.
func TestEditArgumentsMustMatch(t *testing.T) {
	w := newWorld(t)
	id := w.own("old")
	other := w.own("other")
	draft := w.prepareEdit(w.bobRef, id, "new")
	in := editConfirm(t, draft)
	for name, c := range map[string]struct {
		said  string
		wrong func(*core.EditConfirm)
	}{
		"chat":    {"chat of this call is", func(c *core.EditConfirm) { c.Chat = w.famRef }},
		"to":      {"to of this call is", func(c *core.EditConfirm) { c.To = "Family chat" }},
		"message": {"message of this call is", func(c *core.EditConfirm) { c.Message = other }},
		"old":     {"old of this call is", func(c *core.EditConfirm) { c.Old = "other" }},
		"no old":  {"old of this call is", func(c *core.EditConfirm) { c.Old = "" }},
		"text":    {"text of this call is", func(c *core.EditConfirm) { c.Text = "new!" }},
		"all":     {"chat, to, message, old, text of this call are", func(c *core.EditConfirm) { *c = core.EditConfirm{Draft: c.Draft} }},
	} {
		for range core.DefaultSendsPerHour + 1 { // a mismatch counts nothing
			got := in
			c.wrong(&got)
			_, err := w.svc.ApplyEdit(w.ctx(), w.c, got)
			require.Equal(t, "mismatch", refusal(t, err), name)
			require.Contains(t, err.Error(), "Refused (mismatch): the "+c.said+" not edit draft "+in.Draft+"'s, so "+
				"nothing was changed; the draft stays.", name)
		}
	}
	require.Zero(t, w.fake.Called("messages.editMessage"))

	// An edit draft cannot be sent as a new message, nor a message draft applied as an edit.
	_, err := w.svc.Send(w.ctx(), w.c, core.Confirm{Draft: in.Draft, Chat: in.Chat, To: in.To, Text: in.Text})
	require.Equal(t, "wrong_draft", refusal(t, err))
	require.Contains(t, err.Error(), "is an edit of a sent message, not a new message: nothing was sent")
	require.Empty(t, w.fake.Sent())
	msg := w.prepare(w.bobRef, "new", nil)
	c := confirm(t, msg)
	_, err = w.svc.ApplyEdit(w.ctx(), w.c, core.EditConfirm{Draft: c.Draft, Chat: c.Chat, To: c.To, Message: id,
		Text: c.Text})
	require.Equal(t, "wrong_draft", refusal(t, err))
	require.Zero(t, w.fake.Called("messages.editMessage"))

	w.applyEdit(draft)
	w.send(msg)
	require.Len(t, w.fake.Edits(), 1)
	require.Len(t, w.fake.Sent(), 1)
}

// TestEditChangedElsewhere: a message edited in another app after the draft is never overwritten: the person did
// not see its current text. One already edited to the draft's text counts as done.
func TestEditChangedElsewhere(t *testing.T) {
	w := newWorld(t)
	id := w.own("old")
	draft := w.prepareEdit(w.bobRef, id, "new")
	w.fake.EditText(w.a, w.bob.Peer(), id, "changed on the phone")
	_, err := w.svc.ApplyEdit(w.ctx(), w.c, editConfirm(t, draft))
	require.Equal(t, "changed", refusal(t, err))
	require.Contains(t, err.Error(), "was changed since edit draft")
	require.Zero(t, w.fake.Called("messages.editMessage"))
	text, _ := w.fake.Text(w.a, w.bob.Peer(), id)
	require.Equal(t, "changed on the phone", text)

	draft = w.prepareEdit(w.bobRef, id, "new")
	w.fake.EditText(w.a, w.bob.Peer(), id, "new")
	require.Contains(t, w.applyEdit(draft), "already says this")
	require.Zero(t, w.fake.Called("messages.editMessage"))
}

// TestEditTimeLimit: a message older than 48 hours gets a warning in its draft, and Telegram's refusal comes back in
// plain words; Saved Messages have no limit.
func TestEditTimeLimit(t *testing.T) {
	w := newWorld(t)
	id := w.own("old news")
	note := w.fake.Say(w.a, w.a.Peer(), nil, "old note")
	w.clk.Advance(49 * time.Hour)

	draft := w.prepareEdit(w.bobRef, id, "fresh news")
	require.Contains(t, draft, "Warning: the message is older than 48 hours.")
	_, err := w.svc.ApplyEdit(w.ctx(), w.c, editConfirm(t, draft))
	require.Equal(t, "edit_expired", refusal(t, err))
	require.Contains(t, err.Error(), "the time to edit message #"+strconv.Itoa(id)+" is over")
	require.Empty(t, w.fake.Edits())
	_, err = w.svc.ApplyEdit(w.ctx(), w.c, editConfirm(t, draft))
	require.Equal(t, "no_draft", refusal(t, err), "a refused edit drops its draft")

	draft = w.prepareEdit(w.a.Peer().Ref(), note, "new note")
	require.NotContains(t, draft, "Warning")
	w.applyEdit(draft)
	require.Len(t, w.fake.Edits(), 1)
}

// TestEditFormattingWarning: an old text with formatting warns that the plain new text loses it; links and mentions
// Telegram finds by itself do not count.
func TestEditFormattingWarning(t *testing.T) {
	w := newWorld(t)
	bold := tglitetest.Object("messageEntityBold", tl.F("offset", 0), tl.F("length", 4))
	url := tglitetest.Object("messageEntityUrl", tl.F("offset", 5), tl.F("length", 11))
	id := w.own("Big news.example", tglitetest.Entities(bold, url))
	draft := w.prepareEdit(w.bobRef, id, "Big news, see news.example")
	require.Contains(t, draft, "Warning: the old text has formatting (1 span(s): bold, links, quotes…). The new "+
		"text goes out as plain text, so that formatting is lost.\n")

	plain := w.own("see news.example", tglitetest.Entities(tglitetest.Object("messageEntityUrl", tl.F("offset", 4),
		tl.F("length", 12))))
	require.NotContains(t, w.prepareEdit(w.bobRef, plain, "see other.example"), "formatting")
}

// TestEditSharesTheSendLimit: sends and edits through the assistant count together against the hourly limit.
func TestEditSharesTheSendLimit(t *testing.T) {
	w := newWorld(t, func(c *core.Config) { c.SendsPerHour = 1 })
	id := w.own("old")
	w.send(w.prepare(w.bobRef, "hello", nil))
	_, err := w.svc.ApplyEdit(w.ctx(), w.c, editConfirm(t, w.prepareEdit(w.bobRef, id, "new")))
	require.Equal(t, "send_limit", refusal(t, err))
	require.Contains(t, err.Error(), "sent or edited through the assistant")
	require.Empty(t, w.fake.Edits())
}

// TestEditKeepsNoSecrets: the texts of an edit reach no log.
func TestEditKeepsNoSecrets(t *testing.T) {
	w := newWorld(t)
	id := w.own("synthetic-old-marker-71a2")
	w.applyEdit(w.prepareEdit(w.bobRef, id, "synthetic-new-marker-93bd"))
	w.noSecrets("synthetic-old-marker-71a2", "synthetic-new-marker-93bd")
}

// TestEditTrimsAndRetries: the new text's ends are trimmed as Telegram trims them, so the draft shows what stays and
// a repeat after a lost answer counts as done, not as a change made elsewhere.
func TestEditTrimsAndRetries(t *testing.T) {
	w := newWorld(t)
	id := w.own("old")
	draft := w.prepareEdit(w.bobRef, id, "  new\n")
	require.Equal(t, "new", editConfirm(t, draft).Text)
	w.applyEdit(draft)
	text, _ := w.fake.Text(w.a, w.bob.Peer(), id)
	require.Equal(t, "new", text)
	code, _ := w.editRefused(w.bobRef, id, "new ")
	require.Equal(t, "not_modified", code)
}

// TestEditChangedFormatting: a message whose formatting (its edit date) changed elsewhere, with the same text, is not
// overwritten either.
func TestEditChangedFormatting(t *testing.T) {
	w := newWorld(t)
	id := w.own("old")
	draft := w.prepareEdit(w.bobRef, id, "new")
	w.clk.Advance(time.Minute)
	w.fake.EditText(w.a, w.bob.Peer(), id, "old") // bold added on the phone: same text, a new edit date
	_, err := w.svc.ApplyEdit(w.ctx(), w.c, editConfirm(t, draft))
	require.Equal(t, "changed", refusal(t, err))
	require.Zero(t, w.fake.Called("messages.editMessage"))
}

// TestEditRefusalsRefund: an edit refused before it reaches Telegram (changed elsewhere, gone, already done) uses up
// no send of the hourly limit.
func TestEditRefusalsRefund(t *testing.T) {
	w := newWorld(t, func(c *core.Config) { c.SendsPerHour = 1 })
	id := w.own("old")
	for range 3 {
		draft := w.prepareEdit(w.bobRef, id, "new")
		w.fake.EditText(w.a, w.bob.Peer(), id, "changed elsewhere")
		_, err := w.svc.ApplyEdit(w.ctx(), w.c, editConfirm(t, draft))
		require.Equal(t, "changed", refusal(t, err))
		w.fake.EditText(w.a, w.bob.Peer(), id, "old")
		w.clk.Advance(time.Second)
	}
	w.applyEdit(w.prepareEdit(w.bobRef, id, "new"))
	require.Len(t, w.fake.Edits(), 1, "the one real edit still had its send")
}

// TestEditInChannels: a supergroup's message and a broadcast channel's post (channels.getMessages) are edited alike;
// a channel's old post gets no 48-hour warning.
func TestEditInChannels(t *testing.T) {
	w := newWorld(t)
	group := w.fake.AddChannel("Parents", false, true)
	own := w.fake.AddChannel("Our news", true, true)
	g := w.fake.Say(w.a, group.Peer(), nil, "meeting at 5")
	post := w.fake.Say(w.a, own.Peer(), nil, "new post")
	_, err := w.svc.Chats(w.ctx(), w.c, core.ChatsQuery{})
	require.NoError(t, err)
	w.clk.Advance(72 * time.Hour)

	draft := w.prepareEdit(group.Ref(), g, "meeting at 6")
	require.Contains(t, draft, "older than 48 hours")
	_, err = w.svc.ApplyEdit(w.ctx(), w.c, editConfirm(t, draft))
	require.Equal(t, "edit_expired", refusal(t, err))

	draft = w.prepareEdit(own.Ref(), post, "new post, fixed")
	require.NotContains(t, draft, "Warning")
	w.applyEdit(draft)
	text, _ := w.fake.Text(w.a, own.Peer(), post)
	require.Equal(t, "new post, fixed", text)
	require.Equal(t, 4, w.fake.Called("channels.getMessages"), "read by channel: at each draft and again at each edit")
}
