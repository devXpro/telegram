package tglitetest

import (
	"bytes"
	"slices"

	"github.com/gotd/td/tgerr"

	"github.com/devXpro/telegram/pkg/tl"
)

// PhotoSize is a size of a photo or a thumbnail of a document, with its bytes.
type PhotoSize struct {
	Type string // Telegram's size letter: "m", "x", "y"…
	W, H int
	Data []byte
}

// File is a photo or a document the fake stores. Its file reference changes with ExpireFileReferences.
type File struct {
	ID, AccessHash int64
	// DC is where the file lives: upload.getFile on another DC gets FILE_MIGRATE_X.
	DC    int
	Photo bool
	// Sizes are a photo's sizes or a document's thumbnails.
	Sizes []PhotoSize
	// Name, MIME and Data are a document's file name (none when empty), type and bytes.
	Name, MIME string
	Data       []byte
	// Attributes are a document's attributes besides its file name (documentAttributeVideo, …Sticker, …).
	Attributes []*tl.Object

	ref  []byte
	date int
}

// AddPhoto adds a photo on DC 2 with its sizes.
func (t *Telegram) AddPhoto(sizes ...PhotoSize) *File {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := &File{ID: t.id(), AccessHash: randInt64(), DC: 2, Photo: true, Sizes: slices.Clone(sizes),
		ref: randBytes(16), date: int(t.now().Unix())}
	t.files[f.ID] = f
	return f
}

// AddDocument adds a document on DC 2: its file name (none when ""), MIME type, bytes, thumbnails and other
// attributes.
func (t *Telegram) AddDocument(name, mime string, data []byte, thumbs []PhotoSize, attrs ...*tl.Object) *File {
	t.mu.Lock()
	defer t.mu.Unlock()
	f := &File{ID: t.id(), AccessHash: randInt64(), DC: 2, Sizes: slices.Clone(thumbs), Name: name, MIME: mime,
		Data: bytes.Clone(data), Attributes: attrs, ref: randBytes(16), date: int(t.now().Unix())}
	t.files[f.ID] = f
	return f
}

// MoveFile puts a file on another DC.
func (t *Telegram) MoveFile(f *File, dc int) {
	t.mu.Lock()
	f.DC = dc
	t.mu.Unlock()
}

// ExpireFileReferences gives every file a new file reference: the old ones get FILE_REFERENCE_EXPIRED, and a message
// read again carries the new one.
func (t *Telegram) ExpireFileReferences() {
	t.mu.Lock()
	for _, f := range t.files {
		f.ref = randBytes(16)
	}
	t.mu.Unlock()
}

// Object is the photo or document object of the file, with its current file reference.
func (t *Telegram) Object(f *File) *tl.Object {
	t.mu.Lock()
	defer t.mu.Unlock()
	return f.object()
}

func sizeObjects(sizes []PhotoSize) []*tl.Object {
	out := make([]*tl.Object, 0, len(sizes))
	for _, s := range sizes {
		out = append(out, tl.Obj("photoSize", tl.F("type", s.Type), tl.F("w", s.W), tl.F("h", s.H),
			tl.F("size", len(s.Data))))
	}
	return out
}

// object is the TL photo or document; call with t.mu held.
func (f *File) object() *tl.Object {
	if f.Photo {
		return tl.Obj("photo", tl.F("id", f.ID), tl.F("access_hash", f.AccessHash),
			tl.F("file_reference", bytes.Clone(f.ref)), tl.F("date", f.date), tl.F("sizes", sizeObjects(f.Sizes)),
			tl.F("dc_id", f.DC))
	}
	attrs := slices.Clone(f.Attributes)
	if f.Name != "" {
		attrs = append(attrs, tl.Obj("documentAttributeFilename", tl.F("file_name", f.Name)))
	}
	o := tl.Obj("document", tl.F("id", f.ID), tl.F("access_hash", f.AccessHash),
		tl.F("file_reference", bytes.Clone(f.ref)), tl.F("date", f.date), tl.F("mime_type", f.MIME),
		tl.F("size", int64(len(f.Data))), tl.F("dc_id", f.DC), tl.F("attributes", attrs))
	if len(f.Sizes) > 0 {
		o.Fields = append(o.Fields, tl.F("thumbs", sizeObjects(f.Sizes)))
	}
	return o
}

// media is the MessageMedia of the file; call with t.mu held.
func (f *File) media(flags []tl.Field) *tl.Object {
	if f.Photo {
		return tl.Obj("messageMediaPhoto", tl.F("photo", f.object()))
	}
	return tl.Obj("messageMediaDocument", append([]tl.Field{tl.F("document", f.object())}, flags...)...)
}

