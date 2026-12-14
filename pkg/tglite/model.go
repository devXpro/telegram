package tglite

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devXpro/telegram/pkg/tl"
)

// The model: what a person's chats, messages and media look like to the module, mapped from TDLib's TL objects
// (layer tdlib.Layer). Mapping never fails and never panics: a field Telegram leaves out, a constructor the model does
// not know or a value of an unexpected type maps to a zero value or to an "other"/"unsupported" kind, so one odd
// message never costs a page. Raw TL objects stay reachable (Message.Raw, Media.Raw) for what the model does not
// carry.
//
// Strings in the model (texts, names, titles, usernames, file names, phone numbers of contacts) are written by others
// or are personal: they must never reach a log or an error.

// PeerKind is the kind of a peer.
type PeerKind uint8

// Peer kinds.
const (
	PeerUser    PeerKind = iota + 1 // a user or a bot (peerUser)
	PeerChat                        // a basic group (peerChat)
	PeerChannel                     // a channel or a supergroup (peerChannel)
)

// Peer is a user, a basic group or a channel. AccessHash is the person's access hash of a user or channel (none for a
// basic group); zero when the answer did not carry a usable one (min objects carry none, see Peers).
type Peer struct {
	Kind       PeerKind
	ID         int64
	AccessHash int64
}

// IsZero reports whether p names no peer.
func (p Peer) IsZero() bool { return p.Kind == 0 }

// Key is p without its access hash: the identity of the peer, for maps and comparisons.
func (p Peer) Key() Peer { return Peer{Kind: p.Kind, ID: p.ID} }

// Ref is the module's ref of the peer: u<id> for a user, g<id> for a basic group, c<id> for a channel or supergroup;
// "" for the zero Peer.
func (p Peer) Ref() string {
	switch p.Kind {
	case PeerUser:
		return "u" + strconv.FormatInt(p.ID, 10)
	case PeerChat:
		return "g" + strconv.FormatInt(p.ID, 10)
	case PeerChannel:
		return "c" + strconv.FormatInt(p.ID, 10)
	}
	return ""
}

// ErrBadRef is returned by ParseRef for a string that is not a peer ref.
var ErrBadRef = errors.New("tglite: a peer ref is u, g or c followed by a positive id")

var reRef = regexp.MustCompile(`^[ugc][0-9]{1,20}$`)

// ParseRef reads a ref made by Peer.Ref. The result has no access hash: Peers.Resolve adds it.
func ParseRef(ref string) (Peer, error) {
	if !reRef.MatchString(ref) {
		return Peer{}, ErrBadRef
	}
	id, err := strconv.ParseInt(ref[1:], 10, 64)
	if err != nil || id <= 0 {
		return Peer{}, ErrBadRef
	}
	switch ref[0] {
	case 'u':
		return Peer{Kind: PeerUser, ID: id}, nil
	case 'g':
		return Peer{Kind: PeerChat, ID: id}, nil
	default:
		return Peer{Kind: PeerChannel, ID: id}, nil
	}
}

// User is a user or a bot (TL user). userEmpty is left out of Entities.
type User struct {
	ID         int64
	AccessHash int64 // zero for a min user: its hash is not usable on its own
	FirstName  string
	LastName   string
	Username   string // without "@"
	Self       bool   // the person's own account
	Bot        bool
	Deleted    bool
	Contact    bool
	Min        bool // a min object: names may be partial, the access hash is not usable
}

// Peer is the user as a peer, with its access hash.
func (u *User) Peer() Peer { return Peer{Kind: PeerUser, ID: u.ID, AccessHash: u.AccessHash} }

// Chat is a basic group (Kind PeerChat: TL chat, chatForbidden) or a channel or supergroup (Kind PeerChannel: TL
// channel, channelForbidden). chatEmpty is left out of Entities.
type Chat struct {
	Kind         PeerKind
	ID           int64
	AccessHash   int64 // channels only; zero for a min channel
	Title        string
	Username     string // channels only, without "@"
	Broadcast    bool   // a channel (not a supergroup)
	Megagroup    bool   // a supergroup
	Gigagroup    bool
	Forum        bool
	Creator      bool
	Left         bool
	Deactivated  bool  // basic groups: migrated or deleted
	Forbidden    bool  // chatForbidden, channelForbidden: the person was removed or banned
	Min          bool  // a min channel: the access hash is not usable
	NoForwards   bool  // "Restrict saving content": no forwards, no saving, no re-sending of its media
	PostMessages bool  // the person's admin rights include post_messages
	MigratedTo   *Peer // a basic group upgraded to this supergroup (with its access hash)
}

