package tl_test

import (
	"bytes"
	"compress/gzip"
	"errors"
	"math"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
	"github.com/devXpro/telegram/pkg/tl/tltest"
)

// The fuzz targets. Their seeds are the f.Add calls below and the files in testdata/fuzz/<target>; run one with
//
//	go test -run='^$' -fuzz='^FuzzDecode$' -fuzztime=5m ./pkg/tl/

// fuzzTypes are the type expressions FuzzDecode picks from: every boxed type of the schema, Object, a few vectors,
// bare types and primitives. The index len(fuzzTypes) stands for a function call (DecodeRequest).
func fuzzTypes(s *tl.Schema) []string {
	types := boxedFuzzTypes(s)
	return append(types, "vector<IpPort>", "message", "%Error", "int", "long", "double", "string", "bytes", "int256")
}

// boxedFuzzTypes are the types gzip_packed may stand for.
func boxedFuzzTypes(s *tl.Schema) []string {
	var types []string
	for _, t := range s.Types() {
		types = append(types, t.Name())
	}
	return append(types, "Object", "Vector<long>", "Vector<int>", "Vector<User>", "Vector<string>", "Vector<bytes>")
}

// fuzzLimits keep one exec small.
var fuzzLimits = tl.Limits{MaxDepth: 64, MaxNodes: 1 << 16, MaxBytes: 1 << 20}

// decodeAny decodes data as the idx-th of types, or as a function call when idx points past them. It returns the
// value, the type ("" for a call) and the number of bytes consumed.
func decodeAny(s *tl.Schema, types []string, idx uint16, data []byte, l tl.Limits) (tl.Value, string, int, error) {
	b := bin.Buffer{Buf: data}
	var v tl.Value
	var err error
	typ := ""
	if i := int(idx) % (len(types) + 1); i == len(types) {
		v, err = s.DecodeRequest(&b, l)
	} else {
		typ = types[i]
		v, err = s.Decode(&b, typ, l)
	}
	return v, typ, len(data) - b.Len(), err
}

// encodeAny encodes a value decoded by decodeAny back.
func encodeAny(s *tl.Schema, typ string, v tl.Value) ([]byte, error) {
	var b bin.Buffer
	var err error
	if typ == "" {
		err = s.Encode(&b, v.(*tl.Object))
	} else {
		err = s.EncodeValue(&b, typ, v)
	}
	return b.Buf, err
}

// FuzzDecode decodes any bytes as any type. It must fail only with a *DecodeError and leave the buffer as it was; a
// value that decodes must encode, and that encoding must decode to the same value, consume all of itself, and encode
// to the same bytes again (decoding is lenient, encoding canonical).
func FuzzDecode(f *testing.F) {
	s := tdlib.Schema()
	types := fuzzTypes(s)
	_, msg := goldenMessage()
	f.Add(msg, indexOf(types, "Message"))
	f.Add(goldenInvoke(), u16(len(types)))
	f.Add(unhex(f, "15c4b51c 02000000 0100000000000000 feffffffffffffff"), indexOf(types, "Vector<long>"))
	f.Add(packed(f, msg), indexOf(types, "Message"))
	f.Fuzz(func(t *testing.T, data []byte, idx uint16) {
		v, typ, n, err := decodeAny(s, types, idx, data, fuzzLimits)
		if err != nil {
			var de *tl.DecodeError
			if !errors.As(err, &de) {
				t.Fatalf("not a *DecodeError: %v", err)
			}
			if n != 0 {
				t.Fatalf("a failed decode consumed %d bytes", n)
			}
			return
		}
		enc, err := encodeAny(s, typ, v)
		if err != nil {
			t.Fatalf("a decoded value does not encode: %v", err)
		}
		v2, _, n2, err := decodeAny(s, types, idx, enc, fuzzLimits)
		if err != nil {
			t.Fatalf("the re-encoding does not decode: %v", err)
		}
		if n2 != len(enc) {
			t.Fatalf("the re-encoding has %d bytes after the value", len(enc)-n2)
		}
		if d := tltest.Diff(v, v2); d != "" {
			t.Fatalf("decode(encode(v)) != v: %s", d)
		}
		enc2, err := encodeAny(s, typ, v2)
		if err != nil || !bytes.Equal(enc, enc2) {
			t.Fatalf("the encoding is not stable (%v)", err)
		}
	})
}

// FuzzRoundTrip builds a random valid value of the idx-th constructor or function from seed: it must encode, decode
// to the same value with nothing left over, and encode to the same bytes again.
func FuzzRoundTrip(f *testing.F) {
	s := tdlib.Schema()
	all := append(s.Constructors(), s.Functions()...)
	g := tltest.New(s, 0, tltest.Options{})
	for i, name := range []string{"message", "user", "channelFull", "updates", "config", "webPage", "invokeWithLayer"} {
		f.Add(uint64(i), indexOfComb(all, name))
	}
	f.Fuzz(func(t *testing.T, seed uint64, idx uint16) {
		c := all[int(idx)%len(all)]
		if c.Function && s.FunctionByID(c.ID) != c {
			return // one of TDLib's …Prefix helpers: its id decodes as the generic call
		}
		g.Seed(seed)
		o, err := g.Object(c)
		if err != nil {
			t.Fatal(err)
		}
		var b bin.Buffer
		if err := s.Encode(&b, o); err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		first := append([]byte(nil), b.Buf...)
		var got tl.Value
		if c.Function {
			got, err = s.DecodeRequest(&b, tl.Limits{})
		} else {
			got, err = s.Decode(&b, "Object", tl.Limits{})
		}
		if err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		if b.Len() != 0 {
			t.Fatalf("%s: %d bytes left", c.Name, b.Len())
		}
		if d := tltest.Diff(o, got); d != "" {
			t.Fatalf("%s: %s", c.Name, d)
		}
		var again bin.Buffer
		if err := s.Encode(&again, got.(*tl.Object)); err != nil || !bytes.Equal(first, again.Buf) {
			t.Fatalf("%s: the re-encoding differs (%v)", c.Name, err)
		}
	})
}

