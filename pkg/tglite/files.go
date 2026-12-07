package tglite

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tl"
)

// Files on Telegram (https://core.telegram.org/api/files).
const (
	// fileChunk is the limit of every upload.getFile, and the size of every upload part but the last: 512 KiB.
	// Chunks start at multiples of it, so none crosses a 1 MiB boundary, and 1 MiB is a multiple of it, as
	// upload.getFile wants without precise. 512 KiB is also the largest part an upload may have.
	fileChunk = 512 << 10
	// fileWindow is how many chunks or parts are in flight at once: 1 MiB, Telegram Desktop's budget for one
	// connection (with several MiB in flight Telegram may close it with a transport flood, -429).
	fileWindow = 2
	// fileCallTimeout bounds one chunk or part, whatever Config.RequestTimeout says for small requests. 512 KiB in
	// 30 s is 17 KiB/s, so only a connection that stopped answering hits it; the core then repeats the call on a new
	// connection, as for any request.
	fileCallTimeout = 30 * time.Second
	// smallFileMax is the largest upload that goes with upload.saveFilePart; a bigger one goes with saveBigFilePart.
	smallFileMax = 10 << 20
	// maxFileParts is how many parts Telegram takes for one file: upload_max_fileparts_default (Premium has more).
	maxFileParts = 4000
	// maxUpload is the largest file Upload sends: maxFileParts parts of 512 KiB, Telegram's 2 GB.
	maxUpload = maxFileParts * fileChunk
	// maxFileName bounds the name of an uploaded file, in bytes.
	maxFileName = 255
	// maxSizeType bounds the type of a photo size or thumbnail ("x", "m", …) taken from an object.
	maxSizeType = 8
	// defaultSizeType is the photo size or thumbnail chosen when the caller names none: at most 800 px.
	defaultSizeType = "x"
)

// Errors of files and media.
var (
	// ErrTooBig is a file bigger than the caller's cap (Download) or than Telegram takes (Upload).
	ErrTooBig = errors.New("tglite: the file is too big")
	// ErrNoFile means an object holds no file the client can download or send again: an empty photo or document,
	// another constructor, missing fields, or only sizes the client does not fetch (stripped and vector thumbnails).
	ErrNoFile = errors.New("tglite: no usable file in the object")
	// ErrCDNRedirect is a file Telegram serves from a CDN DC (upload.fileCdnRedirect). The client never says it
	// supports CDN downloads (cdn_supported), so Telegram should not send one.
	ErrCDNRedirect = errors.New("tglite: Telegram serves the file from a CDN, which the client does not support")
	// ErrFileChanged means the location a refresh brought is not the file being downloaded: another id, size type or
	// size, as after the message's media was replaced.
	ErrFileChanged = errors.New("tglite: the file changed while it was downloaded")
)

// FileLocation is a file Telegram stores, as Download fetches it. PhotoLocation, DocumentLocation and ThumbLocation
// build it from the photo or document object of a message.
type FileLocation struct {
	// Input is the InputFileLocation of upload.getFile: inputPhotoFileLocation or inputDocumentFileLocation.
	Input *tl.Object
	// DC is the DC that stores the file: the photo's or document's dc_id.
	DC int
	// Size is the size in bytes the object declares for the file; 0 when it declares none. Download refuses a file
	// declared bigger than its cap before asking for any of it, and asks for nothing past the declared end.
	Size int64
	// Thumb is the type of the chosen photo size or thumbnail ("x", "y", "m", …); "" for a whole document.
	Thumb string
	// W and H are the pixel size the object declares for the chosen size or thumbnail; 0 when unknown.
	W, H int
	// Inline holds the bytes of a size the object carries itself (photoCachedSize): Download writes them without
	// asking Telegram. Nil otherwise.
	Inline []byte
}

// FileInfo describes the bytes a Download wrote or an Upload sent.
type FileInfo struct {
	// Size is the number of bytes.
	Size int64
	// MIME is the type Sniff names from the first bytes, never the type Telegram or a sender declared.
	MIME string
	// SHA256 is the SHA-256 of the bytes.
	SHA256 [sha256.Size]byte
}

