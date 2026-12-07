package tldiff

import (
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// TestGoldenAgainstGotd writes the same hand-made values (synthetic data) with gotd's generated types and with ours:
// the bytes must be the same, and ours must decode gotd's bytes back to the value it started from.
func TestGoldenAgainstGotd(t *testing.T) {
	s := tdlib.Schema()
	for _, tc := range []struct {
		name string
		gotd bin.Encoder
		ours *tl.Object
	}{
		{
			name: "message with a photo, entities and a reply",
			gotd: &tg.Message{
				Out: true, ID: 7, FromID: &tg.PeerUser{UserID: 42}, PeerID: &tg.PeerChat{ChatID: 1001},
				ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 5}, Date: 1764000000, Message: "Hello, bold link",
				Media: &tg.MessageMediaPhoto{Photo: &tg.Photo{
					ID: 9, AccessHash: -1, FileReference: []byte{1, 2, 3}, Date: 1764000000, DCID: 2,
					Sizes: []tg.PhotoSizeClass{
						&tg.PhotoStrippedSize{Type: "i", Bytes: []byte{0xff, 0, 0xfe}},
						&tg.PhotoSize{Type: "m", W: 320, H: 240, Size: 15000},
					},
				}},
				Entities: []tg.MessageEntityClass{
					&tg.MessageEntityBold{Offset: 7, Length: 4},
					&tg.MessageEntityTextURL{Offset: 12, Length: 4, URL: "https://example.com/"},
				},
				Views: 10, Forwards: 0,
			},
			ours: tl.Obj("message",
				tl.F("out", true), tl.F("id", 7), tl.F("from_id", tl.Obj("peerUser", tl.F("user_id", 42))),
				tl.F("peer_id", tl.Obj("peerChat", tl.F("chat_id", 1001))),
				tl.F("reply_to", tl.Obj("messageReplyHeader", tl.F("reply_to_msg_id", 5))),
				tl.F("date", 1764000000), tl.F("message", "Hello, bold link"),
				tl.F("media", tl.Obj("messageMediaPhoto", tl.F("photo", tl.Obj("photo",
					tl.F("id", 9), tl.F("access_hash", int64(-1)), tl.F("file_reference", []byte{1, 2, 3}),
					tl.F("date", 1764000000), tl.F("dc_id", 2),
					tl.F("sizes", []tl.Value{
						tl.Obj("photoStrippedSize", tl.F("type", "i"), tl.F("bytes", []byte{0xff, 0, 0xfe})),
						tl.Obj("photoSize", tl.F("type", "m"), tl.F("w", 320), tl.F("h", 240), tl.F("size", 15000)),
					}),
				)))),
				tl.F("entities", []tl.Value{
					tl.Obj("messageEntityBold", tl.F("offset", 7), tl.F("length", 4)),
					tl.Obj("messageEntityTextUrl", tl.F("offset", 12), tl.F("length", 4),
						tl.F("url", "https://example.com/")),
				}),
				tl.F("views", 10), tl.F("forwards", 0),
			),
		},
		{
			name: "user with flags2 fields",
			gotd: &tg.User{
				Contact: true, BotCanEdit: true, ID: 100, AccessHash: 1 << 40, FirstName: "First",
				Username: "user_synthetic", Status: &tg.UserStatusOnline{Expires: 1764003600},
				Usernames: []tg.Username{{Active: true, Username: "user_synthetic"}},
				Color:     &tg.PeerColor{Color: 5},
			},
			ours: tl.Obj("user",
				tl.F("contact", true), tl.F("bot_can_edit", true), tl.F("id", 100), tl.F("access_hash", int64(1)<<40),
				tl.F("first_name", "First"), tl.F("username", "user_synthetic"),
				tl.F("status", tl.Obj("userStatusOnline", tl.F("expires", 1764003600))),
				tl.F("usernames", []tl.Value{tl.Obj("username", tl.F("active", true),
					tl.F("username", "user_synthetic"))}),
				tl.F("color", tl.Obj("peerColor", tl.F("color", 5))),
			),
		},
		{
			name: "invokeWithLayer(initConnection(help.getConfig))",
			gotd: &tg.InvokeWithLayerRequest{Layer: 234, Query: &tg.InitConnectionRequest{
				APIID: 12345, DeviceModel: "Test Device", SystemVersion: "Linux", AppVersion: "1.1.0",
				SystemLangCode: "en", LangCode: "en", Query: &tg.HelpGetConfigRequest{},
			}},
			ours: tl.Obj("invokeWithLayer", tl.F("layer", 234), tl.F("query", tl.Obj("initConnection",
				tl.F("api_id", 12345), tl.F("device_model", "Test Device"), tl.F("system_version", "Linux"),
				tl.F("app_version", "1.1.0"), tl.F("system_lang_code", "en"), tl.F("lang_pack", ""),
				tl.F("lang_code", "en"), tl.F("query", tl.Obj("help.getConfig")),
			))),
		},
		{
			name: "messages.sendMessage with a reply and entities",
			gotd: &tg.MessagesSendMessageRequest{
				NoWebpage: true, Peer: &tg.InputPeerUser{UserID: 42, AccessHash: 77},
				ReplyTo: &tg.InputReplyToMessage{ReplyToMsgID: 3}, Message: "Hi there", RandomID: -5,
				Entities: []tg.MessageEntityClass{&tg.MessageEntityItalic{Offset: 0, Length: 2}},
			},
			ours: tl.Obj("messages.sendMessage",
				tl.F("no_webpage", true), tl.F("peer", tl.Obj("inputPeerUser", tl.F("user_id", 42),
					tl.F("access_hash", 77))),
				tl.F("reply_to", tl.Obj("inputReplyToMessage", tl.F("reply_to_msg_id", 3))),
				tl.F("message", "Hi there"), tl.F("random_id", -5),
				tl.F("entities", []tl.Value{tl.Obj("messageEntityItalic", tl.F("offset", 0), tl.F("length", 2))}),
			),
		},
	} {
		var g, o bin.Buffer
		require.NoError(t, tc.gotd.Encode(&g), tc.name)
		require.NoError(t, s.Encode(&o, tc.ours), tc.name)
		require.Equal(t, g.Buf, o.Buf, tc.name)

		var back tl.Value
		var err error
		if s.Function(tc.ours.Name) != nil {
			back, err = s.DecodeRequest(&g, tl.Limits{})
		} else {
			back, err = s.Decode(&g, "Object", tl.Limits{})
		}
		require.NoError(t, err, tc.name)
		require.Zero(t, g.Len(), tc.name)
		var again bin.Buffer
		require.NoError(t, s.Encode(&again, back.(*tl.Object)), tc.name)
		require.Equal(t, o.Buf, again.Buf, tc.name)
	}
}
