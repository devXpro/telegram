package tl_test

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
	"github.com/devXpro/telegram/pkg/tl/tltest"
)

const nastySchema = `
boolFalse#bc799737 = Bool;
boolTrue#997275b5 = Bool;
node#0000000a next:Node = Node;
leaf#0000000b = Node;
pt#0000000c x:int y:int = Pt;
tree#0000000d kids:Vector<Tree> = Tree;
`

func le32(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }

func cat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// decodeErr decodes and returns the error, which must be one of the sentinels.
func decodeErr(t *testing.T, s *tl.Schema, data []byte, typ string, l tl.Limits) error {
	t.Helper()
	b := bin.Buffer{Buf: data}
	v, err := s.Decode(&b, typ, l)
	require.Error(t, err, "decoded %T", v)
	require.Nil(t, v)
	require.Len(t, b.Buf, len(data), "the buffer moved on error")
	var de *tl.DecodeError
	require.ErrorAs(t, err, &de)
	return err
}

func TestMaliciousCounts(t *testing.T) {
	s := tdlib.Schema()
	vec := le32(0x1cb5c415)
	for _, tc := range []struct {
		name string
		data []byte
		typ  string
		want error
	}{
		{"huge Vector<long> count", cat(vec, le32(0x7fffffff), make([]byte, 64)), "Vector<long>", tl.ErrTruncated},
		{"negative Vector count", cat(vec, le32(0xffffffff)), "Vector<User>", tl.ErrMalformed},
		{"min int32 count", cat(vec, le32(0x80000000)), "Vector<int>", tl.ErrMalformed},
		{"count beyond the bytes", cat(vec, le32(3), le32(1), le32(2)), "Vector<int>", tl.ErrTruncated},
		{"bare vector count", cat(le32(1), le32(2), le32(1<<30)), "help.configSimple", tl.ErrTruncated},
		{"16 MiB string, no bytes", cat(le32(0xc4b9f9bb), le32(1), []byte{0xfe, 0xff, 0xff, 0xff}), "Error",
			tl.ErrTruncated},
		{"string length beyond the bytes", cat(le32(0xc4b9f9bb), le32(1), []byte{0xfe, 0xff, 0xff, 0xff, 'a'}), "Error",
			tl.ErrTruncated},
		{"short string beyond the bytes", cat(le32(0xc4b9f9bb), le32(1), []byte{200, 'a', 'b', 'c'}), "Error",
			tl.ErrTruncated},
		{"0xff length marker", cat(le32(0xc4b9f9bb), le32(1), []byte{0xff, 0, 0, 0, 0, 0, 0, 0}), "Error",
			tl.ErrMalformed},
		{"unknown id", le32(0x12345678), "User", tl.ErrUnknownID},
		{"wrong type", cat(le32(0xd433ad73), le32(1), le32(2)), "User", tl.ErrWrongType},
		{"Bool with a constructor id", cat(le32(0xd433ad73), le32(1), le32(2)), "Bool", tl.ErrWrongType},
		{"Bool with an unknown id", le32(1), "Bool", tl.ErrUnknownID},
		{"Vector with an object id", cat(le32(0xd433ad73), le32(1), le32(2)), "Vector<int>", tl.ErrWrongType},
		{"object where a Vector is", cat(vec, le32(0)), "User", tl.ErrWrongType},
		{"empty input", nil, "User", tl.ErrTruncated},
		{"3 bytes", []byte{1, 2, 3}, "Vector<int>", tl.ErrTruncated},
	} {
		err := decodeErr(t, s, tc.data, tc.typ, tl.Limits{})
		require.ErrorIs(t, err, tc.want, "%s: %v", tc.name, err)

		// Failing allocates a few small things (the error), never anything sized by the input.
		allocs := testing.AllocsPerRun(20, func() {
			_, _ = s.Decode(&bin.Buffer{Buf: tc.data}, tc.typ, tl.Limits{})
		})
		require.LessOrEqual(t, allocs, 20.0, tc.name)
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		before := ms.TotalAlloc
		_, _ = s.Decode(&bin.Buffer{Buf: tc.data}, tc.typ, tl.Limits{})
		runtime.ReadMemStats(&ms)
		require.Less(t, ms.TotalAlloc-before, uint64(4096), tc.name)
	}
}

