package core

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gotd/td/tgerr"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
)

// Attach is the attachment of a draft (telegram_prepare_message's attach): exactly one of its fields.
type Attach struct {
	// PhotoURL and FileURL are https (or http) links Telegram fetches itself when the message goes out, as a photo or
	// as a file: nothing is fetched by the module.
	PhotoURL string
	FileURL  string
	// File is a small file in base64, kept with the draft and uploaded when the message goes out.
	File *InlineFile
	// TextFile is a text the assistant wrote, sent as a file.
	TextFile *TextFile
	// MediaRef sends a photo or file of a message again (a media ref from telegram_read or telegram_search), as a new
	// message: no "Forwarded from".
	MediaRef string
}

// InlineFile is a file given inline.
type InlineFile struct {
	Name   string
	MIME   string // "" takes the type the bytes show
	Base64 string
	// Photo sends a JPEG, PNG or WebP image as a photo (Telegram shows it inline, recompressed) rather than as a file.
	Photo bool
}

// TextFile is a text given inline, sent as a file.
type TextFile struct {
	Name string
	Text string
	MIME string // "" is text/plain
}

// Limits of inline attachments: the hub's gatekeeper takes MCP requests of up to 1 MiB, base64 grows a file by a
// third.
const (
	maxInlineFile = 700 << 10
	maxTextFile   = tglite.MaxAssistantText
)

// Kinds of attachments.
const (
	attachPhotoURL = "photo_url"
	attachFileURL  = "file_url"
	attachFile     = "file"
	attachTextFile = "text_file"
	attachMediaRef = "media_ref"
)

// attachment is a draft's attachment as it goes out.
type attachment struct {
	kind string
	url  string // photo_url, file_url
	name string // file, text_file
	mime string // what goes out: by the bytes
	// declared is the type the assistant declared when the bytes say otherwise (the draft warns), else "".
	declared string
	data     []byte // file, text_file: the bytes the person said yes to
	sum      [sha256.Size]byte
	photo    bool // a file sent as a photo
	// src is the message whose media a media_ref sends again, and what it showed at the draft.
	src source
}

// source is the message of a media_ref.
type source struct {
	ref   string // the media ref
	chat  *chat
	msgID int
	kind  tglite.MediaKind
	name  string
	mime  string
	size  int64
	// file is the photo or document the draft showed: the send goes out with it or not at all.
	file fileID
}

// fileID names a photo or document on Telegram: its constructor, id and access hash.
type fileID struct {
	ctor     string
	id, hash int64
}

func fileOf(raw *tl.Object) fileID {
	id, _ := raw.Long("id")
	hash, _ := raw.Long("access_hash")
	return fileID{ctor: raw.Name, id: id, hash: hash}
}

func mediaChanged() error {
	return &Error{Code: "changed", Words: "The message's media changed since the draft; nothing was sent. Prepare " +
		"it again."}
}

// holdsBytes reports whether the attachment keeps a file's bytes in memory.
func (a *attachment) holdsBytes() bool { return a != nil && a.data != nil }

func badAttach(words string) error { return &Error{Code: "bad_attach", Words: words} }

// checkAttach checks an attachment before anything reaches Telegram; nil for none.
func (s *Service) checkAttach(in *Attach) (*attachment, error) {
	if in == nil {
		return nil, nil
	}
	n := 0
	for _, set := range []bool{in.PhotoURL != "", in.FileURL != "", in.File != nil, in.TextFile != nil, in.MediaRef != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		return nil, badAttach("attach takes exactly one of photo_url, file_url, file, text_file and media_ref.")
	}
	switch {
	case in.PhotoURL != "":
		if _, err := tglite.InputMediaPhotoExternal(in.PhotoURL); err != nil {
			return nil, badAttach("photo_url is an https link to a photo, without user or password: " + err.Error())
		}
		return &attachment{kind: attachPhotoURL, url: in.PhotoURL}, nil
	case in.FileURL != "":
		if _, err := tglite.InputMediaDocumentExternal(in.FileURL); err != nil {
			return nil, badAttach("file_url is an https link to a file, without user or password: " + err.Error())
		}
		return &attachment{kind: attachFileURL, url: in.FileURL}, nil
	case in.File != nil:
		return checkFile(in.File)
	case in.TextFile != nil:
		return checkTextFile(in.TextFile)
	}
	if _, _, ok := parseMediaRef(in.MediaRef); !ok {
		return nil, badAttach("media_ref is the ref of a photo or file from telegram_read or telegram_search, " +
			"like u42/7.")
	}
	return &attachment{kind: attachMediaRef, src: source{ref: in.MediaRef}}, nil
}

