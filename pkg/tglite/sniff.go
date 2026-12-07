package tglite

import (
	"bytes"
	"encoding/binary"
	"strings"
	"unicode/utf8"
)

// What the assistant may be given of a file (LIB-PLAN §5): an image up to MaxAssistantImage bytes, a text up to
// MaxAssistantText bytes.
const (
	// MaxAssistantImage is the largest image the assistant gets: 5 MiB.
	MaxAssistantImage = 5 << 20
	// MaxAssistantText is the largest text file the assistant gets: 256 KiB.
	MaxAssistantText = 256 << 10
)

// sniffLen is how much of a file Sniff looks at.
const sniffLen = 4 << 10

// The types Sniff tells apart.
const (
	mimeJPEG      = "image/jpeg"
	mimePNG       = "image/png"
	mimeWebP      = "image/webp"
	mimeGIF       = "image/gif"
	mimeHEIC      = "image/heic"
	mimeHEIF      = "image/heif"
	mimeAVIF      = "image/avif"
	mimePDF       = "application/pdf"
	mimeZIP       = "application/zip"
	mimeDOCX      = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	mimeXLSX      = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	mimePPTX      = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	mimeMP4       = "video/mp4"
	mimeQuickTime = "video/quicktime"
	mime3GPP      = "video/3gpp"
	mimeM4A       = "audio/mp4"
	mimeOGGAudio  = "audio/ogg"
	mimeOGGVideo  = "video/ogg"
	mimeOGG       = "application/ogg"
	mimeMP3       = "audio/mpeg"
	mimeText      = "text/plain"
	mimeBinary    = "application/octet-stream"
)

// zipStoredTypes are the types a ZIP container names in a stored first entry "mimetype" (OpenDocument, EPUB).
var zipStoredTypes = map[string]bool{
	"application/vnd.oasis.opendocument.text":                  true,
	"application/vnd.oasis.opendocument.text-template":         true,
	"application/vnd.oasis.opendocument.spreadsheet":           true,
	"application/vnd.oasis.opendocument.spreadsheet-template":  true,
	"application/vnd.oasis.opendocument.presentation":          true,
	"application/vnd.oasis.opendocument.presentation-template": true,
	"application/vnd.oasis.opendocument.graphics":              true,
	"application/vnd.oasis.opendocument.graphics-template":     true,
	"application/epub+zip":                                     true,
}

// Sniff names the type of a file by its first bytes (its magic numbers), never by a declared name or type:
//
//   - images: JPEG, PNG, WebP, GIF, and HEIC, HEIF and AVIF (so that they are not taken for video);
//   - PDF;
//   - ZIP, and its OOXML (docx, xlsx, pptx), OpenDocument and EPUB kinds when the names of its first entries show
//     them;
//   - MP4 and QuickTime (an ISO media file's major brand), OGG (Opus, Vorbis, Theora), MP3;
//   - text: valid UTF-8 without NUL bytes in the first 4 KiB;
//   - anything else: application/octet-stream.
//
// It looks at the first 4 KiB of data at most, and decodes nothing: no image, document or archive is opened. The
// type is a label for a policy (see IsImageForAssistant, IsTextForAssistant), not a promise that the file is valid.
func Sniff(data []byte) string {
	b := data
	cut := len(b) > sniffLen
	if cut {
		b = b[:sniffLen]
	}
	switch {
	case hasPrefix(b, "\xff\xd8\xff"):
		return mimeJPEG
	case hasPrefix(b, "\x89PNG\r\n\x1a\n"):
		return mimePNG
	case hasPrefix(b, "RIFF") && len(b) >= 12 && string(b[8:12]) == "WEBP":
		return mimeWebP
	case hasPrefix(b, "GIF87a"), hasPrefix(b, "GIF89a"):
		return mimeGIF
	case hasPrefix(b, "%PDF-"):
		return mimePDF
	case hasPrefix(b, "PK\x03\x04"):
		return sniffZIP(b)
	case hasPrefix(b, "PK\x05\x06"), hasPrefix(b, "PK\x07\x08"):
		// An empty archive, a spanned one.
		return mimeZIP
	case isISOMedia(b):
		return sniffISOMedia(b)
	case hasPrefix(b, "OggS\x00"):
		return sniffOGG(b)
	case hasPrefix(b, "ID3"), isMP3Frame(b):
		return mimeMP3
	case isText(b, cut):
		return mimeText
	}
	return mimeBinary
}