// Peer is the chat as a peer, with its access hash.
func (c *Chat) Peer() Peer { return Peer{Kind: c.Kind, ID: c.ID, AccessHash: c.AccessHash} }

// CanPost reports whether the person may post: in a channel only as its creator or an admin with post_messages; in
// groups and supergroups always (Telegram may still refuse, ErrWriteForbidden).
func (c *Chat) CanPost() bool {
	if c.Kind == PeerChannel && c.Broadcast {
		return c.Creator || c.PostMessages
	}
	return true
}

// Entities are the users and chats of one answer (or several, merged), by id. Basic groups and channels have
// separate id spaces, hence two chat maps.
type Entities struct {
	Users    map[int64]*User
	Chats    map[int64]*Chat // basic groups
	Channels map[int64]*Chat // channels and supergroups
}

// User finds a user.
func (e Entities) User(id int64) (*User, bool) { u, ok := e.Users[id]; return u, ok }

// Chat finds a basic group.
func (e Entities) Chat(id int64) (*Chat, bool) { c, ok := e.Chats[id]; return c, ok }

// Channel finds a channel or supergroup.
func (e Entities) Channel(id int64) (*Chat, bool) { c, ok := e.Channels[id]; return c, ok }

// ChatOf finds the group or channel of a PeerChat or PeerChannel peer.
func (e Entities) ChatOf(p Peer) (*Chat, bool) {
	switch p.Kind {
	case PeerChat:
		return e.Chat(p.ID)
	case PeerChannel:
		return e.Channel(p.ID)
	}
	return nil, false
}

// merge adds o's users and chats; a full object wins over a min one.
func (e *Entities) merge(o Entities) {
	for id, u := range o.Users {
		e.addUser(id, u)
	}
	for id, c := range o.Chats {
		e.addChat(&e.Chats, id, c)
	}
	for id, c := range o.Channels {
		e.addChat(&e.Channels, id, c)
	}
}

func (e *Entities) addUser(id int64, u *User) {
	if e.Users == nil {
		e.Users = map[int64]*User{}
	}
	if old, ok := e.Users[id]; ok && !old.Min && u.Min {
		return
	}
	e.Users[id] = u
}

func (e *Entities) addChat(m *map[int64]*Chat, id int64, c *Chat) {
	if *m == nil {
		*m = map[int64]*Chat{}
	}
	if old, ok := (*m)[id]; ok && !old.Min && c.Min {
		return
	}
	(*m)[id] = c
}

// Dialog is one of the person's chats in the chat list (TL dialog). dialogFolder entries (the archive shown as one
// row) are not Dialogs: DialogPage.Folders counts them.
type Dialog struct {
	Peer            Peer // with the access hash from the answer, when it carried a usable one
	TopMessage      int  // the id of the chat's last message
	ReadInboxMaxID  int
	ReadOutboxMaxID int
	UnreadCount     int
	UnreadMentions  int
	UnreadMark      bool // marked unread by hand
	Pinned          bool
	FolderID        int      // 0: the main list, 1: the archive
	Last            *Message // the chat's last message, when the answer carried it
}

// MessageKind is the kind of a message.
type MessageKind uint8

// Message kinds.
const (
	MessageRegular     MessageKind = iota + 1 // TL message: text, media, or both
	MessageService                            // TL messageService: Action says what happened
	MessageEmpty                              // TL messageEmpty: deleted, or an id that does not exist
	MessageUnsupported                        // a constructor the model does not know
)

// Message is a message of any kind (TL message, messageService, messageEmpty).
type Message struct {
	Kind MessageKind
	ID   int
	Date time.Time // UTC; zero for an empty message
	Peer Peer      // the chat it is in; zero only for an empty message without one
	// From is the sender when Telegram names one (groups, and channel posts signed by a user or another channel);
	// nil in a private chat (the sender is Peer or the person, by Out) and for anonymous channel posts.
	From      *Peer
	Out       bool // sent by the person
	Post      bool // a channel post
	Pinned    bool
	Silent    bool
	Mentioned bool
	// NoForwards is the message's own noforwards flag. Protected is NoForwards or its chat's NoForwards: its media
	// must not be saved or re-sent. A message of a group or channel the answer did not describe counts as protected.
	NoForwards bool
	Protected  bool
	Text       string // the text, or the caption of the media
	Entities   []Entity
	ReplyTo    *ReplyTo
	Forward    *Forward
	EditDate   time.Time // zero if never edited
	GroupedID  int64     // an album's id; zero for none
	PostAuthor string    // a signed channel post's author
	ViaBotID   int64
	Media      *Media // nil for none (messageMediaEmpty)
	// Action is a service message's action as its TL constructor name, such as "messageActionChatAddUser"; the raw
	// action is in Raw.
	Action string
	// Raw is the TL object as decoded, for fields the model does not carry. Never log it.
	Raw *tl.Object
	// Reactions are the reactions on the message, as Telegram counts them; nil for none.
	Reactions []Reaction
}