// The size types of photos and thumbnails (https://core.telegram.org/api/files#image-thumbnail-types), by the longer
// side they bound: "s" to "w" are resized to fit a box, "a" to "d" are square crops.
var sizeTypeBounds = map[string]int{
	"s": 100, "m": 320, "x": 800, "y": 1280, "w": 2560,
	"a": 160, "b": 320, "c": 640, "d": 1280,
}

// PhotoLocation is where a size of a photo is. want names the size type: "" or "x" (at most 800 px), "y" (1280 px),
// or another type of Telegram's table. A photo without that size gets its largest smaller one, or else its smallest
// larger one. A photoSizeProgressive is taken whole (its last size); a photoCachedSize comes with its bytes
// (FileLocation.Inline). Stripped and vector thumbnails are never chosen: they would need decoding.
//
// photo is a photo object as a message, a link preview or a video cover holds it. ErrNoFile when it is not one, or
// has no size the client fetches.
func PhotoLocation(photo *tl.Object, want string) (FileLocation, error) {
	f, err := fileRefOf(photo, "photo")
	if err != nil {
		return FileLocation{}, err
	}
	sizes, _ := photo.Get("sizes")
	c, err := pickSize(sizeChoicesOf(sizes), want, "photo")
	if err != nil {
		return FileLocation{}, err
	}
	return f.location("inputPhotoFileLocation", c), nil
}

// DocumentLocation is where a document's file is: the whole file, with the size the document declares.
// ErrNoFile when doc is not a document.
func DocumentLocation(doc *tl.Object) (FileLocation, error) {
	f, err := fileRefOf(doc, "document")
	if err != nil {
		return FileLocation{}, err
	}
	size, _ := doc.Long("size")
	return FileLocation{Input: f.input("inputDocumentFileLocation", ""), DC: f.dc, Size: max(size, 0)}, nil
}

// ThumbLocation is where a thumbnail of a document is: of a video, a GIF, a sticker or any file Telegram made one
// for. want chooses among the document's thumbnails as in PhotoLocation: "" is "x", which takes the largest one up to
// 800 px (usually "m"). ErrNoFile when doc is not a document or has no thumbnail the client fetches.
func ThumbLocation(doc *tl.Object, want string) (FileLocation, error) {
	f, err := fileRefOf(doc, "document")
	if err != nil {
		return FileLocation{}, err
	}
	thumbs, _ := doc.Get("thumbs")
	c, err := pickSize(sizeChoicesOf(thumbs), want, "document thumbnail")
	if err != nil {
		return FileLocation{}, err
	}
	return f.location("inputDocumentFileLocation", c), nil
}

// fileRef is what locates a photo or document on Telegram.
type fileRef struct {
	id, accessHash int64
	reference      []byte
	dc             int
}

// fileRefOf reads the file fields of a photo or document (ctor). The file reference is copied.
func fileRefOf(o *tl.Object, ctor string) (fileRef, error) {
	if !o.Is(ctor) {
		return fileRef{}, fmt.Errorf("%w: %s is not a %s", ErrNoFile, objectName(o), ctor)
	}
	id, okID := o.Long("id")
	hash, okHash := o.Long("access_hash")
	ref, okRef := o.Bytes("file_reference")
	dc, okDC := o.Int("dc_id")
	if !okID || !okHash || !okRef || !okDC || dc <= 0 {
		return fileRef{}, fmt.Errorf("%w: the %s lacks its id, access hash, file reference or DC", ErrNoFile, ctor)
	}
	return fileRef{id: id, accessHash: hash, reference: bytes.Clone(ref), dc: int(dc)}, nil
}

// input is the InputFileLocation (ctor) of the file, with the size type thumb ("" for a whole document).
func (f fileRef) input(ctor, thumb string) *tl.Object {
	return tl.Obj(ctor, tl.F("id", f.id), tl.F("access_hash", f.accessHash),
		tl.F("file_reference", bytes.Clone(f.reference)), tl.F("thumb_size", thumb))
}

