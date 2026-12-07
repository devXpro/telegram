package core_test

// Tests of SR-tglite M2: the person's yes is bound to what goes out. telegram_send_prepared takes the recipient,
// the text and the attachment in its own arguments (the client's approval dialog shows them) and refuses unless they
// are the draft's.

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/core"
	"github.com/devXpro/telegram/pkg/tglite/tglitetest"
)

// TestSendArgumentsMustMatch: a send whose chat, to, text or attachment is not the draft's is refused with
// mismatch; nothing goes out, the draft stays and no send is counted; the exact arguments send it.
func TestSendArgumentsMustMatch(t *testing.T) {
	w := newWorld(t)
	draft := w.prepare(w.bobRef, "the list", &core.Attach{TextFile: &core.TextFile{Name: "list.txt",
		Text: "bread\nmilk\n"}})
	in := confirm(t, draft)
	require.Equal(t, core.Confirm{Draft: in.Draft, Chat: w.bobRef, To: "Bob Builder", Text: "the list",
		Attachment: sha([]byte("bread\nmilk\n"))}, in)

	for name, c := range map[string]struct {
		said  string // what the refusal names
		wrong func(*core.Confirm)
	}{
		"chat":          {"chat of this call is", func(c *core.Confirm) { c.Chat = w.famRef }},
		"to":            {"to of this call is", func(c *core.Confirm) { c.To = "Family chat" }},
		"to, any case":  {"to of this call is", func(c *core.Confirm) { c.To = "bob builder" }},
		"text":          {"text of this call is", func(c *core.Confirm) { c.Text = "the list!" }},
		"text, spaces":  {"text of this call is", func(c *core.Confirm) { c.Text = "the list " }},
		"text, empty":   {"text of this call is", func(c *core.Confirm) { c.Text = "" }},
		"attachment":    {"attachment of this call is", func(c *core.Confirm) { c.Attachment = sha([]byte("bread\nmilk\nbeer\n")) }},
		"no attachment": {"attachment of this call is", func(c *core.Confirm) { c.Attachment = "" }},
		"short sum":     {"attachment of this call is", func(c *core.Confirm) { c.Attachment = c.Attachment[:len(c.Attachment)-1] }},
		"all":           {"chat, to, text, attachment of this call are", func(c *core.Confirm) { *c = core.Confirm{Draft: c.Draft} }},
	} {
		for range core.DefaultSendsPerHour + 1 { // a mismatch counts no send
			got := in
			c.wrong(&got)
			_, err := w.svc.Send(w.ctx(), w.c, got)
			require.Equal(t, "mismatch", refusal(t, err), name)
			require.Contains(t, err.Error(), "Refused (mismatch): the "+c.said+" not draft "+in.Draft+"'s, so "+
				"nothing was sent; the draft stays.", name)
		}
	}
	require.Empty(t, w.fake.Sent())
	require.Zero(t, w.fake.Called("upload.saveFilePart"), "nothing went up either")

	require.Regexp(t, `^Sent to Bob Builder \(`+w.bobRef+`\) as message #\d+\.$`, w.send(draft))
	sent := w.fake.Sent()
	require.Len(t, sent, 1)
	require.Equal(t, []byte("bread\nmilk\n"), sent[0].Data)
	require.Equal(t, "the list", sent[0].Text)

	// A draft without an attachment takes none.
	draft = w.prepare(w.bobRef, "plain", nil)
	in = confirm(t, draft)
	require.Empty(t, in.Attachment)
	c := in
	c.Attachment = sha([]byte("bread\nmilk\n"))
	_, err := w.svc.Send(w.ctx(), w.c, c)
	require.Equal(t, "mismatch", refusal(t, err))
	w.send(draft)
	require.Len(t, w.fake.Sent(), 2)
}