func checkFile(f *InlineFile) (*attachment, error) {
	data, err := base64.StdEncoding.DecodeString(f.Base64)
	switch {
	case err != nil:
		return nil, badAttach("file.base64 is the file in standard base64.")
	case len(data) == 0:
		return nil, badAttach("The file is empty.")
	case len(data) > maxInlineFile:
		return nil, &Error{Code: "too_big", Words: fmt.Sprintf("An inline file has at most %d KB. Send bigger files "+
			"by file_url, or put them into Saved Messages in Telegram and send them on by media_ref.",
			maxInlineFile>>10)}
	}
	sniffed := tglite.Sniff(data)
	declared := strings.ToLower(f.MIME)
	if err := checkNameAndMIME(f.Name, cmp.Or(declared, sniffed)); err != nil {
		return nil, err
	}
	a := &attachment{kind: attachFile, name: f.Name, data: data, sum: sha256.Sum256(data), photo: f.Photo}
	a.mime, a.declared = typeOf(declared, sniffed)
	if f.Photo {
		switch sniffed {
		case "image/jpeg", "image/png", "image/webp":
		default:
			return nil, badAttach("A file sent as a photo is a JPEG, PNG or WebP image; this one is " + sniffed + ".")
		}
	}
	return a, nil
}

// typeOf is the type a file goes out with, by its bytes (sniffed), not by what the assistant declared: the declared
// type only refines a text (text/csv for text/plain bytes). When the declared type says something else than the
// bytes, it is returned as mismatch for the draft's warning; an undeclared or application/octet-stream type is no
// mismatch.
func typeOf(declared, sniffed string) (mime, mismatch string) {
	switch {
	case declared == "", declared == sniffed, declared == "application/octet-stream":
		return sniffed, ""
	case sniffed == "text/plain" && (strings.HasPrefix(declared, "text/") || textTypes[declared]):
		return declared, ""
	}
	return sniffed, declared
}

// warnings are the draft's warning lines about the attachment: a declared type its bytes contradict, invisible
// characters in a file's name.
func (a *attachment) warnings() string {
	var b strings.Builder
	if a.declared != "" {
		fmt.Fprintf(&b, "Warning: the file is declared as %s, but its bytes are %s: it goes out as %s. Ask the "+
			"person whether this is the file they mean.\n", strconv.Quote(a.declared), a.mime, a.mime)
	}
	if a.name != "" {
		b.WriteString(hiddenWarning("the file name", a.name))
	}
	return b.String()
}

func checkTextFile(f *TextFile) (*attachment, error) {
	switch {
	case f.Text == "":
		return nil, badAttach("The text file is empty.")
	case len(f.Text) > maxTextFile:
		return nil, &Error{Code: "too_big", Words: fmt.Sprintf("A text file has at most %d KB.", maxTextFile>>10)}
	case !utf8.ValidString(f.Text):
		return nil, badAttach("The text file is not UTF-8.")
	case hasTags(f.Text):
		return nil, tagsRefused("The text file")
	}
	declared := strings.ToLower(cmp.Or(f.MIME, "text/plain"))
	if err := checkNameAndMIME(f.Name, declared); err != nil {
		return nil, err
	}
	data := []byte(f.Text)
	a := &attachment{kind: attachTextFile, name: f.Name, data: data, sum: sha256.Sum256(data)}
	a.mime, a.declared = typeOf(declared, tglite.Sniff(data))
	return a, nil
}

// checkNameAndMIME checks a file name and MIME type by the rules the client sends them with; a name may not hide
// text in Unicode tag characters.
func checkNameAndMIME(name, mime string) error {
	if hasTags(name) {
		return tagsRefused("The file name")
	}
	if _, err := tglite.InputMediaUploadedDocument(tl.Obj("inputFile"), name, mime); err != nil {
		return badAttach("A file needs a name (no path, no control characters, at most 255 bytes) and a MIME type " +
			"like text/csv: " + err.Error())
	}
	return nil
}