// location is the location of the size c of the file.
func (f fileRef) location(ctor string, c sizeChoice) FileLocation {
	return FileLocation{
		Input: f.input(ctor, c.typ), DC: f.dc, Size: c.size, Thumb: c.typ, W: c.w, H: c.h,
		Inline: bytes.Clone(c.inline),
	}
}

// objectName names an object for an error: its constructor, which comes from the schema.
func objectName(o *tl.Object) string {
	if o == nil {
		return "nothing"
	}
	return o.Name
}

// sizeChoice is a photo size or thumbnail the client can fetch.
type sizeChoice struct {
	typ    string
	w, h   int
	size   int64  // declared bytes; 0 when not declared
	inline []byte // the bytes of a photoCachedSize
}

// sizeChoicesOf lists the sizes of a photo (sizes) or the thumbnails of a document (thumbs) the client can fetch:
// photoSize, photoSizeProgressive (its last, full size) and photoCachedSize (its bytes). photoStrippedSize and
// photoPathSize would need decoding, photoSizeEmpty has nothing; they and anything malformed are left out.
func sizeChoicesOf(list tl.Value) []sizeChoice {
	var out []sizeChoice
	for _, o := range objectsOf(list) {
		typ, ok := o.Str("type")
		if !ok || typ == "" || len(typ) > maxSizeType {
			continue
		}
		w, _ := o.Int("w")
		h, _ := o.Int("h")
		c := sizeChoice{typ: typ, w: int(max(w, 0)), h: int(max(h, 0))}
		switch o.Name {
		case "photoSize":
			size, _ := o.Int("size")
			c.size = int64(max(size, 0))
		case "photoSizeProgressive":
			sizes, _ := o.Get("sizes")
			c.size = max(lastInt(sizes), 0)
		case "photoCachedSize":
			b, _ := o.Bytes("bytes")
			if len(b) == 0 {
				continue
			}
			c.inline, c.size = b, int64(len(b))
		default:
			continue
		}
		out = append(out, c)
	}
	return out
}

// objectsOf returns the objects of a vector, as decoded ([]tl.Value) or as built ([]*tl.Object); nil for anything
// else.
func objectsOf(v tl.Value) []*tl.Object {
	var out []*tl.Object
	switch l := v.(type) {
	case []tl.Value:
		for _, e := range l {
			if o, ok := e.(*tl.Object); ok && o != nil {
				out = append(out, o)
			}
		}
	case []*tl.Object:
		for _, o := range l {
			if o != nil {
				out = append(out, o)
			}
		}
	}
	return out
}

// lastInt returns the last element of a vector of ints, as decoded ([]tl.Value of int32) or as built ([]int32,
// []int); 0 for an empty vector or anything else.
func lastInt(v tl.Value) int64 {
	switch l := v.(type) {
	case []tl.Value:
		if len(l) > 0 {
			if n, ok := l[len(l)-1].(int32); ok {
				return int64(n)
			}
		}
	case []int32:
		if len(l) > 0 {
			return int64(l[len(l)-1])
		}
	case []int:
		if len(l) > 0 {
			return int64(l[len(l)-1])
		}
	}
	return 0
}

// pickSize chooses the size want ("" is defaultSizeType) among list; what names the list for errors.
func pickSize(list []sizeChoice, want, what string) (sizeChoice, error) {
	if want == "" {
		want = defaultSizeType
	}
	for _, c := range list {
		if c.typ == want {
			return c, nil
		}
	}
	bound, known := sizeTypeBounds[want]
	switch {
	case !known:
		return sizeChoice{}, fmt.Errorf("tglite: unknown size type %q", want)
	case len(list) == 0:
		return sizeChoice{}, fmt.Errorf("%w: the %s has no size the client fetches", ErrNoFile, what)
	}
	return nearestSize(list, bound), nil
}

