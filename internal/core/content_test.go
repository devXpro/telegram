package core_test

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/core"
)

func inline(name, mime string, data []byte) *core.Attach {
	return &core.Attach{File: &core.InlineFile{Name: name, MIME: mime, Base64: base64.StdEncoding.EncodeToString(data)}}
}

// TestInlineFileTypeIsItsBytes (SR-tglite L1): an inline file goes out with the type its bytes show, and a declared
// type the bytes contradict is shown next to it on a warning line.
func TestInlineFileTypeIsItsBytes(t *testing.T) {
	w := newWorld(t)
	exe := []byte("MZ\x90\x00\x03\x00\x00\x00synthetic executable marker")
	draft := w.prepare(w.bobRef, "", inline("holiday.jpg", "image/jpeg", exe))
	require.Contains(t, draft, `Attachment: the file "holiday.jpg" (application/octet-stream, `)
	require.Contains(t, draft, "\nWarning: the file is declared as \"image/jpeg\", but its bytes are "+
		"application/octet-stream: it goes out as application/octet-stream. Ask the person whether this is the "+
		"file they mean.\n")
	w.send(draft)

	png := []byte("\x89PNG\r\n\x1a\nsynthetic png")
	draft = w.prepare(w.bobRef, "", inline("chart.jpg", "IMAGE/JPEG", png))
	require.Contains(t, draft, `"chart.jpg" (image/png, `)
	require.Contains(t, draft, `declared as "image/jpeg", but its bytes are image/png`)
	w.send(draft)

	// Harmless: no type, application/octet-stream, the same type, or a text type for text bytes.
	pdf := []byte("%PDF-1.7 synthetic")
	for _, c := range []struct{ declared, want string }{
		{"", "application/pdf"}, {"application/octet-stream", "application/pdf"}, {"application/pdf", "application/pdf"},
	} {
		draft = w.prepare(w.bobRef, "", inline("menu.pdf", c.declared, pdf))
		require.Contains(t, draft, `"menu.pdf" (`+c.want+`, `, c.declared)
		require.NotContains(t, draft, "Warning", c.declared)
	}
	draft = w.prepare(w.bobRef, "", inline("spend.csv", "text/csv", []byte("a,b\n1,2\n")))
	require.Contains(t, draft, `"spend.csv" (text/csv, `)
	require.NotContains(t, draft, "Warning")
	w.send(draft)

	// A text file declared as something it is not.
	draft = w.prepare(w.bobRef, "", &core.Attach{TextFile: &core.TextFile{Name: "notes.png", Text: "plain words",
		MIME: "image/png"}})
	require.Contains(t, draft, `the text file "notes.png" (text/plain, `)
	require.Contains(t, draft, `declared as "image/png", but its bytes are text/plain`)
	w.send(draft)
	draft = w.prepare(w.bobRef, "", &core.Attach{TextFile: &core.TextFile{Name: "data.json", Text: `{"a":1}`,
		MIME: "application/json"}})
	require.NotContains(t, draft, "Warning")
	w.send(draft)

	sent := w.fake.Sent()
	require.Len(t, sent, 5)
	for i, want := range []string{"application/octet-stream", "image/png", "text/csv", "text/plain",
		"application/json"} {
		require.Equal(t, want, sent[i].MIME, "send %d goes out with the type of its bytes", i)
	}
	require.Equal(t, exe, sent[0].Data)
}

// TestTagCharactersAreRefused (SR-tglite L2): Unicode tag characters hide text in every common client; a text, a
// caption, a file name and a text file's text may not hold them.
func TestTagCharactersAreRefused(t *testing.T) {
	w := newWorld(t)
	tags := "\U000E0073\U000E0065\U000E0063"
	for name, d := range map[string]core.Draft{
		"text":      {Chat: w.bobRef, Text: "ok" + tags},
		"caption":   {Chat: w.bobRef, Text: "ok" + tags, Attach: &core.Attach{PhotoURL: "https://example.com/a.jpg"}},
		"file name": {Chat: w.bobRef, Attach: inline("a"+tags+".pdf", "", []byte("%PDF-1.7"))},
		"text file name": {Chat: w.bobRef, Attach: &core.Attach{TextFile: &core.TextFile{Name: "a" + tags + ".txt",
			Text: "x"}}},
		"text file text": {Chat: w.bobRef, Attach: &core.Attach{TextFile: &core.TextFile{Name: "a.txt",
			Text: "x" + tags}}},
		"a tag flag": {Chat: w.bobRef, Text: "\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F"},
	} {
		_, err := w.svc.Prepare(w.ctx(), w.c, d)
		require.Equal(t, "invisible_text", refusal(t, err), name)
		require.Contains(t, err.Error(), "U+E0000 to U+E007F", name)
	}
	require.Empty(t, w.fake.Sent())
}

