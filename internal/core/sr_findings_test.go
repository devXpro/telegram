package core_test

// Tests of the security review (SR-tglite). Each one asserts the behaviour the review asks for, so it FAILS on the
// reviewed code and passes once the finding is fixed.

import (
	"encoding/base64"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/core"
	"github.com/devXpro/telegram/pkg/tglite/tglitetest"
)

// TestSRMediaRefSwappedAfterTheYes (SR-tglite M1): the person approves a draft that re-sends "the photo of message
// #N"; before the send, the sender of message #N edits it to carry another file (Telegram lets a sender edit a
// message's media). The send must not go out with a file the draft never showed.
func TestSRMediaRefSwappedAfterTheYes(t *testing.T) {
	w := newWorld(t)
	harmless := w.fake.AddPhoto(tglitetest.PhotoSize{Type: "x", W: 800, H: 600, Data: []byte("\xff\xd8\xffsynthetic")})
	other := w.fake.AddDocument("other.pdf", "application/pdf", []byte("%PDF-1.4 synthetic other file"), nil)
	id := w.fake.Say(w.a, w.bob.Peer(), w.bob, "a photo", tglitetest.WithFile(harmless))

	draft := w.prepare(w.famRef, "", &core.Attach{MediaRef: w.bobRef + "/" + strconv.Itoa(id)})
	require.Contains(t, draft, "Attachment: the photo (12 bytes) of message #"+strconv.Itoa(id))

	// The sender edits message #id: it now carries another file (the fake's message points at the same *File).
	*harmless = *other

	_, err := w.svc.Send(w.ctx(), w.c, draftID(t, draft))
	sent := w.fake.Sent()
	if err == nil && len(sent) == 1 {
		t.Fatalf("the draft showed a 12-byte photo; the send went out with %s %d (%q): media the person never saw",
			sent[0].Media, sent[0].FileID, sent[0].Name)
	}
	require.Empty(t, sent, "nothing goes out when the source changed after the draft")
}

// TestSRDeclaredTypeHidesTheBytes (SR-tglite L1): an inline file declared as a JPEG photo file whose bytes are not
// an image. The draft shows the person only the declared type; it must show what the bytes are (or refuse the
// mismatch), since the recipients see a file from the person.
func TestSRDeclaredTypeHidesTheBytes(t *testing.T) {
	w := newWorld(t)
	exe := append([]byte("MZ\x90\x00\x03\x00\x00\x00"), []byte("synthetic executable marker")...)
	out, err := w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: w.bobRef, Attach: &core.Attach{File: &core.InlineFile{
		Name: "holiday.jpg", MIME: "image/jpeg", Base64: base64.StdEncoding.EncodeToString(exe)}}})
	if err != nil {
		return // refused: fixed
	}
	require.NotContains(t, out, "(image/jpeg, ", "the draft shows the declared type of bytes that are no JPEG")
}

// TestSRInvisibleTextInADraft (SR-tglite L2): Unicode tag characters (U+E0000..U+E007F) are invisible in every
// common UI, so a draft can carry text the person cannot see. The draft must refuse them or make them visible.
func TestSRInvisibleTextInADraft(t *testing.T) {
	w := newWorld(t)
	hidden := ""
	for _, r := range "secret 1234" {
		hidden += string(rune(0xE0000 + r))
	}
	out, err := w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: w.bobRef, Text: "ok, thanks" + hidden})
	if err != nil {
		return // refused: fixed
	}
	require.NotContains(t, out, hidden, "the draft carries text the person cannot see")
}
