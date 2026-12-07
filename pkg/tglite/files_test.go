package tglite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
	"github.com/devXpro/telegram/pkg/tl/tltest"
)

// fileTestMarker starts the synthetic files of the tests, so that a test can tell that no file byte reached a log.
const fileTestMarker = "SYNTHETIC-FILE-MARKER-7f3a"

// fileTestData is n bytes of a synthetic file: the marker, then pseudo-random bytes of seed.
func fileTestData(n int, seed byte) []byte {
	b := make([]byte, n)
	r := rand.NewChaCha8([32]byte{seed})
	_, _ = r.Read(b)
	copy(b, fileTestMarker)
	return b
}

// fileKey names a file of the fileTestServer: a photo or document id and the size type ("" for a whole document).
type fileKey struct {
	id    int64
	thumb string
}

// fileTestFile is a file the fileTestServer holds.
type fileTestFile struct {
	data []byte
	dc   int
	// refs are the file references Telegram takes for it.
	refs map[string]bool
	// expireAt: after this many chunks were served, the references taken so far expire; 0: never.
	expireAt int
	served   int
}

// fileTestReq is an upload.getFile the fileTestServer saw.
type fileTestReq struct {
	dc     int
	key    fileKey
	ref    string
	offset int64
	limit  int32
}

// fileTestSave is an upload.saveFilePart or saveBigFilePart the fileTestServer saw.
type fileTestSave struct {
	dc    int
	big   bool
	id    int64
	part  int32
	total int32 // file_total_parts of a big file, -1 for a small one
	size  int
}

// fileTestServer plays Telegram's DCs for files over a fakeNet. It serves files from the DC that stores them (the
// others answer FILE_MIGRATE_X), takes only the file references it knows, checks every upload.getFile against
// Telegram's rules for offset and limit, and keeps the parts of uploads.
type fileTestServer struct {
	t *testing.T
	// auth answers the authorization export and import of a logged-in session; nil: none is expected.
	auth *authDCs
	// delay holds every file call this long, so that the client's window fills.
	delay time.Duration
	// cdn answers every upload.getFile with a CDN redirect; extra adds bytes to every chunk.
	cdn   bool
	extra int
	// failParts answers the saves of these parts with an error, once each; saveFalse answers every save false.
	failParts map[int32]error
	saveFalse bool

	mu          sync.Mutex
	files       map[fileKey]*fileTestFile
	reqs        []fileTestReq
	saves       []fileTestSave
	parts       map[int64]map[int32][]byte
	inflight    int
	maxInflight int
	// fill and full: see fillWindow; full is nil once the window filled.
	fill    int
	entered int
	full    chan struct{}
}

func newFileTestServer(t *testing.T) *fileTestServer {
	return &fileTestServer{t: t, files: map[fileKey]*fileTestFile{}, parts: map[int64]map[int32][]byte{}}
}

// add stores data as the file key on dc, with the file reference ref.
func (s *fileTestServer) add(key fileKey, data []byte, dc int, ref string) *fileTestFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := &fileTestFile{data: data, dc: dc, refs: map[string]bool{ref: true}}
	s.files[key] = f
	return f
}

// renew makes Telegram take the file reference ref for key, as after the message was fetched again.
func (s *fileTestServer) renew(key fileKey, ref string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[key].refs[ref] = true
}

func (s *fileTestServer) requests() []fileTestReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reqs)
}

func (s *fileTestServer) savedParts() []fileTestSave {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Clone(s.saves)
	slices.SortFunc(out, func(a, b fileTestSave) int { return int(a.part - b.part) })
	return out
}

func (s *fileTestServer) peak() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.maxInflight
}

func (s *fileTestServer) answer(ctx context.Context, fc *fakeConn, in bin.Encoder, out bin.Decoder) error {
	call := tlCall(in)
	if call == nil {
		s.t.Error("a request that is not a TL call")
		return tgerr.New(400, "UNEXPECTED")
	}
	switch call.Name {
	case "upload.getFile":
		return s.getFile(ctx, fc, call, out)
	case "upload.saveFilePart", "upload.saveBigFilePart":
		return s.savePart(ctx, fc, call, out)
	case "auth.exportAuthorization", "auth.importAuthorization":
		if s.auth != nil {
			return s.auth.answer(ctx, fc, in, out)
		}
	}
	s.t.Errorf("unexpected call %s", call.Name)
	return tgerr.New(400, "METHOD_NOT_EXPECTED")
}

// enter counts a file call in flight for its duration, held for s.delay; leave is deferred by the caller. Before the
// window is full (fillWindow), a call also waits for the window's other calls, so that a test sees them in flight
// together however slow the machine.
func (s *fileTestServer) enter(ctx context.Context) (leave func(), err error) {
	s.mu.Lock()
	s.inflight++
	s.maxInflight = max(s.maxInflight, s.inflight)
	s.entered++
	full := s.full
	if s.entered <= 2 {
		// A connection's first request goes alone (initConnection: the others wait for its answer), and the chunk
		// asked with it may be answered before the other one arrives: the window fills from the third call on.
		full = nil
	}
	if s.full != nil && s.inflight >= s.fill {
		close(s.full)
		s.full = nil
	}
	s.mu.Unlock()
	leave = func() {
		s.mu.Lock()
		s.inflight--
		s.mu.Unlock()
	}
	if full != nil {
		select {
		case <-full:
		case <-ctx.Done():
			return leave, ctx.Err()
		case <-time.After(waitBudget):
			s.t.Error("the window never filled")
		}
	}
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return leave, ctx.Err()
		}
	}
	return leave, nil
}

// fillWindow holds the file calls from the third one on until n of them are in flight at once.
func (s *fileTestServer) fillWindow(n int) {
	s.mu.Lock()
	s.fill, s.full = n, make(chan struct{})
	s.mu.Unlock()
}

