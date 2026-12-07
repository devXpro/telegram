package tglite

import (
	"testing"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

func TestWrapperIDs(t *testing.T) {
	s := tdlib.Schema()
	for name, id := range map[string]uint32{
		"invokeWithLayer": idInvokeWithLayer, "initConnection": idInitConnection,
		"invokeWithoutUpdates": idInvokeWithoutUpdates,
	} {
		fn := s.Function(name)
		require.NotNil(t, fn, name)
		require.Equal(t, id, fn.ID, name)
	}
}

// encode returns the bytes of e.
func encode(t *testing.T, e bin.Encoder) []byte {
	t.Helper()
	var b bin.Buffer
	require.NoError(t, e.Encode(&b))
	return b.Buf
}

func TestWrappersMatchTheSchema(t *testing.T) {
	s := tdlib.Schema()
	query, err := s.Request("messages.getHistory",
		tl.F("peer", tl.Obj("inputPeerSelf")), tl.F("offset_id", 0), tl.F("offset_date", 0), tl.F("add_offset", 0),
		tl.F("limit", 20), tl.F("max_id", 0), tl.F("min_id", 0), tl.F("hash", int64(0)))
	require.NoError(t, err)

	for _, d := range []Device{
		Device{}.withDefaults(),
		{Model: "Model with ünïcode", System: "OS 1", AppVersion: "1.2.3", LangCode: "pl"},
		{Model: string(make([]byte, 300)), System: "x", AppVersion: "y", LangCode: "z"},
	} {
		noUpdates, err := s.Request("invokeWithoutUpdates", tl.F("query", query))
		require.NoError(t, err)
		init, err := s.Request("initConnection",
			tl.F("api_id", 12345), tl.F("device_model", d.Model), tl.F("system_version", d.System),
			tl.F("app_version", d.AppVersion), tl.F("system_lang_code", d.LangCode), tl.F("lang_pack", ""),
			tl.F("lang_code", d.LangCode), tl.F("query", noUpdates))
		require.NoError(t, err)
		first, err := s.Request("invokeWithLayer", tl.F("layer", tdlib.Layer), tl.F("query", init))
		require.NoError(t, err)

		// The same bytes as the schema's encoder writes, and the same result type.
		require.Equal(t, encode(t, first), encode(t, prefixed{initPrefix(12345, d), query}))
		require.Equal(t, encode(t, noUpdates), encode(t, prefixed{noUpdatesPrefix, query}))
		require.Equal(t, "messages.Messages", first.Result().String())

		// And they decode as the nested calls they are.
		b := &bin.Buffer{Buf: encode(t, prefixed{initPrefix(12345, d), query})}
		o, err := s.DecodeRequest(b, tl.DefaultLimits)
		require.NoError(t, err)
		require.True(t, o.Is("invokeWithLayer"))
		layer, _ := o.Int("layer")
		require.Equal(t, int32(tdlib.Layer), layer)
	}
}

func TestPrefixed(t *testing.T) {
	q := &testReq{N: 5}
	first := prefixed{initPrefix(1, Device{}.withDefaults()), q}
	rest := prefixed{noUpdatesPrefix, q}
	require.True(t, first.inits())
	require.False(t, rest.inits())
	require.Equal(t, uint32(idInvokeWithLayer), first.TypeID())
	require.Equal(t, uint32(idInvokeWithoutUpdates), rest.TypeID())
}

func TestDeviceDefaults(t *testing.T) {
	require.Equal(t, Device{Model: "Family Hub", System: "Linux", AppVersion: "1.0", LangCode: "en"},
		Device{}.withDefaults())
	d := Device{Model: "m", System: "s", AppVersion: "v", LangCode: "uk"}
	require.Equal(t, d, d.withDefaults())
}
