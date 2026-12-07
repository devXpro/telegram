package tglite

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"github.com/devXpro/telegram/pkg/tl"
)

// Media to send: the InputMedia objects messages.sendMedia takes, built from a URL Telegram fetches itself, from an
// Upload, or from a photo or document Telegram already has (sent again without uploading it).

const (
	// maxURL bounds a URL handed to Telegram, in bytes: room for signed links of file storages.
	maxURL = 4096
	// maxMIME bounds a MIME type, in bytes.
	maxMIME = 255
)

// InputMediaPhotoExternal is a photo Telegram fetches from rawURL (inputMediaPhotoExternal). The URL must be http or
// https with a host and no user info; nothing here fetches it.
func InputMediaPhotoExternal(rawURL string) (*tl.Object, error) {
	if err := checkURL(rawURL); err != nil {
		return nil, err
	}
	return tl.Obj("inputMediaPhotoExternal", tl.F("url", rawURL)), nil
}

// InputMediaDocumentExternal is a file Telegram fetches from rawURL (inputMediaDocumentExternal), with the same rules
// as InputMediaPhotoExternal.
func InputMediaDocumentExternal(rawURL string) (*tl.Object, error) {
	if err := checkURL(rawURL); err != nil {
		return nil, err
	}
	return tl.Obj("inputMediaDocumentExternal", tl.F("url", rawURL)), nil
}

// InputMediaUploadedPhoto is an uploaded file sent as a photo (inputMediaUploadedPhoto): Telegram makes the photo
// and its sizes. file is the inputFile from Upload; a photo cannot be a big upload (inputFileBig), Telegram takes
// photos of up to 10 MB.
func InputMediaUploadedPhoto(file *tl.Object) (*tl.Object, error) {
	if !file.Is("inputFile") {
		return nil, fmt.Errorf("tglite: a photo is an inputFile from Upload of up to 10 MiB, not %s", objectName(file))
	}
	return tl.Obj("inputMediaUploadedPhoto", tl.F("file", file)), nil
}

// InputMediaUploadedDocument is an uploaded file sent as a file (inputMediaUploadedDocument): file is the inputFile or
// inputFileBig from Upload, name the file name people see (documentAttributeFilename), mime its MIME type
// (type/subtype, no parameters; lowercased). It carries no other attribute, and force_file is always set, as TDLib
// sets it for a document sent with content type detection off (FileType::DocumentAsFile): Telegram keeps the file as
// it is, and does not turn it into a video, an animation or a sticker.
func InputMediaUploadedDocument(file *tl.Object, name, mime string) (*tl.Object, error) {
	if !file.Is("inputFile") && !file.Is("inputFileBig") {
		return nil, fmt.Errorf("tglite: a document is an inputFile or inputFileBig from Upload, not %s",
			objectName(file))
	}
	if err := checkFileName(name); err != nil {
		return nil, err
	}
	mime, err := normMIME(mime)
	if err != nil {
		return nil, err
	}
	return tl.Obj("inputMediaUploadedDocument",
		tl.F("force_file", true),
		tl.F("file", file),
		tl.F("mime_type", mime),
		tl.F("attributes", []*tl.Object{tl.Obj("documentAttributeFilename", tl.F("file_name", name))}),
	), nil
}

// InputMediaPhoto sends a photo Telegram already has again (inputMediaPhoto), without uploading it: photo is the photo
// object of a message (or a link preview). protected says whether that message or its chat restricts saving and
// forwarding (noforwards): then ErrProtectedContent. ErrNoFile when photo is not a photo.
//
// An expired file reference comes back from messages.sendMedia as *FileReferenceError: the caller fetches the
// message again, builds the media anew, and sends with the same random id.
func InputMediaPhoto(photo *tl.Object, protected bool) (*tl.Object, error) {
	if protected {
		return nil, ErrProtectedContent
	}
	f, err := fileRefOf(photo, "photo")
	if err != nil {
		return nil, err
	}
	return tl.Obj("inputMediaPhoto", tl.F("id", f.inputRef("inputPhoto"))), nil
}

// InputMediaDocument sends a document Telegram already has again (inputMediaDocument), without uploading it: a file,
// a video, a voice message, a sticker. Like InputMediaPhoto otherwise.
func InputMediaDocument(doc *tl.Object, protected bool) (*tl.Object, error) {
	if protected {
		return nil, ErrProtectedContent
	}
	f, err := fileRefOf(doc, "document")
	if err != nil {
		return nil, err
	}
	return tl.Obj("inputMediaDocument", tl.F("id", f.inputRef("inputDocument"))), nil
}

// InputMediaWebPage is a link with its preview (inputMediaWebPage), sent with a message's text. optional is set: when
// Telegram can make no preview of rawURL, the text still goes out, without one, instead of the send failing with
// WEBPAGE_NOT_FOUND. The URL follows the rules of InputMediaPhotoExternal.
func InputMediaWebPage(rawURL string) (*tl.Object, error) {
	if err := checkURL(rawURL); err != nil {
		return nil, err
	}
	return tl.Obj("inputMediaWebPage", tl.F("optional", true), tl.F("url", rawURL)), nil
}

// inputRef is the InputPhoto or InputDocument (ctor) of the file: id, access hash and file reference.
func (f fileRef) inputRef(ctor string) *tl.Object {
	return tl.Obj(ctor, tl.F("id", f.id), tl.F("access_hash", f.accessHash),
		tl.F("file_reference", bytes.Clone(f.reference)))
}

// checkURL refuses what is not an absolute http or https URL with a host, no user info, no white space or control
// characters, of at most maxURL bytes. The URL never goes into the error (url.Parse's errors quote it).
func checkURL(rawURL string) error {
	if rawURL == "" || len(rawURL) > maxURL {
		return fmt.Errorf("tglite: a URL must have 1 to %d bytes", maxURL)
	}
	if strings.ContainsFunc(rawURL, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return errors.New("tglite: a URL must have no white space or control characters")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return errors.New("tglite: not a URL")
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Opaque != "" {
		return errors.New("tglite: a URL must be http or https, with a host and no user info")
	}
	return nil
}

// normMIME returns mime lowercased if it is a MIME type: type/subtype of token characters, no parameters.
func normMIME(mime string) (string, error) {
	m := strings.ToLower(mime)
	typ, sub, ok := strings.Cut(m, "/")
	if !ok || len(m) > maxMIME || !isMIMEToken(typ) || !isMIMEToken(sub) {
		return "", errors.New("tglite: a MIME type must be type/subtype, without parameters")
	}
	return m, nil
}

// isMIMEToken reports whether s is a non-empty name of a MIME type or subtype (RFC 6838 restricted names).
func isMIMEToken(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && !strings.ContainsRune("!#$&-^_.+", r) {
			return false
		}
	}
	return true
}
