package tglite

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// requireSendable checks that media encodes as an InputMedia and as the media of messages.sendMedia.
func requireSendable(t *testing.T, media *tl.Object) {
	t.Helper()
	requireEncodes(t, "InputMedia", media)
	_, err := tdlib.Schema().Request("messages.sendMedia",
		tl.F("peer", tl.Obj("inputPeerSelf")), tl.F("media", media), tl.F("message", ""), tl.F("random_id", int64(42)))
	require.NoError(t, err)
}

func TestInputMediaExternal(t *testing.T) {
	for _, u := range []string{
		"https://example.com/photo.jpg",
		"http://example.com/a/b?c=d&e=f#g",
		"HTTPS://EXAMPLE.COM/x",
		"https://example.com:8443/файл.pdf",
		"https://bucket.example.com/f.pdf?X-Signature=" + strings.Repeat("a", 3000),
	} {
		photo, err := InputMediaPhotoExternal(u)
		require.NoError(t, err, u)
		require.Equal(t, tl.Obj("inputMediaPhotoExternal", tl.F("url", u)), photo)
		requireSendable(t, photo)

		doc, err := InputMediaDocumentExternal(u)
		require.NoError(t, err, u)
		require.Equal(t, tl.Obj("inputMediaDocumentExternal", tl.F("url", u)), doc)
		requireSendable(t, doc)

		page, err := InputMediaWebPage(u)
		require.NoError(t, err, u)
		require.Equal(t, tl.Obj("inputMediaWebPage", tl.F("optional", true), tl.F("url", u)), page)
		requireSendable(t, page)
	}
}

func TestInputMediaExternalRefuses(t *testing.T) {
	for _, u := range []string{
		"",
		"https://example.com/" + strings.Repeat("a", maxURL),
		"ftp://example.com/file",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"mailto:someone@example.com",
		"//example.com/no-scheme",
		"/relative/path",
		"example.com/no-scheme",
		"https:///no-host",
		"https://user:secret-7c1f@example.com/x",
		"https://example.com/a b",
		"https://example.com/a\tb",
		"https://example.com/\x00",
		"https://example.com:port/x",
		"https://[::1/x",
	} {
		for _, build := range []func(string) (*tl.Object, error){
			InputMediaPhotoExternal, InputMediaDocumentExternal, InputMediaWebPage,
		} {
			m, err := build(u)
			require.Error(t, err, "%q", u)
			require.Nil(t, m)
			if len(u) > 4 {
				require.NotContains(t, err.Error(), u, "the URL stays out of the error")
			}
			require.NotContains(t, err.Error(), "secret-7c1f")
		}
	}
}

func TestInputMediaUploaded(t *testing.T) {
	small := tl.Obj("inputFile", tl.F("id", int64(77)), tl.F("parts", 2), tl.F("name", "f.bin"),
		tl.F("md5_checksum", ""))
	big := tl.Obj("inputFileBig", tl.F("id", int64(78)), tl.F("parts", 30), tl.F("name", "f.bin"))

	photo, err := InputMediaUploadedPhoto(small)
	require.NoError(t, err)
	require.Equal(t, tl.Obj("inputMediaUploadedPhoto", tl.F("file", small)), photo)
	requireSendable(t, photo)

	for _, file := range []*tl.Object{small, big} {
		doc, err := InputMediaUploadedDocument(file, "Звіт за листопад.csv", "Text/CSV")
		require.NoError(t, err)
		require.Equal(t, tl.Obj("inputMediaUploadedDocument",
			tl.F("force_file", true),
			tl.F("file", file),
			tl.F("mime_type", "text/csv"),
			tl.F("attributes", []*tl.Object{tl.Obj("documentAttributeFilename",
				tl.F("file_name", "Звіт за листопад.csv"))}),
		), doc)
		requireSendable(t, doc)
	}
}

func TestInputMediaUploadedRefuses(t *testing.T) {
	small := tl.Obj("inputFile", tl.F("id", int64(77)), tl.F("parts", 2), tl.F("name", "f.bin"),
		tl.F("md5_checksum", ""))
	big := tl.Obj("inputFileBig", tl.F("id", int64(78)), tl.F("parts", 30), tl.F("name", "f.bin"))
	story := tl.Obj("inputFileStoryDocument", tl.F("id", tl.Obj("inputDocumentEmpty")))

	for _, file := range []*tl.Object{nil, big, story, tl.Obj("inputPhotoEmpty")} {
		_, err := InputMediaUploadedPhoto(file)
		require.Error(t, err)
	}
	for _, file := range []*tl.Object{nil, story, tl.Obj("inputPhotoEmpty")} {
		_, err := InputMediaUploadedDocument(file, "f.txt", "text/plain")
		require.Error(t, err)
	}
	for _, name := range []string{"", "..", "a/b", "a\x00", "\u202egpj.exe"} {
		_, err := InputMediaUploadedDocument(small, name, "text/plain")
		require.Error(t, err, "%q", name)
	}
	for _, mime := range []string{"", "text", "text/", "/plain", "text/plain; charset=utf-8", "text/pla in",
		"текст/plain", "a/b/c", strings.Repeat("a", 200) + "/" + strings.Repeat("b", 60)} {
		_, err := InputMediaUploadedDocument(small, "f.txt", mime)
		require.Error(t, err, "%q", mime)
	}
}

func TestInputMediaResend(t *testing.T) {
	photo := fileTestPhoto(t, fileTestSize("x", 800, 600, 1))
	m, err := InputMediaPhoto(photo, false)
	require.NoError(t, err)
	require.Equal(t, tl.Obj("inputMediaPhoto", tl.F("id", tl.Obj("inputPhoto", tl.F("id", int64(1001)),
		tl.F("access_hash", int64(-2002)), tl.F("file_reference", []byte("photo-ref"))))), m)
	requireSendable(t, m)

	doc := fileTestDocument(t)
	m, err = InputMediaDocument(doc, false)
	require.NoError(t, err)
	require.Equal(t, tl.Obj("inputMediaDocument", tl.F("id", tl.Obj("inputDocument", tl.F("id", int64(3003)),
		tl.F("access_hash", int64(4004)), tl.F("file_reference", []byte("doc-ref"))))), m)
	requireSendable(t, m)

	// The reference is copied: the source object may change afterwards.
	ref, _ := doc.Bytes("file_reference")
	ref[0] = 'X'
	id, _ := m.Obj("id")
	got, _ := id.Bytes("file_reference")
	require.Equal(t, []byte("doc-ref"), got)
}

func TestInputMediaResendRefuses(t *testing.T) {
	photo := fileTestPhoto(t, fileTestSize("x", 800, 600, 1))
	doc := fileTestDocument(t)

	// Protected content is refused before anything else, whatever the object.
	for _, o := range []*tl.Object{photo, doc, nil} {
		_, err := InputMediaPhoto(o, true)
		require.ErrorIs(t, err, ErrProtectedContent)
		_, err = InputMediaDocument(o, true)
		require.ErrorIs(t, err, ErrProtectedContent)
	}
	for _, o := range []*tl.Object{nil, doc, wire(t, tl.Obj("photoEmpty", tl.F("id", int64(1))))} {
		_, err := InputMediaPhoto(o, false)
		require.ErrorIs(t, err, ErrNoFile)
	}
	for _, o := range []*tl.Object{nil, photo, wire(t, tl.Obj("documentEmpty", tl.F("id", int64(1))))} {
		_, err := InputMediaDocument(o, false)
		require.ErrorIs(t, err, ErrNoFile)
	}
}