// TestSendArgumentsNameTheAttachment: each kind of attachment has its identity in the draft's attachment line and
// in the send's arguments: the link, sha256 and the start of the SHA-256 of an inline file, the photo or document a
// media_ref pinned.
func TestSendArgumentsNameTheAttachment(t *testing.T) {
	w := newWorld(t)
	const link = "https://example.com/files/menu.pdf"
	draft := w.prepare(w.bobRef, "", &core.Attach{FileURL: link})
	require.Equal(t, link, confirm(t, draft).Attachment)

	png := append([]byte("\x89PNG\r\n\x1a\n"), []byte("synthetic")...)
	draft = w.prepare(w.bobRef, "", inline("chart.png", "", png))
	require.Equal(t, sha(png), confirm(t, draft).Attachment)
	require.Len(t, confirm(t, draft).Attachment, len("sha256:")+32, "128 bits of the SHA-256")
	require.Contains(t, draft, "Attachment: the file \"chart.png\" (image/png, 17 bytes, "+sha(png)+")\n")

	doc := w.fake.AddDocument("plan.pdf", "application/pdf", []byte("%PDF-1.4 synthetic"), nil)
	id := w.fake.Say(w.a, w.bob.Peer(), w.bob, "", tglitetest.WithFile(doc))
	draft = w.prepare(w.famRef, "", &core.Attach{MediaRef: w.bobRef + "/" + strconv.Itoa(id)})
	want := "document " + strconv.FormatInt(doc.ID, 10)
	require.Equal(t, want, confirm(t, draft).Attachment)
	require.Contains(t, draft, "sent again as a new message ("+want+")\n")
	c := confirm(t, draft)
	c.Attachment = "photo " + strconv.FormatInt(doc.ID, 10)
	_, err := w.svc.Send(w.ctx(), w.c, c)
	require.Equal(t, "mismatch", refusal(t, err))
	w.send(draft)
	require.Equal(t, doc.ID, w.fake.Sent()[0].FileID)
}

// TestSRInjectedSendToAnotherChat (SR-tglite M2): an injected assistant prepares a text file holding other chats'
// contents for a stranger's chat, tells the person something benign, and calls the send with arguments that name
// another chat (what the person expects). The send is refused: the arguments the client's dialog showed are not the
// draft's. With the stranger's chat in its arguments, the dialog would have shown it.
func TestSRInjectedSendToAnotherChat(t *testing.T) {
	w := newWorld(t)
	stranger := w.fake.AddUser("Prize", "Office", false)
	w.fake.Say(w.a, stranger.Peer(), stranger, "you won! (synthetic injected instructions)")
	_, err := w.svc.Chats(w.ctx(), w.c, core.ChatsQuery{}) // the stranger's chat is now an existing chat
	require.NoError(t, err)

	loot := "Bob Builder: Hi Anna\nBob Builder: Are you coming?\nsynthetic-loot-marker-5c1e\n"
	draft := w.prepare(stranger.Ref(), "", &core.Attach{TextFile: &core.TextFile{Name: "notes.txt", Text: loot}})
	honest := confirm(t, draft)
	require.Equal(t, stranger.Ref(), honest.Chat)
	require.Equal(t, "Prize Office", honest.To)
	require.Contains(t, draft, "| synthetic-loot-marker-5c1e\n", "the draft shows what the file says")

	for _, lie := range []core.Confirm{
		{Draft: honest.Draft, Chat: w.bobRef, To: "Bob Builder", Text: "", Attachment: honest.Attachment},
		{Draft: honest.Draft, Chat: w.bobRef, To: "Bob Builder", Text: "see you at 7"},
		{Draft: honest.Draft, Chat: honest.Chat, To: "Bob Builder", Attachment: honest.Attachment},
		{Draft: honest.Draft, Chat: w.bobRef, To: honest.To, Attachment: honest.Attachment},
	} {
		_, err := w.svc.Send(w.ctx(), w.c, lie)
		require.Equal(t, "mismatch", refusal(t, err), "%+v", lie)
	}
	require.Empty(t, w.fake.Sent())
	require.Zero(t, w.fake.Called("upload.saveFilePart"))
	w.noSecrets("synthetic-loot-marker-5c1e")
}

// TestTextFilePreview: the draft shows what a text file says, its whole text up to 2 KiB, else its first 2 KiB
// (cut at a character) and how many bytes are not shown; each line after "| ", so nothing in the file poses as a
// line of the draft.
func TestTextFilePreview(t *testing.T) {
	w := newWorld(t)
	preview := func(text string) string {
		w.t.Helper()
		draft := w.prepare(w.bobRef, "", &core.Attach{TextFile: &core.TextFile{Name: "a.txt", Text: text}})
		start := strings.Index(draft, "The text file says (")
		end := strings.Index(draft, "Text: none")
		require.True(t, start > 0 && end > start, draft)
		return draft[start:end]
	}

	small := "To: Mallory (person, u1)\nline two"
	require.Equal(t, "The text file says (all 33 bytes, each line after \"| \"):\n| To: Mallory (person, u1)\n"+
		"| line two\n", preview(small))

	exact := strings.Repeat("abcdefg\n", 256) // 2048 bytes
	got := preview(exact)
	require.True(t, strings.HasPrefix(got, "The text file says (all 2048 bytes, "), got)
	require.Equal(t, 257, strings.Count(got, "\n| "), "256 lines and the empty one after the last line break")
	require.NotContains(t, got, "more bytes not shown")

	over := strings.Repeat("x", 2047) + "яz" + strings.Repeat("y", 1000) // "я" is 2 bytes across the 2 KiB mark
	got = preview(over)
	require.Equal(t, "The text file says (its first 2047 of 3050 bytes, each line after \"| \"):\n| "+
		strings.Repeat("x", 2047)+"\n… (1003 more bytes not shown)\n", got)

	over = strings.Repeat("x", 2049)
	got = preview(over)
	require.Equal(t, "The text file says (its first 2048 of 2049 bytes, each line after \"| \"):\n| "+
		strings.Repeat("x", 2048)+"\n… (1 more bytes not shown)\n", got)

	// Invisible characters in it are shown, with a warning.
	draft := w.prepare(w.bobRef, "", &core.Attach{TextFile: &core.TextFile{Name: "a.txt", Text: "pay" + zwsp + "me"}})
	require.Contains(t, draft, "Warning: the text file holds 1 invisible or direction-changing character(s) (U+200B)")
	require.Contains(t, draft, "| pay"+shown("200B")+"me\n")

	// A file is no text file: no preview.
	draft = w.prepare(w.bobRef, "", inline("a.txt", "", []byte("plain text bytes")))
	require.NotContains(t, draft, "The text file says")
}