func TestMaliciousLimits(t *testing.T) {
	s := tdlib.Schema()
	vec := le32(0x1cb5c415)

	// More elements than the value limit: refused before the slice is made.
	ints := cat(vec, le32(2000), make([]byte, 8000))
	err := decodeErr(t, s, ints, "Vector<int>", tl.Limits{MaxNodes: 1000})
	require.ErrorIs(t, err, tl.ErrLimit)
	b := bin.Buffer{Buf: ints}
	_, err = s.Decode(&b, "Vector<int>", tl.Limits{MaxNodes: 2001})
	require.NoError(t, err)

	// The byte limit, for plain bytes too.
	long := cat(le32(0xc4b9f9bb), le32(1), []byte{0xfe, 0x00, 0x10, 0x00}, make([]byte, 4096))
	err = decodeErr(t, s, long, "Error", tl.Limits{MaxBytes: 4096})
	require.ErrorIs(t, err, tl.ErrLimit)

	// Nesting deeper than the limit, through objects and through vectors.
	ns, err := tl.Parse([]byte(nastySchema))
	require.NoError(t, err)
	var deep []byte
	for range 100 {
		deep = append(deep, le32(0x0a)...)
	}
	deep = append(deep, le32(0x0b)...)
	err = decodeErr(t, ns, deep, "Node", tl.Limits{})
	require.ErrorIs(t, err, tl.ErrLimit)
	var de *tl.DecodeError
	require.ErrorAs(t, err, &de)
	require.True(t, strings.HasPrefix(de.Path, ".next.next.next"), de.Path)
	b = bin.Buffer{Buf: deep}
	_, err = ns.Decode(&b, "Node", tl.Limits{MaxDepth: 101})
	require.NoError(t, err)

	// Vectors count as levels too: tree → Vector<Tree> → tree → … is two levels per tree.
	var trees []byte
	for range 40 {
		trees = append(trees, cat(le32(0x0d), vec, le32(1))...)
	}
	trees = append(trees, cat(le32(0x0d), vec, le32(0))...)
	err = decodeErr(t, ns, trees, "Tree", tl.Limits{})
	require.ErrorIs(t, err, tl.ErrLimit)
	b = bin.Buffer{Buf: trees}
	_, err = ns.Decode(&b, "Tree", tl.Limits{MaxDepth: 82})
	require.NoError(t, err)

	// TDLib's RichText nests itself (textBold → textItalic → …): 100 levels are refused.
	var rich []byte
	for range 100 {
		rich = append(rich, le32(0x6724abc4)...) // textBold#6724abc4 text:RichText
	}
	rich = append(rich, le32(0xdc3d824f)...) // textEmpty
	err = decodeErr(t, s, rich, "RichText", tl.Limits{})
	require.ErrorIs(t, err, tl.ErrLimit)
}

func TestMaliciousTruncation(t *testing.T) {
	s := tdlib.Schema()
	msg, msgBytes := goldenMessage()
	inputs := []struct {
		typ  string
		data []byte
	}{
		{"Message", msgBytes},
		{"Vector<long>", cat(le32(0x1cb5c415), le32(2), make([]byte, 16))},
	}
	g := tltest.New(s, 7, tltest.Options{})
	for _, name := range []string{"messages.messages", "user", "channel", "updates", "config", "document", "webPage"} {
		c := s.Constructor(name)
		o, err := g.Object(c)
		require.NoError(t, err)
		var b bin.Buffer
		require.NoError(t, s.Encode(&b, o))
		inputs = append(inputs, struct {
			typ  string
			data []byte
		}{c.Result.String(), b.Buf})
	}
	_ = msg
	cuts := 0
	for _, in := range inputs {
		for i := range len(in.data) {
			err := decodeErr(t, s, in.data[:i], in.typ, tl.Limits{})
			require.True(t, errors.Is(err, tl.ErrTruncated), "%s cut at %d: %v", in.typ, i, err)
			cuts++
		}
		b := bin.Buffer{Buf: in.data}
		_, err := s.Decode(&b, in.typ, tl.Limits{})
		require.NoError(t, err)
	}
	t.Logf("%d truncated inputs, all refused with ErrTruncated", cuts)
}