// resolveSource finds the message of a media_ref among the person's chats: it must have a photo or file that may be
// sent on.
func (s *Service) resolveSource(ctx context.Context, p *person, l *live, a *attachment) error {
	m, ch, err := s.mediaMessage(ctx, p, l, a.src.ref)
	if err != nil {
		return err
	}
	md := m.Media
	if err := mayCopy(ctx, l, md); err != nil {
		return err
	}
	a.src = source{ref: a.src.ref, chat: ch, msgID: m.ID, kind: md.Kind, name: md.FileName, mime: md.MIME,
		size: md.Size, file: fileOf(md.Raw)}
	return nil
}

// describe is the attachment's identity in a draft.
func (a *attachment) describe() string {
	switch a.kind {
	case attachPhotoURL:
		return "a photo that Telegram fetches from " + a.url
	case attachFileURL:
		return "a file that Telegram fetches from " + a.url
	case attachFile, attachTextFile:
		what := "the file"
		switch {
		case a.photo:
			what = "the photo"
		case a.kind == attachTextFile:
			what = "the text file"
		}
		out := fmt.Sprintf("%s %s (%s, %d bytes, %s)", what, strconv.Quote(reveal(a.name)), a.mime, len(a.data),
			a.identity())
		if a.photo {
			out += ", sent as a photo"
		}
		return out
	}
	src := a.src
	what := "the " + string(src.kind)
	if src.name != "" {
		what += " " + strconv.Quote(oneLine(src.name))
	}
	var facts []string
	if src.mime != "" {
		facts = append(facts, src.mime)
	}
	if src.size > 0 {
		facts = append(facts, strconv.FormatInt(src.size, 10)+" bytes")
	}
	if len(facts) > 0 {
		what += " (" + strings.Join(facts, ", ") + ")"
	}
	return fmt.Sprintf("%s of message #%d in %s (%s), sent again as a new message (%s)", what, src.msgID,
		src.chat.title, src.chat.ref, a.identity())
}

// sumShown is how much of an inline file's SHA-256 its identity shows: 128 bits, so that two files with the same
// identity cannot be made (a collision costs about 2^64 tries).
const sumShown = 16

// identity names the attachment in the draft's attachment line and in the send's arguments: "sha256:" and the start
// of an inline file's SHA-256, the photo or document a media_ref pinned ("photo 5000000001"), or the link Telegram
// fetches. "" for none.
func (a *attachment) identity() string {
	switch {
	case a == nil:
		return ""
	case a.kind == attachPhotoURL, a.kind == attachFileURL:
		return reveal(a.url)
	case a.kind == attachMediaRef:
		return a.src.file.ctor + " " + strconv.FormatInt(a.src.file.id, 10)
	}
	return "sha256:" + hex.EncodeToString(a.sum[:sumShown])
}

// previewBytes is how much of a text file the draft shows.
const previewBytes = 2 << 10

// content shows the person what a text file says: all of it up to previewBytes, else its first previewBytes (cut at
// a character) and how many bytes are not shown. Each line follows "| ", so nothing in the file can pose as a line
// of the draft. "" for any other attachment.
func (a *attachment) content() string {
	if a == nil || a.kind != attachTextFile {
		return ""
	}
	shown := a.data
	if len(shown) > previewBytes {
		cut := previewBytes
		for cut > 0 && !utf8.RuneStart(shown[cut]) {
			cut--
		}
		shown = shown[:cut]
	}
	var b strings.Builder
	b.WriteString(hiddenWarning("the text file", string(a.data)))
	if len(shown) == len(a.data) {
		fmt.Fprintf(&b, "The text file says (all %d bytes, each line after \"| \"):\n", len(a.data))
	} else {
		fmt.Fprintf(&b, "The text file says (its first %d of %d bytes, each line after \"| \"):\n", len(shown),
			len(a.data))
	}
	for line := range strings.SplitSeq(reveal(string(shown)), "\n") {
		b.WriteString("| " + line + "\n")
	}
	if more := len(a.data) - len(shown); more > 0 {
		fmt.Fprintf(&b, "… (%d more bytes not shown)\n", more)
	}
	return b.String()
}