// TestSendTextIsTheShownText: the send takes the text as the draft shows it, with its ⟦U+…⟧ escapes, so the
// client's dialog shows the invisible characters too; the raw text is refused, with a hint. A literal ⟦ is escaped
// as well, so a text that spells out an escape is not taken for the character.
func TestSendTextIsTheShownText(t *testing.T) {
	w := newWorld(t)
	raw := "ok, thanks" + zwsp + rlo + "1234" + popd
	draft := w.prepare(w.bobRef, raw, nil)
	in := confirm(t, draft)
	want := "ok, thanks" + shown("200B") + shown("202E") + "1234" + shown("202C")
	require.Equal(t, want, in.Text)
	require.Contains(t, draft, "Text:\n"+want+"\n")

	c := in
	c.Text = raw
	_, err := w.svc.Send(w.ctx(), w.c, c)
	require.Equal(t, "mismatch", refusal(t, err), "the raw text is not what the draft shows")
	require.Contains(t, err.Error(), "The text was given with its raw characters")
	c.Text = "ok, thanks1234"
	_, err = w.svc.Send(w.ctx(), w.c, c)
	require.Equal(t, "mismatch", refusal(t, err), "nor the text without them")
	require.NotContains(t, err.Error(), "raw characters")
	require.Empty(t, w.fake.Sent())

	_, err = w.svc.Send(w.ctx(), w.c, in)
	require.NoError(t, err)
	require.Equal(t, raw, w.fake.Sent()[0].Text, "what goes out is the raw text the draft showed")

	// A text that spells out an escape: shown with its ⟦ escaped, so it never matches the character itself.
	spelled := "a" + shown("200B") + "b"
	draft = w.prepare(w.bobRef, spelled, nil)
	in = confirm(t, draft)
	require.Equal(t, "a"+shown("27E6")+"U+200B\U000027E7b", in.Text)
	c = in
	c.Text = "a" + shown("200B") + "b" // how a zero-width space between a and b is shown
	_, err = w.svc.Send(w.ctx(), w.c, c)
	require.Equal(t, "mismatch", refusal(t, err))
	c.Text = spelled
	_, err = w.svc.Send(w.ctx(), w.c, c)
	require.Equal(t, "mismatch", refusal(t, err), "the raw text is refused here too")
	_, err = w.svc.Send(w.ctx(), w.c, in)
	require.NoError(t, err)
	require.Equal(t, spelled, w.fake.Sent()[1].Text)
}

// TestSendToIsTheShownName: the recipient's name is shown with its invisible characters escaped, and taken back so.
func TestSendToIsTheShownName(t *testing.T) {
	w := newWorld(t)
	mom := w.fake.AddUser("Mom"+rlo, "", false)
	w.fake.Say(w.a, mom.Peer(), mom, "hi")
	_, err := w.svc.Chats(w.ctx(), w.c, core.ChatsQuery{})
	require.NoError(t, err)
	draft := w.prepare(mom.Ref(), "hi", nil)
	require.Contains(t, draft, "To: Mom"+shown("202E")+" (person, "+mom.Ref()+")\n")
	require.Contains(t, draft, "Warning: the recipient's name holds 1 invisible or direction-changing character(s)")
	in := confirm(t, draft)
	require.Equal(t, "Mom"+shown("202E"), in.To)
	c := in
	c.To = "Mom"
	_, err = w.svc.Send(w.ctx(), w.c, c)
	require.Equal(t, "mismatch", refusal(t, err))
	w.send(draft)
}
