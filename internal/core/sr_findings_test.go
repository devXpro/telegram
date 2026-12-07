package core_test

// Tests of the security review (SR-tglite). Each one asserts the behaviour the review asks for, so it FAILS on the
// reviewed code and passes once the finding is fixed.

import (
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
