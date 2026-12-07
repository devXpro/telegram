package tl_test

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
	"github.com/devXpro/telegram/pkg/tl/tltest"
)

// A small schema for what TDLib's file does not use: int128, int256, nested vectors, bare objects.
const goldenSchema = `
boolFalse#bc799737 = Bool;
boolTrue#997275b5 = Bool;
nums#01020304 a:int128 b:int256 = Nums;
pt#0a0b0c0d x:int y:int = Pt;
grid#0e0f1011 rows:Vector<Vector<int>> pts:vector<pt> boxed:Vector<Pt> = Grid;
`

// unhex reads hex with spaces and the shorthand "<N x HH>" for N bytes of HH.
func unhex(t testing.TB, s string) []byte {
	t.Helper()
	var out []byte
	for _, part := range strings.Fields(s) {
		b, err := hex.DecodeString(part)
		require.NoError(t, err, part)
		out = append(out, b...)
	}
	return out
}

func rep(b byte, n int) string { return strings.Repeat(hex.EncodeToString([]byte{b}), n) }

func gz(t testing.TB, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

// packed returns gzip_packed#3072cfa1 packed_data:bytes holding data.
func packed(t testing.TB, data []byte) []byte {
	t.Helper()
	var b bin.Buffer
	b.PutID(0x3072cfa1)
	b.PutBytes(gz(t, data))
	return b.Buf
}

type golden struct {
	name string
	typ  string
	v    tl.Value
	hex  string
}

func check(t *testing.T, s *tl.Schema, g golden) {
	t.Helper()
	want := unhex(t, g.hex)
	var b bin.Buffer
	require.NoError(t, s.EncodeValue(&b, g.typ, g.v), g.name)
	require.Equal(t, hex.EncodeToString(want), hex.EncodeToString(b.Buf), g.name)

	got, err := s.Decode(&bin.Buffer{Buf: want}, g.typ, tl.Limits{})
	require.NoError(t, err, g.name)
	want2 := withIDs(s, g.v)
	require.True(t, tltest.Equal(want2, got), "%s: %s", g.name, tltest.Diff(want2, got))
}

func TestGoldenPrimitives(t *testing.T) {
	s := tdlib.Schema()
	a253, a254, a255, a1k := rep('a', 253), rep('a', 254), rep('a', 255), rep('a', 1024)
	str := func(n int) string { return strings.Repeat("a", n) }
	for _, g := range []golden{
		{"int: ipPort", "IpPort", tl.Obj("ipPort", tl.F("ipv4", int32(0x0a000001)), tl.F("port", int32(443))),
			"73ad33d4 0100000a bb010000"},
		{"long: inputPeerUser", "InputPeer", tl.Obj("inputPeerUser", tl.F("user_id", int64(1)), tl.F("access_hash", int64(-1))),
			"4ca5e8dd 0100000000000000 ffffffffffffffff"},
		{"double, flags 0: inputGeoPoint", "InputGeoPoint",
			tl.Obj("inputGeoPoint", tl.F("lat", 1.5), tl.F("long", -2.25)),
			"af2f2248 00000000 000000000000f83f 00000000000002c0"},
		{"flags.0?int: inputGeoPoint", "InputGeoPoint",
			tl.Obj("inputGeoPoint", tl.F("lat", 1.5), tl.F("long", -2.25), tl.F("accuracy_radius", int32(5))),
			"af2f2248 01000000 000000000000f83f 00000000000002c0 05000000"},
		{"string 3: error", "Error", tl.Obj("error", tl.F("code", int32(400)), tl.F("text", "BAD")),
			"bbf9b9c4 90010000 03424144"},
		{"string 0", "Error", tl.Obj("error", tl.F("code", int32(0)), tl.F("text", "")),
			"bbf9b9c4 00000000 00000000"},
		{"string 1", "Error", tl.Obj("error", tl.F("code", int32(0)), tl.F("text", str(1))),
			"bbf9b9c4 00000000 01610000"},
		{"string 4", "Error", tl.Obj("error", tl.F("code", int32(0)), tl.F("text", str(4))),
			"bbf9b9c4 00000000 0461616161000000"},
		{"string 253: last 1-byte length", "Error", tl.Obj("error", tl.F("code", int32(0)), tl.F("text", str(253))),
			"bbf9b9c4 00000000 fd" + a253 + "0000"},
		{"string 254: first 0xfe length", "Error", tl.Obj("error", tl.F("code", int32(0)), tl.F("text", str(254))),
			"bbf9b9c4 00000000 fefe0000" + a254 + "0000"},
		{"string 255", "Error", tl.Obj("error", tl.F("code", int32(0)), tl.F("text", str(255))),
			"bbf9b9c4 00000000 feff0000" + a255 + "00"},
		{"string 1 KiB", "Error", tl.Obj("error", tl.F("code", int32(0)), tl.F("text", str(1024))),
			"bbf9b9c4 00000000 fe000400" + a1k},
		{"bytes 0..3: ipPortSecret", "IpPort",
			tl.Obj("ipPortSecret", tl.F("ipv4", int32(1)), tl.F("port", int32(2)), tl.F("secret", []byte{0xde, 0xad, 0xbe})),
			"46269837 01000000 02000000 03deadbe"},
		{"bytes 254", "IpPort",
			tl.Obj("ipPortSecret", tl.F("ipv4", int32(1)), tl.F("port", int32(2)), tl.F("secret", bytes.Repeat([]byte{0x61}, 254))),
			"46269837 01000000 02000000 fefe0000" + a254 + "0000"},
		{"Bool true", "Bool", true, "b5757299"},
		{"Bool false", "Bool", false, "379779bc"},
		{"?Bool: inputPeerNotifySettings", "InputPeerNotifySettings",
			tl.Obj("inputPeerNotifySettings", tl.F("silent", true)),
			"e26acbca 02000000 b5757299"},
		{"Vector<long>", "Vector<long>", []tl.Value{int64(1), int64(-2)},
			"15c4b51c 02000000 0100000000000000 feffffffffffffff"},
		{"Vector<int> empty", "Vector<int>", []tl.Value{}, "15c4b51c 00000000"},
		{"bare constructor", "ipPort", tl.Obj("ipPort", tl.F("ipv4", int32(1)), tl.F("port", int32(2))),
			"01000000 02000000"},
		{"%Type: the bare form of a one-constructor type", "%Error",
			tl.Obj("error", tl.F("code", int32(1)), tl.F("text", "")), "01000000 00000000"},
	} {
		check(t, s, g)
	}
}

func TestGoldenFlags(t *testing.T) {
	s := tdlib.Schema()
	// user: self is flags.10?true, first_name flags.1?string, bot_can_edit flags2.1?true; flags2 comes after the
	// ?true fields of flags, id after the ?true fields of flags2.
	user := tl.Obj("user",
		tl.F("self", true),
		tl.F("bot_can_edit", true),
		tl.F("id", int64(5)),
		tl.F("first_name", "Bob"),
	)
	check(t, s, golden{"flags and flags2 with ?true: user", "User", user,
		"83ccb8b1 02040000 02000000 0500000000000000 03426f62"})

	// A false ?true is an absent one: it encodes to the same bytes and decodes without the field.
	var b bin.Buffer
	require.NoError(t, s.Encode(&b, tl.Obj("user", tl.F("self", true), tl.F("contact", false),
		tl.F("bot_can_edit", true), tl.F("id", int64(5)), tl.F("first_name", "Bob"))))
	require.Equal(t, unhex(t, "83ccb8b1 02040000 02000000 0500000000000000 03426f62"), b.Buf)

	// Two value fields share flags.10 in message: views and forwards. And flags.31 as the top bit, in a small schema.
	ms, err := tl.Parse([]byte(`top#01000000 flags:# a:flags.31?int b:flags.0?true = Top;`))
	require.NoError(t, err)
	check(t, ms, golden{"flags.31", "Top", tl.Obj("top", tl.F("a", int32(7)), tl.F("b", true)),
		"00000001 01000080 07000000"})
}

func TestGoldenVectors(t *testing.T) {
	gs, err := tl.Parse([]byte(goldenSchema))
	require.NoError(t, err)
	check(t, gs, golden{"int128 and int256", "Nums",
		tl.Obj("nums", tl.F("a", tl.Int128{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}),
			tl.F("b", tl.Int256{0xff, 31: 0x01})),
		"04030201 0102030405060708090a0b0c0d0e0f10 ff" + rep(0, 30) + "01"})
	check(t, gs, golden{"nested vectors, bare vs boxed elements", "Grid",
		tl.Obj("grid",
			tl.F("rows", []tl.Value{[]tl.Value{int32(1), int32(2)}, []tl.Value{}}),
			tl.F("pts", []tl.Value{tl.Obj("pt", tl.F("x", int32(3)), tl.F("y", int32(4)))}),
			tl.F("boxed", []tl.Value{tl.Obj("pt", tl.F("x", int32(5)), tl.F("y", int32(6)))}),
		),
		"11100f0e" +
			" 15c4b51c 02000000 15c4b51c 02000000 01000000 02000000 15c4b51c 00000000" + // Vector<Vector<int>>
			" 01000000 03000000 04000000" + // vector<pt>: a count, then bare pts
			" 15c4b51c 01000000 0d0c0b0a 05000000 06000000"}) // Vector<Pt>: boxed pts
	check(t, gs, golden{"Vector<Vector<int>> at the top", "Vector<Vector<int>>",
		[]tl.Value{[]tl.Value{int32(-1)}},
		"15c4b51c 01000000 15c4b51c 01000000 ffffffff"})

	// TDLib's help.configSimple: vector<AccessPointRule> (bare vector, boxed rules), each with vector<IpPort>.
	s := tdlib.Schema()
	check(t, s, golden{"bare vectors of boxed objects: help.configSimple", "help.ConfigSimple",
		tl.Obj("help.configSimple", tl.F("date", int32(1)), tl.F("expires", int32(2)), tl.F("rules", []tl.Value{
			tl.Obj("accessPointRule", tl.F("phone_prefix_rules", ""), tl.F("dc_id", int32(2)), tl.F("ips", []tl.Value{
				tl.Obj("ipPort", tl.F("ipv4", int32(3)), tl.F("port", int32(4))),
			})),
		})),
		"6c2a595a 01000000 02000000 01000000" +
			" 5fb67946 00000000 02000000 01000000 73ad33d4 03000000 04000000"})
}

func TestGoldenGzip(t *testing.T) {
	s := tdlib.Schema()
	ipPort := unhex(t, "73ad33d4 0100000a bb010000")
	want := withIDs(s, tl.Obj("ipPort", tl.F("ipv4", int32(0x0a000001)), tl.F("port", int32(443))))

	// At the top.
	b := bin.Buffer{Buf: packed(t, ipPort)}
	got, err := s.Decode(&b, "IpPort", tl.Limits{})
	require.NoError(t, err)
	require.Zero(t, b.Len())
	require.True(t, tltest.Equal(want, got), tltest.Diff(want, got))

	// Nested: the second element of a Vector<IpPort>, and a whole Vector<long> and a Bool.
	vec := unhex(t, "15c4b51c 02000000")
	vec = append(vec, ipPort...)
	vec = append(vec, packed(t, ipPort)...)
	b = bin.Buffer{Buf: vec}
	got, err = s.Decode(&b, "Vector<IpPort>", tl.Limits{})
	require.NoError(t, err)
	require.True(t, tltest.Equal([]tl.Value{want, want}, got))

	b = bin.Buffer{Buf: packed(t, unhex(t, "15c4b51c 01000000 0700000000000000"))}
	got, err = s.Decode(&b, "Vector<long>", tl.Limits{})
	require.NoError(t, err)
	require.True(t, tltest.Equal([]tl.Value{int64(7)}, got))

	b = bin.Buffer{Buf: packed(t, unhex(t, "b5757299"))}
	got, err = s.Decode(&b, "Bool", tl.Limits{})
	require.NoError(t, err)
	require.Equal(t, true, got)

	// gzip_packed inside gzip_packed, and a gzip'd request.
	b = bin.Buffer{Buf: packed(t, packed(t, ipPort))}
	got, err = s.Decode(&b, "IpPort", tl.Limits{})
	require.NoError(t, err)
	require.True(t, tltest.Equal(want, got))

	b = bin.Buffer{Buf: packed(t, unhex(t, "6b18f9c4"))}
	call, err := s.DecodeRequest(&b, tl.Limits{})
	require.NoError(t, err)
	require.Equal(t, "help.getConfig", call.Name)
}

// The golden message is built with gotd's own primitives, field by field from the declarations in
// telegram_api.tl; heavy/tldiff checks the same value against gotd's generated tg.Message.
func goldenMessage() (*tl.Object, []byte) {
	photo := tl.Obj("photo",
		tl.F("id", int64(0x1122334455667788)),
		tl.F("access_hash", int64(-2)),
		tl.F("file_reference", []byte{1, 2, 3}),
		tl.F("date", int32(1700000000)),
		tl.F("sizes", []tl.Value{
			tl.Obj("photoStrippedSize", tl.F("type", "i"), tl.F("bytes", []byte{0x01, 0x28, 0x28})),
			tl.Obj("photoSize", tl.F("type", "x"), tl.F("w", int32(800)), tl.F("h", int32(600)), tl.F("size", int32(12345))),
		}),
		tl.F("dc_id", int32(2)),
	)
	msg := tl.Obj("message",
		tl.F("out", true),
		tl.F("id", int32(7)),
		tl.F("from_id", tl.Obj("peerUser", tl.F("user_id", int64(42)))),
		tl.F("peer_id", tl.Obj("peerUser", tl.F("user_id", int64(1001)))),
		tl.F("date", int32(1764000000)),
		tl.F("message", "Hello, bold link"),
		tl.F("media", tl.Obj("messageMediaPhoto", tl.F("photo", photo))),
		tl.F("entities", []tl.Value{
			tl.Obj("messageEntityBold", tl.F("offset", int32(7)), tl.F("length", int32(4))),
			tl.Obj("messageEntityTextUrl", tl.F("offset", int32(12)), tl.F("length", int32(4)),
				tl.F("url", "https://example.com/")),
		}),
	)

	var b bin.Buffer
	b.PutID(0x7600b9d3)
	b.PutInt32(1<<1 | 1<<7 | 1<<8 | 1<<9) // out, entities, from_id, media
	b.PutInt32(0)                         // flags2
	b.PutInt32(7)                         // id
	b.PutID(0x59511722)                   // from_id: peerUser
	b.PutLong(42)
	b.PutID(0x59511722) // peer_id: peerUser
	b.PutLong(1001)
	b.PutInt32(1764000000) // date
	b.PutString("Hello, bold link")
	b.PutID(0xe216eb63) // media: messageMediaPhoto
	b.PutInt32(1 << 0)  // photo
	b.PutID(0xfb197a65) // photo
	b.PutInt32(0)       // flags
	b.PutLong(0x1122334455667788)
	b.PutLong(-2)
	b.PutBytes([]byte{1, 2, 3})
	b.PutInt32(1700000000)
	b.PutVectorHeader(2)
	b.PutID(0xe0b0bc2e) // photoStrippedSize
	b.PutString("i")
	b.PutBytes([]byte{0x01, 0x28, 0x28})
	b.PutID(0x75c78e60) // photoSize
	b.PutString("x")
	b.PutInt32(800)
	b.PutInt32(600)
	b.PutInt32(12345)
	b.PutInt32(2) // dc_id
	b.PutVectorHeader(2)
	b.PutID(0xbd610bc9) // messageEntityBold
	b.PutInt32(7)
	b.PutInt32(4)
	b.PutID(0x76a6d327) // messageEntityTextUrl
	b.PutInt32(12)
	b.PutInt32(4)
	b.PutString("https://example.com/")
	return msg, b.Buf
}

func TestGoldenMessage(t *testing.T) {
	s := tdlib.Schema()
	msg, want := goldenMessage()
	check(t, s, golden{"message with entities and a photo", "Message", msg, hex.EncodeToString(want)})

	// The typed accessors on the decoded value.
	v, err := s.Decode(&bin.Buffer{Buf: want}, "Message", tl.Limits{})
	require.NoError(t, err)
	m := v.(*tl.Object)
	text, ok := m.Str("message")
	require.True(t, ok)
	require.Equal(t, "Hello, bold link", text)
	out, ok := m.Bool("out")
	require.True(t, ok && out)
	silent, ok := m.Bool("silent")
	require.False(t, ok || silent)
	media, ok := m.Obj("media")
	require.True(t, ok && media.Is("messageMediaPhoto"))
	photo, _ := media.Obj("photo")
	sizes, ok := photo.List("sizes")
	require.True(t, ok)
	require.Len(t, sizes, 2)
	w, ok := sizes[1].(*tl.Object).Int("w")
	require.True(t, ok)
	require.Equal(t, int32(800), w)
	_, ok = m.Int("message") // a string, not an int
	require.False(t, ok)
	_, ok = m.Long("nope")
	require.False(t, ok)
}

// goldenInvoke is invokeWithLayer(234, initConnection(…, help.getConfig())), built with gotd's primitives.
func goldenInvoke() []byte {
	var b bin.Buffer
	b.PutID(0xda9b0d0d) // invokeWithLayer
	b.PutInt32(234)
	b.PutID(0xc1cd5ea9) // initConnection
	b.PutInt32(0)       // flags: no proxy, no params
	b.PutInt32(12345)   // api_id
	b.PutString("Test Device")
	b.PutString("Linux")
	b.PutString("1.1.0")
	b.PutString("en")
	b.PutString("")
	b.PutString("en")
	b.PutID(0xc4f9186b) // help.getConfig
	return b.Buf
}

func TestGoldenInvokeWithLayer(t *testing.T) {
	s := tdlib.Schema()
	getConfig, err := s.Request("help.getConfig")
	require.NoError(t, err)
	require.Equal(t, "Config", getConfig.Result().String())

	initConn, err := s.Request("initConnection",
		tl.F("api_id", 12345), // a Go int is accepted for int
		tl.F("device_model", "Test Device"),
		tl.F("system_version", "Linux"),
		tl.F("app_version", "1.1.0"),
		tl.F("system_lang_code", "en"),
		tl.F("lang_pack", ""),
		tl.F("lang_code", "en"),
		tl.F("query", getConfig),
	)
	require.NoError(t, err)
	require.Equal(t, "Config", initConn.Result().String())

	req, err := s.Request("invokeWithLayer", tl.F("layer", tdlib.Layer), tl.F("query", initConn))
	require.NoError(t, err)
	require.Equal(t, "Config", req.Result().String())
	require.Equal(t, "invokeWithLayer", req.Method())
	require.Equal(t, uint32(0xda9b0d0d), req.TypeID())

	var b bin.Buffer
	require.NoError(t, req.Encode(&b))
	require.Equal(t, hex.EncodeToString(goldenInvoke()), hex.EncodeToString(b.Buf))
	b.Reset()
	require.NoError(t, req.Encode(&b)) // a resend gives the same bytes
	require.Equal(t, goldenInvoke(), b.Buf)

	// The same call from nested objects instead of nested requests.
	obj := tl.Obj("invokeWithLayer", tl.F("layer", int32(234)), tl.F("query", tl.Obj("initConnection",
		tl.F("api_id", int32(12345)), tl.F("device_model", "Test Device"), tl.F("system_version", "Linux"),
		tl.F("app_version", "1.1.0"), tl.F("system_lang_code", "en"), tl.F("lang_pack", ""), tl.F("lang_code", "en"),
		tl.F("query", tl.Obj("help.getConfig")))))
	b.Reset()
	require.NoError(t, s.Encode(&b, obj))
	require.Equal(t, goldenInvoke(), b.Buf)
	got, err := s.DecodeRequest(&b, tl.Limits{})
	require.NoError(t, err)
	require.True(t, tltest.Equal(withIDs(s, obj), got), tltest.Diff(withIDs(s, obj), got))

	// The response decoder takes the resolved result type.
	resp := req.Response(tl.Limits{})
	require.Equal(t, "Config", resp.Type().String())
}

// withIDs fills in the ids of an object tree built by name, as the decoder returns them.
func withIDs(s *tl.Schema, v tl.Value) tl.Value {
	switch x := v.(type) {
	case *tl.Object:
		c := s.Constructor(x.Name)
		if c == nil {
			c = s.Function(x.Name)
		}
		o := &tl.Object{Name: x.Name, ID: c.ID}
		for _, f := range x.Fields {
			o.Fields = append(o.Fields, tl.F(f.Name, withIDs(s, f.Value)))
		}
		return o
	case []tl.Value:
		out := make([]tl.Value, len(x))
		for i := range x {
			out[i] = withIDs(s, x[i])
		}
		return out
	}
	return v
}