func (s *fileTestServer) getFile(ctx context.Context, fc *fakeConn, call *tl.Object, out bin.Decoder) error {
	off, _ := call.Long("offset")
	limit, _ := call.Int("limit")
	loc, _ := call.Obj("location")
	id, _ := loc.Long("id")
	thumb, _ := loc.Str("thumb_size")
	ref, _ := loc.Bytes("file_reference")
	req := fileTestReq{dc: fc.dc, key: fileKey{id: id, thumb: thumb}, ref: string(ref), offset: off, limit: limit}

	// Telegram's rules without precise (https://core.telegram.org/api/files#downloading-files).
	const mib = 1 << 20
	if call.Has("precise") || call.Has("cdn_supported") {
		s.t.Errorf("precise or cdn_supported set: %+v", req)
	}
	if off < 0 || off%4096 != 0 || limit <= 0 || limit%4096 != 0 || mib%limit != 0 ||
		off/mib != (off+int64(limit)-1)/mib {
		s.t.Errorf("a request against Telegram's rules: %+v", req)
	}
	if limit != fileChunk || off%fileChunk != 0 {
		s.t.Errorf("not a 512 KiB chunk: %+v", req)
	}
	if !loc.Is("inputPhotoFileLocation") && !loc.Is("inputDocumentFileLocation") {
		s.t.Errorf("location %s", objectName(loc))
	}

	leave, err := s.enter(ctx)
	defer leave()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, req)
	f := s.files[req.key]
	switch {
	case f == nil:
		return tgerr.New(400, "FILE_ID_INVALID")
	case fc.dc != f.dc:
		return tgerr.New(303, fmt.Sprintf("FILE_MIGRATE_%d", f.dc))
	case f.expireAt > 0 && f.served >= f.expireAt:
		f.refs, f.expireAt = map[string]bool{}, 0
	}
	if !f.refs[req.ref] {
		return tgerr.New(400, "FILE_REFERENCE_EXPIRED")
	}
	if s.cdn {
		return reply(out, tl.Obj("upload.fileCdnRedirect", tl.F("dc_id", 201), tl.F("file_token", []byte("t")),
			tl.F("encryption_key", []byte("k")), tl.F("encryption_iv", []byte("v")),
			tl.F("file_hashes", []tl.Value{})))
	}
	f.served++
	var chunk []byte
	if off < int64(len(f.data)) {
		chunk = f.data[off:min(off+int64(limit), int64(len(f.data)))]
	}
	if s.extra > 0 {
		chunk = append(slices.Clone(chunk), make([]byte, s.extra)...)
	}
	return reply(out, tl.Obj("upload.file", tl.F("type", tl.Obj("storage.filePartial")), tl.F("mtime", 0),
		tl.F("bytes", chunk)))
}

func (s *fileTestServer) savePart(ctx context.Context, fc *fakeConn, call *tl.Object, out bin.Decoder) error {
	id, _ := call.Long("file_id")
	part, _ := call.Int("file_part")
	data, _ := call.Bytes("bytes")
	save := fileTestSave{dc: fc.dc, big: call.Name == "upload.saveBigFilePart", id: id, part: part, total: -1,
		size: len(data)}
	if save.big {
		save.total, _ = call.Int("file_total_parts")
	}
	if len(data) == 0 || len(data) > fileChunk || part < 0 || part >= maxFileParts {
		s.t.Errorf("a part against Telegram's rules: %+v", save)
	}

	leave, err := s.enter(ctx)
	defer leave()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failParts[part]; err != nil {
		delete(s.failParts, part)
		return err
	}
	s.saves = append(s.saves, save)
	if s.parts[id] == nil {
		s.parts[id] = map[int32][]byte{}
	}
	s.parts[id][part] = slices.Clone(data)
	return replyBool(out, !s.saveFalse)
}

// replyBool answers a call with a Bool, through the wire format.
func replyBool(out bin.Decoder, v bool) error {
	var b bin.Buffer
	if err := tdlib.Schema().EncodeValue(&b, "Bool", v); err != nil {
		return err
	}
	return out.Decode(&b)
}

// fileTestClient is a running test client over a fresh fileTestServer.
func fileTestClient(t *testing.T) (*testClient, *fileTestServer) {
	t.Helper()
	srv := newFileTestServer(t)
	fn := newFakeNet()
	fn.answer = srv.answer
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)
	return tc, srv
}

// fileTestDocInput is the location of a whole document.
func fileTestDocInput(id int64, ref string) *tl.Object {
	return tl.Obj("inputDocumentFileLocation", tl.F("id", id), tl.F("access_hash", id+1),
		tl.F("file_reference", []byte(ref)), tl.F("thumb_size", ""))
}

// requireNoFileInLogs checks that neither the marker of the files nor name reached the client's logs.
func requireNoFileInLogs(t *testing.T, tc *testClient, names ...string) {
	t.Helper()
	logs := tc.logs.String()
	require.NotContains(t, logs, fileTestMarker)
	for _, n := range names {
		require.NotContains(t, logs, n)
	}
}

func TestDownloadSizes(t *testing.T) {
	ctx := testCtx(t)
	for _, size := range []int{0, 1, fileChunk - 1, fileChunk, 1<<20 + 1, 12 << 20, 12_000_000} {
		for _, declared := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d declared %t", size, declared), func(t *testing.T) {
				tc, srv := fileTestClient(t)
				data := fileTestData(size, 1)
				srv.add(fileKey{id: 7}, data, 2, "ref-1")
				loc := FileLocation{Input: fileTestDocInput(7, "ref-1"), DC: 2}
				if declared {
					loc.Size = int64(size)
				}
				var buf bytes.Buffer
				info, err := tc.Download(ctx, loc, &buf, 64<<20, nil)
				require.NoError(t, err)
				require.True(t, bytes.Equal(data, buf.Bytes()), "the file as written")
				require.Equal(t, FileInfo{Size: int64(size), MIME: Sniff(data), SHA256: sha256.Sum256(data)}, info)

				// The chunks the file needs: up to the short one; a declared size spares the empty one after a full
				// last chunk.
				need := size/fileChunk + 1
				if loc.Size > 0 && size%fileChunk == 0 {
					need = size / fileChunk
				}
				var offs []int64
				for _, r := range srv.requests() {
					require.Equal(t, 2, r.dc)
					offs = append(offs, r.offset)
				}
				slices.Sort(offs)
				for i := range need {
					require.Equal(t, int64(i)*fileChunk, offs[i], "chunk %d", i)
				}
				if loc.Size > 0 {
					require.Len(t, offs, need, "nothing past the declared end")
				} else {
					// At most the one chunk the window asked for past the end.
					require.LessOrEqual(t, len(offs), need+1)
				}
				require.LessOrEqual(t, srv.peak(), fileWindow)
				requireNoFileInLogs(t, tc)
			})
		}
	}
}

func TestDownloadWindow(t *testing.T) {
	ctx := testCtx(t)
	tc, srv := fileTestClient(t)
	srv.delay = 5 * time.Millisecond
	srv.fillWindow(fileWindow)
	data := fileTestData(3<<20+5, 2)
	srv.add(fileKey{id: 7}, data, 2, "ref")

	var buf bytes.Buffer
	_, err := tc.Download(ctx, FileLocation{Input: fileTestDocInput(7, "ref"), DC: 2}, &buf, 8<<20, nil)
	require.NoError(t, err)
	require.True(t, bytes.Equal(data, buf.Bytes()))
	require.Equal(t, fileWindow, srv.peak(), "two chunks in flight, never more")
}

