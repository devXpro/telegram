package tldiff

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
	"github.com/devXpro/telegram/pkg/tl/tltest"
)

// outcome classifies one input decoded by both.
type outcome int

const (
	bothRefuse       outcome = iota // neither decoder takes the input
	sameBytes                       // both take it and re-encode it to the same bytes
	sameButFlags                    // both take it; the re-encodings differ only in flags bits the schema does not define
	bothGotdIPsBug                  // both take it; it holds a non-empty vector<IpPort>, which gotd re-encodes wrongly
	onlyGotdNewer                   // only gotd takes it: it holds a constructor only gotd's newer layer declares
	onlyGotdLimit                   // only gotd takes it: it nests deeper than our limit
	onlyGotdNegative                // only gotd takes it: a bare vector with a negative count, which gotd reads as empty
	onlyOursOlder                   // only we take it: it holds a constructor only TDLib's layer declares
	onlyOursPacked                  // only we take it: it holds a gzip_packed value, which gotd unpacks only at the top
	numOutcomes
)

var outcomeNames = [numOutcomes]string{
	"both refuse", "same bytes", "same but undefined flags bits", "gotd's vector<IpPort> bug",
	"only gotd: newer constructor", "only gotd: our nesting limit", "only gotd: negative bare vector count",
	"only ours: older constructor", "only ours: nested gzip_packed",
}

var gzipPackedLE = binary.LittleEndian.AppendUint32(nil, 0x3072cfa1)

// gotdDecode decodes b into obj, turning a panic into an error.
func gotdDecode(obj bin.Object, b *bin.Buffer) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("gotd panics: %v", r)
		}
	}()
	return obj.Decode(b)
}

// compare decodes data with both decoders, as the constructor its first 4 bytes name (one gotd knows), and returns
// how the two outcomes relate; an error is a disagreement nothing above explains.
func compare(s *tl.Schema, data []byte) (outcome, error) {
	obj := registry[binary.LittleEndian.Uint32(data)]()
	gb := &bin.Buffer{Buf: append([]byte(nil), data...)}
	gotdErr := gotdDecode(obj, gb)
	ob := &bin.Buffer{Buf: data}
	v, ourErr := s.Decode(ob, "Object", tl.DefaultLimits)

	switch {
	case gotdErr != nil && ourErr != nil:
		return bothRefuse, nil
	case gotdErr == nil && ourErr == nil:
		return compareAccepted(s, obj, v.(*tl.Object), len(data)-gb.Len(), len(data)-ob.Len())
	case ourErr != nil:
		var de *tl.DecodeError
		if !errors.As(ourErr, &de) {
			return 0, fmt.Errorf("not a *tl.DecodeError: %w", ourErr)
		}
		switch {
		case errors.Is(ourErr, tl.ErrLimit):
			return onlyGotdLimit, nil
		case errors.Is(ourErr, tl.ErrUnknownID) && registry[de.ID] != nil:
			return onlyGotdNewer, nil
		case errors.Is(ourErr, tl.ErrMalformed) && strings.HasPrefix(de.Type, "vector<") &&
			strings.HasPrefix(de.Detail, "negative vector count"):
			// gotd checks the sign of a boxed Vector's count (bin.Buffer.VectorHeader) but reads a bare vector's
			// count with Int and loops while idx < count; TDLib reads counts unsigned and refuses this too.
			return onlyGotdNegative, nil
		}
		return 0, fmt.Errorf("only gotd decodes it; we: %w", ourErr)
	}
	switch {
	case holdsUnshared(v):
		return onlyOursOlder, nil
	case bytes.Contains(data, gzipPackedLE):
		return onlyOursPacked, nil
	}
	return 0, fmt.Errorf("only we decode it; gotd: %w", gotdErr)
}

func compareAccepted(s *tl.Schema, obj bin.Object, v *tl.Object, gotdTook, weTook int) (outcome, error) {
	if gotdTook != weTook {
		return 0, fmt.Errorf("gotd takes %d bytes, we take %d", gotdTook, weTook)
	}
	var gotdEnc, ourEnc bin.Buffer
	if err := obj.Encode(&gotdEnc); err != nil {
		return 0, fmt.Errorf("gotd does not re-encode what it decoded: %w", err)
	}
	if err := s.Encode(&ourEnc, v); err != nil {
		return 0, fmt.Errorf("we do not re-encode what we decoded: %w", err)
	}
	if bytes.Equal(gotdEnc.Buf, ourEnc.Buf) {
		return sameBytes, nil
	}
	if holdsIPs(v) {
		return bothGotdIPsBug, nil // see TestGotdBareVectorBug
	}
	// gotd keeps the flags words as it read them, undefined bits included; we keep only the bits the schema
	// defines. Then gotd's re-encoding, read by us, must give our re-encoding, and be as long.
	again, err := s.Decode(&bin.Buffer{Buf: gotdEnc.Buf}, "Object", tl.DefaultLimits)
	if err != nil {
		return 0, fmt.Errorf("we do not decode gotd's re-encoding: %w", err)
	}
	var canon bin.Buffer
	if err := s.Encode(&canon, again.(*tl.Object)); err != nil {
		return 0, err
	}
	if !bytes.Equal(canon.Buf, ourEnc.Buf) || gotdEnc.Len() != ourEnc.Len() {
		return 0, fmt.Errorf("the re-encodings differ from offset %d", firstDiff(gotdEnc.Buf, ourEnc.Buf))
	}
	return sameButFlags, nil
}