// TopicID is the forum topic the message is in: the id of the message that opened it; 0 outside a forum and in its
// General topic.
func (m Message) TopicID() int {
	if m.ReplyTo == nil || !m.ReplyTo.ForumTopic {
		return 0
	}
	if m.ReplyTo.TopID != 0 {
		return m.ReplyTo.TopID
	}
	return m.ReplyTo.MsgID
}

// Reaction is one reaction on a message (TL reactionCount).
type Reaction struct {
	// Emoji is the reaction's emoji; "" for a custom emoji or a paid reaction (Kind says which).
	Emoji string
	// Kind is "emoji", "custom" (a custom emoji) or "paid" (Telegram Stars).
	Kind  string
	Count int
	// Mine reports the person's own reaction (chosen_order).
	Mine bool
}

// Entity is a formatting or link span of a text (TL messageEntity*). Offset and Length count UTF-16 code units.
type Entity struct {
	// Type is the constructor's name without "messageEntity", first letter lower: "bold", "textUrl", "mentionName",
	// "pre", "unknown"…
	Type     string
	Offset   int
	Length   int
	URL      string // textUrl
	Language string // pre
	UserID   int64  // mentionName
}

// ReplyTo is the reply header of a message (TL messageReplyHeader, messageReplyStoryHeader).
type ReplyTo struct {
	MsgID      int   // the message replied to; 0 when it is not given (a story reply, a topic root)
	Peer       *Peer // set when the message replied to is in another chat
	TopID      int   // the thread's top message (forum topics, comments)
	ForumTopic bool
	Quote      bool // the reply quotes a part of the message
	StoryPeer  *Peer
	StoryID    int // a reply to a story
}

// Forward is the forward header of a message (TL messageFwdHeader).
type Forward struct {
	From           *Peer  // the original sender, when not hidden
	FromName       string // the sender's name when hidden by their privacy settings
	Date           time.Time
	ChannelPost    int // the id of the original channel post
	PostAuthor     string
	SavedFrom      *Peer // where a message saved to Saved Messages came from
	SavedFromMsgID int
	Imported       bool
}

// MediaKind is the kind of a message's media. The values equal the module's media types.
type MediaKind string

// Media kinds.
const (
	MediaPhoto        MediaKind = "photo"
	MediaVoice        MediaKind = "voice"
	MediaVideoMessage MediaKind = "video_message" // a round video
	MediaVideo        MediaKind = "video"
	MediaAudio        MediaKind = "audio"
	MediaSticker      MediaKind = "sticker"
	MediaGIF          MediaKind = "gif"
	MediaFile         MediaKind = "file"
	MediaLocation     MediaKind = "location" // messageMediaGeo, messageMediaGeoLive
	MediaVenue        MediaKind = "place"    // messageMediaVenue
	MediaContact      MediaKind = "contact"
	MediaPoll         MediaKind = "poll"
	MediaDice         MediaKind = "dice"
	MediaStory        MediaKind = "story"
	MediaWebPage      MediaKind = "webpage" // a link preview: the link is in the text
	// MediaOther is media the model knows by name only (a game, an invoice, a giveaway, paid media, a to-do list…):
	// Media.TL names it.
	MediaOther MediaKind = "other"
	// MediaUnsupported is Telegram's messageMediaUnsupported (the layer is too old for it) or a constructor the model
	// does not know.
	MediaUnsupported MediaKind = "unsupported"
)

