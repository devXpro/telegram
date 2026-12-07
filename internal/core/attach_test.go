package core_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"

	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/core"
	"github.com/devXpro/telegram/pkg/tglite/tglitetest"
)

// prepare makes a draft of text with attachment a into chat and returns its answer.
func (w *world) prepare(chat, text string, a *core.Attach) string {
	w.t.Helper()
	out, err := w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: chat, Text: text, Attach: a})
	require.NoError(w.t, err)
	return out
}

func (w *world) send(draft string) string {
	w.t.Helper()
	out, err := w.svc.Send(w.ctx(), w.c, confirm(w.t, draft))
	require.NoError(w.t, err)
	return out
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:16])
}

func TestAttachURLs(t *testing.T) {
	w := newWorld(t)
	const photoURL, fileURL = "https://example.com/pics/cat.jpg", "https://example.com/files/menu.pdf"
	draft := w.prepare(w.bobRef, "look", &core.Attach{PhotoURL: photoURL})
	require.Contains(t, draft, "Attachment: a photo that Telegram fetches from "+photoURL+"\n")
	require.Contains(t, draft, "Text (the caption):\nlook\n")
	require.Contains(t, draft, "Show the person this recipient, text and attachment exactly")
	require.Empty(t, w.fake.Sent(), "a draft sends nothing")
	require.Regexp(t, `^Sent to Bob Builder \(`+w.bobRef+`\) as message #\d+\.$`, w.send(draft))

	draft = w.prepare(w.famRef, "", &core.Attach{FileURL: fileURL})
	require.Contains(t, draft, "Attachment: a file that Telegram fetches from "+fileURL+"\n")
	require.Contains(t, draft, "Text: none, the attachment goes without a caption\n")
	w.send(draft)

	sent := w.fake.Sent()
	require.Len(t, sent, 2)
	require.Equal(t, tglitetest.Sent{Account: w.a.User.ID, Peer: w.bob.Peer(), ID: sent[0].ID, Text: "look",
		RandomID: sent[0].RandomID, Media: "photo_url", URL: photoURL}, sent[0])
	require.Equal(t, "document_url", sent[1].Media)
	require.Equal(t, fileURL, sent[1].URL)
	require.Empty(t, sent[1].Text)
	require.Zero(t, w.fake.Called("upload.saveFilePart"), "Telegram fetches URLs itself")
	w.noSecrets("example.com")
}

func TestAttachInlineFile(t *testing.T) {
	w := newWorld(t)
	data := []byte("%PDF-1.7 synthetic file marker-6d2e")
	draft := w.prepare(w.bobRef, "the menu", &core.Attach{File: &core.InlineFile{Name: "menu.pdf",
		Base64: base64.StdEncoding.EncodeToString(data)}})
	require.Contains(t, draft, `Attachment: the file "menu.pdf" (application/pdf, `+strconv.Itoa(len(data))+
		` bytes, `+sha(data)+`)`)
	require.Zero(t, w.fake.Called("upload.saveFilePart"), "nothing goes up before the yes")
	w.send(draft)
	sent := w.fake.Sent()
	require.Len(t, sent, 1)
	require.Equal(t, "uploaded_document", sent[0].Media)
	require.Equal(t, data, sent[0].Data)
	require.Equal(t, "menu.pdf", sent[0].Name)
	require.Equal(t, "application/pdf", sent[0].MIME)
	require.True(t, sent[0].ForceFile, "a file stays a file")
	require.Equal(t, 1, w.fake.Called("upload.saveFilePart"))
	w.noSecrets("marker-6d2e", "menu.pdf")
}