// holdsUnshared reports whether v holds an object whose constructor gotd does not declare.
func holdsUnshared(v tl.Value) bool {
	switch x := v.(type) {
	case *tl.Object:
		if x == nil {
			return false
		}
		if registry[x.ID] == nil {
			return true
		}
		for _, f := range x.Fields {
			if holdsUnshared(f.Value) {
				return true
			}
		}
	case []tl.Value:
		for _, e := range x {
			if holdsUnshared(e) {
				return true
			}
		}
	}
	return false
}

// sharedConstructors are the constructors gotd declares too.
func sharedConstructors(s *tl.Schema) []*tl.Combinator {
	var cs []*tl.Combinator
	for _, c := range s.Constructors() {
		if shared(c) {
			cs = append(cs, c)
		}
	}
	return cs
}

// FuzzDiff: the idx-th shared constructor's id followed by any bytes, decoded by both. Where both take it, the
// re-encodings must be the same (but for flags bits the schema does not define, see compareAccepted); where only one
// does, the difference must be one compare explains.
func FuzzDiff(f *testing.F) {
	s := tdlib.Schema()
	cs := sharedConstructors(s)
	g := tltest.New(s, 3, tltest.Options{Allow: shared, MaxDepth: 4, MaxVector: 2})
	for i := 0; i < len(cs); i += 25 {
		if _, ok := g.Height(cs[i]); !ok {
			continue
		}
		g.Seed(uint64(i))
		o, err := g.Object(cs[i])
		require.NoError(f, err)
		var b bin.Buffer
		require.NoError(f, s.Encode(&b, o))
		f.Add(uint16(i), b.Buf[4:])
	}
	f.Fuzz(func(t *testing.T, idx uint16, body []byte) {
		c := cs[int(idx)%len(cs)]
		data := append(binary.LittleEndian.AppendUint32(nil, c.ID), body...)
		if _, err := compare(s, data); err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
	})
}

// TestDiffMutations runs compare over valid encodings of every shared constructor with random damage done to them,
// and counts the outcomes.
func TestDiffMutations(t *testing.T) {
	s := tdlib.Schema()
	cs := sharedConstructors(s)
	g := tltest.New(s, 5, tltest.Options{Allow: shared, MaxDepth: 5, MaxVector: 2})
	r := rand.New(rand.NewPCG(5, 6)) //nolint:gosec // G404: test data
	// Ids to write over a word: the shared constructors, and those only one side declares.
	ids := make([]uint32, 0, len(cs))
	for _, c := range cs {
		ids = append(ids, c.ID)
	}
	for _, c := range s.Constructors() {
		if !shared(c) {
			ids = append(ids, c.ID)
		}
	}
	for id := range registry {
		if s.ConstructorByID(id) == nil && s.FunctionByID(id) == nil {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] }) // the map order would make the test random
	var counts [numOutcomes]int
	var failures []string
	total := 0
	for _, c := range cs {
		if _, ok := g.Height(c); !ok {
			continue // users.userFull: see TestDiffConstructors
		}
		for v := range 2 {
			g.Seed(uint64(c.ID)<<8 | uint64(v))
			o, err := g.Object(c)
			require.NoError(t, err)
			var b bin.Buffer
			require.NoError(t, s.Encode(&b, o))
			for range 40 {
				data := mutate(r, b.Buf, ids)
				total++
				out, err := compare(s, data)
				if err != nil {
					if len(failures) < 10 {
						failures = append(failures, fmt.Sprintf("%s: %v", c.Name, err))
					}
					continue
				}
				counts[out]++
			}
		}
	}
	t.Logf("%d damaged encodings of %d shared constructors:", total, len(cs))
	for i, n := range counts {
		t.Logf("  %-38s %7d", outcomeNames[i], n)
	}
	require.Empty(t, failures)
}

// mutate returns a damaged copy of an encoding; the first word (the constructor id) is kept.
func mutate(r *rand.Rand, enc []byte, ids []uint32) []byte {
	data := append([]byte(nil), enc...)
	words := len(data) / 4
	word := func() int { return 4 * (1 + r.IntN(max(words-1, 1))) }
	put := func(v uint32) {
		if words > 1 {
			binary.LittleEndian.PutUint32(data[word():], v)
		}
	}
	switch r.IntN(9) {
	case 0: // flip a bit
		if len(data) > 4 {
			i := 4 + r.IntN(len(data)-4)
			data[i] ^= 1 << r.IntN(8)
		}
	case 1: // a random byte
		if len(data) > 4 {
			data[4+r.IntN(len(data)-4)] = byte(r.Uint32() & 0xff)
		}
	case 2: // a word that means something: a count, a length, an id
		magic := []uint32{0, 1, 0xffffffff, 0x7fffffff, 0x80000000, 0x1cb5c415, 0x997275b5, 0xbc799737, 0xfe, 0x3072cfa1}
		put(magic[r.IntN(len(magic))])
	case 3: // another constructor's id
		put(ids[r.IntN(len(ids))])
	case 4: // set a high bit in a word, as an undefined flag would be
		if words > 1 {
			i := word()
			binary.LittleEndian.PutUint32(data[i:], binary.LittleEndian.Uint32(data[i:])|1<<(20+r.IntN(12)))
		}
	case 5: // truncate
		data = data[:4+r.IntN(len(data)-3)]
	case 6: // insert a word
		i := 4 * (1 + r.IntN(words))
		data = append(data[:i:i], append(binary.LittleEndian.AppendUint32(nil, r.Uint32()), data[i:]...)...)
	case 7: // delete a word
		if words > 1 {
			i := word()
			data = append(data[:i:i], data[i+4:]...)
		}
	case 8: // bytes after the value
		data = append(data, byte(r.Uint32()&0xff), 0, 0, 0)
	}
	return data
}