// Media is a message's media.
type Media struct {
	Kind MediaKind
	TL   string // the TL constructor, such as "messageMediaDocument"

	// Raw is the TL photo (photo) or document (document) object: of the media itself, or of a link preview's photo
	// or document. S5's file helpers build download locations and re-send inputs from it (id, access_hash,
	// file_reference, dc_id, sizes, thumbs). Nil when there is no file (expired, empty, or not a file kind).
	Raw *tl.Object
	// Peer and MsgID are the message the media came from: Messenger.Messages with them gets a fresh file reference.
	Peer  Peer
	MsgID int
	// Protected is the message's Protected: no download for the assistant, no re-send (Send refuses it).
	Protected bool

	MIME     string // documents
	FileName string // documents with a file name attribute
	Size     int64  // bytes: a document's size, a photo's largest size
	W, H     int    // a photo's largest size, a video's or an image document's dimensions
	Duration time.Duration
	// Sizes are a photo's sizes or a document's thumbnails, as Telegram lists them.
	Sizes []PhotoSize
	// HasThumb reports a downloadable thumbnail: a document thumb, or for a photo a size besides the largest.
	HasThumb  bool
	Spoiler   bool
	TTL       int    // self-destructing media: seconds
	Title     string // an audio's title
	Performer string // an audio's performer
	Emoji     string // a sticker's emoji

	WebPage *WebPage
	Poll    *Poll
	Contact *Contact
	Geo     *Geo // a location, a live location, a venue's point
	Venue   *Venue
	Dice    *Dice
	Story   *Story
}

// PhotoSize is one size of a photo, or one thumbnail of a document (TL photoSize*).
type PhotoSize struct {
	Type string // Telegram's size letter: "s", "m", "x", "y", "w", "i" (stripped), "j" (path)…
	W, H int
	Size int // bytes; for a progressive size, its largest
	// Inline marks a size whose bytes came in the answer (photoCachedSize, photoStrippedSize, photoPathSize): there
	// is nothing to download.
	Inline bool
}

// WebPage is a link preview (TL webPage, webPagePending, webPageEmpty).
type WebPage struct {
	URL         string
	DisplayURL  string
	Type        string // "article", "photo", "video"…
	SiteName    string
	Title       string
	Description string
	Pending     bool // Telegram is still making the preview
	Empty       bool // no preview
}

// Poll is a poll (TL poll); answer texts in order.
type Poll struct {
	Question       string
	Answers        []string
	Closed         bool
	Quiz           bool
	MultipleChoice bool
}

// Contact is a shared contact (TL messageMediaContact).
type Contact struct {
	FirstName string
	LastName  string
	Phone     string
	UserID    int64 // 0 if not a Telegram user
}

// Geo is a point (TL geoPoint).
type Geo struct {
	Lat, Long float64
	Live      bool // a live location
}

// Venue is a place (TL messageMediaVenue).
type Venue struct {
	Title   string
	Address string
}

// Dice is an animated emoji with a random value (TL messageMediaDice).
type Dice struct {
	Emoticon string
	Value    int
}

// Story is a forwarded story (TL messageMediaStory).
type Story struct {
	Peer Peer
	ID   int
}

// ---- mapping from TL objects ----

// The accessors below never fail: a missing field or one of another type is the zero value.

func intOf(o *tl.Object, name string) int {
	v, _ := o.Int(name)
	return int(v)
}

func longOf(o *tl.Object, name string) int64 {
	v, _ := o.Long(name)
	return v
}

func strOf(o *tl.Object, name string) string {
	v, _ := o.Str(name)
	return v
}

func flag(o *tl.Object, name string) bool {
	v, _ := o.Bool(name)
	return v
}

func objOf(o *tl.Object, name string) *tl.Object {
	v, _ := o.Obj(name)
	return v
}

// objs is a vector field's objects; elements of another type are skipped.
func objs(o *tl.Object, name string) []*tl.Object {
	l, _ := o.List(name)
	return objects(l)
}

func objects(l []tl.Value) []*tl.Object {
	out := make([]*tl.Object, 0, len(l))
	for _, v := range l {
		if x, ok := v.(*tl.Object); ok && x != nil {
			out = append(out, x)
		}
	}
	return out
}

func unixTime(sec int) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(int64(sec), 0).UTC()
}

// seconds turns a TL duration in seconds into a Duration; nonsense (negative, NaN, beyond a year) is zero.
func seconds(s float64) time.Duration {
	if !(s >= 0 && s <= 365*24*3600) { // NaN fails both
		return 0
	}
	return time.Duration(s * float64(time.Second))
}

// peerOf maps a TL Peer (peerUser, peerChat, peerChannel); the zero Peer for anything else.
func peerOf(o *tl.Object) Peer {
	if o == nil {
		return Peer{}
	}
	switch o.Name {
	case "peerUser":
		return Peer{Kind: PeerUser, ID: longOf(o, "user_id")}
	case "peerChat":
		return Peer{Kind: PeerChat, ID: longOf(o, "chat_id")}
	case "peerChannel":
		return Peer{Kind: PeerChannel, ID: longOf(o, "channel_id")}
	}
	return Peer{}
}