func TestAttachInlinePhotoAndTextFile(t *testing.T) {
	w := newWorld(t)
	png := append([]byte("\x89PNG\r\n\x1a\n"), []byte("chart marker-23fa")...)
	draft := w.prepare(w.bobRef, "", &core.Attach{File: &core.InlineFile{Name: "chart.png", Photo: true,
		Base64: base64.StdEncoding.EncodeToString(png)}})
	require.Contains(t, draft, `Attachment: the photo "chart.png" (image/png, `)
	require.Contains(t, draft, sha(png)+"), sent as a photo\n")
	w.send(draft)

	text := "date,amount\n2026-12-01,10\n"
	draft = w.prepare(w.bobRef, "", &core.Attach{TextFile: &core.TextFile{Name: "spend.csv", Text: text,
		MIME: "text/csv"}})
	require.Contains(t, draft, `Attachment: the text file "spend.csv" (text/csv, `+strconv.Itoa(len(text))+` bytes, `+
		sha([]byte(text))+`)`)
	w.send(draft)

	sent := w.fake.Sent()
	require.Len(t, sent, 2)
	require.Equal(t, "uploaded_photo", sent[0].Media)
	require.Equal(t, png, sent[0].Data)
	require.Equal(t, "uploaded_document", sent[1].Media)
	require.Equal(t, []byte(text), sent[1].Data)
	require.Equal(t, "text/csv", sent[1].MIME)
}

// TestAttachUploadsAgainWhenPartsAreLost: Telegram lost the uploaded parts before the send; the module uploads again
// and sends once, with the draft's random id.
func TestAttachUploadsAgainWhenPartsAreLost(t *testing.T) {
	w := newWorld(t)
	draft := w.prepare(w.bobRef, "", &core.Attach{TextFile: &core.TextFile{Name: "a.txt", Text: "synthetic"}})
	w.fake.Fail("messages.sendMedia", tgerr.New(400, "FILE_PART_0_MISSING"))
	w.send(draft)
	require.Len(t, w.fake.Sent(), 1)
	require.Equal(t, 2, w.fake.Called("upload.saveFilePart"))
	require.Equal(t, 2, w.fake.Called("messages.sendMedia"))
}

func TestAttachMediaRef(t *testing.T) {
	w := newWorld(t)
	photo := w.fake.AddPhoto(tglitetest.PhotoSize{Type: "x", W: 800, H: 600, Data: []byte("\xff\xd8\xffsynthetic")})
	id := w.fake.Say(w.a, w.bob.Peer(), w.bob, "a photo", tglitetest.WithFile(photo))
	ref := w.bobRef + "/" + strconv.Itoa(id)

	draft := w.prepare(w.famRef, "from Bob", &core.Attach{MediaRef: ref})
	require.Contains(t, draft, "Attachment: the photo (12 bytes) of message #"+strconv.Itoa(id)+
		" in Bob Builder ("+w.bobRef+"), sent again as a new message (photo "+
		strconv.FormatInt(photo.ID, 10)+")\n")
	w.fake.ExpireFileReferences() // the module fetches the message again at the send
	w.send(draft)
	sent := w.fake.Sent()
	require.Len(t, sent, 1)
	require.Equal(t, "photo", sent[0].Media)
	require.Equal(t, photo.ID, sent[0].FileID)
	require.Equal(t, w.family.Peer(), sent[0].Peer)
	require.Zero(t, w.fake.Called("upload.saveFilePart"), "nothing is uploaded again")

	doc := w.fake.AddDocument("plan.pdf", "application/pdf", []byte("%PDF-1.4 synthetic"), nil)
	id = w.fake.Say(w.a, w.bob.Peer(), w.bob, "", tglitetest.WithFile(doc))
	draft = w.prepare(w.a.User.Ref(), "", &core.Attach{MediaRef: w.bobRef + "/" + strconv.Itoa(id)})
	require.Contains(t, draft, `Attachment: the file "plan.pdf" (application/pdf, 18 bytes) of message #`)
	require.Contains(t, draft, "To: Saved Messages (person, "+w.a.User.Ref()+")")
	w.send(draft)
	require.Equal(t, "document", w.fake.Sent()[1].Media)
}