// nearestSize returns the size of list (not empty) with the largest extent within bound, or else the smallest extent
// above it; a size of unknown extent only when no other is there. Ties go to the first in the list.
func nearestSize(list []sizeChoice, bound int) sizeChoice {
	best, bestExt := -1, 0
	for i, c := range list {
		if e := extentOf(c); e >= 0 && e <= bound && (best < 0 || e > bestExt) {
			best, bestExt = i, e
		}
	}
	if best >= 0 {
		return list[best]
	}
	for i, c := range list {
		if e := extentOf(c); e >= 0 && (best < 0 || e < bestExt) {
			best, bestExt = i, e
		}
	}
	if best >= 0 {
		return list[best]
	}
	return list[0]
}

// extentOf is the longer side of a size: as declared, or else the bound of its type; -1 when neither is known.
func extentOf(c sizeChoice) int {
	if e := max(c.w, c.h); e > 0 {
		return e
	}
	if b, ok := sizeTypeBounds[c.typ]; ok {
		return b
	}
	return -1
}

// Download writes the file at loc to w, at most maxBytes of it, and returns what it wrote.
//
// It asks upload.getFile for chunks of 512 KiB at offsets that are multiples of 512 KiB, so no request crosses a
// 1 MiB boundary; precise and cdn_supported are never set. At most two chunks are in flight, each under its own
// timeout (fileCallTimeout), and they go to loc.DC: the core carries a logged-in session's authorization there and
// follows FILE_MIGRATE_X. The file ends with the first chunk shorter than 512 KiB, or at loc.Size when the object
// declared one: nothing past it is asked for. A loc with Inline bytes is written without asking Telegram.
//
// When Telegram refuses the file reference (FILE_REFERENCE_*), Download calls refresh once for a new location of the
// same file: the caller fetches the message again (messages.getMessages or channels.getMessages) and builds the
// location anew from its media. It then goes on from where it stopped. A second refusal, or no refresh (nil), returns
// the *FileReferenceError.
//
// Errors besides the core's (ErrUnavailable, *FloodWaitError, ErrSessionRevoked, Telegram's *tgerr.Error):
//
//   - ErrTooBig: the file has more than maxBytes bytes, as declared (nothing is asked for) or as it comes;
//   - ErrCDNRedirect: Telegram serves the file from a CDN;
//   - ErrFileChanged: the refreshed location is another file;
//   - w's error, and the refresh's.
//
// w never gets more than maxBytes bytes, but on an error it may hold the start of the file: the caller drops it.
func (c *Client) Download(ctx context.Context, loc FileLocation, w io.Writer, maxBytes int64,
	refresh func(ctx context.Context) (FileLocation, error),
) (FileInfo, error) {
	switch {
	case maxBytes <= 0:
		return FileInfo{}, errors.New("tglite: download: the cap must be positive")
	case loc.Size > maxBytes:
		return FileInfo{}, fmt.Errorf("%w: %d bytes declared, %d allowed", ErrTooBig, loc.Size, maxBytes)
	}
	sink := &fileSink{w: w, max: maxBytes, digest: newFileDigest()}
	if loc.Inline != nil {
		if err := sink.write(loc.Inline); err != nil {
			return FileInfo{}, err
		}
		return sink.digest.info(), nil
	}
	if loc.Input == nil || loc.DC <= 0 {
		return FileInfo{}, errors.New("tglite: download: the location has no input or DC")
	}
	d := download{c: c, loc: loc, refresh: refresh, sink: sink}
	if err := d.run(ctx); err != nil {
		return FileInfo{}, err
	}
	c.log.Debug("file downloaded", zap.Int("dc", d.loc.DC), zap.Int("chunks", d.chunks),
		zap.Bool("refreshed", d.refreshed))
	return sink.digest.info(), nil
}

// download is one Download: chunks asked in order, at most fileWindow at a time, written in order.
type download struct {
	c       *Client
	loc     FileLocation // the current location
	gen     int          // bumped when a refresh replaces loc
	refresh func(ctx context.Context) (FileLocation, error)
	sink    *fileSink

	refreshed bool
	chunks    int // chunks written
}

