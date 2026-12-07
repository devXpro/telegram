package core

import (
	"bytes"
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
	kind  string
	url   string // photo_url, file_url
	name  string // file, text_file
	mime  string
	data  []byte // file, text_file: the bytes the person said yes to
	sum   [sha256.Size]byte
	photo bool // a file sent as a photo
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
	mime := f.MIME
	if mime == "" {
		mime = sniffed
	}
	if err := checkNameAndMIME(f.Name, mime); err != nil {
		return nil, err
	}
	a := &attachment{kind: attachFile, name: f.Name, mime: strings.ToLower(mime), data: data, sum: sha256.Sum256(data),
		photo: f.Photo}
	if f.Photo {
		switch sniffed {
		case "image/jpeg", "image/png", "image/webp":
			a.mime = sniffed
		default:
			return nil, badAttach("A file sent as a photo is a JPEG, PNG or WebP image; this one is " + sniffed + ".")
		}
	}
	return a, nil
}

func checkTextFile(f *TextFile) (*attachment, error) {
	switch {
	case f.Text == "":
		return nil, badAttach("The text file is empty.")
	case len(f.Text) > maxTextFile:
		return nil, &Error{Code: "too_big", Words: fmt.Sprintf("A text file has at most %d KB.", maxTextFile>>10)}
	case !utf8.ValidString(f.Text):
		return nil, badAttach("The text file is not UTF-8.")
	}
	mime := f.MIME
	if mime == "" {
		mime = "text/plain"
	}
	if err := checkNameAndMIME(f.Name, mime); err != nil {
		return nil, err
	}
	data := []byte(f.Text)
	return &attachment{kind: attachTextFile, name: f.Name, mime: strings.ToLower(mime), data: data,
		sum: sha256.Sum256(data)}, nil
}

// checkNameAndMIME checks a file name and MIME type by the rules the client sends them with.
func checkNameAndMIME(name, mime string) error {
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
	if md.Protected {
		return protected()
	}
	a.src = source{ref: a.src.ref, chat: ch, msgID: m.ID, kind: md.Kind, name: md.FileName, mime: md.MIME,
		size: md.Size}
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
		out := fmt.Sprintf("%s %s (%s, %d bytes, SHA-256 %s…)", what, strconv.Quote(a.name), a.mime, len(a.data),
			hex.EncodeToString(a.sum[:8]))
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
	return fmt.Sprintf("%s of message #%d in %s (%s), sent again as a new message", what, src.msgID, src.chat.title,
		src.chat.ref)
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
// reference expired meanwhile.
func (s *Service) sendAgain(ctx context.Context, p *person, l *live, d *draft, out tglite.Outgoing) (tglite.Sent, error) {
	for try := 0; ; try++ {
		m, _, err := s.mediaMessage(ctx, p, l, d.att.src.ref)
		if err != nil {
			return tglite.Sent{}, err
		}
		md := m.Media
		if md.Protected {
			return tglite.Sent{}, protected()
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