func TestDownloadMigrate(t *testing.T) {
	ctx := testCtx(t)
	tc, srv := fileTestClient(t)
	data := fileTestData(1<<20+1, 3)
	srv.add(fileKey{id: 7}, data, 4, "ref")

	var buf bytes.Buffer
	info, err := tc.Download(ctx, FileLocation{Input: fileTestDocInput(7, "ref"), DC: 2, Size: int64(len(data))},
		&buf, 8<<20, nil)
	require.NoError(t, err)
	require.True(t, bytes.Equal(data, buf.Bytes()))
	require.Equal(t, int64(len(data)), info.Size)
	// Each chunk asked at DC 2 went on to DC 4, which answered it.
	byOffset := map[int64][]int{}
	for _, r := range srv.requests() {
		byOffset[r.offset] = append(byOffset[r.offset], r.dc)
	}
	require.Equal(t, map[int64][]int{0: {2, 4}, fileChunk: {2, 4}, 2 * fileChunk: {2, 4}}, byOffset)
	require.Equal(t, 2, tc.Session().HomeDC, "a file's DC is not the home DC")
}

func TestDownloadOtherDCLoggedIn(t *testing.T) {
	ctx := testCtx(t)
	srv := newFileTestServer(t)
	srv.auth = &authDCs{t: t}
	fn := newFakeNet()
	fn.answer = srv.answer
	tc := newTestClient(t, fn, loggedIn(), Config{})
	tc.start(t)
	data := fileTestData(fileChunk+1, 4)
	srv.add(fileKey{id: 7}, data, 3, "ref")

	var buf bytes.Buffer
	_, err := tc.Download(ctx, FileLocation{Input: fileTestDocInput(7, "ref"), DC: 3, Size: int64(len(data))},
		&buf, 8<<20, nil)
	require.NoError(t, err)
	require.True(t, bytes.Equal(data, buf.Bytes()))
	// The authorization went to DC 3 once, before the chunks.
	require.Equal(t, []string{"auth.exportAuthorization@2", "auth.importAuthorization@3", "upload.getFile@3",
		"upload.getFile@3"}, methods(fn.requests()))
	require.True(t, tc.Session().DCs[3].Imported)
}

func TestDownloadFileReference(t *testing.T) {
	ctx := testCtx(t)
	key := fileKey{id: 7}
	data := fileTestData(3<<20+1, 5)
	newLoc := func(ref string) FileLocation {
		return FileLocation{Input: fileTestDocInput(7, ref), DC: 2, Size: int64(len(data))}
	}

	t.Run("refreshed", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		f := srv.add(key, data, 2, "old")
		f.expireAt = 3
		refreshes := 0
		refresh := func(context.Context) (FileLocation, error) {
			refreshes++
			srv.renew(key, "new")
			return newLoc("new"), nil
		}
		var buf bytes.Buffer
		info, err := tc.Download(ctx, newLoc("old"), &buf, 8<<20, refresh)
		require.NoError(t, err)
		require.True(t, bytes.Equal(data, buf.Bytes()))
		require.Equal(t, sha256.Sum256(data), info.SHA256)
		require.Equal(t, 1, refreshes)
		// The old reference was refused only for the chunks in flight when it expired (at most the window), and
		// each of them was asked once more, with the new one; every other chunk was asked once.
		refs := map[int64][]string{}
		for _, r := range srv.requests() {
			refs[r.offset] = append(refs[r.offset], r.ref)
		}
		require.Len(t, refs, 7)
		again := 0
		for off, rs := range refs {
			if len(rs) > 1 {
				require.Equal(t, []string{"old", "new"}, rs, "offset %d", off)
				again++
			}
		}
		require.Positive(t, again)
		require.LessOrEqual(t, again, fileWindow)
	})

	t.Run("two chunks in flight refused", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.delay = 5 * time.Millisecond
		srv.add(key, data, 2, "new") // the old reference was never taken
		refreshes := 0
		refresh := func(context.Context) (FileLocation, error) {
			refreshes++
			return newLoc("new"), nil
		}
		var buf bytes.Buffer
		_, err := tc.Download(ctx, newLoc("old"), &buf, 8<<20, refresh)
		require.NoError(t, err)
		require.True(t, bytes.Equal(data, buf.Bytes()))
		require.Equal(t, 1, refreshes, "one refresh serves both chunks")
		refused := 0
		for _, r := range srv.requests() {
			if r.ref == "old" {
				refused++
			}
		}
		require.Equal(t, fileWindow, refused)
	})

	t.Run("refused again", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.add(key, data, 2, "never")
		refreshes := 0
		refresh := func(context.Context) (FileLocation, error) {
			refreshes++
			return newLoc("stale too"), nil
		}
		_, err := tc.Download(ctx, newLoc("stale"), io.Discard, 8<<20, refresh)
		var refErr *FileReferenceError
		require.ErrorAs(t, err, &refErr)
		require.Equal(t, "FILE_REFERENCE_EXPIRED", refErr.Err.Type)
		require.Equal(t, 1, refreshes)
	})

	t.Run("no refresh", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.add(key, data, 2, "never")
		_, err := tc.Download(ctx, newLoc("stale"), io.Discard, 8<<20, nil)
		var refErr *FileReferenceError
		require.ErrorAs(t, err, &refErr)
	})

	t.Run("refresh fails", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.add(key, data, 2, "never")
		gone := errors.New("synthetic: the message is gone")
		_, err := tc.Download(ctx, newLoc("stale"), io.Discard, 8<<20, func(context.Context) (FileLocation, error) {
			return FileLocation{}, gone
		})
		require.ErrorIs(t, err, gone)
	})

	t.Run("another file", func(t *testing.T) {
		for name, other := range map[string]FileLocation{
			"id":       {Input: fileTestDocInput(8, "new"), DC: 2, Size: int64(len(data))},
			"size":     {Input: fileTestDocInput(7, "new"), DC: 2, Size: int64(len(data)) + 1},
			"thumb":    {Input: (&fileRef{id: 7, accessHash: 8, dc: 2}).input("inputDocumentFileLocation", "m"), DC: 2},
			"kind":     {Input: (&fileRef{id: 7, accessHash: 8, dc: 2}).input("inputPhotoFileLocation", ""), DC: 2},
			"no input": {DC: 2},
		} {
			t.Run(name, func(t *testing.T) {
				tc, srv := fileTestClient(t)
				srv.add(key, data, 2, "never")
				_, err := tc.Download(ctx, newLoc("stale"), io.Discard, 8<<20,
					func(context.Context) (FileLocation, error) { return other, nil })
				require.ErrorIs(t, err, ErrFileChanged)
			})
		}
	})
}

