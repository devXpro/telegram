package tglite

import (
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// msgrDecoded encodes o (built with zeroObject: every required field present) under TDLib's schema and decodes it
// back: a value exactly as Telegram's answer would reach the model (schema order, int32/int64, []tl.Value vectors).
func msgrDecoded(t testing.TB, o *tl.Object) *tl.Object {
	t.Helper()
	s := tdlib.Schema()
	c := s.Constructor(o.Name)
	require.NotNil(t, c, o.Name)
	var b bin.Buffer
	require.NoError(t, s.Encode(&b, o), o.Name)
	v, err := s.Decode(&b, c.Result.String(), tl.DefaultLimits)
	require.NoError(t, err, o.Name)
	return v.(*tl.Object)
}

// z is zeroObject, short for nested test objects.
func z(name string, set ...tl.Field) *tl.Object { return zeroObject(name, set...) }

// Synthetic peers of the tests.
const (
	tSelf      = int64(1000)
	tAlice     = int64(1001)
	tBot       = int64(1002)
	tMinUser   = int64(1003)
	tGroup     = int64(2001)
	tOldGroup  = int64(2002)
	tChannel   = int64(3001)
	tSuper     = int64(3002)
	tProtected = int64(3003)
	tMinChan   = int64(3004)
	tGone      = int64(3005)
)

func tPeerUser(id int64) *tl.Object    { return z("peerUser", tl.F("user_id", id)) }
func tPeerGroup() *tl.Object           { return z("peerChat", tl.F("chat_id", tGroup)) }
func tPeerChannel(id int64) *tl.Object { return z("peerChannel", tl.F("channel_id", id)) }

func tUsers() []*tl.Object {
	return []*tl.Object{
		z("user", tl.F("id", tSelf), tl.F("self", true), tl.F("access_hash", int64(11)), tl.F("first_name", "Me")),
		z("user", tl.F("id", tAlice), tl.F("access_hash", int64(12)), tl.F("first_name", "Alice"),
			tl.F("last_name", "Example"), tl.F("username", "alice_example"), tl.F("contact", true)),
		z("user", tl.F("id", tBot), tl.F("access_hash", int64(13)), tl.F("first_name", "Weather"), tl.F("bot", true),
			tl.F("bot_info_version", 1)),
		z("user", tl.F("id", tMinUser), tl.F("min", true), tl.F("access_hash", int64(99)), tl.F("first_name", "Min")),
		z("userEmpty", tl.F("id", int64(1999))),
	}
}

func tChats() []*tl.Object {
	photo := tl.F("photo", z("chatPhotoEmpty"))
	return []*tl.Object{
		z("chat", tl.F("id", tGroup), tl.F("title", "Family"), photo, tl.F("creator", true)),
		z("chatForbidden", tl.F("id", tOldGroup), tl.F("title", "Old group")),
		z("channel", tl.F("id", tChannel), tl.F("access_hash", int64(31)), tl.F("title", "News"), photo,
			tl.F("broadcast", true), tl.F("username", "news_example")),
		z("channel", tl.F("id", tSuper), tl.F("access_hash", int64(32)), tl.F("title", "Neighbours"), photo,
			tl.F("megagroup", true), tl.F("forum", true),
			tl.F("admin_rights", z("chatAdminRights", tl.F("post_messages", true)))),
		z("channel", tl.F("id", tProtected), tl.F("access_hash", int64(33)), tl.F("title", "Closed"), photo,
			tl.F("broadcast", true), tl.F("noforwards", true)),
		z("channel", tl.F("id", tMinChan), tl.F("min", true), tl.F("access_hash", int64(98)), tl.F("title", "Min"),
			photo),
		z("channelForbidden", tl.F("id", tGone), tl.F("access_hash", int64(35)), tl.F("title", "Gone"),
			tl.F("megagroup", true)),
		z("chatEmpty", tl.F("id", int64(2999))),
	}
}

func tEntities(t testing.TB) Entities {
	t.Helper()
	ans := msgrDecoded(t, z("messages.messages", tl.F("users", tUsers()), tl.F("chats", tChats())))
	return entitiesOfAnswer(ans)
}

func TestRefs(t *testing.T) {
	for _, c := range []struct {
		ref  string
		peer Peer
	}{
		{"u1", Peer{Kind: PeerUser, ID: 1}},
		{"g45", Peer{Kind: PeerChat, ID: 45}},
		{"c9223372036854775807", Peer{Kind: PeerChannel, ID: 9223372036854775807}},
	} {
		p, err := ParseRef(c.ref)
		require.NoError(t, err)
		require.Equal(t, c.peer, p)
		require.Equal(t, c.ref, p.Ref())
	}
	for _, bad := range []string{"", "u", "x1", "u-1", "u0", "u 1", "U1", "c9223372036854775808",
		"u123456789012345678901", "g1a"} {
		_, err := ParseRef(bad)
		require.ErrorIs(t, err, ErrBadRef, bad)
	}
	require.Empty(t, Peer{}.Ref())
}

func TestEntitiesMapping(t *testing.T) {
	ent := tEntities(t)
	require.Len(t, ent.Users, 4, "userEmpty is left out")
	me, _ := ent.User(tSelf)
	require.True(t, me.Self)
	alice, _ := ent.User(tAlice)
	require.Equal(t, &User{ID: tAlice, AccessHash: 12, FirstName: "Alice", LastName: "Example",
		Username: "alice_example", Contact: true}, alice)
	bot, _ := ent.User(tBot)
	require.True(t, bot.Bot)
	minU, _ := ent.User(tMinUser)
	require.True(t, minU.Min)
	require.Zero(t, minU.AccessHash, "a min user's hash is not usable")

	require.Len(t, ent.Chats, 2)
	g, _ := ent.Chat(tGroup)
	require.Equal(t, &Chat{Kind: PeerChat, ID: tGroup, Title: "Family", Creator: true}, g)
	old, _ := ent.Chat(tOldGroup)
	require.True(t, old.Forbidden)

	require.Len(t, ent.Channels, 5)
	news, _ := ent.Channel(tChannel)
	require.Equal(t, &Chat{Kind: PeerChannel, ID: tChannel, AccessHash: 31, Title: "News", Username: "news_example",
		Broadcast: true}, news)
	require.False(t, news.CanPost())
	super, _ := ent.Channel(tSuper)
	require.True(t, super.Megagroup && super.Forum && super.PostMessages && super.CanPost())
	closed, _ := ent.Channel(tProtected)
	require.True(t, closed.NoForwards)
	minC, _ := ent.Channel(tMinChan)
	require.True(t, minC.Min)
	require.Zero(t, minC.AccessHash)
	gone, _ := ent.Channel(tGone)
	require.Equal(t, &Chat{Kind: PeerChannel, ID: tGone, AccessHash: 35, Title: "Gone", Megagroup: true,
		Forbidden: true}, gone)
	require.Equal(t, Peer{Kind: PeerChannel, ID: tGone, AccessHash: 35}, gone.Peer())

	// A full object wins over a min one, in either order.
	var e Entities
	e.merge(Entities{Users: map[int64]*User{5: {ID: 5, AccessHash: 7}}})
	e.merge(Entities{Users: map[int64]*User{5: {ID: 5, Min: true}}})
	require.Equal(t, int64(7), e.Users[5].AccessHash)
}

func TestMigratedGroup(t *testing.T) {
	o := msgrDecoded(t, z("chat", tl.F("id", tGroup), tl.F("title", "Family"), tl.F("photo", z("chatPhotoEmpty")),
		tl.F("deactivated", true), tl.F("migrated_to", z("inputChannel", tl.F("channel_id", tSuper),
			tl.F("access_hash", int64(32))))))
	c, ok := chatOf(o)
	require.True(t, ok)
	require.True(t, c.Deactivated)
	require.Equal(t, &Peer{Kind: PeerChannel, ID: tSuper, AccessHash: 32}, c.MigratedTo)
}

// tMsg is a message of chat peer with the given extra fields.
func tMsg(id int, peer *tl.Object, set ...tl.Field) *tl.Object {
	return z("message", append([]tl.Field{tl.F("id", id), tl.F("peer_id", peer), tl.F("date", 1765000000+id)},
		set...)...)
}

func tDoc(id int64, set ...tl.Field) *tl.Object {
	base := []tl.Field{tl.F("id", id), tl.F("access_hash", id*10), tl.F("file_reference", []byte{1, 2, 3}),
		tl.F("mime_type", "application/octet-stream"), tl.F("size", int64(4096)), tl.F("dc_id", 4)}
	for _, f := range set {
		base = setField(base, f)
	}
	return z("document", base...)
}

func setField(fs []tl.Field, f tl.Field) []tl.Field {
	for i := range fs {
		if fs[i].Name == f.Name {
			fs[i] = f
			return fs
		}
	}
	return append(fs, f)
}

func attrs(a ...*tl.Object) tl.Field { return tl.F("attributes", a) }

func tPhoto(id int64) *tl.Object {
	return z("photo", tl.F("id", id), tl.F("access_hash", id*10), tl.F("file_reference", []byte{9}),
		tl.F("dc_id", 2), tl.F("sizes", []*tl.Object{
			z("photoStrippedSize", tl.F("type", "i"), tl.F("bytes", []byte{1, 2, 3, 4, 5})),
			z("photoSize", tl.F("type", "m"), tl.F("w", 320), tl.F("h", 240), tl.F("size", 9000)),
			z("photoSizeProgressive", tl.F("type", "y"), tl.F("w", 1280), tl.F("h", 960),
				tl.F("sizes", []int32{1000, 50000, 120000})),
		}))
}

func docMedia(set ...tl.Field) *tl.Object { return z("messageMediaDocument", set...) }

// TestMediaKinds covers every media kind the module renders, with the module's document rules (flags first, then
// the attributes in order, then the video flag).
func TestMediaKinds(t *testing.T) {
	sticker := z("documentAttributeSticker", tl.F("alt", "🙂"), tl.F("stickerset", z("inputStickerSetEmpty")))
	video := func(round bool) *tl.Object {
		return z("documentAttributeVideo", tl.F("duration", 12.5), tl.F("w", 640), tl.F("h", 360),
			tl.F("round_message", round))
	}
	audio := func(voice bool) *tl.Object {
		return z("documentAttributeAudio", tl.F("duration", 61), tl.F("voice", voice), tl.F("title", "Song"),
			tl.F("performer", "Band"))
	}
	name := z("documentAttributeFilename", tl.F("file_name", "report.pdf"))
	geo := z("geoPoint", tl.F("lat", 51.1), tl.F("long", 17.0), tl.F("access_hash", int64(1)))
	twe := func(s string) *tl.Object { return z("textWithEntities", tl.F("text", s)) }
	for _, c := range []struct {
		name  string
		media *tl.Object
		want  Media
	}{
		{"photo", z("messageMediaPhoto", tl.F("photo", tPhoto(77)), tl.F("spoiler", true)),
			Media{Kind: MediaPhoto, W: 1280, H: 960, Size: 120000, HasThumb: true, Spoiler: true, Sizes: []PhotoSize{
				{Type: "i", Size: 5, Inline: true}, {Type: "m", W: 320, H: 240, Size: 9000},
				{Type: "y", W: 1280, H: 960, Size: 120000}}}},
		{"expired photo", z("messageMediaPhoto", tl.F("ttl_seconds", 10)), Media{Kind: MediaPhoto, TTL: 10}},
		{"voice flag", docMedia(tl.F("voice", true), tl.F("document", tDoc(1, attrs(audio(true))))),
			Media{Kind: MediaVoice, Size: 4096, MIME: "application/octet-stream", Duration: 61 * time.Second,
				Title: "Song", Performer: "Band"}},
		{"voice attribute", docMedia(tl.F("document", tDoc(1, attrs(audio(true))))),
			Media{Kind: MediaVoice, Size: 4096, MIME: "application/octet-stream", Duration: 61 * time.Second,
				Title: "Song", Performer: "Band"}},
		{"round flag", docMedia(tl.F("round", true), tl.F("document", tDoc(1, attrs(video(false))))),
			Media{Kind: MediaVideoMessage, Size: 4096, MIME: "application/octet-stream", W: 640, H: 360,
				Duration: 12500 * time.Millisecond}},
		{"round attribute", docMedia(tl.F("document", tDoc(1, attrs(video(true))))),
			Media{Kind: MediaVideoMessage, Size: 4096, MIME: "application/octet-stream", W: 640, H: 360,
				Duration: 12500 * time.Millisecond}},
		{"video", docMedia(tl.F("document", tDoc(1, tl.F("mime_type", "video/mp4"), attrs(video(false), name)))),
			Media{Kind: MediaVideo, Size: 4096, MIME: "video/mp4", W: 640, H: 360, Duration: 12500 * time.Millisecond,
				FileName: "report.pdf"}},
		{"video flag", docMedia(tl.F("video", true), tl.F("document", tDoc(1, attrs(name)))),
			Media{Kind: MediaVideo, Size: 4096, MIME: "application/octet-stream", FileName: "report.pdf"}},
		{"audio", docMedia(tl.F("document", tDoc(1, attrs(audio(false), name)))),
			Media{Kind: MediaAudio, Size: 4096, MIME: "application/octet-stream", Duration: 61 * time.Second,
				Title: "Song", Performer: "Band", FileName: "report.pdf"}},
		{"sticker", docMedia(tl.F("document", tDoc(1, tl.F("mime_type", "image/webp"),
			attrs(z("documentAttributeImageSize", tl.F("w", 512), tl.F("h", 512)), sticker)))),
			Media{Kind: MediaSticker, Size: 4096, MIME: "image/webp", W: 512, H: 512, Emoji: "🙂"}},
		{"gif", docMedia(tl.F("document", tDoc(1, attrs(video(false), z("documentAttributeAnimated"))))),
			Media{Kind: MediaGIF, Size: 4096, MIME: "application/octet-stream", W: 640, H: 360,
				Duration: 12500 * time.Millisecond}},
		{"file with thumb", docMedia(tl.F("document", tDoc(1, attrs(name), tl.F("thumbs", []*tl.Object{
			z("photoSize", tl.F("type", "m"), tl.F("w", 90), tl.F("h", 120), tl.F("size", 2000))})))),
			Media{Kind: MediaFile, Size: 4096, MIME: "application/octet-stream", FileName: "report.pdf",
				HasThumb: true, Sizes: []PhotoSize{{Type: "m", W: 90, H: 120, Size: 2000}}}},
		{"file without document", docMedia(), Media{Kind: MediaFile}},
		{"file, empty document", docMedia(tl.F("document", z("documentEmpty", tl.F("id", int64(1))))),
			Media{Kind: MediaFile}},
		{"location", z("messageMediaGeo", tl.F("geo", geo)),
			Media{Kind: MediaLocation, Geo: &Geo{Lat: 51.1, Long: 17.0}}},
		{"live location", z("messageMediaGeoLive", tl.F("geo", geo), tl.F("period", 60)),
			Media{Kind: MediaLocation, Geo: &Geo{Lat: 51.1, Long: 17.0, Live: true}}},
		{"empty location", z("messageMediaGeo", tl.F("geo", z("geoPointEmpty"))), Media{Kind: MediaLocation}},
		{"venue", z("messageMediaVenue", tl.F("geo", geo), tl.F("title", "Park"), tl.F("address", "Main 1")),
			Media{Kind: MediaVenue, Geo: &Geo{Lat: 51.1, Long: 17.0}, Venue: &Venue{Title: "Park", Address: "Main 1"}}},
		{"contact", z("messageMediaContact", tl.F("first_name", "Bob"), tl.F("last_name", "Sample"),
			tl.F("phone_number", "99966 0000"), tl.F("user_id", int64(5))),
			Media{Kind: MediaContact, Contact: &Contact{FirstName: "Bob", LastName: "Sample", Phone: "99966 0000",
				UserID: 5}}},
		{"poll", z("messageMediaPoll", tl.F("results", z("pollResults")), tl.F("poll", z("poll",
			tl.F("id", int64(1)), tl.F("question", twe("Pizza?")), tl.F("quiz", true), tl.F("answers", []*tl.Object{
				z("pollAnswer", tl.F("text", twe("Yes")), tl.F("option", []byte{0})),
				z("pollAnswer", tl.F("text", twe("No")), tl.F("option", []byte{1}))})))),
			Media{Kind: MediaPoll, Poll: &Poll{Question: "Pizza?", Answers: []string{"Yes", "No"}, Quiz: true}}},
		{"dice", z("messageMediaDice", tl.F("value", 6), tl.F("emoticon", "🎲")),
			Media{Kind: MediaDice, Dice: &Dice{Emoticon: "🎲", Value: 6}}},
		{"story", z("messageMediaStory", tl.F("peer", tPeerUser(tAlice)), tl.F("id", 4)),
			Media{Kind: MediaStory, Story: &Story{Peer: Peer{Kind: PeerUser, ID: tAlice}, ID: 4}}},
		{"web page", z("messageMediaWebPage", tl.F("webpage", z("webPage", tl.F("id", int64(1)),
			tl.F("url", "https://example.com/a"), tl.F("display_url", "example.com/a"), tl.F("type", "article"),
			tl.F("site_name", "Example"), tl.F("title", "A"), tl.F("description", "About A"),
			tl.F("photo", tPhoto(78))))),
			Media{Kind: MediaWebPage, W: 1280, H: 960, Size: 120000, HasThumb: true, Sizes: []PhotoSize{
				{Type: "i", Size: 5, Inline: true}, {Type: "m", W: 320, H: 240, Size: 9000},
				{Type: "y", W: 1280, H: 960, Size: 120000}},
				WebPage: &WebPage{URL: "https://example.com/a", DisplayURL: "example.com/a", Type: "article",
					SiteName: "Example", Title: "A", Description: "About A"}}},
		{"pending web page", z("messageMediaWebPage", tl.F("webpage", z("webPagePending", tl.F("id", int64(1)),
			tl.F("url", "https://example.com/b")))),
			Media{Kind: MediaWebPage, WebPage: &WebPage{URL: "https://example.com/b", Pending: true}}},
		{"invoice", z("messageMediaInvoice", tl.F("title", "T"), tl.F("description", "D"), tl.F("currency", "EUR"),
			tl.F("total_amount", int64(100)), tl.F("start_param", "")), Media{Kind: MediaOther}},
		{"unsupported", z("messageMediaUnsupported"), Media{Kind: MediaUnsupported}},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := msgrDecoded(t, c.media)
			got := mediaOf(o)
			require.NotNil(t, got)
			c.want.TL = c.media.Name
			// Raw is the decoded photo or document itself.
			switch {
			case c.want.Kind == MediaPhoto && got.Raw != nil, c.want.Kind == MediaWebPage && got.Raw != nil:
				require.True(t, got.Raw.Is("photo"))
			case got.Raw != nil:
				require.True(t, got.Raw.Is("document"))
				id, _ := got.Raw.Long("id")
				require.Equal(t, int64(1), id)
			}
			c.want.Raw = got.Raw
			require.Equal(t, &c.want, got)
		})
	}
	require.Nil(t, mediaOf(nil))
	require.Nil(t, mediaOf(msgrDecoded(t, z("messageMediaEmpty"))))
}