// TestAttachProtectedMedia: media of a chat or message that restricts saving content is not sent on: refused at the
// draft, and at the send when the chat became protected meanwhile.
func TestAttachProtectedMedia(t *testing.T) {
	w := newWorld(t)
	photo := w.fake.AddPhoto(tglitetest.PhotoSize{Type: "x", W: 800, H: 600, Data: []byte("\xff\xd8\xffsynthetic")})
	secret := w.fake.AddGroup("Secret group")
	w.fake.SetNoForwards(secret, true)
	id := w.fake.Say(w.a, secret.Peer(), w.bob, "", tglitetest.WithFile(photo))
	_, err := w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: w.bobRef, Attach: &core.Attach{
		MediaRef: secret.Ref() + "/" + strconv.Itoa(id)}})
	require.Equal(t, "protected", refusal(t, err))

	open := w.fake.AddGroup("Open group")
	id = w.fake.Say(w.a, open.Peer(), w.bob, "", tglitetest.WithFile(photo))
	draft := w.prepare(w.bobRef, "", &core.Attach{MediaRef: open.Ref() + "/" + strconv.Itoa(id)})
	w.fake.SetNoForwards(open, true)
	_, err = w.svc.Send(w.ctx(), w.c, confirm(t, draft))
	require.Equal(t, "protected", refusal(t, err))
	require.Empty(t, w.fake.Sent())
	require.Zero(t, w.fake.Called("messages.sendMedia"))
	_, err = w.svc.Send(w.ctx(), w.c, confirm(t, draft))
	require.Equal(t, "no_draft", refusal(t, err), "the refused draft is dropped")
}

func TestAttachRefusals(t *testing.T) {
	w := newWorld(t)
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	for name, c := range map[string]struct {
		text string
		a    *core.Attach
		code string
	}{
		"none":            {a: &core.Attach{}, code: "bad_attach"},
		"two":             {a: &core.Attach{PhotoURL: "https://example.com/a.jpg", MediaRef: "u1/1"}, code: "bad_attach"},
		"ftp":             {a: &core.Attach{FileURL: "ftp://example.com/a"}, code: "bad_attach"},
		"user info":       {a: &core.Attach{PhotoURL: "https://user:pw@example.com/a.jpg"}, code: "bad_attach"}, //nolint:gosec // G101: a URL the module must refuse, not a credential
		"not base64":      {a: &core.Attach{File: &core.InlineFile{Name: "a.bin", Base64: "%%%"}}, code: "bad_attach"},
		"empty file":      {a: &core.Attach{File: &core.InlineFile{Name: "a.bin", Base64: ""}}, code: "bad_attach"},
		"too big":         {a: &core.Attach{File: &core.InlineFile{Name: "a.bin", Base64: b64(make([]byte, 701<<10))}}, code: "too_big"},
		"path in name":    {a: &core.Attach{File: &core.InlineFile{Name: "../a.txt", Base64: b64([]byte("x"))}}, code: "bad_attach"},
		"no name":         {a: &core.Attach{TextFile: &core.TextFile{Text: "x"}}, code: "bad_attach"},
		"bad mime":        {a: &core.Attach{TextFile: &core.TextFile{Name: "a.txt", Text: "x", MIME: "text"}}, code: "bad_attach"},
		"empty text":      {a: &core.Attach{TextFile: &core.TextFile{Name: "a.txt"}}, code: "bad_attach"},
		"long text file":  {a: &core.Attach{TextFile: &core.TextFile{Name: "a.txt", Text: strings.Repeat("x", 257<<10)}}, code: "too_big"},
		"photo not image": {a: &core.Attach{File: &core.InlineFile{Name: "a.txt", Photo: true, Base64: b64([]byte("text"))}}, code: "bad_attach"},
		"bad media ref":   {a: &core.Attach{MediaRef: "photo-7"}, code: "bad_attach"},
		"long caption":    {text: strings.Repeat("я", 1025), a: &core.Attach{PhotoURL: "https://example.com/a.jpg"}, code: "too_long"},
		"no media":        {a: &core.Attach{MediaRef: "u1/1"}, code: "unknown_chat"},
	} {
		_, err := w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: w.bobRef, Text: c.text, Attach: c.a})
		require.Equal(t, c.code, refusal(t, err), name)
	}
	_, err := w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: w.bobRef, Attach: &core.Attach{
		MediaRef: w.bobRef + "/" + strconv.Itoa(w.first)}})
	require.Equal(t, "no_media", refusal(t, err))
	require.Empty(t, w.fake.Sent())
}