func TestDownloadCap(t *testing.T) {
	ctx := testCtx(t)
	for _, tc := range []struct {
		name     string
		size     int
		declared bool
		max      int64
		tooBig   bool
		asked    bool // any chunk was asked for
	}{
		{name: "declared over the cap", size: 1<<20 + 1, declared: true, max: 1 << 20, tooBig: true},
		{name: "seen over the cap", size: 1<<20 + 1, max: 1 << 20, tooBig: true, asked: true},
		{name: "a chunk over the rest of the cap", size: 600_000, max: fileChunk + 10, tooBig: true, asked: true},
		{name: "at the cap", size: 1 << 20, max: 1 << 20, asked: true},
		{name: "declared at the cap", size: 1<<20 - 3, declared: true, max: 1<<20 - 3, asked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, srv := fileTestClient(t)
			data := fileTestData(tc.size, 6)
			srv.add(fileKey{id: 7}, data, 2, "ref")
			loc := FileLocation{Input: fileTestDocInput(7, "ref"), DC: 2}
			if tc.declared {
				loc.Size = int64(tc.size)
			}
			var buf bytes.Buffer
			info, err := c.Download(ctx, loc, &buf, tc.max, nil)
			require.LessOrEqual(t, int64(buf.Len()), tc.max, "never more than the cap")
			require.Equal(t, tc.asked, len(srv.requests()) > 0)
			if tc.tooBig {
				require.ErrorIs(t, err, ErrTooBig)
				require.Zero(t, info)
				return
			}
			require.NoError(t, err)
			require.True(t, bytes.Equal(data, buf.Bytes()))
		})
	}
}

func TestDownloadAnswers(t *testing.T) {
	ctx := testCtx(t)
	data := fileTestData(fileChunk+100, 7)
	loc := FileLocation{Input: fileTestDocInput(7, "ref"), DC: 2}

	t.Run("cdn redirect", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.cdn = true
		srv.add(fileKey{id: 7}, data, 2, "ref")
		_, err := tc.Download(ctx, loc, io.Discard, 8<<20, nil)
		require.ErrorIs(t, err, ErrCDNRedirect)
	})

	t.Run("a chunk longer than asked", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.extra = 1
		srv.add(fileKey{id: 7}, data, 2, "ref")
		var buf bytes.Buffer
		_, err := tc.Download(ctx, loc, &buf, 8<<20, nil)
		require.ErrorContains(t, err, "bytes for a chunk of")
		require.Zero(t, buf.Len(), "nothing of a bad chunk is written")
	})

	t.Run("a short chunk before the declared end", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.add(fileKey{id: 7}, data, 2, "ref")
		var buf bytes.Buffer
		info, err := tc.Download(ctx, FileLocation{Input: loc.Input, DC: 2, Size: 3 << 20}, &buf, 8<<20, nil)
		require.NoError(t, err)
		require.True(t, bytes.Equal(data, buf.Bytes()), "the file ends at its short chunk")
		require.Equal(t, int64(len(data)), info.Size)
	})

	t.Run("a declared size short of the file", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.add(fileKey{id: 7}, data, 2, "ref")
		var buf bytes.Buffer
		_, err := tc.Download(ctx, FileLocation{Input: loc.Input, DC: 2, Size: 10}, &buf, 8<<20, nil)
		require.NoError(t, err)
		require.True(t, bytes.Equal(data[:fileChunk], buf.Bytes()), "nothing asked for past the declared end")
		require.Len(t, srv.requests(), 1)
	})

	t.Run("telegram's refusal", func(t *testing.T) {
		tc, _ := fileTestClient(t)
		_, err := tc.Download(ctx, loc, io.Discard, 8<<20, nil)
		require.True(t, tgerr.Is(err, "FILE_ID_INVALID"), "%v", err)
	})

	t.Run("writer fails", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.add(fileKey{id: 7}, data, 2, "ref")
		full := errors.New("synthetic: disk full")
		_, err := tc.Download(ctx, loc, failingWriter{err: full}, 8<<20, nil)
		require.ErrorIs(t, err, full)
	})

	t.Run("short write", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.add(fileKey{id: 7}, data, 2, "ref")
		_, err := tc.Download(ctx, loc, failingWriter{}, 8<<20, nil)
		require.ErrorIs(t, err, io.ErrShortWrite)
	})

	t.Run("canceled", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.delay = time.Second
		srv.add(fileKey{id: 7}, data, 2, "ref")
		cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		_, err := tc.Download(cctx, loc, io.Discard, 8<<20, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("not running", func(t *testing.T) {
		srv := newFileTestServer(t)
		fn := newFakeNet()
		fn.answer = srv.answer
		tc := newTestClient(t, fn, nil, Config{})
		_, err := tc.Download(ctx, loc, io.Discard, 8<<20, nil)
		require.ErrorIs(t, err, ErrNotRunning)
	})
}

// failingWriter fails every write with err; with no err it writes nothing and says so.
type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestDownloadArguments(t *testing.T) {
	ctx := testCtx(t)
	tc, srv := fileTestClient(t)
	for name, loc := range map[string]FileLocation{
		"no input": {DC: 2},
		"no DC":    {Input: fileTestDocInput(7, "ref")},
	} {
		_, err := tc.Download(ctx, loc, io.Discard, 1<<20, nil)
		require.Error(t, err, name)
	}
	_, err := tc.Download(ctx, FileLocation{Input: fileTestDocInput(7, "ref"), DC: 2}, io.Discard, 0, nil)
	require.Error(t, err)
	require.Empty(t, srv.requests())
}

func TestDownloadInline(t *testing.T) {
	ctx := testCtx(t)
	tc, srv := fileTestClient(t)
	cached := []byte("\xff\xd8\xff synthetic cached size")
	loc := FileLocation{Inline: cached, Size: int64(len(cached))}

	var buf bytes.Buffer
	info, err := tc.Download(ctx, loc, &buf, 1<<10, nil)
	require.NoError(t, err)
	require.Equal(t, cached, buf.Bytes())
	require.Equal(t, FileInfo{Size: int64(len(cached)), MIME: mimeJPEG, SHA256: sha256.Sum256(cached)}, info)
	require.Empty(t, srv.requests(), "inline bytes need no request")

	_, err = tc.Download(ctx, loc, io.Discard, 4, nil)
	require.ErrorIs(t, err, ErrTooBig)
	_, err = tc.Download(ctx, FileLocation{Inline: cached}, io.Discard, 4, nil)
	require.ErrorIs(t, err, ErrTooBig, "the cap holds for inline bytes that declare no size")
}

func TestFileCall(t *testing.T) {
	require.Equal(t, Call{DC: 3, Timeout: fileCallTimeout}, fileCall(3))
	require.False(t, fileCall(3).Once, "chunks and parts may be repeated")
	// A 512 KiB chunk in its time needs no more than 17 KiB/s.
	require.Less(t, float64(fileChunk)/fileCallTimeout.Seconds(), float64(18<<10))
}

func TestUploadParts(t *testing.T) {
	ctx := testCtx(t)
	for _, size := range []int{1, fileChunk - 1, fileChunk, 1<<20 + 1, smallFileMax - 1, smallFileMax,
		smallFileMax + 1, 12 << 20} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			tc, srv := fileTestClient(t)
			data := fileTestData(size, 8)
			const name = "synthetic-name-4e1d.bin"
			file, info, err := tc.Upload(ctx, bytes.NewReader(data), int64(size), name)
			require.NoError(t, err)
			require.Equal(t, FileInfo{Size: int64(size), MIME: Sniff(data), SHA256: sha256.Sum256(data)}, info)

			big := size > smallFileMax
			parts := (size + fileChunk - 1) / fileChunk
			saves := srv.savedParts()
			require.Len(t, saves, parts)
			id := saves[0].id
			require.NotZero(t, id)
			var got []byte
			for i, s := range saves {
				require.Equal(t, int32(i), s.part)
				require.Equal(t, 2, s.dc, "parts go to the home DC")
				require.Equal(t, big, s.big)
				require.Equal(t, id, s.id)
				if big {
					require.EqualValues(t, parts, s.total)
				}
				want := fileChunk
				if i == parts-1 {
					want = size - (parts-1)*fileChunk
				}
				require.Equal(t, want, s.size, "part %d", i)
				got = append(got, srv.parts[id][s.part]...)
			}
			require.True(t, bytes.Equal(data, got), "the parts make the file")
			require.LessOrEqual(t, srv.peak(), fileWindow)

			if big {
				require.Equal(t, tl.Obj("inputFileBig", tl.F("id", id), tl.F("parts", parts), tl.F("name", name)), file)
			} else {
				require.Equal(t, tl.Obj("inputFile", tl.F("id", id), tl.F("parts", parts), tl.F("name", name),
					tl.F("md5_checksum", "")), file)
			}
			requireEncodes(t, "InputFile", file)
			requireNoFileInLogs(t, tc, name)
		})
	}
}