// optPeer maps an optional TL Peer field; nil when absent or unknown.
func optPeer(o *tl.Object, name string) *Peer {
	p := peerOf(objOf(o, name))
	if p.IsZero() {
		return nil
	}
	return &p
}

// withHash is p with the access hash ent knows for it (a full object's), else p as it is.
func (e Entities) withHash(p Peer) Peer {
	switch p.Kind {
	case PeerUser:
		if u, ok := e.User(p.ID); ok && u.AccessHash != 0 {
			p.AccessHash = u.AccessHash
		}
	case PeerChannel:
		if c, ok := e.Channel(p.ID); ok && c.AccessHash != 0 {
			p.AccessHash = c.AccessHash
		}
	}
	return p
}

// userOf maps a TL user; false for userEmpty and anything else.
func userOf(o *tl.Object) (*User, bool) {
	if !o.Is("user") {
		return nil, false
	}
	u := &User{
		ID:        longOf(o, "id"),
		FirstName: strOf(o, "first_name"),
		LastName:  strOf(o, "last_name"),
		Username:  strOf(o, "username"),
		Self:      flag(o, "self"),
		Bot:       flag(o, "bot"),
		Deleted:   flag(o, "deleted"),
		Contact:   flag(o, "contact"),
		Min:       flag(o, "min"),
	}
	if !u.Min {
		u.AccessHash = longOf(o, "access_hash")
	}
	return u, true
}

// chatOf maps a TL chat, chatForbidden, channel or channelForbidden; false for chatEmpty and anything else.
func chatOf(o *tl.Object) (*Chat, bool) {
	if o == nil {
		return nil, false
	}
	c := &Chat{ID: longOf(o, "id"), Title: strOf(o, "title")}
	switch o.Name {
	case "chat":
		c.Kind = PeerChat
		c.Creator, c.Left, c.Deactivated = flag(o, "creator"), flag(o, "left"), flag(o, "deactivated")
		c.NoForwards = flag(o, "noforwards")
		c.PostMessages = flag(objOf(o, "admin_rights"), "post_messages")
		if m := objOf(o, "migrated_to"); m.Is("inputChannel") {
			c.MigratedTo = &Peer{Kind: PeerChannel, ID: longOf(m, "channel_id"), AccessHash: longOf(m, "access_hash")}
		}
	case "chatForbidden":
		c.Kind, c.Forbidden = PeerChat, true
	case "channel":
		c.Kind = PeerChannel
		c.Min = flag(o, "min")
		if !c.Min {
			c.AccessHash = longOf(o, "access_hash")
		}
		c.Username = strOf(o, "username")
		c.Broadcast, c.Megagroup, c.Gigagroup = flag(o, "broadcast"), flag(o, "megagroup"), flag(o, "gigagroup")
		c.Forum, c.Creator, c.Left = flag(o, "forum"), flag(o, "creator"), flag(o, "left")
		c.NoForwards = flag(o, "noforwards")
		c.PostMessages = flag(objOf(o, "admin_rights"), "post_messages")
	case "channelForbidden":
		c.Kind, c.Forbidden = PeerChannel, true
		c.AccessHash = longOf(o, "access_hash")
		c.Broadcast, c.Megagroup = flag(o, "broadcast"), flag(o, "megagroup")
	default:
		return nil, false
	}
	return c, true
}

// entitiesOf maps the users and chats vectors of an answer.
func entitiesOf(users, chats []tl.Value) Entities {
	var e Entities
	for _, o := range objects(users) {
		if u, ok := userOf(o); ok {
			e.addUser(u.ID, u)
		}
	}
	for _, o := range objects(chats) {
		c, ok := chatOf(o)
		switch {
		case !ok:
		case c.Kind == PeerChat:
			e.addChat(&e.Chats, c.ID, c)
		default:
			e.addChat(&e.Channels, c.ID, c)
		}
	}
	return e
}

// entitiesOfAnswer maps the users and chats of an answer object that has them.
func entitiesOfAnswer(o *tl.Object) Entities {
	users, _ := o.List("users")
	chats, _ := o.List("chats")
	return entitiesOf(users, chats)
}