// IsImageForAssistant reports whether data may go to the assistant as an image: a JPEG, PNG, WebP or GIF by its magic
// bytes, of at most MaxAssistantImage bytes.
func IsImageForAssistant(data []byte) bool {
	if len(data) > MaxAssistantImage {
		return false
	}
	switch Sniff(data) {
	case mimeJPEG, mimePNG, mimeWebP, mimeGIF:
		return true
	}
	return false
}

// IsTextForAssistant reports whether data may go to the assistant as text: at most MaxAssistantText bytes that Sniff
// takes for text, valid UTF-8 without NUL bytes to the end (not only in the 4 KiB Sniff looks at).
func IsTextForAssistant(data []byte) bool {
	return len(data) <= MaxAssistantText && Sniff(data) == mimeText && utf8.Valid(data) &&
		bytes.IndexByte(data, 0) < 0
}

func hasPrefix(b []byte, prefix string) bool {
	return len(b) >= len(prefix) && string(b[:len(prefix)]) == prefix
}

// The ZIP local file header (APPNOTE 4.3.7): the fields sniffZIP reads, by offset.
const (
	zipHeaderLen  = 30
	zipFlagsAt    = 6
	zipMethodAt   = 8
	zipCompSizeAt = 18
	zipNameLenAt  = 26
	zipExtraLenAt = 28
	zipDescriptor = 1 << 3 // the sizes follow the data (a data descriptor)
	zipStored     = 0      // compression method: none
	zipMaxEntries = 8
	zipMaxTypeLen = 128 // the longest "mimetype" content read
)

// sniffZIP names a ZIP archive by the names of its first entries, read from their local file headers inside b; nothing
// is decompressed.
//
//   - OpenDocument and EPUB store their type as the content of a first entry "mimetype", uncompressed: it is taken
//     when it is one of zipStoredTypes.
//   - OOXML has an entry "[Content_Types].xml" and its parts under "word/", "xl/" or "ppt/".
//
// The walk stops at zipMaxEntries entries, at the end of b, or at anything that is not a local file header.
func sniffZIP(b []byte) string {
	var contentTypes bool
	var office string
	off := 0
	for i := 0; i < zipMaxEntries && len(b)-off >= zipHeaderLen && hasPrefix(b[off:], "PK\x03\x04"); i++ {
		h := b[off:]
		flags := binary.LittleEndian.Uint16(h[zipFlagsAt:])
		method := binary.LittleEndian.Uint16(h[zipMethodAt:])
		compSize := int64(binary.LittleEndian.Uint32(h[zipCompSizeAt:]))
		nameEnd := zipHeaderLen + int(binary.LittleEndian.Uint16(h[zipNameLenAt:]))
		if nameEnd > len(h) {
			break
		}
		name := string(h[zipHeaderLen:nameEnd])
		dataAt := int64(nameEnd) + int64(binary.LittleEndian.Uint16(h[zipExtraLenAt:]))
		if i == 0 && name == "mimetype" {
			if method == zipStored && flags&zipDescriptor == 0 && compSize <= zipMaxTypeLen &&
				dataAt+compSize <= int64(len(h)) {
				if t := string(h[dataAt : dataAt+compSize]); zipStoredTypes[t] {
					return t
				}
			}
			return mimeZIP
		}
		switch {
		case name == "[Content_Types].xml":
			contentTypes = true
		case office != "":
		case strings.HasPrefix(name, "word/"):
			office = mimeDOCX
		case strings.HasPrefix(name, "xl/"):
			office = mimeXLSX
		case strings.HasPrefix(name, "ppt/"):
			office = mimePPTX
		}
		if contentTypes && office != "" {
			return office
		}
		next := int64(off) + dataAt + compSize
		if flags&zipDescriptor != 0 {
			// The sizes follow the data: the next entry is found by its signature.
			if int64(off)+dataAt > int64(len(b)) {
				break
			}
			j := bytes.Index(b[int64(off)+dataAt:], []byte("PK\x03\x04"))
			if j < 0 {
				break
			}
			next = int64(off) + dataAt + int64(j)
		}
		if next <= int64(off) || next > int64(len(b)) {
			break
		}
		off = int(next)
	}
	return mimeZIP
}