// TestMessages maps a whole channelMessages answer: every message kind, headers, entities, and protection.
func TestMessages(t *testing.T) {
	ans := msgrDecoded(t, z("messages.channelMessages", tl.F("count", 3), tl.F("users", tUsers()),
		tl.F("chats", tChats()), tl.F("messages", []*tl.Object{
			tMsg(10, tPeerChannel(tSuper), tl.F("from_id", tPeerUser(tAlice)), tl.F("message", "Hello *all*"),
				tl.F("edit_date", 1765000100), tl.F("pinned", true), tl.F("grouped_id", int64(55)),
				tl.F("entities", []*tl.Object{
					z("messageEntityBold", tl.F("offset", 6), tl.F("length", 5)),
					z("messageEntityTextUrl", tl.F("offset", 0), tl.F("length", 5), tl.F("url", "https://example.com")),
					z("messageEntityMentionName", tl.F("offset", 0), tl.F("length", 5), tl.F("user_id", tAlice)),
					z("inputMessageEntityMentionName", tl.F("offset", 1), tl.F("length", 2),
						tl.F("user_id", z("inputUser", tl.F("user_id", tBot), tl.F("access_hash", int64(13))))),
					z("messageEntityPre", tl.F("offset", 0), tl.F("length", 1), tl.F("language", "go")),
				}),
				tl.F("reply_to", z("messageReplyHeader", tl.F("reply_to_msg_id", 9), tl.F("reply_to_top_id", 3),
					tl.F("forum_topic", true), tl.F("quote", true))),
				tl.F("fwd_from", z("messageFwdHeader", tl.F("from_id", tPeerChannel(tChannel)), tl.F("date", 1764000000),
					tl.F("channel_post", 77), tl.F("post_author", "Editor")))),
			tMsg(9, tPeerChannel(tSuper), tl.F("from_id", tPeerUser(tMinUser)), tl.F("message", "hidden"),
				tl.F("fwd_from", z("messageFwdHeader", tl.F("from_name", "Hidden Person"), tl.F("date", 1764000000))),
				tl.F("reply_to", z("messageReplyStoryHeader", tl.F("peer", tPeerUser(tAlice)), tl.F("story_id", 2)))),
			z("messageService", tl.F("id", 8), tl.F("peer_id", tPeerChannel(tSuper)), tl.F("date", 1765000008),
				tl.F("from_id", tPeerUser(tAlice)), tl.F("action", z("messageActionChatAddUser",
					tl.F("users", []int64{tBot})))),
			z("messageEmpty", tl.F("id", 7)),
			tMsg(6, tPeerChannel(tChannel), tl.F("post", true), tl.F("noforwards", true),
				tl.F("media", z("messageMediaPhoto", tl.F("photo", tPhoto(70))))),
			tMsg(5, tPeerChannel(tProtected), tl.F("post", true), tl.F("media", z("messageMediaPhoto",
				tl.F("photo", tPhoto(71))))),
			tMsg(4, tPeerChannel(7777), tl.F("message", "a channel the answer does not describe")),
			tMsg(3, tPeerUser(tAlice), tl.F("out", true), tl.F("message", "private")),
			tMsg(2, tPeerGroup(), tl.F("from_id", tPeerUser(tBot)), tl.F("via_bot_id", tBot)),
		})))
	page := messagePage(ans)
	require.Equal(t, 3, page.Count)
	require.Len(t, page.Messages, 9)
	ms := page.Messages
	raw := objs(ans, "messages")
	for i := range ms {
		require.Same(t, raw[i], ms[i].Raw)
		ms[i].Raw = nil
		if ms[i].Media != nil {
			ms[i].Media.Raw, ms[i].Media.Sizes = nil, nil
		}
	}
	at := func(id int) time.Time { return time.Unix(int64(1765000000+id), 0).UTC() }
	alice := &Peer{Kind: PeerUser, ID: tAlice, AccessHash: 12}
	super := Peer{Kind: PeerChannel, ID: tSuper, AccessHash: 32}
	require.Equal(t, Message{Kind: MessageRegular, ID: 10, Date: at(10), Peer: super, From: alice, Pinned: true,
		Text: "Hello *all*", EditDate: at(100), GroupedID: 55,
		Entities: []Entity{{Type: "bold", Offset: 6, Length: 5}, {Type: "textUrl", Length: 5, URL: "https://example.com"},
			{Type: "mentionName", Length: 5, UserID: tAlice}, {Type: "mentionName", Offset: 1, Length: 2, UserID: tBot},
			{Type: "pre", Length: 1, Language: "go"}},
		ReplyTo: &ReplyTo{MsgID: 9, TopID: 3, ForumTopic: true, Quote: true},
		Forward: &Forward{From: &Peer{Kind: PeerChannel, ID: tChannel}, Date: time.Unix(1764000000, 0).UTC(),
			ChannelPost: 77, PostAuthor: "Editor"}}, ms[0])
	require.Equal(t, Message{Kind: MessageRegular, ID: 9, Date: at(9), Peer: super,
		From: &Peer{Kind: PeerUser, ID: tMinUser}, Text: "hidden",
		Forward: &Forward{FromName: "Hidden Person", Date: time.Unix(1764000000, 0).UTC()},
		ReplyTo: &ReplyTo{StoryPeer: &Peer{Kind: PeerUser, ID: tAlice}, StoryID: 2}}, ms[1],
		"a min sender has no hash")
	require.Equal(t, Message{Kind: MessageService, ID: 8, Date: at(8), Peer: super, From: alice,
		Action: "messageActionChatAddUser"}, ms[2])
	require.Equal(t, Message{Kind: MessageEmpty, ID: 7}, ms[3])

	news := Peer{Kind: PeerChannel, ID: tChannel, AccessHash: 31}
	require.True(t, ms[4].NoForwards && ms[4].Protected, "the message's own noforwards")
	require.Equal(t, &Media{Kind: MediaPhoto, TL: "messageMediaPhoto", Peer: news, MsgID: 6, Protected: true,
		W: 1280, H: 960, Size: 120000, HasThumb: true}, ms[4].Media)
	require.True(t, !ms[5].NoForwards && ms[5].Protected && ms[5].Media.Protected, "the chat's noforwards")
	require.True(t, ms[6].Protected, "a channel the answer does not describe counts as protected")
	require.Equal(t, Message{Kind: MessageRegular, ID: 3, Date: at(3), Peer: *alice, Out: true, Text: "private"}, ms[7])
	require.Equal(t, Message{Kind: MessageRegular, ID: 2, Date: at(2), Peer: Peer{Kind: PeerChat, ID: tGroup},
		From: &Peer{Kind: PeerUser, ID: tBot, AccessHash: 13}, ViaBotID: tBot}, ms[8], "a group is not protected")
}

func TestEntityType(t *testing.T) {
	for in, want := range map[string]string{
		"messageEntityBold":             "bold",
		"messageEntityTextUrl":          "textUrl",
		"messageEntityUnknown":          "unknown",
		"inputMessageEntityMentionName": "mentionName",
		"messageEntity":                 "messageEntity",
		"somethingElse":                 "somethingElse",
	} {
		require.Equal(t, want, entityType(in), in)
	}
}

func TestSeconds(t *testing.T) {
	require.Equal(t, 1500*time.Millisecond, seconds(1.5))
	for _, bad := range []float64{-1, 1e300, 366 * 24 * 3600} {
		require.Zero(t, seconds(bad))
	}
	nan := 0.0
	require.Zero(t, seconds(nan/nan))
}