// dialogOf maps a TL dialog; false for dialogFolder and anything else.
func dialogOf(o *tl.Object, ent Entities) (Dialog, bool) {
	if !o.Is("dialog") {
		return Dialog{}, false
	}
	return Dialog{
		Peer:            ent.withHash(peerOf(objOf(o, "peer"))),
		TopMessage:      intOf(o, "top_message"),
		ReadInboxMaxID:  intOf(o, "read_inbox_max_id"),
		ReadOutboxMaxID: intOf(o, "read_outbox_max_id"),
		UnreadCount:     intOf(o, "unread_count"),
		UnreadMentions:  intOf(o, "unread_mentions_count"),
		UnreadMark:      flag(o, "unread_mark"),
		Pinned:          flag(o, "pinned"),
		FolderID:        intOf(o, "folder_id"),
	}, true
}

// messageOf maps a TL message, messageService or messageEmpty, never failing.
func messageOf(o *tl.Object, ent Entities) Message {
	m := Message{Raw: o, ID: intOf(o, "id"), Peer: ent.withHash(peerOf(objOf(o, "peer_id")))}
	switch {
	case o.Is("message"):
		m.Kind = MessageRegular
	case o.Is("messageService"):
		m.Kind = MessageService
	case o.Is("messageEmpty"):
		m.Kind = MessageEmpty
		return m
	default:
		m.Kind = MessageUnsupported
		return m
	}
	m.Date = unixTime(intOf(o, "date"))
	m.From = optPeer(o, "from_id")
	if m.From != nil {
		*m.From = ent.withHash(*m.From)
	}
	m.Out, m.Post, m.Silent, m.Mentioned = flag(o, "out"), flag(o, "post"), flag(o, "silent"), flag(o, "mentioned")
	m.ReplyTo = replyOf(objOf(o, "reply_to"))
	m.NoForwards = flag(o, "noforwards")
	m.Protected = m.NoForwards || chatProtected(m.Peer, ent)
	if m.Kind == MessageService {
		if a := objOf(o, "action"); a != nil {
			m.Action = a.Name
		}
		return m
	}
	m.Pinned = flag(o, "pinned")
	m.Text = strOf(o, "message")
	m.Entities = entitiesList(objs(o, "entities"))
	m.Forward = forwardOf(objOf(o, "fwd_from"))
	m.EditDate = unixTime(intOf(o, "edit_date"))
	m.GroupedID = longOf(o, "grouped_id")
	m.PostAuthor = strOf(o, "post_author")
	m.ViaBotID = longOf(o, "via_bot_id")
	m.Reactions = reactionsOf(objOf(o, "reactions"))
	m.Media = mediaOf(objOf(o, "media"))
	if m.Media != nil {
		m.Media.Peer, m.Media.MsgID, m.Media.Protected = m.Peer, m.ID, m.Protected
	}
	return m
}

// reactionsOf maps a TL messageReactions; nil for none.
func reactionsOf(o *tl.Object) []Reaction {
	if !o.Is("messageReactions") {
		return nil
	}
	var out []Reaction
	for _, rc := range objs(o, "results") {
		r := Reaction{Count: intOf(rc, "count"), Mine: rc.Has("chosen_order")}
		switch re := objOf(rc, "reaction"); {
		case re.Is("reactionEmoji"):
			r.Kind, r.Emoji = "emoji", strOf(re, "emoticon")
		case re.Is("reactionCustomEmoji"):
			r.Kind = "custom"
		case re.Is("reactionPaid"):
			r.Kind = "paid"
		default:
			continue
		}
		out = append(out, r)
	}
	return out
}

// chatProtected reports a chat's noforwards; a group or channel the answer does not describe counts as protected.
func chatProtected(p Peer, ent Entities) bool {
	if p.Kind != PeerChat && p.Kind != PeerChannel {
		return false
	}
	c, ok := ent.ChatOf(p)
	return !ok || c.NoForwards
}

func replyOf(o *tl.Object) *ReplyTo {
	switch {
	case o.Is("messageReplyHeader"):
		return &ReplyTo{MsgID: intOf(o, "reply_to_msg_id"), Peer: optPeer(o, "reply_to_peer_id"),
			TopID: intOf(o, "reply_to_top_id"), ForumTopic: flag(o, "forum_topic"), Quote: flag(o, "quote")}
	case o.Is("messageReplyStoryHeader"):
		return &ReplyTo{StoryPeer: optPeer(o, "peer"), StoryID: intOf(o, "story_id")}
	}
	return nil
}

func forwardOf(o *tl.Object) *Forward {
	if !o.Is("messageFwdHeader") {
		return nil
	}
	return &Forward{From: optPeer(o, "from_id"), FromName: strOf(o, "from_name"), Date: unixTime(intOf(o, "date")),
		ChannelPost: intOf(o, "channel_post"), PostAuthor: strOf(o, "post_author"),
		SavedFrom: optPeer(o, "saved_from_peer"), SavedFromMsgID: intOf(o, "saved_from_msg_id"),
		Imported: flag(o, "imported")}
}