// FuzzSchema parses any text. It must fail only with an error, never a panic; a schema that parses must be usable:
// its types resolve, and random values of its first constructors round-trip.
func FuzzSchema(f *testing.F) {
	f.Add(goldenSchema)
	f.Add(nastySchema)
	f.Add("vector#1cb5c415 {t:Type} # [ t ] = Vector t;\na#1 flags:# x:flags.0?Vector<int> y:flags.0?true = A;")
	f.Add("---functions---\nf#1 {X:Type} q:!X = X;\ng#2 = Bool;\nboolTrue#997275b5 = Bool;")
	f.Fuzz(func(t *testing.T, src string) {
		s, err := tl.Parse([]byte(src))
		if err != nil {
			return
		}
		for _, typ := range s.Types() {
			if _, err := s.Type(typ.Name()); err != nil {
				t.Fatalf("type %s does not resolve: %v", typ.Name(), err)
			}
		}
		g := tltest.New(s, 1, tltest.Options{MaxDepth: 4})
		for i, c := range s.Constructors() {
			if i == 16 {
				break
			}
			if h, ok := g.Height(c); !ok || h > 32 {
				continue // no finite value (a type that only contains itself), or one nested too deep to bother
			}
			o, err := g.Object(c)
			if err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			var b bin.Buffer
			if err := s.Encode(&b, o); err != nil {
				t.Fatalf("%s: a generated value does not encode: %v", c.Name, err)
			}
			got, err := s.Decode(&b, "Object", tl.Limits{})
			if err != nil {
				t.Fatalf("%s: does not decode: %v", c.Name, err)
			}
			if d := tltest.Diff(o, got); d != "" || b.Len() != 0 {
				t.Fatalf("%s: %s (%d bytes left)", c.Name, d, b.Len())
			}
		}
	})
}

// FuzzGzip checks gzip_packed. With raw set, data is the packed payload itself (any garbage, a bomb): the decode
// must fail only with a *DecodeError. Otherwise data is compressed first: when data alone decodes as exactly one
// value, gzip_packed(data) must decode to the same value (unless it runs into a limit, as it reads more), and when it
// does not, gzip_packed(data) must not either.
func FuzzGzip(f *testing.F) {
	s := tdlib.Schema()
	types := boxedFuzzTypes(s)
	_, msg := goldenMessage()
	f.Add(msg, indexOf(types, "Message"), false)
	f.Add(gz(f, msg), indexOf(types, "Message"), true)
	f.Add(unhex(f, "15c4b51c 01000000 0700000000000000"), indexOf(types, "Vector<long>"), false)
	f.Add(goldenInvoke(), u16(len(types)), false)
	limits := tl.Limits{MaxDepth: 64, MaxNodes: 1 << 16, MaxBytes: 64 << 10}
	// One gzip writer per worker process (a new one allocates ~1 MB): the fuzz function runs one input at a time.
	var zbuf bytes.Buffer
	zw := gzip.NewWriter(&zbuf)
	compress := func(data []byte) []byte {
		zbuf.Reset()
		zw.Reset(&zbuf)
		_, _ = zw.Write(data)
		_ = zw.Close()
		return packedRaw(zbuf.Bytes())
	}
	f.Fuzz(func(t *testing.T, data []byte, idx uint16, raw bool) {
		if raw {
			_, _, _, err := decodeAny(s, types, idx, packedRaw(data), limits)
			var de *tl.DecodeError
			if err != nil && !errors.As(err, &de) {
				t.Fatalf("not a *DecodeError: %v", err)
			}
			return
		}
		plain, _, n, plainErr := decodeAny(s, types, idx, data, limits)
		inGzip, _, _, gzipErr := decodeAny(s, types, idx, compress(data), limits)
		switch {
		case plainErr == nil && n == len(data):
			if errors.Is(gzipErr, tl.ErrLimit) {
				return
			}
			if gzipErr != nil {
				t.Fatalf("data decodes, gzip_packed(data) does not: %v", gzipErr)
			}
			if d := tltest.Diff(plain, inGzip); d != "" {
				t.Fatalf("gzip_packed(data) decodes differently: %s", d)
			}
		case gzipErr == nil:
			t.Fatalf("gzip_packed(data) decodes, data does not (or not all of it): %v", plainErr)
		}
	})
}

// u16 is a fuzz argument from a small index.
func u16(i int) uint16 {
	if i < 0 || i > math.MaxUint16 {
		panic(i)
	}
	return uint16(i)
}

func indexOf(list []string, s string) uint16 {
	for i, v := range list {
		if v == s {
			return u16(i)
		}
	}
	panic(s)
}

func indexOfComb(list []*tl.Combinator, name string) uint16 {
	for i, c := range list {
		if c.Name == name {
			return u16(i)
		}
	}
	panic(name)
}

func TestFuzzTypes(t *testing.T) {
	s := tdlib.Schema()
	for _, typ := range fuzzTypes(s) {
		_, err := s.Type(typ)
		require.NoError(t, err, typ)
	}
}