// bomb returns gzip data that inflates to about size bytes of zeros: one member of 64 MiB, repeated.
func bomb(t *testing.T, size int64) []byte {
	t.Helper()
	const member = 64 << 20
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	require.NoError(t, err)
	zero := make([]byte, 1<<20)
	for range member / len(zero) {
		_, err := w.Write(zero)
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	one := buf.Bytes()
	return bytes.Repeat(one, int(size/member)) // a multi-member gzip stream
}

func TestGzipBomb(t *testing.T) {
	s := tdlib.Schema()
	data := bomb(t, 1<<30) // 1 GiB of zeros
	t.Logf("gzip bomb: %d compressed bytes for 1 GiB", len(data))
	var b bin.Buffer
	b.PutID(0x3072cfa1)
	b.PutBytes(data)
	input := b.Buf

	for _, l := range []tl.Limits{{}, {MaxBytes: 1 << 20}} {
		var ms runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&ms)
		before := ms.TotalAlloc
		err := decodeErr(t, s, input, "messages.Messages", l)
		runtime.ReadMemStats(&ms)
		require.ErrorIs(t, err, tl.ErrLimit)
		limit := l.MaxBytes
		if limit == 0 {
			limit = tl.DefaultLimits.MaxBytes
		}
		alloc := ms.TotalAlloc - before
		t.Logf("MaxBytes %d: refused, %d bytes allocated", limit, alloc)
		require.Less(t, alloc, uint64(1<<20), "a refused bomb allocates nothing sized by it")
	}

	// A bomb nested in a vector, and gzip_packed inside gzip_packed, are bounded the same way.
	nested := cat(le32(0x1cb5c415), le32(1), input)
	err := decodeErr(t, s, nested, "Vector<User>", tl.Limits{MaxBytes: 1 << 20})
	require.ErrorIs(t, err, tl.ErrLimit)
}

func TestGzipBroken(t *testing.T) {
	s := tdlib.Schema()
	ipPort := cat(le32(0xd433ad73), le32(1), le32(2))
	for _, tc := range []struct {
		name string
		data []byte
		want error
	}{
		{"not gzip", packedRaw([]byte("not gzip at all")), tl.ErrMalformed},
		{"bad checksum", packedRaw(corrupt(gz(t, ipPort))), tl.ErrMalformed},
		{"trailing bytes inside", packed(t, cat(ipPort, le32(0))), tl.ErrMalformed},
		{"truncated inside", packed(t, ipPort[:8]), tl.ErrTruncated},
		{"empty", packed(t, nil), tl.ErrTruncated},
		{"wrong type inside", packed(t, cat(le32(0xc4b9f9bb), le32(1), le32(0))), tl.ErrWrongType},
	} {
		err := decodeErr(t, s, tc.data, "IpPort", tl.Limits{})
		require.ErrorIs(t, err, tc.want, "%s: %v", tc.name, err)
	}
	// Nested deeper than the limit through gzip_packed alone.
	data := ipPort
	for range 70 {
		data = packed(t, data)
	}
	err := decodeErr(t, s, data, "IpPort", tl.Limits{})
	require.ErrorIs(t, err, tl.ErrLimit)
}

func packedRaw(payload []byte) []byte {
	var b bin.Buffer
	b.PutID(0x3072cfa1)
	b.PutBytes(payload)
	return b.Buf
}

func corrupt(gzipped []byte) []byte {
	out := append([]byte(nil), gzipped...)
	out[len(out)-5] ^= 0xff // the CRC32 in the trailer
	return out
}

func TestResponseTrailingBytes(t *testing.T) {
	s := tdlib.Schema()
	resp, err := s.Response("Bool", tl.Limits{})
	require.NoError(t, err)
	err = resp.Decode(&bin.Buffer{Buf: cat(le32(0x997275b5), le32(0))})
	require.ErrorIs(t, err, tl.ErrMalformed)
	require.Nil(t, resp.Value)
	require.NoError(t, resp.Decode(&bin.Buffer{Buf: le32(0x997275b5)}))
	require.Equal(t, true, resp.Value)
	_, ok := resp.Object()
	require.False(t, ok)

	_, err = s.Response("NoSuchType", tl.Limits{})
	require.Error(t, err)
}

func TestDecodeErrorText(t *testing.T) {
	s := tdlib.Schema()
	// messages.messages with one message whose media has an unknown id.
	_, msgBytes := goldenMessage()
	bad := append([]byte(nil), msgBytes...)
	off := bytes.Index(bad, le32(0xe216eb63))
	copy(bad[off:], le32(0x0badf00d))
	data := cat(le32(0x1d73e7ea), le32(0x1cb5c415), le32(1), bad)
	err := decodeErr(t, s, data, "messages.Messages", tl.Limits{})
	var de *tl.DecodeError
	require.ErrorAs(t, err, &de)
	require.ErrorIs(t, err, tl.ErrUnknownID)
	require.Equal(t, uint32(0x0badf00d), de.ID)
	require.Equal(t, ".messages[0].media", de.Path)
	require.Equal(t, "MessageMedia", de.Type)
	require.Equal(t, "tl: decode at .messages[0].media (MessageMedia): unknown constructor id 0x0badf00d", err.Error())
}
