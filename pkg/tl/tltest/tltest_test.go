package tltest_test

import (
	"errors"
	"math"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tltest"
)

const schema = `
boolFalse#bc799737 = Bool;
boolTrue#997275b5 = Bool;
leaf#00000001 n:int = Node;
node#00000002 kids:Vector<Node> next:Node = Node;
deep#00000003 a:Node = Deep;
only#00000004 x:Missing2 = Only;
missing2#00000005 = Missing2;
pair#00000006 flags:# a:flags.0?int b:flags.0?long c:flags.1?true d:flags.1?Node = Pair;
`

func TestGenerator(t *testing.T) {
	s, err := tl.Parse([]byte(schema))
	require.NoError(t, err)

	g := tltest.New(s, 1, tltest.Options{})
	h, ok := g.Height(s.Constructor("node"))
	require.True(t, ok)
	require.Equal(t, 2, h) // node → leaf
	h, _ = g.Height(s.Constructor("deep"))
	require.Equal(t, 2, h)

	// Without leaf, Node has no finite value.
	noLeaf := tltest.New(s, 1, tltest.Options{Allow: func(c *tl.Combinator) bool { return c.Name != "leaf" }})
	_, ok = noLeaf.Height(s.Constructor("node"))
	require.False(t, ok)
	_, err = noLeaf.Object(s.Constructor("deep"))
	require.True(t, errors.Is(err, tltest.ErrUnbuildable))
	_, err = noLeaf.Value(s.Constructors()[2].Result)
	require.True(t, errors.Is(err, tltest.ErrUnbuildable))

	// Deterministic, within the depth, and shared flags bits all set or all clear.
	encode := func(seed uint64) []byte {
		g.Seed(seed)
		o, err := g.Object(s.Constructor("deep"))
		require.NoError(t, err)
		var b bin.Buffer
		require.NoError(t, s.Encode(&b, o))
		return b.Buf
	}
	require.Equal(t, encode(5), encode(5))
	differ := false
	for seed := range uint64(20) {
		if string(encode(seed)) != string(encode(seed+100)) {
			differ = true
		}
	}
	require.True(t, differ)

	gp := tltest.New(s, 3, tltest.Options{MaxDepth: 3})
	for seed := range uint64(200) {
		gp.Seed(seed)
		o, err := gp.Object(s.Constructor("pair"))
		require.NoError(t, err)
		require.Equal(t, o.Has("a"), o.Has("b"))
		require.Equal(t, o.Has("c"), o.Has("d"))
		var b bin.Buffer
		require.NoError(t, s.Encode(&b, o))
		_, err = s.Decode(&b, "Pair", tl.Limits{MaxDepth: 3})
		require.NoError(t, err)
	}
}

func TestEqual(t *testing.T) {
	nan := math.Float64frombits(0x7ff8000000000001)
	for _, tc := range []struct {
		a, b tl.Value
		eq   bool
	}{
		{nan, nan, true},
		{nan, math.Float64frombits(0x7ff8000000000002), false},
		{0.0, math.Copysign(0, -1), false},
		{[]byte(nil), []byte{}, true},
		{[]tl.Value(nil), []tl.Value{}, true},
		{&tl.Object{Name: "a"}, &tl.Object{Name: "a", Fields: []tl.Field{}}, true},
		{&tl.Object{Name: "a"}, &tl.Object{Name: "a", ID: 1}, false},
		{tl.Obj("a", tl.F("x", int32(1))), tl.Obj("a", tl.F("x", int64(1))), false},
		{tl.Obj("a", tl.F("x", int32(1))), tl.Obj("a", tl.F("y", int32(1))), false},
		{[]tl.Value{"a"}, []tl.Value{"b"}, false},
		{tl.Int128{1}, tl.Int128{1}, true},
		{(*tl.Object)(nil), (*tl.Object)(nil), true},
		{(*tl.Object)(nil), tl.Obj("a"), false},
		{struct{}{}, struct{}{}, false},
	} {
		require.Equal(t, tc.eq, tltest.Equal(tc.a, tc.b), "%#v vs %#v: %s", tc.a, tc.b, tltest.Diff(tc.a, tc.b))
	}
	require.Equal(t, ".x[1]: string differs", tltest.Diff(
		tl.Obj("a", tl.F("x", []tl.Value{"s", "t"})), tl.Obj("a", tl.F("x", []tl.Value{"s", "u"}))))
}
