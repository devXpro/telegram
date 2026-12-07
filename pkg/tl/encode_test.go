package tl_test

import (
	"math"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

func TestEncodeErrors(t *testing.T) {
	s := tdlib.Schema()
	peer := tl.Obj("inputPeerUser", tl.F("user_id", int64(1)), tl.F("access_hash", int64(2)))
	cyclic := tl.Obj("textBold")
	cyclic.Fields = []tl.Field{tl.F("text", cyclic)}
	for _, tc := range []struct {
		name string
		o    *tl.Object
		want string
	}{
		{"nil", nil, "nil object"},
		{"unknown name", tl.Obj("noSuchThing"), `no constructor or function "noSuchThing"`},
		{"missing field", tl.Obj("inputPeerUser", tl.F("user_id", int64(1))), "missing field access_hash"},
		{"unknown field", tl.Obj("inputPeerSelf", tl.F("x", 1)), `inputPeerSelf has no field "x"`},
		{"field twice", tl.Obj("peerUser", tl.F("user_id", int64(1)), tl.F("user_id", int64(2))), "given twice"},
		{"Go type", tl.Obj("peerUser", tl.F("user_id", "1")), ".user_id: long needs int64 or int, not string"},
		{"int range", tl.Obj("ipPort", tl.F("ipv4", math.MaxInt32+1), tl.F("port", 1)), "does not fit an int"},
		{"constructor of another type", tl.Obj("inputMediaPhoto", tl.F("id", peer)),
			".id: inputPeerUser is a InputPeer, not a InputPhoto"},
		{"nil object field", tl.Obj("inputMediaPhoto", tl.F("id", (*tl.Object)(nil))), ".id: InputPhoto needs *tl.Object"},
		{"id mismatch", &tl.Object{Name: "inputPeerSelf", ID: 1}, "has the id"},
		{"valid: a send with a reply header", tl.Obj("messages.sendMessage",
			tl.F("peer", tl.Obj("inputPeerSelf")), tl.F("message", "x"), tl.F("random_id", int64(1)),
			tl.F("reply_to", tl.Obj("inputReplyToMessage", tl.F("reply_to_msg_id", int32(1)))),
		), ""},
		{"value field without its ?true twin", tl.Obj("inputMediaPhoto",
			tl.F("id", tl.Obj("inputPhotoEmpty")), tl.F("video", tl.Obj("inputDocumentEmpty"))),
			"live_photo shares the bit flags.2 with a field that is present"},
		{"?true without its value twin", tl.Obj("inputMediaPhoto",
			tl.F("id", tl.Obj("inputPhotoEmpty")), tl.F("live_photo", true)),
			"video shares the bit flags.2 with a field that is present"},
		{"?true not a bool", tl.Obj("inputMediaPhoto", tl.F("id", tl.Obj("inputPhotoEmpty")), tl.F("spoiler", 1)),
			".spoiler: true needs bool"},
		{"vector element", tl.Obj("inputPhoneContact", tl.F("client_id", int64(1)), tl.F("phone", ""),
			tl.F("first_name", ""), tl.F("last_name", ""), tl.F("note", tl.Obj("textWithEntities",
				tl.F("text", ""), tl.F("entities", []tl.Value{tl.Obj("messageEntityBold")})))),
			".note.entities[0]: messageEntityBold: missing field offset"},
		{"vector of the wrong Go type", tl.Obj("textWithEntities", tl.F("text", ""), tl.F("entities", []string{"x"})),
			".entities[0]: MessageEntity needs *tl.Object, not string"},
		{"not a vector", tl.Obj("textWithEntities", tl.F("text", ""), tl.F("entities", 5)),
			".entities: Vector<MessageEntity> needs []tl.Value or a typed slice, not int"},
		{"!X takes a function", tl.Obj("invokeWithLayer", tl.F("layer", 1), tl.F("query", peer)),
			`.query: !X: no function "inputPeerUser"`},
		{"cycle", cyclic, "nested deeper than 1024"},
	} {
		var b bin.Buffer
		b.PutInt32(7)
		err := s.Encode(&b, tc.o)
		if tc.want == "" { // a valid object
			require.NoError(t, err, tc.name)
			continue
		}
		require.Error(t, err, tc.name)
		require.Contains(t, err.Error(), tc.want, tc.name)
		var ee *tl.EncodeError
		require.ErrorAs(t, err, &ee, tc.name)
		require.Equal(t, []byte{7, 0, 0, 0}, b.Buf, "%s: the buffer changed", tc.name)
	}

	_, err := s.Request("noSuchMethod")
	require.ErrorContains(t, err, "no function")
	_, err = s.Request("help.getConfig", tl.F("x", 1))
	require.ErrorContains(t, err, `help.getConfig has no field "x"`)
	var nilReq *tl.Request
	require.Error(t, nilReq.Encode(&bin.Buffer{}))
	require.Error(t, s.EncodeValue(&bin.Buffer{}, "NoSuchType", 1))
	require.Error(t, s.EncodeValue(&bin.Buffer{}, "Bool", 1))
	require.ErrorContains(t, s.EncodeValue(&bin.Buffer{}, "int", int64(1)), "int needs int32 or int, not int64")
}

func TestEncodeLongString(t *testing.T) {
	s := tdlib.Schema()
	var b bin.Buffer
	err := s.EncodeValue(&b, "bytes", make([]byte, 1<<24))
	require.ErrorContains(t, err, "longer than TL allows")
	require.NoError(t, s.EncodeValue(&b, "bytes", make([]byte, 1<<24-1)))
	require.Equal(t, []byte{0xfe, 0xff, 0xff, 0xff}, b.Buf[:4])
	require.Len(t, b.Buf, 4+1<<24-1+1)
}

func TestEncodeConveniences(t *testing.T) {
	s := tdlib.Schema()
	for _, tc := range []struct {
		typ   string
		plain tl.Value
		typed tl.Value
	}{
		{"Vector<long>", []tl.Value{int64(1), int64(2)}, []int64{1, 2}},
		{"Vector<long>", []tl.Value{int64(1), int64(-2)}, []int{1, -2}},
		{"Vector<int>", []tl.Value{int32(3)}, []int32{3}},
		{"Vector<int>", []tl.Value{int32(3)}, []int{3}},
		{"Vector<string>", []tl.Value{"a", ""}, []string{"a", ""}},
		{"Vector<bytes>", []tl.Value{[]byte{1}}, [][]byte{{1}}},
		{"Vector<Bool>", []tl.Value{true, false}, []bool{true, false}},
		{"Vector<double>", []tl.Value{1.5}, []float64{1.5}},
		{"Vector<InputPeer>", []tl.Value{tl.Obj("inputPeerSelf")}, []*tl.Object{tl.Obj("inputPeerSelf")}},
		{"long", int64(-5), -5},
		{"int", int32(-5), -5},
	} {
		var a, b bin.Buffer
		require.NoError(t, s.EncodeValue(&a, tc.typ, tc.plain), tc.typ)
		require.NoError(t, s.EncodeValue(&b, tc.typ, tc.typed), tc.typ)
		require.Equal(t, a.Buf, b.Buf, tc.typ)
	}
	// Fields in any order give the schema order on the wire.
	var a, b bin.Buffer
	require.NoError(t, s.Encode(&a, tl.Obj("ipPort", tl.F("ipv4", int32(1)), tl.F("port", int32(2)))))
	require.NoError(t, s.Encode(&b, tl.Obj("ipPort", tl.F("port", int32(2)), tl.F("ipv4", int32(1)))))
	require.Equal(t, a.Buf, b.Buf)
}

func TestObjectAccessors(t *testing.T) {
	o := tl.Obj("x",
		tl.F("i", int32(1)), tl.F("l", int64(2)), tl.F("d", 3.5), tl.F("s", "four"), tl.F("b", []byte{5}),
		tl.F("t", true), tl.F("o", tl.Obj("y")), tl.F("v", []tl.Value{int32(6)}), tl.F("nilobj", (*tl.Object)(nil)),
		tl.F("i128", tl.Int128{7}), tl.F("i256", tl.Int256{8}),
	)
	i, ok := o.Int("i")
	require.True(t, ok)
	require.Equal(t, int32(1), i)
	l, _ := o.Long("l")
	require.Equal(t, int64(2), l)
	d, _ := o.Double("d")
	require.InDelta(t, 3.5, d, 0)
	str, _ := o.Str("s")
	require.Equal(t, "four", str)
	bs, _ := o.Bytes("b")
	require.Equal(t, []byte{5}, bs)
	bl, ok := o.Bool("t")
	require.True(t, ok && bl)
	sub, ok := o.Obj("o")
	require.True(t, ok && sub.Is("y"))
	v, ok := o.List("v")
	require.True(t, ok)
	require.Len(t, v, 1)
	i128, ok := o.Int128("i128")
	require.True(t, ok)
	require.Equal(t, byte(7), i128[0])
	i256, ok := o.Int256("i256")
	require.True(t, ok)
	require.Equal(t, byte(8), i256[0])

	// Misses and wrong types: zero and false.
	_, ok = o.Int("l")
	require.False(t, ok)
	_, ok = o.Long("missing")
	require.False(t, ok)
	_, ok = o.Obj("nilobj")
	require.False(t, ok)
	_, ok = o.Obj("i")
	require.False(t, ok)
	require.True(t, o.Has("nilobj"))
	require.False(t, o.Has("missing"))

	var none *tl.Object
	_, ok = none.Get("i")
	require.False(t, ok)
	_, ok = none.Str("s")
	require.False(t, ok)
	require.False(t, none.Is("x"))
	require.False(t, none.Has("i"))
}