// chunk is a request for the 512 KiB at off, asked with the location of generation gen.
type chunk struct {
	off  int64
	gen  int
	done chan chunkResult // gets one result
}

type chunkResult struct {
	data []byte
	err  error
}

func (d *download) run(ctx context.Context) error {
	cctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		// The chunks still in flight (past the end, or after an error) are not wanted.
		cancel()
		wg.Wait()
	}()
	ask := func(off int64) *chunk {
		ch := &chunk{off: off, gen: d.gen, done: make(chan chunkResult, 1)}
		input, dc := d.loc.Input, d.loc.DC
		wg.Add(1)
		go func() {
			defer wg.Done()
			data, err := d.c.getFile(cctx, dc, input, off)
			ch.done <- chunkResult{data: data, err: err}
		}()
		return ch
	}

	var queue []*chunk
	next := int64(0) // the offset of the next chunk to ask for
	for {
		// The declared size ends the file: nothing past it is asked for.
		for len(queue) < fileWindow && (d.loc.Size <= 0 || next < d.loc.Size) {
			queue = append(queue, ask(next))
			next += fileChunk
		}
		if len(queue) == 0 {
			return nil
		}
		ch := queue[0]
		queue = queue[1:]
		var res chunkResult
		select {
		case res = <-ch.done:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		if res.err != nil {
			if err := d.renew(ctx, ch, res.err); err != nil {
				return err
			}
			// Asked again with the new location, first in line.
			queue = append([]*chunk{ask(ch.off)}, queue...)
			continue
		}
		if len(res.data) > fileChunk {
			return fmt.Errorf("tglite: upload.getFile returned %d bytes for a chunk of %d", len(res.data), fileChunk)
		}
		if err := d.sink.write(res.data); err != nil {
			return err
		}
		d.chunks++
		if len(res.data) < fileChunk {
			// The last chunk.
			return nil
		}
	}
}

// renew reads the error of chunk ch. A refused file reference is renewed once: a chunk asked with a reference that a
// refresh already replaced is simply asked again. Any other error, a second refusal, or a refresh that fails or
// brings another file, ends the download.
func (d *download) renew(ctx context.Context, ch *chunk, err error) error {
	var refErr *FileReferenceError
	switch {
	case !errors.As(err, &refErr):
		return err
	case ch.gen < d.gen:
		return nil
	case d.refreshed || d.refresh == nil:
		return err
	}
	d.refreshed = true
	loc, rerr := d.refresh(ctx)
	if rerr != nil {
		return fmt.Errorf("tglite: refresh the file reference: %w", rerr)
	}
	if loc.Input == nil || loc.DC <= 0 || !sameFile(d.loc, loc) {
		return ErrFileChanged
	}
	d.loc.Input, d.loc.DC = loc.Input, loc.DC
	d.gen++
	return nil
}

// sameFile reports whether b locates the same file as a: the same location constructor, id and size type, and no
// other declared size.
func sameFile(a, b FileLocation) bool {
	if a.Input.Name != b.Input.Name {
		return false
	}
	idA, okA := a.Input.Long("id")
	idB, okB := b.Input.Long("id")
	thumbA, _ := a.Input.Str("thumb_size")
	thumbB, _ := b.Input.Str("thumb_size")
	return okA == okB && idA == idB && thumbA == thumbB && (a.Size <= 0 || b.Size <= 0 || a.Size == b.Size)
}

// getFile asks dc for the chunk of 512 KiB at off of the file at input.
func (c *Client) getFile(ctx context.Context, dc int, input *tl.Object, off int64) ([]byte, error) {
	v, err := c.InvokeCall(ctx, fileCall(dc), "upload.getFile",
		tl.F("location", input), tl.F("offset", off), tl.F("limit", fileChunk))
	if err != nil {
		return nil, err
	}
	o, _ := v.(*tl.Object)
	switch {
	case o.Is("upload.file"):
		data, ok := o.Bytes("bytes")
		if !ok {
			return nil, errors.New("tglite: upload.getFile returned a file without bytes")
		}
		return data, nil
	case o.Is("upload.fileCdnRedirect"):
		return nil, ErrCDNRedirect
	}
	return nil, fmt.Errorf("tglite: upload.getFile returned %s", objectName(o))
}