// Downloads of upload.getFile, by Telegram's rules (core.telegram.org/api/files).
const (
	chunkAlign = 4 << 10
	chunkMax   = 1 << 20
	partMax    = 512 << 10
)

// getFile answers upload.getFile on dc.
func (t *Telegram) getFile(dc int, req *tl.Object) (tl.Value, error) {
	loc := objOf(req, "location")
	offset := longOf(req, "offset")
	limit := intOf(req, "limit")
	switch {
	case limit <= 0 || limit%chunkAlign != 0 || chunkMax%limit != 0:
		return nil, tgerr.New(400, "LIMIT_INVALID")
	case offset < 0 || offset%chunkAlign != 0 || offset/chunkMax != (offset+int64(limit)-1)/chunkMax:
		return nil, tgerr.New(400, "OFFSET_INVALID")
	}
	f := t.files[longOf(loc, "id")]
	switch {
	case !loc.Is("inputPhotoFileLocation") && !loc.Is("inputDocumentFileLocation"):
		return nil, tgerr.New(400, "LOCATION_INVALID")
	case f == nil || f.Photo != loc.Is("inputPhotoFileLocation") || f.AccessHash != longOf(loc, "access_hash"):
		return nil, tgerr.New(400, "LOCATION_INVALID")
	case !bytes.Equal(f.ref, bytesOf(loc, "file_reference")):
		return nil, tgerr.New(400, "FILE_REFERENCE_EXPIRED")
	case f.DC != dc:
		return nil, tgerr.New(303, "FILE_MIGRATE_"+itoa(f.DC))
	}
	data := f.Data
	if thumb := strOf(loc, "thumb_size"); thumb != "" || f.Photo {
		i := slices.IndexFunc(f.Sizes, func(s PhotoSize) bool { return s.Type == thumb })
		if i < 0 {
			return nil, tgerr.New(400, "LOCATION_INVALID")
		}
		data = f.Sizes[i].Data
	}
	var part []byte
	if offset < int64(len(data)) {
		part = data[offset:min(offset+int64(limit), int64(len(data)))]
	}
	return tl.Obj("upload.file", tl.F("type", tl.Obj("storage.fileUnknown")), tl.F("mtime", f.date),
		tl.F("bytes", bytes.Clone(part))), nil
}

// upload is a file being uploaded: its parts by number.
type upload struct {
	parts map[int][]byte
	total int // saveBigFilePart's file_total_parts; 0 for a small file
}

// savePart answers upload.saveFilePart and upload.saveBigFilePart.
func (t *Telegram) savePart(req *tl.Object, big bool) (tl.Value, error) {
	id, part, data := longOf(req, "file_id"), intOf(req, "file_part"), bytesOf(req, "bytes")
	switch {
	case id == 0:
		return nil, tgerr.New(400, "FILE_PART_INVALID")
	case part < 0 || part >= 4000:
		return nil, tgerr.New(400, "FILE_PART_INVALID")
	case len(data) == 0 || len(data) > partMax:
		return nil, tgerr.New(400, "FILE_PART_SIZE_INVALID")
	}
	u := t.uploads[id]
	if u == nil {
		u = &upload{parts: map[int][]byte{}}
		t.uploads[id] = u
	}
	if big {
		total := intOf(req, "file_total_parts")
		if total <= 0 || part >= total || u.total != 0 && u.total != total {
			return nil, tgerr.New(400, "FILE_PARTS_INVALID")
		}
		u.total = total
	}
	u.parts[part] = bytes.Clone(data)
	return true, nil
}

// uploaded assembles the bytes of the file an InputFile names; FILE_PART_X_MISSING for a part it never got.
func (t *Telegram) uploaded(in *tl.Object) ([]byte, error) {
	if !in.Is("inputFile") && !in.Is("inputFileBig") {
		return nil, tgerr.New(400, "FILE_PARTS_INVALID")
	}
	u := t.uploads[longOf(in, "id")]
	parts := intOf(in, "parts")
	if parts <= 0 || u == nil {
		return nil, tgerr.New(400, "FILE_PARTS_INVALID")
	}
	var b bytes.Buffer
	for i := range parts {
		p, ok := u.parts[i]
		if !ok {
			return nil, tgerr.New(400, "FILE_PART_"+itoa(i)+"_MISSING")
		}
		b.Write(p)
	}
	return b.Bytes(), nil
}

// ForgetUploads drops every uploaded part, as Telegram does after a while.
func (t *Telegram) ForgetUploads() {
	t.mu.Lock()
	t.uploads = map[int64]*upload{}
	t.mu.Unlock()
}