// Invisible characters, spelled as escapes so that the source shows them.
const (
	zwsp = "\U0000200B" // zero-width space
	zwj  = "\U0000200D" // zero-width joiner
	lrm  = "\U0000200E" // left-to-right mark
	rlo  = "\U0000202E" // right-to-left override
	popd = "\U0000202C" // pop directional formatting
	lri  = "\U00002066" // left-to-right isolate
	pdi  = "\U00002069" // pop directional isolate
	wj   = "\U00002060" // word joiner
	bom  = "\U0000FEFF" // zero-width no-break space
	vs16 = "\U0000FE0F" // emoji presentation selector
)

// shown is how a draft shows an invisible character: its code point in brackets.
func shown(point string) string { return "\U000027E6U+" + point + "\U000027E7" }

// TestInvisibleCharactersAreShown (SR-tglite L2): zero-width and direction-changing characters go out as they are,
// but the draft names them on a warning line and shows each as its code point; an emoji ZWJ sequence is a visible
// picture, not hidden text.
func TestInvisibleCharactersAreShown(t *testing.T) {
	w := newWorld(t)
	text := "pay" + zwsp + " to " + rlo + "evil" + popd + " and" + zwsp + " " + lri + "x" + pdi + " " + lrm + "y" + bom
	draft := w.prepare(w.bobRef, text, nil)
	require.Contains(t, draft, "\nWarning: the text holds 8 invisible or direction-changing character(s) (U+200B, "+
		"U+202E, U+202C, U+2066, U+2069, U+200E, U+FEFF). They are shown as "+shown("\U00002026")+" below and go "+
		"out as they are: ask the person whether they are meant.\nText:\n")
	require.Contains(t, draft, "Text:\npay"+shown("200B")+" to "+shown("202E")+"evil"+shown("202C")+" and"+
		shown("200B")+" "+shown("2066")+"x"+shown("2069")+" "+shown("200E")+"y"+shown("FEFF")+"\n")
	for _, r := range zwsp + rlo + popd + lri + pdi + lrm + bom {
		require.NotContains(t, draft, string(r), "U+%04X is never shown raw", r)
	}
	w.send(draft)
	require.Equal(t, text, w.fake.Sent()[0].Text, "what goes out is what the person approved, unchanged")

	// Emoji ZWJ sequences (a family, a heart on fire with its variation selector, a runner with a skin tone and a
	// sign) are fine; a joiner between letters, or after an emoji at the end, is not.
	emoji := "\U0001F468" + zwj + "\U0001F469" + zwj + "\U0001F467 \U00002764" + vs16 + zwj + "\U0001F525 " +
		"\U0001F3C3\U0001F3FD" + zwj + "\U00002640" + vs16
	draft = w.prepare(w.bobRef, emoji, nil)
	require.NotContains(t, draft, "Warning")
	require.Contains(t, draft, "Text:\n"+emoji+"\n")
	draft = w.prepare(w.bobRef, "a"+zwj+"b \U0001F468"+zwj, nil)
	require.Contains(t, draft, "holds 2 invisible or direction-changing character(s) (U+200D)")
	require.Contains(t, draft, "a"+shown("200D")+"b \U0001F468"+shown("200D"))

	// A caption and a file name.
	draft = w.prepare(w.bobRef, "see"+wj+"this", inline("re"+zwsp+"port.pdf", "", []byte("%PDF-1.7")))
	require.Contains(t, draft, "Attachment: the file \"re"+shown("200B")+"port.pdf\" (application/pdf, ")
	require.Contains(t, draft, "Warning: the file name holds 1 invisible or direction-changing character(s) (U+200B)")
	require.Contains(t, draft, "Warning: the caption holds 1 invisible or direction-changing character(s) (U+2060)")
	require.Contains(t, draft, "Text (the caption):\nsee"+shown("2060")+"this\n")
	require.False(t, strings.ContainsAny(draft, zwsp+wj))
}
