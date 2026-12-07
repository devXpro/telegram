package tl_test

import (
	"bytes"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
	"github.com/devXpro/telegram/pkg/tl/tltest"
)

// valuesPer is how many random values every constructor and every function of the schema goes through.
const valuesPer = 20

// roundTrip encodes o, decodes it back as typ, compares, and encodes the decoded value again: same bytes.
// It returns the first encoding.
func roundTrip(t testing.TB, s *tl.Schema, o *tl.Object, typ string) []byte {
	t.Helper()
	var b bin.Buffer
	require.NoError(t, s.Encode(&b, o), o.Name)
	first := append([]byte(nil), b.Buf...)

	got, err := s.Decode(&b, typ, tl.Limits{})
	require.NoError(t, err, o.Name)
	require.Zero(t, b.Len(), "%s: bytes left after decoding", o.Name)
	require.True(t, tltest.Equal(o, got), "%s: %s", o.Name, tltest.Diff(o, got))

	var again bin.Buffer
	require.NoError(t, s.Encode(&again, got.(*tl.Object)), o.Name)
	require.True(t, bytes.Equal(first, again.Buf), "%s: re-encoding differs", o.Name)
	return first
}

func TestRoundTripEveryConstructor(t *testing.T) {
	s := tdlib.Schema()
	g := tltest.New(s, 0, tltest.Options{})
	total := 0
	for _, c := range s.Constructors() {
		boxed := c.Result.String()
		if c.Result.Kind() == tl.KindBool {
			boxed = "Object" // as Bool they decode to a Go bool
		}
		for i := range valuesPer {
			g.Seed(uint64(c.ID)<<16 | uint64(i))
			o, err := g.Object(c)
			require.NoError(t, err, c.Name)
			enc := roundTrip(t, s, o, boxed)

			// The bare form: the same bytes without the id. ("true" alone means flags.N?true, so %True.)
			bareType := c.Name
			if c.Name == "true" {
				bareType = "%True"
			}
			b := bin.Buffer{Buf: enc[4:]}
			bare, err := s.Decode(&b, bareType, tl.Limits{})
			require.NoError(t, err, c.Name)
			require.Zero(t, b.Len(), c.Name)
			require.True(t, tltest.Equal(o, bare), "%s bare: %s", c.Name, tltest.Diff(o, bare))
			total++
		}
	}
	require.Equal(t, 1761*valuesPer, total)
}

func TestRoundTripEveryFunction(t *testing.T) {
	s := tdlib.Schema()
	g := tltest.New(s, 0, tltest.Options{})
	total := 0
	for _, fn := range s.Functions() {
		require.Nil(t, s.Constructor(fn.Name), "a function and a constructor share the name %s", fn.Name)
		if s.FunctionByID(fn.ID) != fn {
			continue // a TDLib …Prefix helper: its id decodes as the generic call
		}
		for i := range valuesPer {
			g.Seed(uint64(fn.ID)<<16 | uint64(i))
			o, err := g.Object(fn)
			require.NoError(t, err, fn.Name)

			var b bin.Buffer
			require.NoError(t, s.Encode(&b, o), fn.Name)
			first := append([]byte(nil), b.Buf...)

			// Request builds the same bytes.
			req, err := s.Request(fn.Name, o.Fields...)
			require.NoError(t, err, fn.Name)
			var rb bin.Buffer
			require.NoError(t, req.Encode(&rb))
			require.Equal(t, first, rb.Buf, fn.Name)
			require.Equal(t, fn.ID, req.TypeID())

			got, err := s.DecodeRequest(&b, tl.Limits{})
			require.NoError(t, err, fn.Name)
			require.Zero(t, b.Len(), fn.Name)
			require.True(t, tltest.Equal(o, got), "%s: %s", fn.Name, tltest.Diff(o, got))

			var again bin.Buffer
			require.NoError(t, s.Encode(&again, got), fn.Name)
			require.Equal(t, first, again.Buf, fn.Name)
			total++
		}
	}
	require.Equal(t, 881*valuesPer, total)
}

// TestRoundTripGenericCalls gives the 11 calls with a !X param many more values: their argument is any other call,
// and it must never be one of TDLib's …Prefix helpers, which encode as the head of a generic call (the generator used
// to pick them, in 14 of 3,000 values; the fixed seeds above had missed it).
func TestRoundTripGenericCalls(t *testing.T) {
	s := tdlib.Schema()
	g := tltest.New(s, 0, tltest.Options{})
	generic := 0
	for _, fn := range s.Functions() {
		hasCall := false
		for _, p := range fn.Params {
			hasCall = hasCall || p.Type.Kind() == tl.KindCall
		}
		if !hasCall {
			continue
		}
		generic++
		for i := range 500 {
			g.Seed(uint64(i))
			o, err := g.Object(fn)
			require.NoError(t, err, fn.Name)
			var b bin.Buffer
			require.NoError(t, s.Encode(&b, o), fn.Name)
			got, err := s.DecodeRequest(&b, tl.Limits{})
			require.NoError(t, err, "%s, seed %d", fn.Name, i)
			require.Zero(t, b.Len(), fn.Name)
			require.True(t, tltest.Equal(o, got), "%s: %s", fn.Name, tltest.Diff(o, got))
		}
	}
	require.Equal(t, 11, generic)
}