// entitiesList maps TL message entities; constructors without the messageEntity prefix keep their full name.
func entitiesList(l []*tl.Object) []Entity {
	if len(l) == 0 {
		return nil
	}
	out := make([]Entity, 0, len(l))
	for _, o := range l {
		e := Entity{Type: entityType(o.Name), Offset: intOf(o, "offset"), Length: intOf(o, "length"),
			URL: strOf(o, "url"), Language: strOf(o, "language"), UserID: longOf(o, "user_id")}
		if o.Name == "inputMessageEntityMentionName" {
			e.UserID = longOf(objOf(o, "user_id"), "user_id")
		}
		out = append(out, e)
	}
	return out
}

func entityType(name string) string {
	if name == "inputMessageEntityMentionName" {
		return "mentionName"
	}
	t := strings.TrimPrefix(name, "messageEntity")
	if t == "" || t == name {
		return name
	}
	r, n := utf8.DecodeRuneInString(t)
	return string(unicode.ToLower(r)) + t[n:]
}

// mediaOf maps a TL MessageMedia; nil for none (absent, messageMediaEmpty).
func mediaOf(o *tl.Object) *Media {
	if o == nil || o.Name == "messageMediaEmpty" {
		return nil
	}
	m := &Media{TL: o.Name, Kind: MediaOther}
	switch o.Name {
	case "messageMediaPhoto":
		m.Kind = MediaPhoto
		m.Spoiler, m.TTL = flag(o, "spoiler"), intOf(o, "ttl_seconds")
		photoInto(m, objOf(o, "photo"))
	case "messageMediaDocument":
		documentInto(m, o)
	case "messageMediaGeo":
		m.Kind, m.Geo = MediaLocation, geoOf(objOf(o, "geo"))
	case "messageMediaGeoLive":
		m.Kind, m.Geo = MediaLocation, geoOf(objOf(o, "geo"))
		if m.Geo != nil {
			m.Geo.Live = true
		}
	case "messageMediaVenue":
		m.Kind, m.Geo = MediaVenue, geoOf(objOf(o, "geo"))
		m.Venue = &Venue{Title: strOf(o, "title"), Address: strOf(o, "address")}
	case "messageMediaContact":
		m.Kind = MediaContact
		m.Contact = &Contact{FirstName: strOf(o, "first_name"), LastName: strOf(o, "last_name"),
			Phone: strOf(o, "phone_number"), UserID: longOf(o, "user_id")}
	case "messageMediaPoll":
		m.Kind, m.Poll = MediaPoll, pollOf(objOf(o, "poll"))
	case "messageMediaDice":
		m.Kind, m.Dice = MediaDice, &Dice{Emoticon: strOf(o, "emoticon"), Value: intOf(o, "value")}
	case "messageMediaStory":
		m.Kind, m.Story = MediaStory, &Story{Peer: peerOf(objOf(o, "peer")), ID: intOf(o, "id")}
	case "messageMediaWebPage":
		m.Kind = MediaWebPage
		webPageInto(m, objOf(o, "webpage"))
	case "messageMediaUnsupported":
		m.Kind = MediaUnsupported
	default:
		if !strings.HasPrefix(o.Name, "messageMedia") {
			m.Kind = MediaUnsupported
		}
	}
	return m
}

// photoInto sets m's file fields from a TL photo; photoEmpty or nothing leaves them empty.
func photoInto(m *Media, p *tl.Object) {
	if !p.Is("photo") {
		return
	}
	m.Raw = p
	m.Sizes = sizesOf(objs(p, "sizes"))
	best, downloadable := -1, 0
	for i, s := range m.Sizes {
		if s.Inline {
			continue
		}
		downloadable++
		if best < 0 || s.W*s.H >= m.Sizes[best].W*m.Sizes[best].H {
			best = i
		}
	}
	if best >= 0 {
		m.W, m.H, m.Size = m.Sizes[best].W, m.Sizes[best].H, int64(m.Sizes[best].Size)
	}
	m.HasThumb = downloadable > 1
}