// fileCall is how a chunk or a part goes: to dc (0: the home DC), repeatable, under fileCallTimeout.
func fileCall(dc int) Call {
	return Call{DC: dc, Timeout: fileCallTimeout}
}

// fileSink writes a download to the caller's writer, up to its cap.
type fileSink struct {
	w      io.Writer
	max    int64
	digest *fileDigest
}

func (s *fileSink) write(p []byte) error {
	if int64(len(p)) > s.max-s.digest.n {
		return fmt.Errorf("%w: more than %d bytes", ErrTooBig, s.max)
	}
	n, err := s.w.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("tglite: write the file: %w", err)
	}
	s.digest.add(p)
	return nil
}

// fileDigest follows the bytes of a file: their count, their SHA-256 and the first of them for Sniff (one more than
// it looks at, so that it knows whether the file goes on).
type fileDigest struct {
	n    int64
	sum  hash.Hash
	head []byte
}

func newFileDigest() *fileDigest { return &fileDigest{sum: sha256.New()} }

func (d *fileDigest) add(p []byte) {
	d.n += int64(len(p))
	d.sum.Write(p)
	if room := sniffLen + 1 - len(d.head); room > 0 {
		d.head = append(d.head, p[:min(room, len(p))]...)
	}
}

func (d *fileDigest) info() FileInfo {
	fi := FileInfo{Size: d.n, MIME: Sniff(d.head)}
	d.sum.Sum(fi.SHA256[:0])
	return fi
}

// Upload sends size bytes of r to Telegram as a file named name, and returns the InputFile to send it with (see
// InputMediaUploadedPhoto and InputMediaUploadedDocument) and what was sent.
//
// A file of up to 10 MiB goes with upload.saveFilePart and comes back as inputFile; a bigger one goes with
// upload.saveBigFilePart and comes back as inputFileBig. The parts have 512 KiB, the last one less; at most two are in
// flight, each under its own timeout (fileCallTimeout), and they go to the home DC. The file id is random
// (crypto/rand). inputFile's md5_checksum stays empty, as TDLib sends it: MTProto already authenticates every part,
// and FileInfo.SHA256 tells the caller what went up.
//
// r must yield exactly size bytes: a reader that ends early or has more is refused (the extra byte is seen before
// the last part goes out). An empty file (Telegram takes none) or one over Telegram's 2 GB (ErrTooBig) is refused
// before anything is read. Telegram keeps the parts only for a while: the file is meant to be sent at once.
func (c *Client) Upload(ctx context.Context, r io.Reader, size int64, name string) (*tl.Object, FileInfo, error) {
	if err := checkFileName(name); err != nil {
		return nil, FileInfo{}, err
	}
	switch {
	case size <= 0:
		return nil, FileInfo{}, errors.New("tglite: upload: the file is empty")
	case size > maxUpload:
		return nil, FileInfo{}, fmt.Errorf("%w: %d bytes, Telegram takes up to %d", ErrTooBig, size, int64(maxUpload))
	}
	id, err := newFileID()
	if err != nil {
		return nil, FileInfo{}, err
	}
	u := upload{c: c, id: id, parts: int((size + fileChunk - 1) / fileChunk), big: size > smallFileMax}
	digest := newFileDigest()
	if err := u.run(ctx, r, size, digest); err != nil {
		return nil, FileInfo{}, err
	}
	c.log.Debug("file uploaded", zap.Int("parts", u.parts), zap.Bool("big", u.big))
	if u.big {
		return tl.Obj("inputFileBig", tl.F("id", id), tl.F("parts", u.parts), tl.F("name", name)), digest.info(), nil
	}
	return tl.Obj("inputFile", tl.F("id", id), tl.F("parts", u.parts), tl.F("name", name),
		tl.F("md5_checksum", "")), digest.info(), nil
}

