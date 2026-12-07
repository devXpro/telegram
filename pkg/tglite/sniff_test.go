package tglite

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

// sniffZipEntry is a ZIP local file header with its name and data, as a writer that knows the sizes up front puts it
// (no data descriptor): enough for Sniff, which reads only the headers.
func sniffZipEntry(name string, data []byte, method uint16) []byte {
	var b []byte
	b = append(b, "PK\x03\x04"...)
	b = binary.LittleEndian.AppendUint16(b, 20) // version needed
	b = binary.LittleEndian.AppendUint16(b, 0)  // flags
	b = binary.LittleEndian.AppendUint16(b, method)
	b = binary.LittleEndian.AppendUint32(b, 0) // time, date
	b = binary.LittleEndian.AppendUint32(b, crc32.ChecksumIEEE(data))
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data))) //nolint:gosec // G115: small test data
	b = binary.LittleEndian.AppendUint32(b, uint32(len(data))) //nolint:gosec // G115: small test data
	b = binary.LittleEndian.AppendUint16(b, uint16(len(name))) //nolint:gosec // G115: short test names
	b = binary.LittleEndian.AppendUint16(b, 0)                 // extra length
	b = append(b, name...)
	return append(b, data...)
}

// sniffZipArchive writes a ZIP archive with Go's writer: deflated entries followed by data descriptors, as streaming
// writers make them.
func sniffZipArchive(t *testing.T, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, n := range names {
		f, err := w.Create(n)
		require.NoError(t, err)
		_, err = f.Write([]byte(strings.Repeat("<synthetic part "+n+"/>", 20)))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// sniffODF writes an OpenDocument-like archive: a stored first entry "mimetype" with the type, then a deflated one.
func sniffODF(t *testing.T, typ string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.CreateRaw(&zip.FileHeader{
		Name: "mimetype", Method: zip.Store, CRC32: crc32.ChecksumIEEE([]byte(typ)),
		CompressedSize64: uint64(len(typ)), UncompressedSize64: uint64(len(typ)),
	})
	require.NoError(t, err)
	_, err = f.Write([]byte(typ))
	require.NoError(t, err)
	g, err := w.Create("content.xml")
	require.NoError(t, err)
	_, err = g.Write([]byte("<synthetic/>"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// sniffOgg is the first page of an OGG stream whose first packet starts with head.
func sniffOgg(head string) []byte {
	b := []byte("OggS\x00\x02")
	b = append(b, make([]byte, 8+4+4+4)...) // granule position, serial, sequence, CRC
	b = append(b, 1, byte(len(head)))       //nolint:gosec // G115: one segment of a short test packet
	return append(b, head...)
}

func TestSniff(t *testing.T) {
	// A text longer than the sniffed window whose 4096th byte is the middle of a two-byte rune.
	cutRune := strings.Repeat("a", sniffLen-1) + "ж" + strings.Repeat("b", 10)
	require.False(t, utf8.Valid([]byte(cutRune)[:sniffLen]))
	// The same rune cut at the very end of a file is not text.
	endCut := []byte("abc\xd0")

	for _, tc := range []struct {
		name string
		data []byte
		want string
	}{
		{"jpeg", []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01"), mimeJPEG},
		{"jpeg exif", []byte("\xff\xd8\xff\xe1\x00\x18Exif\x00\x00"), mimeJPEG},
		{"png", []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), mimePNG},
		{"webp", []byte("RIFF\x24\x00\x00\x00WEBPVP8 \x18\x00\x00\x00"), mimeWebP},
		{"riff wave", []byte("RIFF\x24\x00\x00\x00WAVEfmt "), mimeBinary},
		{"gif87a", []byte("GIF87a\x01\x00\x01\x00\x80\x00\x00"), mimeGIF},
		{"gif89a", []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00"), mimeGIF},
		{"pdf", []byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n1 0 obj"), mimePDF},
		{"ascii pdf", []byte("%PDF-1.4\n1 0 obj << >> endobj\n"), mimePDF},
		{"zip stored", sniffZipEntry("notes.txt", []byte("synthetic"), 0), mimeZIP},
		{"zip of go", sniffZipArchive(t, "a/one.txt", "a/two.txt"), mimeZIP},
		{"empty zip", []byte("PK\x05\x06" + strings.Repeat("\x00", 18)), mimeZIP},
		{"spanned zip", append([]byte("PK\x07\x08"), sniffZipEntry("x", nil, 0)...), mimeZIP},
		{"docx", sniffZipArchive(t, "[Content_Types].xml", "_rels/.rels", "word/document.xml"), mimeDOCX},
		{"xlsx", sniffZipArchive(t, "[Content_Types].xml", "_rels/.rels", "xl/workbook.xml"), mimeXLSX},
		{"pptx", sniffZipArchive(t, "[Content_Types].xml", "_rels/.rels", "ppt/presentation.xml"), mimePPTX},
		{"docx with sizes", append(append(sniffZipEntry("[Content_Types].xml", []byte("<Types/>"), 0),
			sniffZipEntry("_rels/.rels", []byte("<Relationships/>"), 8)...),
			sniffZipEntry("word/document.xml", []byte("<w:document/>"), 8)...), mimeDOCX},
		{"word folder without content types", sniffZipArchive(t, "word/readme.txt"), mimeZIP},
		{"odt", sniffODF(t, "application/vnd.oasis.opendocument.text"), "application/vnd.oasis.opendocument.text"},
		{"ods", sniffODF(t, "application/vnd.oasis.opendocument.spreadsheet"),
			"application/vnd.oasis.opendocument.spreadsheet"},
		{"epub", sniffODF(t, "application/epub+zip"), "application/epub+zip"},
		{"unknown stored type", sniffODF(t, "application/x-synthetic"), mimeZIP},
		{"compressed mimetype", sniffZipEntry("mimetype", []byte("application/epub+zip"), 8), mimeZIP},
		{"truncated zip header", []byte("PK\x03\x04\x14\x00"), mimeZIP},
		{"mp4", []byte("\x00\x00\x00\x20ftypisom\x00\x00\x02\x00isomiso2avc1mp41"), mimeMP4},
		{"mp4 mp42", []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"), mimeMP4},
		{"mov", []byte("\x00\x00\x00\x14ftypqt  \x20\x05\x03\x00qt  "), mimeQuickTime},
		{"heic", []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic"), mimeHEIC},
		{"heif", []byte("\x00\x00\x00\x18ftypmif1\x00\x00\x00\x00mif1heic"), mimeHEIF},
		{"avif", []byte("\x00\x00\x00\x1cftypavif\x00\x00\x00\x00avifmif1miaf"), mimeAVIF},
		{"m4a", []byte("\x00\x00\x00\x20ftypM4A \x00\x00\x02\x00M4A mp42isom\x00\x00\x00\x00"), mimeM4A},
		{"3gp", []byte("\x00\x00\x00\x14ftyp3gp4\x00\x00\x00\x003gp4"), mime3GPP},
		{"ftyp box too big", []byte("\x00\x01\x00\x00ftypisom\x00\x00\x02\x00isom"), mimeBinary},
		{"ftyp in text", []byte("abcdftypisom and then some words"), mimeText},
		{"ogg opus", sniffOgg("OpusHead\x01\x02\x38\x01\x80\xbb\x00\x00\x00\x00\x00"), mimeOGGAudio},
		{"ogg vorbis", sniffOgg("\x01vorbis\x00\x00\x00\x00\x02\x44\xac"), mimeOGGAudio},
		{"ogg theora", sniffOgg("\x80theora\x03\x02\x01"), mimeOGGVideo},
		{"ogg other", sniffOgg("\x00synthetic"), mimeOGG},
		{"ogg short", []byte("OggS\x00\x02\x00"), mimeOGG},
		{"mp3 id3", []byte("ID3\x04\x00\x00\x00\x00\x00\x00\xff\xfb"), mimeMP3},
		{"mp3 frame", []byte("\xff\xfb\x90\x44\x00\x00\x00\x00"), mimeMP3},
		{"mpeg2 layer3 frame", []byte("\xff\xf3\x48\xc4\x00\x00"), mimeMP3},
		{"aac adts", []byte("\xff\xf1\x50\x80\x02\x1f\xfc"), mimeBinary},
		{"mp3 reserved rate", []byte("\xff\xfb\x9c\x44"), mimeBinary},
		{"text", []byte("synthetic notes\nline two\r\n\ttabbed"), mimeText},
		{"cyrillic", []byte("Синтетичний текст, рядок 1\nрядок 2"), mimeText},
		{"emoji", []byte("ok 👍 done"), mimeText},
		{"bom", []byte("\xef\xbb\xbfwith a byte order mark"), mimeText},
		{"empty", nil, mimeText},
		{"rune cut by the window", []byte(cutRune), mimeText},
		{"rune cut by the end", endCut, mimeBinary},
		{"invalid utf-8", []byte("synthetic \xc3\x28 text"), mimeBinary},
		{"nul", []byte("synthetic\x00text"), mimeBinary},
		{"utf-16", []byte("\xff\xfes\x00y\x00n\x00"), mimeBinary},
		{"truncated jpeg", []byte("\xff\xd8"), mimeBinary},
		{"binary", []byte{0x01, 0x02, 0x03, 0xfe, 0xff}, mimeBinary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, Sniff(tc.data))
		})
	}
}

func TestSniffLooksAtTheWindowOnly(t *testing.T) {
	head := []byte(strings.Repeat("synthetic text ", sniffLen/15+1))[:sniffLen]
	require.Equal(t, mimeText, Sniff(append(head, 0, 0xff, 0xfe)), "a NUL after the window")
	require.Equal(t, mimeBinary, Sniff(append([]byte("\x00"), head...)))
	// A ZIP whose word/ entry starts past the window is a plain ZIP.
	pad := sniffZipEntry("[Content_Types].xml", bytes.Repeat([]byte("x"), sniffLen), 0)
	require.Equal(t, mimeZIP, Sniff(append(pad, sniffZipEntry("word/document.xml", nil, 0)...)))
}

func TestIsImageForAssistant(t *testing.T) {
	jpeg := []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01")
	for _, tc := range []struct {
		name string
		data []byte
		want bool
	}{
		{"jpeg", jpeg, true},
		{"png", []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), true},
		{"webp", []byte("RIFF\x24\x00\x00\x00WEBPVP8 "), true},
		{"gif", []byte("GIF89a\x01\x00\x01\x00"), true},
		{"jpeg at the cap", append(jpeg, make([]byte, MaxAssistantImage-len(jpeg))...), true},
		{"jpeg over the cap", append(jpeg, make([]byte, MaxAssistantImage-len(jpeg)+1)...), false},
		{"heic", []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic"), false},
		{"pdf", []byte("%PDF-1.7\n"), false},
		{"text", []byte("synthetic"), false},
		{"empty", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, IsImageForAssistant(tc.data))
		})
	}
}

func TestIsTextForAssistant(t *testing.T) {
	text := []byte(strings.Repeat("synthetic line, рядок\n", 200))
	atCap := bytes.Repeat([]byte("a"), MaxAssistantText)
	lateNUL := append(bytes.Repeat([]byte("a"), sniffLen*2), 0)
	lateBad := append(bytes.Repeat([]byte("a"), sniffLen*2), 0xff)
	for _, tc := range []struct {
		name string
		data []byte
		want bool
	}{
		{"text", text, true},
		{"empty", nil, true},
		{"at the cap", atCap, true},
		{"over the cap", append(atCap, 'a'), false},
		{"nul past the sniffed window", lateNUL, false},
		{"invalid utf-8 past the sniffed window", lateBad, false},
		{"ascii pdf", []byte("%PDF-1.4\n1 0 obj << >> endobj\n"), false},
		{"jpeg", []byte("\xff\xd8\xff\xe0"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, IsTextForAssistant(tc.data))
		})
	}
}

// sniffTypes are all the types Sniff may return, besides the stored types of zipStoredTypes.
var sniffTypes = map[string]bool{
	mimeJPEG: true, mimePNG: true, mimeWebP: true, mimeGIF: true, mimeHEIC: true, mimeHEIF: true, mimeAVIF: true,
	mimePDF: true, mimeZIP: true, mimeDOCX: true, mimeXLSX: true, mimePPTX: true, mimeMP4: true, mimeQuickTime: true,
	mime3GPP: true, mimeM4A: true, mimeOGGAudio: true, mimeOGGVideo: true, mimeOGG: true, mimeMP3: true, mimeText: true,
	mimeBinary: true,
}

func FuzzSniff(f *testing.F) {
	for _, seed := range [][]byte{
		nil, []byte("\xff\xd8\xff"), []byte("\x89PNG\r\n\x1a\n"), []byte("RIFF\x00\x00\x00\x00WEBP"), []byte("GIF89a"),
		[]byte("%PDF-"), sniffZipEntry("mimetype", []byte("application/epub+zip"), 0),
		append(sniffZipEntry("[Content_Types].xml", []byte("x"), 0), sniffZipEntry("xl/a", nil, 0)...),
		[]byte("PK\x03\x04\x14\x00\x08\x00\x08\x00"), []byte("\x00\x00\x00\x18ftypheic"), sniffOgg("OpusHead"),
		[]byte("ID3"), []byte("\xff\xfb\x90\x44"), []byte("text"), []byte("\xd0"),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		got := Sniff(data)
		if !sniffTypes[got] && !zipStoredTypes[got] {
			t.Fatalf("unknown type %q", got)
		}
		if len(data) > sniffLen+1 && Sniff(data[:sniffLen+1]) != got {
			t.Fatal("Sniff looked past its window")
		}
		if IsTextForAssistant(data) && (!utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0) {
			t.Fatal("binary data passed for text")
		}
		if IsImageForAssistant(data) && !strings.HasPrefix(got, "image/") {
			t.Fatal("a non-image passed for an image")
		}
	})
}