func TestLinkPreview(t *testing.T) {
	w := newWorld(t)
	draft, err := w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: w.bobRef, Text: "see https://example.com",
		NoPreview: true})
	require.NoError(t, err)
	require.Contains(t, draft, "Link preview: off\n")
	w.send(draft)
	w.send(w.prepare(w.bobRef, "and https://example.org", nil))
	sent := w.fake.Sent()
	require.True(t, sent[0].NoWebpage)
	require.False(t, sent[1].NoWebpage, "a preview by default, as in v1.0.0")
}

// TestFileDraftsAreBounded: a person keeps at most three drafts with a file's bytes; the oldest goes first.
func TestFileDraftsAreBounded(t *testing.T) {
	w := newWorld(t)
	var drafts []string
	for i := range 4 {
		drafts = append(drafts, w.prepare(w.bobRef, "", &core.Attach{TextFile: &core.TextFile{
			Name: "f" + strconv.Itoa(i) + ".txt", Text: "synthetic"}}))
		w.clk.Advance(1)
	}
	_, err := w.svc.Send(w.ctx(), w.c, confirm(t, drafts[0]))
	require.Equal(t, "no_draft", refusal(t, err))
	for _, d := range drafts[1:] {
		w.send(d)
	}
}

// TestMediaRefPinsTheFile (SR-tglite M1): a media_ref draft pins the photo or document it showed. A send whose
// refetched message carries another file is refused (changed) and the draft dropped, also when the other file shows
// up only at the retry after an expired file reference; a retry that finds the same file sends it.
func TestMediaRefPinsTheFile(t *testing.T) {
	w := newWorld(t)
	jpeg := func(s string) []byte { return []byte("\xff\xd8\xff" + s) }
	photo := w.fake.AddPhoto(tglitetest.PhotoSize{Type: "x", W: 800, H: 600, Data: jpeg("synthetic one")})
	other := w.fake.AddPhoto(tglitetest.PhotoSize{Type: "x", W: 800, H: 600, Data: jpeg("synthetic two")})
	id := w.fake.Say(w.a, w.bob.Peer(), w.bob, "", tglitetest.WithFile(photo))
	ref := w.bobRef + "/" + strconv.Itoa(id)

	// Edited to another photo between the draft and the send.
	draft := w.prepare(w.famRef, "", &core.Attach{MediaRef: ref})
	saved := *photo
	*photo = *other
	_, err := w.svc.Send(w.ctx(), w.c, confirm(t, draft))
	require.Equal(t, "changed", refusal(t, err))
	require.Contains(t, err.Error(), "The message's media changed since the draft")
	_, err = w.svc.Send(w.ctx(), w.c, confirm(t, draft))
	require.Equal(t, "no_draft", refusal(t, err), "the refused draft is dropped")
	require.Zero(t, w.fake.Called("messages.sendMedia"))

	// Edited while the send is retried after an expired file reference.
	*photo = saved
	draft = w.prepare(w.famRef, "", &core.Attach{MediaRef: ref})
	w.fake.Fail("messages.sendMedia", tgerr.New(400, "FILE_REFERENCE_EXPIRED"))
	w.fake.Before("messages.sendMedia", func() { *photo = *other })
	_, err = w.svc.Send(w.ctx(), w.c, confirm(t, draft))
	require.Equal(t, "changed", refusal(t, err))
	require.Equal(t, 1, w.fake.Called("messages.sendMedia"), "the retry never goes out")

	// The same file at the retry: it goes out, once.
	*photo = saved
	draft = w.prepare(w.famRef, "", &core.Attach{MediaRef: ref})
	w.fake.Fail("messages.sendMedia", tgerr.New(400, "FILE_REFERENCE_EXPIRED"))
	w.send(draft)
	sent := w.fake.Sent()
	require.Len(t, sent, 1)
	require.Equal(t, saved.ID, sent[0].FileID)
	require.Equal(t, 3, w.fake.Called("messages.sendMedia"))
}