func TestUploadWindow(t *testing.T) {
	ctx := testCtx(t)
	tc, srv := fileTestClient(t)
	srv.delay = 5 * time.Millisecond
	srv.fillWindow(fileWindow)
	data := fileTestData(3<<20, 9)
	_, _, err := tc.Upload(ctx, bytes.NewReader(data), int64(len(data)), "f.bin")
	require.NoError(t, err)
	require.Equal(t, fileWindow, srv.peak(), "two parts in flight, never more")
}

// noRead fails the test on a read: Upload must refuse before reading.
type noRead struct{ t *testing.T }

func (r noRead) Read([]byte) (int, error) {
	r.t.Error("the reader was read")
	return 0, io.EOF
}

func TestUploadRefuses(t *testing.T) {
	ctx := testCtx(t)
	tc, srv := fileTestClient(t)

	_, _, err := tc.Upload(ctx, noRead{t}, 0, "f.bin")
	require.ErrorContains(t, err, "empty")
	_, _, err = tc.Upload(ctx, noRead{t}, -1, "f.bin")
	require.Error(t, err)
	_, _, err = tc.Upload(ctx, noRead{t}, maxUpload+1, "f.bin")
	require.ErrorIs(t, err, ErrTooBig)
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "a\x00b", "a\nb", "\u202etxt.exe", "\xff",
		strings.Repeat("я", 128)} {
		_, _, err = tc.Upload(ctx, noRead{t}, 1, name)
		require.Error(t, err, "%q", name)
		if name != "" {
			require.NotContains(t, err.Error(), name)
		}
	}
	_, _, err = tc.Upload(ctx, bytes.NewReader([]byte("ok")), 2, strings.Repeat("я", 126)+".tx")
	require.NoError(t, err, "a 255-byte name")
	require.Len(t, srv.savedParts(), 1)
}

func TestUploadLyingReader(t *testing.T) {
	ctx := testCtx(t)
	size := 1<<20 + 1

	t.Run("shorter", func(t *testing.T) {
		tc, _ := fileTestClient(t)
		file, _, err := tc.Upload(ctx, bytes.NewReader(fileTestData(size-1, 1)), int64(size), "f.bin")
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Nil(t, file)
	})

	t.Run("longer", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		file, _, err := tc.Upload(ctx, bytes.NewReader(fileTestData(size+1, 1)), int64(size), "f.bin")
		require.ErrorContains(t, err, "more than")
		require.Nil(t, file)
		for _, s := range srv.savedParts() {
			require.Less(t, s.part, int32(2), "the last part never went out")
		}
	})

	t.Run("failing", func(t *testing.T) {
		tc, _ := fileTestClient(t)
		broken := errors.New("synthetic: read error")
		_, _, err := tc.Upload(ctx, iotest.ErrReader(broken), int64(size), "f.bin")
		require.ErrorIs(t, err, broken)
		_, _, err = tc.Upload(ctx, io.MultiReader(bytes.NewReader(make([]byte, size)), iotest.ErrReader(broken)),
			int64(size), "f.bin")
		require.ErrorIs(t, err, broken, "an error after exactly size bytes")
	})

	t.Run("one byte at a time", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		data := fileTestData(fileChunk+3, 2)
		_, info, err := tc.Upload(ctx, iotest.OneByteReader(bytes.NewReader(data)), int64(len(data)), "f.bin")
		require.NoError(t, err)
		require.Equal(t, sha256.Sum256(data), info.SHA256)
		require.Len(t, srv.savedParts(), 2)
	})
}