// isISOMedia reports whether b starts with the ftyp box of an ISO base media file: a size of a few bytes to a few
// KiB (so never text), the type "ftyp", then the major brand.
func isISOMedia(b []byte) bool {
	if len(b) < 16 || string(b[4:8]) != "ftyp" {
		return false
	}
	size := binary.BigEndian.Uint32(b)
	return size >= 16 && size <= sniffLen && size%4 == 0
}

// sniffISOMedia names an ISO base media file (MP4, QuickTime, HEIF, AVIF, …) by the major brand of its ftyp box.
func sniffISOMedia(b []byte) string {
	brand := string(b[8:12])
	switch {
	case brand == "qt  ":
		return mimeQuickTime
	case brand == "heic", brand == "heix", brand == "heim", brand == "heis", brand == "hevc", brand == "hevx",
		brand == "hevm", brand == "hevs":
		return mimeHEIC
	case brand == "mif1", brand == "msf1":
		return mimeHEIF
	case brand == "avif", brand == "avis":
		return mimeAVIF
	case brand == "M4A ", brand == "M4B ", brand == "M4P ":
		return mimeM4A
	case strings.HasPrefix(brand, "3gp"), strings.HasPrefix(brand, "3g2"):
		return mime3GPP
	}
	return mimeMP4
}

// sniffOGG names an OGG stream by the codec header that opens its first packet.
func sniffOGG(b []byte) string {
	if len(b) < 27 {
		return mimeOGG
	}
	packet := b[min(27+int(b[26]), len(b)):]
	switch {
	case hasPrefix(packet, "OpusHead"), hasPrefix(packet, "\x01vorbis"), hasPrefix(packet, "\x7fFLAC"),
		hasPrefix(packet, "Speex   "):
		return mimeOGGAudio
	case hasPrefix(packet, "\x80theora"):
		return mimeOGGVideo
	}
	return mimeOGG
}

// isMP3Frame reports whether b starts with the header of an MPEG audio layer III frame (a file without an ID3 tag).
func isMP3Frame(b []byte) bool {
	if len(b) < 4 || b[0] != 0xff || b[1]&0xe0 != 0xe0 {
		return false
	}
	version := (b[1] >> 3) & 3 // 1 is reserved
	layer := (b[1] >> 1) & 3   // 1 is layer III
	bitrate := b[2] >> 4       // 0 (free) and 15 (bad) are not taken
	rate := (b[2] >> 2) & 3    // 3 is reserved
	emphasis := b[3] & 3       // 2 is reserved
	return version != 1 && layer == 1 && bitrate != 0 && bitrate != 15 && rate != 3 && emphasis != 2
}

// isText reports whether b is valid UTF-8 without NUL bytes. A rune cut by the end of b is accepted when b is only the
// start of the file (cut).
func isText(b []byte, cut bool) bool {
	if bytes.IndexByte(b, 0) >= 0 {
		return false
	}
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n <= 1 {
			return cut && !utf8.FullRune(b)
		}
		b = b[n:]
	}
	return true
}
