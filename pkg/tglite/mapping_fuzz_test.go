package tglite

import (
	"context"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
	"github.com/devXpro/telegram/pkg/tl/tltest"
)

// mappedTypes are the answers and objects the model maps.
var mappedTypes = []string{"messages.Messages", "messages.Dialogs", "Updates", "Message", "User", "Chat",
	"MessageMedia", "Dialog", "MessageFwdHeader", "MessageReplyHeader", "MessageEntity", "Photo", "Document"}

// mapRandom maps a random value of mappedTypes[which] (as generated, and after an encode/decode round trip) and
// checks that nothing panics and no message or dialog is lost.
func mapRandom(t *testing.T, g *tltest.Generator, which int) {
	s := tdlib.Schema()
	typ := mappedTypes[which%len(mappedTypes)]
	ty, err := s.Type(typ)
	require.NoError(t, err)
	v, err := g.Value(ty)
	require.NoError(t, err, typ)
	var b bin.Buffer
	require.NoError(t, s.EncodeValue(&b, typ, v), typ)
	decoded, err := s.Decode(&b, typ, tl.DefaultLimits)
	require.NoError(t, err, typ)
	for _, val := range []tl.Value{v, decoded} {
		mapValue(t, typ, val)
	}
}

func mapValue(t *testing.T, typ string, v tl.Value) {
	ctx := context.Background()
	o, _ := v.(*tl.Object)
	peers := NewPeers(nil)
	switch typ {
	case "messages.Messages":
		page := messagePage(v)
		if raw, ok := o.List("messages"); ok {
			require.Len(t, page.Messages, len(raw), "one message per message, whatever it holds")
		}
		_ = olderPage(v, page, Cursor{})
		_ = globalNext(v, page, Cursor{ID: 1})
		require.NoError(t, peers.Learn(ctx, page.Entities, page.Messages))
		for _, m := range page.Messages {
			_, _ = peers.InputPeer(ctx, m.Peer)
			if m.From != nil {
				_, _ = peers.InputPeer(ctx, *m.From)
			}
			if m.Media != nil && m.Media.Raw != nil {
				require.True(t, m.Media.Raw.Is("photo") || m.Media.Raw.Is("document"), m.Media.Raw.Name)
			}
		}
	case "messages.Dialogs":
		page, msgs := dialogPage(v, DialogCursor{})
		if raw, ok := o.List("dialogs"); ok {
			require.Equal(t, len(raw), page.Raw)
			require.Equal(t, page.Raw, len(page.Dialogs)+page.Folders, "every dialog is a Dialog or a folder row")
		}
		require.NoError(t, peers.Learn(ctx, page.Entities, msgs))
		if page.Next != nil {
			_ = peers.offsetPeer(ctx, page.Next.Peer)
		}
	case "Updates":
		_, _ = sentOf(v, 1)
		_ = entitiesOfAnswer(o)
	case "Message":
		m := messageOf(o, Entities{})
		require.Equal(t, o, m.Raw)
	case "User":
		_, _ = userOf(o)
	case "Chat":
		_, _ = chatOf(o)
	case "MessageMedia":
		_ = mediaOf(o)
	case "Dialog":
		_, _ = dialogOf(o, Entities{})
	case "MessageFwdHeader":
		_ = forwardOf(o)
	case "MessageReplyHeader":
		_ = replyOf(o)
	case "MessageEntity":
		_ = entitiesList([]*tl.Object{o})
	case "Photo":
		photoInto(&Media{}, o)
	case "Document":
		_ = mediaOf(&tl.Object{Name: "messageMediaDocument", Fields: []tl.Field{tl.F("document", o)}})
		_ = checkResend(&tl.Object{Name: "inputMediaDocument"}, &Media{Raw: o})
	}
}

// TestMappingRandom runs the mapping over a fixed set of random values of every mapped type.
func TestMappingRandom(t *testing.T) {
	n := 300
	if testing.Short() {
		n = 40
	}
	g := tltest.New(tdlib.Schema(), 1, tltest.Options{MaxDepth: 6, MaxVector: 4})
	for which := range mappedTypes {
		for seed := range uint64(n) {
			g.Seed(seed*1000 + uint64(which))
			mapRandom(t, g, which)
		}
	}
}

// FuzzMapping maps random values: go test -fuzz FuzzMapping ./pkg/tglite/
func FuzzMapping(f *testing.F) {
	for which := range mappedTypes {
		f.Add(uint64(which), uint8(which))
	}
	g := tltest.New(tdlib.Schema(), 1, tltest.Options{MaxDepth: 6, MaxVector: 4})
	f.Fuzz(func(t *testing.T, seed uint64, which uint8) {
		g.Seed(seed)
		mapRandom(t, g, int(which))
	})
}

// FuzzMappingBytes decodes any bytes as an answer and maps what decodes.
func FuzzMappingBytes(f *testing.F) {
	s := tdlib.Schema()
	g := tltest.New(s, 7, tltest.Options{MaxDepth: 5, MaxVector: 3})
	for which, typ := range mappedTypes[:4] {
		ty, err := s.Type(typ)
		require.NoError(f, err)
		v, err := g.Value(ty)
		require.NoError(f, err)
		var b bin.Buffer
		require.NoError(f, s.EncodeValue(&b, typ, v))
		f.Add(b.Buf, uint8(which))
	}
	f.Fuzz(func(t *testing.T, data []byte, which uint8) {
		typ := mappedTypes[int(which)%4]
		v, err := s.Decode(&bin.Buffer{Buf: data}, typ, tl.Limits{MaxDepth: 32, MaxNodes: 1 << 16, MaxBytes: 1 << 20})
		if err != nil {
			return
		}
		mapValue(t, typ, v)
	})
}
