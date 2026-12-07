package tl

import (
	"hash/crc32"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const testSchema = `
// A line comment.
/* A block
   comment. */
int ? = Int;
long ? = Long;
double ? = Double;
string ? = String;
bytes = Bytes;
int128 4*[ int ] = Int128;
int256 8*[ int ] = Int256;
vector#1cb5c415 {t:Type} # [ t ] = Vector t;

boolFalse#bc799737 = Bool;
boolTrue#997275b5 = Bool;
true#3fedd339 = True;

point#1a2b3c4d x:int y:int = Point;
pair#0badf00d a:%Point b:point = Pair;
---functions---
ping#77777777 n:long = Bool;
---types---
box#5e5e5e5e flags:# small:flags.0?true label:flags.1?string flags2:# big:flags2.31?true
    n:flags2.3?long tags:Vector<string> ids:vector<long> p:Pair = Box;
nums#01020304 a:int128 b:int256 c:double d:bytes = Nums;
---functions---
wrap#55555555 {X:Type} tag:int query:!X = X;
list#66666666 = Vector<Point>;
noid = Point;
`

func TestParseFeatures(t *testing.T) {
	s, err := Parse([]byte(testSchema))
	require.NoError(t, err)

	names := func(cs []*Combinator) (out []string) {
		for _, c := range cs {
			out = append(out, c.Name)
		}
		return out
	}
	require.Equal(t, []string{"boolFalse", "boolTrue", "true", "point", "pair", "box", "nums"}, names(s.Constructors()))
	require.Equal(t, []string{"ping", "wrap", "list", "noid"}, names(s.Functions()))

	var types []string
	for _, tp := range s.Types() {
		types = append(types, tp.Name())
	}
	require.Equal(t, []string{"Bool", "True", "Point", "Pair", "Box", "Nums"}, types)

	point := s.Constructor("point")
	require.Equal(t, uint32(0x1a2b3c4d), point.ID)
	require.Same(t, point, s.ConstructorByID(0x1a2b3c4d))
	require.Equal(t, "point#1a2b3c4d x:int y:int = Point", point.String())
	require.Equal(t, KindObject, point.Result.Kind())
	require.Equal(t, KindBool, s.Constructor("boolTrue").Result.Kind())

	pair := s.Constructor("pair")
	require.Equal(t, uint32(0x0badf00d), pair.ID)
	for _, p := range pair.Params {
		require.Equal(t, KindBareObject, p.Type.Kind(), p.Name)
		require.Same(t, point, p.Type.Constructor())
	}
	require.Equal(t, 16, s.bare[pair].min)

	box := s.Constructor("box")
	kinds := map[string]Kind{}
	for _, p := range box.Params {
		kinds[p.Name] = p.Type.Kind()
	}
	require.Equal(t, map[string]Kind{
		"flags": KindFlags, "small": KindTrue, "label": KindString, "flags2": KindFlags, "big": KindTrue,
		"n": KindLong, "tags": KindVector, "ids": KindBareVector, "p": KindObject,
	}, kinds)
	byName := map[string]*Param{}
	for _, p := range box.Params {
		byName[p.Name] = p
	}
	require.Same(t, byName["flags"], byName["small"].Flags)
	require.Equal(t, uint(1), byName["label"].Bit)
	require.Same(t, byName["flags2"], byName["big"].Flags)
	require.Equal(t, uint(31), byName["big"].Bit)
	require.Equal(t, uint(3), byName["n"].Bit)
	require.True(t, byName["n"].Optional())
	require.False(t, byName["tags"].Optional())
	require.Equal(t, KindString, byName["tags"].Type.Elem().Kind())
	require.Equal(t, KindLong, byName["ids"].Type.Elem().Kind())
	require.Equal(t, "n:flags2.3?long", byName["n"].String())
	require.Equal(t, 2, box.flagWords)

	nums := s.Constructor("nums")
	require.Equal(t, []Kind{KindInt128, KindInt256, KindDouble, KindBytes},
		[]Kind{nums.Params[0].Type.Kind(), nums.Params[1].Type.Kind(), nums.Params[2].Type.Kind(), nums.Params[3].Type.Kind()})

	wrap := s.Function("wrap")
	require.True(t, wrap.Function)
	require.Equal(t, KindTypeVar, wrap.Result.Kind())
	require.Equal(t, KindCall, wrap.Params[1].Type.Kind())
	require.Equal(t, "!X", wrap.Params[1].Type.String())
	require.Equal(t, "Vector<Point>", s.Function("list").Result.String())
	require.Same(t, s.Function("ping"), s.FunctionByID(0x77777777))

	// A declaration without an id gets the CRC32 of its normalized form.
	noid := s.Function("noid")
	require.Equal(t, crc32.ChecksumIEEE([]byte("noid = Point")), noid.ID)
	require.Same(t, noid, s.FunctionByID(noid.ID))
}

func TestSchemaType(t *testing.T) {
	s, err := Parse([]byte(testSchema))
	require.NoError(t, err)
	for expr, kind := range map[string]Kind{
		"Point": KindObject, "Bool": KindBool, "Object": KindAny, "int": KindInt, "bytes": KindBytes,
		"Vector<Point>": KindVector, "vector<long>": KindBareVector, "point": KindBareObject, "%Point": KindBareObject,
		"Vector<Vector<int>>": KindVector, "Vector< Point >": KindVector, "int128": KindInt128,
	} {
		tp, err := s.Type(expr)
		require.NoError(t, err, expr)
		require.Equal(t, kind, tp.Kind(), expr)
	}
	vp, err := s.Type("Vector<Point>")
	require.NoError(t, err)
	require.Equal(t, "Vector<Point>", vp.String())
	require.Same(t, s.Constructor("point").Result, vp.Elem())

	for _, expr := range []string{
		"", "Vector", "Foo", "X", "#", "true", "!X", "Vector<true>", "Point<int>", "Vector<int,long>", "Int",
		"Point Point", "%Pair2", "vector<", "@",
	} {
		_, err := s.Type(expr)
		require.Error(t, err, expr)
	}
}

func TestParseErrors(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{"a#1 x:Foo = A;", "unknown type Foo"},
		{"a#1 x:int y:x.0?int = A;", "not an earlier # param"},
		{"a#1 y:flags.0?int flags:# = A;", "not an earlier # param"},
		{"a#1 flags:# y:flags.32?int = A;", "out of 0..31"},
		{"a#1 flags:# y:flags?int = A;", "needs a bit"},
		{"a#1 flags:# f2:flags.0?# = A;", "cannot be conditional"},
		{"a#1 x:true = A;", "only valid as flags.N?true"},
		{"a#1 = A; a#2 = A;", "already declared"},
		{"a#1 = A; b#1 = A;", "has the id"},
		{"---functions--- f#1 = A; f#2 = A; ---types--- a#3 = A;", "already declared"},
		{"a#1 x:int x:int = A;", "declared twice"},
		{"a#1 = a;", "must be a boxed type name"},
		{"a#1 = Vector<int>;", "must be a boxed type name"},
		{"a#1 {X:Type} = A;", "only functions can be generic"},
		{"---functions--- f#1 x:!Y = Bool;", "not a type variable"},
		{"---functions--- f#1 {X:Type} x:X = X;", "passed as !X"},
		{"a#1 = A", "expected \";\""},
		{"/* never closed", "unterminated comment"},
		{"---foo--- a#1 = A;", "unexpected"},
		{"a#123456789 = A;", "longer than 32 bits"},
		{"a#1 x:int [ int ] = A;", "unsupported"},
		{"a#1 = A; b#2 = A; c#3 x:%A = C;", "exactly one constructor"},
		{"a#1 x:Vector<true> = A;", "cannot be a vector element"},
		{"a#1 x:Vector = A;", "needs an element type"},
		{"a#1 x:Foo<int> = A;", "only Vector and vector"},
		{"a#1 x:Vector<int,long> = A;", "one type argument"},
		{"boolTrue#1 = Bool;", "Bool constructors"},
		{"a#1 x:a = A;", "bare type cycle"},
		{"a#1 x:b = A; b#2 y:a = B;", "bare type cycle"},
		{"a#1 x:" + strings.Repeat("Vector<", 40) + "int" + strings.Repeat(">", 40) + " = A;", "nesting deeper"},
		{"a#1 = A; @", "unexpected character"},
		{"a#1 {X:Foo} = A;", "only {X:Type}"},
		{"vector#12345678 {t:Type} # [ t ] = Vector t;", "vector must have id"},
		{"a#1 x:int", "unterminated declaration"},
		{"int ? = Int", "unterminated declaration"},
		{"a#1 x = A;", "expected \":\""},
		{"a#1 x:flags. = A;", "expected a bit number"},
		{"a#1 : = A;", "unsupported"},
		{"a#1 x:int = ;", "expected a type"},
		{"---functions--- f#1 = #;", "cannot be a result"},
		{"#1 = A;", "expected a declaration"},
		{"a#1 x:!X = A;", "not a type variable"},
		{"true#3fedd339 x:int = True;", "cannot be redefined"},
		{"e#1 = E; z#2 v:vector<e> = Z;", "take no bytes"},
		{"e#1 = E; z#2 v:Vector<Vector<%E>> = Z;", "take no bytes"},
		{"e#1 = E; ---functions--- f#2 = Vector<e>;", "take no bytes"},
	} {
		_, err := Parse([]byte(tc.src))
		require.Error(t, err, tc.src)
		require.Contains(t, err.Error(), tc.want, tc.src)
	}
}