func TestUploadPartFails(t *testing.T) {
	ctx := testCtx(t)
	data := fileTestData(3<<20, 3)

	t.Run("refused", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.failParts = map[int32]error{1: tgerr.New(400, "FILE_PART_INVALID")}
		file, _, err := tc.Upload(ctx, bytes.NewReader(data), int64(len(data)), "f.bin")
		require.True(t, tgerr.Is(err, "FILE_PART_INVALID"), "%v", err)
		require.ErrorContains(t, err, "part 1 of 6")
		require.Nil(t, file)
	})

	t.Run("repeated after a server error", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.failParts = map[int32]error{2: tgerr.New(500, "INTERNAL")}
		_, _, err := tc.Upload(ctx, bytes.NewReader(data), int64(len(data)), "f.bin")
		require.NoError(t, err, "the core repeats the part")
		require.Len(t, srv.savedParts(), 6)
	})

	t.Run("not saved", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.saveFalse = true
		_, _, err := tc.Upload(ctx, bytes.NewReader(data[:10]), 10, "f.bin")
		require.ErrorContains(t, err, "did not save")
	})

	t.Run("canceled", func(t *testing.T) {
		tc, srv := fileTestClient(t)
		srv.delay = time.Second
		cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		_, _, err := tc.Upload(cctx, bytes.NewReader(data), int64(len(data)), "f.bin")
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestUploadIDs(t *testing.T) {
	ctx := testCtx(t)
	tc, _ := fileTestClient(t)
	ids := map[int64]bool{}
	for range 5 {
		file, _, err := tc.Upload(ctx, strings.NewReader("synthetic"), 9, "f.txt")
		require.NoError(t, err)
		id, ok := file.Long("id")
		require.True(t, ok)
		require.NotZero(t, id)
		ids[id] = true
	}
	require.Len(t, ids, 5, "a new random id for every upload")
}

// requireEncodes checks that v encodes as the TL type typ and decodes back to the same bytes.
func requireEncodes(t *testing.T, typ string, v tl.Value) {
	t.Helper()
	s := tdlib.Schema()
	var b bin.Buffer
	require.NoError(t, s.EncodeValue(&b, typ, v))
	raw := slices.Clone(b.Buf)
	back, err := s.Decode(&b, typ, tl.DefaultLimits)
	require.NoError(t, err)
	var again bin.Buffer
	require.NoError(t, s.EncodeValue(&again, typ, back))
	require.Equal(t, raw, again.Buf)
}

// Synthetic photo sizes and thumbnails of every kind.
func fileTestSize(typ string, w, h, size int) *tl.Object {
	return tl.Obj("photoSize", tl.F("type", typ), tl.F("w", w), tl.F("h", h), tl.F("size", size))
}

func fileTestProgressive(typ string, w, h int, sizes ...int32) *tl.Object {
	return tl.Obj("photoSizeProgressive", tl.F("type", typ), tl.F("w", w), tl.F("h", h), tl.F("sizes", sizes))
}

func fileTestCached(typ string, w, h int, data string) *tl.Object {
	return tl.Obj("photoCachedSize", tl.F("type", typ), tl.F("w", w), tl.F("h", h), tl.F("bytes", []byte(data)))
}

func fileTestStripped() *tl.Object {
	return tl.Obj("photoStrippedSize", tl.F("type", "i"), tl.F("bytes", []byte("\x01\x28\x1e synthetic")))
}

func fileTestPath() *tl.Object {
	return tl.Obj("photoPathSize", tl.F("type", "j"), tl.F("bytes", []byte("synthetic path")))
}

// fileTestPhoto is a photo as it comes off the wire, with the sizes given.
func fileTestPhoto(t *testing.T, sizes ...*tl.Object) *tl.Object {
	t.Helper()
	return wire(t, tl.Obj("photo", tl.F("id", int64(1001)), tl.F("access_hash", int64(-2002)),
		tl.F("file_reference", []byte("photo-ref")), tl.F("date", 1700000000), tl.F("sizes", sizes),
		tl.F("dc_id", 4)))
}

// fileTestDocument is a document as it comes off the wire, with the thumbnails given (none: no thumbs field).
func fileTestDocument(t *testing.T, thumbs ...*tl.Object) *tl.Object {
	t.Helper()
	fields := []tl.Field{
		tl.F("id", int64(3003)), tl.F("access_hash", int64(4004)), tl.F("file_reference", []byte("doc-ref")),
		tl.F("date", 1700000000), tl.F("mime_type", "video/mp4"), tl.F("size", int64(12_345_678)), tl.F("dc_id", 2),
		tl.F("attributes", []*tl.Object{tl.Obj("documentAttributeFilename", tl.F("file_name", "synthetic.mp4"))}),
	}
	if len(thumbs) > 0 {
		fields = append(fields, tl.F("thumbs", thumbs))
	}
	return wire(t, tl.Obj("document", fields...))
}

func TestPhotoLocation(t *testing.T) {
	full := fileTestPhoto(t, fileTestStripped(), fileTestSize("m", 320, 240, 9000), fileTestSize("x", 800, 600, 51000),
		fileTestProgressive("y", 1280, 960, 20000, 70000, 125000), fileTestProgressive("w", 2560, 1920, 90000, 400000))
	for _, tc := range []struct {
		name  string
		photo *tl.Object
		want  string
		typ   string // chosen
		size  int64
		w, h  int
	}{
		{"default is x", full, "", "x", 51000, 800, 600},
		{"x", full, "x", "x", 51000, 800, 600},
		{"y is progressive: its last size", full, "y", "y", 125000, 1280, 960},
		{"w", full, "w", "w", 400000, 2560, 1920},
		{"m", full, "m", "m", 9000, 320, 240},
		{"s missing: the smallest larger", full, "s", "m", 9000, 320, 240},
		{"d missing: the largest within 1280", full, "d", "y", 125000, 1280, 960},
		{"x missing: the largest smaller",
			fileTestPhoto(t, fileTestSize("m", 320, 213, 9000), fileTestProgressive("y", 1280, 853, 1, 2)), "",
			"m", 9000, 320, 213},
		{"only larger", fileTestPhoto(t, fileTestStripped(), fileTestProgressive("y", 1280, 853, 5, 6)), "x",
			"y", 6, 1280, 853},
		{"a small photo's x", fileTestPhoto(t, fileTestSize("m", 320, 200, 7), fileTestSize("x", 640, 400, 8)),
			"y", "x", 8, 640, 400},
		{"cached", fileTestPhoto(t, fileTestCached("m", 90, 90, "cached-bytes")), "", "m", 12, 90, 90},
		{"progressive without sizes", fileTestPhoto(t, fileTestProgressive("x", 800, 600)), "", "x", 0, 800, 600},
		{"no dimensions: the type's bound",
			fileTestPhoto(t, fileTestSize("x", 0, 0, 10), fileTestSize("w", 0, 0, 20)), "y", "x", 10, 0, 0},
		{"unknown type with dimensions",
			fileTestPhoto(t, fileTestSize("m", 320, 320, 1), fileTestSize("z", 500, 400, 2)), "", "z", 2, 500, 400},
		{"unknown type without dimensions", fileTestPhoto(t, fileTestSize("z", 0, 0, 3)), "", "z", 3, 0, 0},
		{"negative numbers", fileTestPhoto(t, fileTestSize("x", -1, -2, -3)), "", "x", 0, 0, 0},
		{"a cached size without bytes is skipped",
			fileTestPhoto(t, fileTestCached("x", 800, 600, ""), fileTestSize("m", 320, 240, 4)), "", "m", 4, 320, 240},
		{"an overlong type is skipped",
			fileTestPhoto(t, fileTestSize("xxxxxxxxx", 800, 600, 1), fileTestSize("s", 90, 90, 5)), "", "s", 5, 90, 90},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc, err := PhotoLocation(tc.photo, tc.want)
			require.NoError(t, err)
			require.Equal(t, tc.typ, loc.Thumb)
			require.Equal(t, tc.size, loc.Size)
			require.Equal(t, [2]int{tc.w, tc.h}, [2]int{loc.W, loc.H})
			require.Equal(t, 4, loc.DC)
			require.Equal(t, tl.Obj("inputPhotoFileLocation", tl.F("id", int64(1001)), tl.F("access_hash", int64(-2002)),
				tl.F("file_reference", []byte("photo-ref")), tl.F("thumb_size", tc.typ)), loc.Input)
			requireEncodes(t, "InputFileLocation", loc.Input)
			if tc.name == "cached" {
				require.Equal(t, []byte("cached-bytes"), loc.Inline)
			} else {
				require.Nil(t, loc.Inline)
			}
		})
	}
}

