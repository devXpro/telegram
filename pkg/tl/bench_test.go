package tl_test

import (
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// benchMessages is a synthetic messages.messages: 100 messages with text and entities (every third one with a
// photo, every third one with a document, every fifth one a reply), 20 users and 5 chats.
func benchMessages() *tl.Object {
	msgs := make([]tl.Value, 0, 100)
	for i := range 100 {
		m := tl.Obj("message",
			tl.F("out", i%2 == 0),
			tl.F("id", 1000+i),
			tl.F("from_id", tl.Obj("peerUser", tl.F("user_id", 100+i%20))),
			tl.F("peer_id", tl.Obj("peerChat", tl.F("chat_id", 500+i%5))),
			tl.F("date", 1764000000+i*60),
			tl.F("message", strings.Repeat("Synthetic message text. ", 1+i%8)),
			tl.F("entities", []tl.Value{
				tl.Obj("messageEntityBold", tl.F("offset", 0), tl.F("length", 9)),
				tl.Obj("messageEntityTextUrl", tl.F("offset", 10), tl.F("length", 7),
					tl.F("url", "https://example.com/item")),
			}),
			tl.F("views", i*3),
			tl.F("forwards", i),
		)
		switch i % 3 {
		case 0:
			m.Fields = append(m.Fields, tl.F("media", tl.Obj("messageMediaPhoto", tl.F("photo", benchPhoto(i)))))
		case 1:
			m.Fields = append(m.Fields, tl.F("media", tl.Obj("messageMediaDocument", tl.F("document", benchDocument(i)))))
		}
		if i%5 == 0 {
			m.Fields = append(m.Fields, tl.F("reply_to", tl.Obj("messageReplyHeader", tl.F("reply_to_msg_id", 999+i))))
		}
		msgs = append(msgs, m)
	}
	users := make([]tl.Value, 0, 20)
	for i := range 20 {
		users = append(users, tl.Obj("user",
			tl.F("contact", i%2 == 0),
			tl.F("id", 100+i),
			tl.F("access_hash", int64(0x0123456789abcdef)+int64(i)),
			tl.F("first_name", "First"),
			tl.F("last_name", "Last"),
			tl.F("username", "user_synthetic"),
			tl.F("photo", tl.Obj("userProfilePhoto", tl.F("photo_id", 7000+i),
				tl.F("stripped_thumb", make([]byte, 120)), tl.F("dc_id", 2))),
			tl.F("status", tl.Obj("userStatusOnline", tl.F("expires", 1764003600))),
		))
	}
	chats := make([]tl.Value, 0, 5)
	for i := range 5 {
		chats = append(chats, tl.Obj("chat",
			tl.F("id", 500+i),
			tl.F("title", "Synthetic group"),
			tl.F("photo", tl.Obj("chatPhoto", tl.F("photo_id", 8000+i), tl.F("dc_id", 2))),
			tl.F("participants_count", 12),
			tl.F("date", 1760000000),
			tl.F("version", 3),
		))
	}
	return tl.Obj("messages.messages",
		tl.F("messages", msgs), tl.F("topics", []tl.Value{}), tl.F("chats", chats), tl.F("users", users))
}

func benchPhoto(i int) *tl.Object {
	return tl.Obj("photo",
		tl.F("id", 9000+i),
		tl.F("access_hash", int64(-42)),
		tl.F("file_reference", make([]byte, 24)),
		tl.F("date", 1764000000),
		tl.F("sizes", []tl.Value{
			tl.Obj("photoStrippedSize", tl.F("type", "i"), tl.F("bytes", make([]byte, 100))),
			tl.Obj("photoSize", tl.F("type", "m"), tl.F("w", 320), tl.F("h", 240), tl.F("size", 15000)),
			tl.Obj("photoSize", tl.F("type", "x"), tl.F("w", 800), tl.F("h", 600), tl.F("size", 60000)),
		}),
		tl.F("dc_id", 2),
	)
}

func benchDocument(i int) *tl.Object {
	return tl.Obj("document",
		tl.F("id", 9500+i),
		tl.F("access_hash", int64(-43)),
		tl.F("file_reference", make([]byte, 24)),
		tl.F("date", 1764000000),
		tl.F("mime_type", "video/mp4"),
		tl.F("size", int64(5_000_000)),
		tl.F("thumbs", []tl.Value{
			tl.Obj("photoSize", tl.F("type", "m"), tl.F("w", 320), tl.F("h", 180), tl.F("size", 9000)),
		}),
		tl.F("dc_id", 4),
		tl.F("attributes", []tl.Value{
			tl.Obj("documentAttributeVideo", tl.F("supports_streaming", true), tl.F("duration", 12.5),
				tl.F("w", 1280), tl.F("h", 720)),
			tl.Obj("documentAttributeFilename", tl.F("file_name", "clip.mp4")),
		}),
	)
}

func benchBytes(b *testing.B, s *tl.Schema) []byte {
	var buf bin.Buffer
	require.NoError(b, s.Encode(&buf, benchMessages()))
	return buf.Buf
}

func BenchmarkDecode(b *testing.B) {
	s := tdlib.Schema()
	data := benchBytes(b, s)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := s.Decode(&bin.Buffer{Buf: data}, "messages.Messages", tl.Limits{}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeGzip(b *testing.B) {
	s := tdlib.Schema()
	data := packed(b, benchBytes(b, s))
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := s.Decode(&bin.Buffer{Buf: data}, "messages.Messages", tl.Limits{}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncode(b *testing.B) {
	s := tdlib.Schema()
	o := benchMessages()
	var buf bin.Buffer
	require.NoError(b, s.Encode(&buf, o))
	b.SetBytes(int64(buf.Len()))
	b.ReportAllocs()
	for b.Loop() {
		buf.Reset()
		if err := s.Encode(&buf, o); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseTDLib(b *testing.B) {
	src := tdlib.Source()
	b.SetBytes(int64(len(src)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := tl.Parse(src); err != nil {
			b.Fatal(err)
		}
	}
}

func TestBenchPayload(t *testing.T) {
	s := tdlib.Schema()
	var buf bin.Buffer
	require.NoError(t, s.Encode(&buf, benchMessages()))
	v, err := s.Decode(&buf, "messages.Messages", tl.Limits{})
	require.NoError(t, err)
	o := v.(*tl.Object)
	msgs, _ := o.List("messages")
	users, _ := o.List("users")
	chats, _ := o.List("chats")
	require.Len(t, msgs, 100)
	require.Len(t, users, 20)
	require.Len(t, chats, 5)
	media := map[string]int{}
	for _, m := range msgs {
		if md, ok := m.(*tl.Object).Obj("media"); ok {
			media[md.Name]++
		}
	}
	require.Equal(t, map[string]int{"messageMediaPhoto": 34, "messageMediaDocument": 33}, media)
}