func TestParseEmptyAndBuiltins(t *testing.T) {
	s, err := Parse(nil)
	require.NoError(t, err)
	require.Empty(t, s.Constructors())

	// Builtins are skipped whatever their body; a ? body declares nothing usable.
	s, err = Parse([]byte("int#a8509bda ? = Int; nat ? = Nat; vector {t:Type} # [ t ] = Vector t; a#1 x:int = A;"))
	require.NoError(t, err)
	require.Len(t, s.Constructors(), 1)
	_, err = Parse([]byte("nat ? = Nat; a#1 x:Nat = A;"))
	require.ErrorContains(t, err, "unknown type Nat")
}

// TestCanonicalIDs recomputes every explicit id of TDLib's schema as the CRC32 of the normalized declaration. Nine
// ids are not CRC32s of their declarations, all for known reasons; everything else must match, which also proves the
// normalization used for the two functions declared without an id.
func TestCanonicalIDs(t *testing.T) {
	src, err := os.ReadFile("tdlib/telegram_api.tl")
	require.NoError(t, err)
	s, err := Parse(src)
	require.NoError(t, err)

	known := map[string]string{
		// TDLib's helpers that reuse the ids of the generic invokeWith… calls (no !X, result Error).
		"invokeWithBusinessConnectionPrefix":  "prefix helper",
		"invokeWithGooglePlayIntegrityPrefix": "prefix helper",
		"invokeWithApnsSecretPrefix":          "prefix helper",
		"invokeWithReCaptchaPrefix":           "prefix helper",
		// Renamed by TDLib: the ids are the CRC32s of the old names, without "Legacy".
		"inputPeerPhotoFileLocationLegacy": "renamed",
		"inputStickerSetThumbLegacy":       "renamed",
		// TDLib's "simple config" (DNS) schema: historic ids; ipPortSecret's is computed with secret:bytes.
		"ipPortSecret":      "historic",
		"accessPointRule":   "historic",
		"help.configSimple": "historic",
	}
	matched, implicit := 0, 0
	all := append(s.Constructors(), s.Functions()...)
	for _, c := range all {
		sum := crc32.ChecksumIEEE([]byte(canonical(c)))
		switch {
		case c.Name == "test.useConfigSimple" || c.Name == "test.parseInputAppEvent":
			implicit++ // declared without an id, so computed; see TestTDLibCounts for the values
		case sum == c.ID:
			require.NotContains(t, known, c.Name)
			matched++
		default:
			require.Contains(t, known, c.Name, "%s: id %#08x, CRC32 %#08x of %q", c.Name, c.ID, sum, canonical(c))
		}
	}
	require.Equal(t, 2, implicit)
	require.Equal(t, len(all)-len(known)-implicit, matched)
	require.Equal(t, 2635, matched)
}