func TestPhotoLocationRefuses(t *testing.T) {
	sized := fileTestPhoto(t, fileTestSize("x", 800, 600, 1))
	for _, tc := range []struct {
		name  string
		photo *tl.Object
		want  string
		err   error // nil: not ErrNoFile
	}{
		{"nil", nil, "", ErrNoFile},
		{"photoEmpty", wire(t, tl.Obj("photoEmpty", tl.F("id", int64(1)))), "", ErrNoFile},
		{"a document", fileTestDocument(t), "", ErrNoFile},
		{"only stripped and vector sizes", fileTestPhoto(t, fileTestStripped(), fileTestPath(),
			tl.Obj("photoSizeEmpty", tl.F("type", "s"))), "", ErrNoFile},
		{"no sizes", fileTestPhoto(t), "y", ErrNoFile},
		{"no DC", wire(t, tl.Obj("photo", tl.F("id", int64(1)), tl.F("access_hash", int64(2)),
			tl.F("file_reference", []byte{}), tl.F("date", 1), tl.F("sizes", []*tl.Object{}), tl.F("dc_id", 0))), "",
			ErrNoFile},
		{"missing fields", tl.Obj("photo", tl.F("id", int64(1))), "", ErrNoFile},
		{"the stripped type asked for", sized, "i", nil},
		{"an unknown type asked for", sized, "q", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := PhotoLocation(tc.photo, tc.want)
			require.Error(t, err)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			} else {
				require.NotErrorIs(t, err, ErrNoFile)
			}
		})
	}
}

func TestPhotoLocationCopies(t *testing.T) {
	photo := fileTestPhoto(t, fileTestCached("m", 90, 90, "cached-bytes"))
	loc, err := PhotoLocation(photo, "m")
	require.NoError(t, err)
	ref, _ := photo.Bytes("file_reference")
	ref[0] = 'X'
	sizes, _ := photo.List("sizes")
	cached, _ := sizes[0].(*tl.Object).Bytes("bytes")
	cached[0] = 'X'
	got, _ := loc.Input.Bytes("file_reference")
	require.Equal(t, []byte("photo-ref"), got)
	require.Equal(t, []byte("cached-bytes"), loc.Inline)
}

func TestDocumentLocation(t *testing.T) {
	doc := fileTestDocument(t, fileTestStripped(), fileTestSize("m", 320, 180, 7000))
	loc, err := DocumentLocation(doc)
	require.NoError(t, err)
	require.Equal(t, FileLocation{
		Input: tl.Obj("inputDocumentFileLocation", tl.F("id", int64(3003)), tl.F("access_hash", int64(4004)),
			tl.F("file_reference", []byte("doc-ref")), tl.F("thumb_size", "")),
		DC: 2, Size: 12_345_678,
	}, loc)
	requireEncodes(t, "InputFileLocation", loc.Input)

	neg := wire(t, tl.Obj("document", tl.F("id", int64(1)), tl.F("access_hash", int64(2)),
		tl.F("file_reference", []byte{}), tl.F("date", 1), tl.F("mime_type", ""), tl.F("size", int64(-5)),
		tl.F("dc_id", 1), tl.F("attributes", []*tl.Object{})))
	loc, err = DocumentLocation(neg)
	require.NoError(t, err)
	require.Zero(t, loc.Size, "a negative size is no size")

	for _, o := range []*tl.Object{nil, wire(t, tl.Obj("documentEmpty", tl.F("id", int64(1)))),
		fileTestPhoto(t, fileTestSize("x", 1, 1, 1))} {
		_, err := DocumentLocation(o)
		require.ErrorIs(t, err, ErrNoFile)
	}
}

func TestThumbLocation(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  *tl.Object
		want string
		typ  string
	}{
		{"video", fileTestDocument(t, fileTestStripped(), fileTestSize("m", 320, 180, 7000)), "", "m"},
		{"sticker", fileTestDocument(t, fileTestSize("m", 128, 128, 3000), fileTestPath()), "", "m"},
		{"several", fileTestDocument(t, fileTestSize("s", 90, 90, 1), fileTestSize("m", 320, 320, 2),
			fileTestSize("x", 800, 800, 3)), "m", "m"},
		{"cached", fileTestDocument(t, fileTestCached("s", 40, 40, "tiny")), "", "s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			loc, err := ThumbLocation(tc.doc, tc.want)
			require.NoError(t, err)
			require.Equal(t, tc.typ, loc.Thumb)
			require.Equal(t, 2, loc.DC)
			thumb, _ := loc.Input.Str("thumb_size")
			require.Equal(t, tc.typ, thumb)
			require.True(t, loc.Input.Is("inputDocumentFileLocation"))
			requireEncodes(t, "InputFileLocation", loc.Input)
		})
	}
	for name, doc := range map[string]*tl.Object{
		"no thumbs":     fileTestDocument(t),
		"only stripped": fileTestDocument(t, fileTestStripped(), fileTestPath()),
		"not a doc":     fileTestPhoto(t, fileTestSize("m", 1, 1, 1)),
	} {
		_, err := ThumbLocation(doc, "")
		require.ErrorIs(t, err, ErrNoFile, name)
	}
}