// upload is one Upload: parts read in order and saved at most fileWindow at a time.
type upload struct {
	c     *Client
	id    int64
	parts int
	big   bool
}

func (u upload) run(ctx context.Context, r io.Reader, size int64, digest *fileDigest) error {
	pctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	slots := make(chan struct{}, fileWindow)
	err := func() error {
		for part := range u.parts {
			data := make([]byte, min(fileChunk, size-int64(part)*fileChunk))
			if n, err := io.ReadFull(r, data); err != nil {
				return readError(int64(part)*fileChunk+int64(n), size, err)
			}
			if part == u.parts-1 {
				if err := atEOF(r, size); err != nil {
					return err
				}
			}
			digest.add(data)
			select {
			case slots <- struct{}{}:
			case <-pctx.Done():
				return context.Cause(pctx)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				if err := u.save(pctx, part, data); err != nil {
					cancel(err)
				}
			}()
		}
		return nil
	}()
	if err != nil {
		cancel(err)
	}
	wg.Wait()
	return context.Cause(pctx)
}

// save sends one part.
func (u upload) save(ctx context.Context, part int, data []byte) error {
	var (
		v   tl.Value
		err error
	)
	if u.big {
		v, err = u.c.InvokeCall(ctx, fileCall(0), "upload.saveBigFilePart", tl.F("file_id", u.id),
			tl.F("file_part", part), tl.F("file_total_parts", u.parts), tl.F("bytes", data))
	} else {
		v, err = u.c.InvokeCall(ctx, fileCall(0), "upload.saveFilePart", tl.F("file_id", u.id),
			tl.F("file_part", part), tl.F("bytes", data))
	}
	if err != nil {
		return fmt.Errorf("tglite: upload part %d of %d: %w", part, u.parts, err)
	}
	if saved, _ := v.(bool); !saved {
		return fmt.Errorf("tglite: upload part %d of %d: Telegram did not save it", part, u.parts)
	}
	return nil
}

// readError is the error of a reader that failed or ended after read of size bytes.
func readError(read, size int64, err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("tglite: upload: the reader ended after %d of %d bytes: %w", read, size, io.ErrUnexpectedEOF)
	}
	return fmt.Errorf("tglite: upload: read the file: %w", err)
}

// atEOF checks that r, which yielded size bytes, has no more.
func atEOF(r io.Reader, size int64) error {
	var one [1]byte
	n, err := io.ReadFull(r, one[:])
	switch {
	case n > 0:
		return fmt.Errorf("tglite: upload: the reader has more than %d bytes", size)
	case errors.Is(err, io.EOF):
		return nil
	}
	return fmt.Errorf("tglite: upload: read the file: %w", err)
}

// newFileID is a random upload id, never zero.
func newFileID() (int64, error) {
	var b [8]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			return 0, fmt.Errorf("tglite: upload: a random file id: %w", err)
		}
		if id := int64(binary.LittleEndian.Uint64(b[:])); id != 0 { //nolint:gosec // G115: random bits
			return id, nil
		}
	}
}

// checkFileName refuses a file name that is empty, longer than maxFileName bytes, not UTF-8, or holds a control
// character, a bidirectional control (which can make a name read as another) or a path separator. The name never
// goes into the error.
func checkFileName(name string) error {
	switch {
	case name == "" || name == "." || name == "..":
		return errors.New("tglite: a file name must not be empty")
	case len(name) > maxFileName:
		return fmt.Errorf("tglite: a file name must have at most %d bytes", maxFileName)
	case !utf8.ValidString(name):
		return errors.New("tglite: a file name must be UTF-8")
	case strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '/' || r == '\\'
	}):
		return errors.New("tglite: a file name must have no control characters or path separators")
	}
	return nil
}