func sizesOf(l []*tl.Object) []PhotoSize {
	if len(l) == 0 {
		return nil
	}
	out := make([]PhotoSize, 0, len(l))
	for _, o := range l {
		s := PhotoSize{Type: strOf(o, "type"), W: intOf(o, "w"), H: intOf(o, "h")}
		switch o.Name {
		case "photoSize":
			s.Size = intOf(o, "size")
		case "photoSizeProgressive":
			if l, _ := o.List("sizes"); len(l) > 0 {
				if v, ok := l[len(l)-1].(int32); ok {
					s.Size = int(v)
				}
			}
		case "photoCachedSize", "photoStrippedSize", "photoPathSize":
			b, _ := o.Bytes("bytes")
			s.Size, s.Inline = len(b), true
		default: // photoSizeEmpty: nothing to show or fetch
			s.Inline = true
		}
		out = append(out, s)
	}
	return out
}

// documentInto sets m from a TL messageMediaDocument. The kind follows the module's rules exactly: the voice and
// round flags first; then the attributes in order (an audio is audio, or voice; a video is video, or a round video;
// a sticker or an animation decides at once); then the video flag; a document without attributes is a file.
func documentInto(m *Media, o *tl.Object) {
	m.Spoiler, m.TTL = flag(o, "spoiler"), intOf(o, "ttl_seconds")
	doc := objOf(o, "document")
	if doc.Is("document") {
		m.Raw = doc
		m.MIME, m.Size = strOf(doc, "mime_type"), longOf(doc, "size")
		m.Sizes = sizesOf(objs(doc, "thumbs"))
		for _, s := range m.Sizes {
			if !s.Inline {
				m.HasThumb = true
			}
		}
	}
	m.Kind = MediaFile
	decided := false
	switch {
	case flag(o, "voice"):
		m.Kind, decided = MediaVoice, true
	case flag(o, "round"):
		m.Kind, decided = MediaVideoMessage, true
	case !doc.Is("document"):
		decided = true
	}
	for _, a := range objs(doc, "attributes") {
		switch a.Name {
		case "documentAttributeAudio":
			m.Duration = seconds(float64(intOf(a, "duration")))
			m.Title, m.Performer = strOf(a, "title"), strOf(a, "performer")
			if !decided {
				m.Kind = MediaAudio
				if flag(a, "voice") {
					m.Kind, decided = MediaVoice, true
				}
			}
		case "documentAttributeVideo":
			d, _ := a.Double("duration")
			m.Duration, m.W, m.H = seconds(d), intOf(a, "w"), intOf(a, "h")
			if !decided {
				m.Kind = MediaVideo
				if flag(a, "round_message") {
					m.Kind, decided = MediaVideoMessage, true
				}
			}
		case "documentAttributeImageSize":
			if m.W == 0 && m.H == 0 {
				m.W, m.H = intOf(a, "w"), intOf(a, "h")
			}
		case "documentAttributeSticker":
			m.Emoji = strOf(a, "alt")
			if !decided {
				m.Kind, decided = MediaSticker, true
			}
		case "documentAttributeAnimated":
			if !decided {
				m.Kind, decided = MediaGIF, true
			}
		case "documentAttributeFilename":
			m.FileName = strOf(a, "file_name")
		}
	}
	if !decided && flag(o, "video") {
		m.Kind = MediaVideo
	}
}

func geoOf(o *tl.Object) *Geo {
	if !o.Is("geoPoint") {
		return nil
	}
	lat, _ := o.Double("lat")
	long, _ := o.Double("long")
	return &Geo{Lat: lat, Long: long}
}

func pollOf(o *tl.Object) *Poll {
	if !o.Is("poll") {
		return &Poll{}
	}
	p := &Poll{Question: strOf(objOf(o, "question"), "text"), Closed: flag(o, "closed"), Quiz: flag(o, "quiz"),
		MultipleChoice: flag(o, "multiple_choice")}
	for _, a := range objs(o, "answers") {
		p.Answers = append(p.Answers, strOf(objOf(a, "text"), "text"))
	}
	return p
}

func webPageInto(m *Media, o *tl.Object) {
	w := &WebPage{URL: strOf(o, "url")}
	m.WebPage = w
	switch {
	case o.Is("webPage"):
		w.DisplayURL, w.Type, w.SiteName = strOf(o, "display_url"), strOf(o, "type"), strOf(o, "site_name")
		w.Title, w.Description = strOf(o, "title"), strOf(o, "description")
		if p := objOf(o, "photo"); p.Is("photo") {
			photoInto(m, p)
		} else if d := objOf(o, "document"); d.Is("document") {
			m.Raw, m.MIME, m.Size = d, strOf(d, "mime_type"), longOf(d, "size")
		}
	case o.Is("webPagePending"):
		w.Pending = true
	default:
		w.Empty = true
	}
}