// FuzzFileLocations feeds the location helpers and the re-send builders random photos, documents and other objects
// of TDLib's schema (pkg/tl/tltest): they must never panic, and what they return must encode under the schema.
func FuzzFileLocations(f *testing.F) {
	for seed := range uint64(16) {
		f.Add(seed)
	}
	s := tdlib.Schema()
	ctors := s.Constructors()
	types := []string{"s", "m", "x", "y", "w", "a", "b", "c", "d", "i", "j", "", "q", "xx"}
	f.Fuzz(func(t *testing.T, seed uint64) {
		g := tltest.New(s, seed, tltest.Options{MaxVector: 6})
		r := rand.New(rand.NewPCG(seed, ^seed)) //nolint:gosec // G404: test data
		var objs []*tl.Object
		for _, name := range []string{"photo", "document", "photoEmpty", "documentEmpty"} {
			o, err := g.Object(s.Constructor(name))
			require.NoError(t, err)
			objs = append(objs, o)
		}
		o, err := g.Object(ctors[r.IntN(len(ctors))])
		require.NoError(t, err)
		objs = append(objs, o)
		// Known size types in the sizes and thumbnails, so that the choice has something to choose from.
		for _, o := range objs[:2] {
			for _, field := range []string{"sizes", "thumbs"} {
				v, _ := o.Get(field)
				for _, size := range objectsOf(v) {
					for i := range size.Fields {
						if size.Fields[i].Name == "type" {
							size.Fields[i].Value = types[r.IntN(len(types))]
						}
					}
				}
			}
		}
		for _, o := range objs {
			want := types[r.IntN(len(types))]
			for _, call := range []func() (FileLocation, error){
				func() (FileLocation, error) { return PhotoLocation(o, want) },
				func() (FileLocation, error) { return DocumentLocation(o) },
				func() (FileLocation, error) { return ThumbLocation(o, want) },
			} {
				loc, err := call()
				if err != nil {
					continue
				}
				if loc.DC <= 0 || loc.Size < 0 || loc.W < 0 || loc.H < 0 || loc.Input == nil {
					t.Fatalf("a bad location: %+v", loc)
				}
				requireEncodes(t, "InputFileLocation", loc.Input)
			}
			for _, build := range []func() (*tl.Object, error){
				func() (*tl.Object, error) { return InputMediaPhoto(o, false) },
				func() (*tl.Object, error) { return InputMediaDocument(o, false) },
			} {
				if m, err := build(); err == nil {
					requireEncodes(t, "InputMedia", m)
				}
			}
		}
	})
}

// TestE2EFiles runs a download and an upload through the whole client (the mtproto copy, the transport, the
// wrappers) against the loopback MTProto server of the core's tests: a full 512 KiB chunk comes in, and 512 KiB
// parts go out, through the real codecs.
func TestE2EFiles(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	chunkData := fileTestData(fileChunk, 11)
	var (
		mu    sync.Mutex
		calls []string
	)
	srv.setHook(func(ctx context.Context, sc *srvConn, msgID int64, method string) bool {
		if strings.HasPrefix(method, "upload.") {
			mu.Lock()
			calls = append(calls, method)
			mu.Unlock()
		}
		switch method {
		case "upload.getFile":
			_ = sc.result(ctx, msgID, tlAnswer{tl.Obj("upload.file", tl.F("type", tl.Obj("storage.fileUnknown")),
				tl.F("mtime", 0), tl.F("bytes", chunkData))})
			return true
		case "upload.saveFilePart":
			_ = sc.result(ctx, msgID, rawAnswer{0xb5, 0x75, 0x72, 0x99}) // boolTrue
			return true
		}
		return false
	})
	c := e2eClient(t, logs, sharedStore(srv), Production, srv)
	startClient(t, c)

	var buf bytes.Buffer
	info, err := c.Download(ctx, FileLocation{Input: fileTestDocInput(7, "ref"), DC: 2, Size: fileChunk}, &buf,
		fileChunk, nil)
	require.NoError(t, err)
	require.True(t, bytes.Equal(chunkData, buf.Bytes()))
	require.Equal(t, sha256.Sum256(chunkData), info.SHA256)

	up := fileTestData(1<<20+1, 12)
	file, info, err := c.Upload(ctx, bytes.NewReader(up), int64(len(up)), "synthetic-e2e-name.bin")
	require.NoError(t, err)
	require.True(t, file.Is("inputFile"))
	require.Equal(t, sha256.Sum256(up), info.SHA256)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"upload.getFile", "upload.saveFilePart", "upload.saveFilePart", "upload.saveFilePart"},
		calls)
	text := logs.String()
	require.NotContains(t, text, fileTestMarker)
	require.NotContains(t, text, "synthetic-e2e-name")
}

// TestLocationsOfBuiltObjects takes objects as built by hand ([]*tl.Object vectors, []int32 and []int sizes), not
// decoded: the helpers read both forms.
func TestLocationsOfBuiltObjects(t *testing.T) {
	photo := tl.Obj("photo", tl.F("id", int64(1)), tl.F("access_hash", int64(2)), tl.F("file_reference", []byte("r")),
		tl.F("date", 1), tl.F("dc_id", int32(3)), tl.F("sizes", []*tl.Object{
			nil,
			fileTestProgressive("y", 1280, 960, 10, 20),
			tl.Obj("photoSizeProgressive", tl.F("type", "x"), tl.F("w", int32(800)), tl.F("h", int32(600)),
				tl.F("sizes", []int{5, 6})),
		}))
	loc, err := PhotoLocation(photo, "")
	require.NoError(t, err)
	require.Equal(t, int64(6), loc.Size)
	loc, err = PhotoLocation(photo, "y")
	require.NoError(t, err)
	require.Equal(t, int64(20), loc.Size)
	require.Equal(t, 3, loc.DC)

	odd := tl.Obj("photo", tl.F("id", int64(1)), tl.F("access_hash", int64(2)), tl.F("file_reference", []byte("r")),
		tl.F("date", 1), tl.F("dc_id", int32(3)), tl.F("sizes", []tl.Value{
			"not an object",
			tl.Obj("photoSizeProgressive", tl.F("type", "x"), tl.F("w", int32(800)), tl.F("h", int32(600)),
				tl.F("sizes", []tl.Value{"not an int"})),
			tl.Obj("photoSizeProgressive", tl.F("type", "y"), tl.F("w", int32(1280)), tl.F("h", int32(960)),
				tl.F("sizes", "not a vector")),
		}))
	loc, err = PhotoLocation(odd, "x")
	require.NoError(t, err)
	require.Zero(t, loc.Size, "a size that is not an int is no size")
	_, err = PhotoLocation(tl.Obj("photo", tl.F("id", int64(1)), tl.F("access_hash", int64(2)),
		tl.F("file_reference", []byte("r")), tl.F("dc_id", int32(3)), tl.F("sizes", "not a vector")), "")
	require.ErrorIs(t, err, ErrNoFile)
}