// sendAttached sends a draft with its attachment: a URL Telegram fetches, the draft's bytes uploaded now (after the
// person's yes; Telegram keeps uploaded parts only for a while), or a photo or file of a message sent again.
func (s *Service) sendAttached(ctx context.Context, p *person, l *live, d *draft, out tglite.Outgoing) (tglite.Sent, error) {
	a := d.att
	var err error
	switch a.kind {
	case attachPhotoURL:
		out.Media, err = tglite.InputMediaPhotoExternal(a.url)
	case attachFileURL:
		out.Media, err = tglite.InputMediaDocumentExternal(a.url)
	case attachFile, attachTextFile:
		return s.sendUploaded(ctx, p, l, d, out)
	case attachMediaRef:
		return s.sendAgain(ctx, p, l, d, out)
	}
	if err != nil {
		return tglite.Sent{}, err
	}
	return l.msgr.Send(ctx, d.chat.peer, out)
}

// sendUploaded uploads the draft's bytes and sends them; once more if Telegram lost the parts meanwhile.
func (s *Service) sendUploaded(ctx context.Context, p *person, l *live, d *draft, out tglite.Outgoing) (tglite.Sent, error) {
	a := d.att
	done, err := p.transfer(ctx)
	if err != nil {
		return tglite.Sent{}, err
	}
	defer done()
	for try := 0; ; try++ {
		file, info, err := l.conn.Upload(ctx, bytes.NewReader(a.data), int64(len(a.data)), a.name)
		if err != nil {
			return tglite.Sent{}, err
		}
		if info.SHA256 != a.sum || info.Size != int64(len(a.data)) {
			return tglite.Sent{}, &Error{Code: "changed", Words: "The file that went up is not the one in the draft; " +
				"nothing was sent. Prepare the message again."}
		}
		if a.photo {
			out.Media, err = tglite.InputMediaUploadedPhoto(file)
		} else {
			out.Media, err = tglite.InputMediaUploadedDocument(file, a.name, a.mime)
		}
		if err != nil {
			return tglite.Sent{}, err
		}
		sent, err := l.msgr.Send(ctx, d.chat.peer, out)
		if try == 0 && partMissing(err) {
			continue // the same random id: a send that went through is not doubled
		}
		return sent, err
	}
}

// partMissing reports Telegram's FILE_PART_X_MISSING: it no longer has a part of an upload.
func partMissing(err error) bool {
	rpc, ok := tgerr.As(err)
	return ok && strings.HasPrefix(rpc.Type, "FILE_PART_") && strings.HasSuffix(rpc.Type, "_MISSING")
}

// sendAgain sends the photo or file of a media_ref's message again, with a fresh file reference; once more if the
// reference expired meanwhile. The message is fetched again only for the fresh reference: its media must still be
// the file the draft showed (a sender may edit a message's media), else nothing goes out.
func (s *Service) sendAgain(ctx context.Context, p *person, l *live, d *draft, out tglite.Outgoing) (tglite.Sent, error) {
	for try := 0; ; try++ {
		m, _, err := s.mediaMessage(ctx, p, l, d.att.src.ref)
		if err != nil {
			return tglite.Sent{}, err
		}
		md := m.Media
		if err := mayCopy(ctx, l, md); err != nil {
			return tglite.Sent{}, err
		}
		if fileOf(md.Raw) != d.att.src.file {
			return tglite.Sent{}, mediaChanged()
		}
		if md.Raw.Is("photo") {
			out.Media, err = tglite.InputMediaPhoto(md.Raw, md.Protected)
		} else {
			out.Media, err = tglite.InputMediaDocument(md.Raw, md.Protected)
		}
		if err != nil {
			return tglite.Sent{}, err
		}
		out.Source = md
		sent, err := l.msgr.Send(ctx, d.chat.peer, out)
		var refErr *tglite.FileReferenceError
		if try == 0 && errors.As(err, &refErr) {
			continue
		}
		return sent, err
	}
}
