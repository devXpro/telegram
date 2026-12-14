package tglitetest

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/proto"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
)

// DCs are the data centers of the fake. Accounts live on DC 2 unless SetDC moves them; every DC answers every
// method, as Telegram's do.
var DCs = []int{1, 2, 3, 4, 5}

// User is a user of the fake: an account's own user, a contact or a bot.
type User struct {
	ID, AccessHash int64
	FirstName      string
	LastName       string
	Username       string
	Bot, Deleted   bool
	Phone          string // digits; only an account's own user has one, seen only by that account
}

// Peer is the user as a peer, without its access hash.
func (u *User) Peer() tglite.Peer { return tglite.Peer{Kind: tglite.PeerUser, ID: u.ID} }

// Ref is the user's ref (u<id>).
func (u *User) Ref() string { return u.Peer().Ref() }

// Chat is a basic group (Kind tglite.PeerChat) or a channel or supergroup (tglite.PeerChannel).
type Chat struct {
	Kind           tglite.PeerKind
	ID, AccessHash int64
	Title          string
	Broadcast      bool // a channel; a supergroup otherwise
	Creator        bool // the accounts created it: they may post in a channel
	NoForwards     bool // "Restrict saving content"
	Forum          bool // a supergroup with topics (AddTopic)
	topics         []topic
}

// topic is a forum topic of a supergroup: its id is the id of the service message that opened it.
type topic struct {
	id     int
	title  string
	closed bool
}

// Peer is the chat as a peer, without its access hash.
func (c *Chat) Peer() tglite.Peer { return tglite.Peer{Kind: c.Kind, ID: c.ID} }

// Ref is the chat's ref (g<id> or c<id>).
func (c *Chat) Ref() string { return c.Peer().Ref() }

// Account is an account of the fake that a test logs in to.
type Account struct {
	User  *User
	Phone string // digits only
	// DC is the account's home DC; a login code asked for on another DC gets PHONE_MIGRATE_X.
	DC int
	// CodeType is how its login codes go: "" (the Telegram app), "email", "setup_email" (Telegram asks to set up a
	// login e-mail first), "sms_word" (the code is a word).
	CodeType string

	password  *srpParams
	dialogs   map[tglite.Peer]*dialog
	randomIDs map[int64]int // random_id → message id, for RANDOM_ID_DUPLICATE
	nextMsg   int
}

// Peer is the account's own user as a peer: its Saved Messages.
func (a *Account) Peer() tglite.Peer { return a.User.Peer() }

type dialog struct {
	peer     tglite.Peer
	messages []*message // ascending ids
	readIn   int        // read_inbox_max_id
	pinned   bool
	// noforwardsMy and noforwardsPeer: a private chat restricts saving content, set by the account or by the
	// other user (userFull's noforwards_my_enabled, noforwards_peer_enabled).
	noforwardsMy, noforwardsPeer bool
	// readOut is read_outbox_max_id, the top message when unset; readDates are when the other user read the
	// account's messages (a private chat), hideRead hides them; readers are who of a group read which message,
	// tooBig makes the group too big for that.
	readOut   *int
	readDates map[int]int
	hideRead  bool
	readers   map[int][]reader
	tooBig    bool
	// reactions are the reactions the chat allows; nil allows every one.
	reactions []string
}

// reader is a member of a group who read a message.
type reader struct {
	user int64
	date int
}

// reaction is one reaction on a message: its emoji and how many others chose it.
type reaction struct {
	emoji  string
	others int
}

func (d *dialog) top() *message {
	if len(d.messages) == 0 {
		return nil
	}
	return d.messages[len(d.messages)-1]
}

func (d *dialog) unread() int {
	n := 0
	for _, m := range d.messages {
		if !m.out && m.id > d.readIn {
			n++
		}
	}
	return n
}

// message is one message of an account's dialog.
type message struct {
	id         int
	peer       tglite.Peer
	from       *tglite.Peer
	out        bool
	post       bool
	date       int
	text       string
	replyTo    int
	fwdName    string
	noForwards bool
	media      *tl.Object // a MessageMedia without a file of the fake
	file       *File      // a photo or document of the fake: its media is made with its current file reference
	fileFlags  []tl.Field // flags of messageMediaDocument (voice, round, video…)
	action     *tl.Object // a service message's action
	editDate   int        // when it was last edited, 0 if never
	entities   []*tl.Object
	topic      int        // the forum topic it is in, 0 for none (or General)
	pinned     bool       // pinned in its chat
	reactions  []reaction // others' reactions
	mine       string     // the account's own reaction, "" for none
}

// Msg adjusts a message Say adds.
type Msg func(m *message)

// Media sets the message's media: any MessageMedia object (a poll, a contact, a location…). For a photo or document
// whose bytes can be downloaded, use WithFile.
func Media(media *tl.Object) Msg { return func(m *message) { m.media = media } }

// WithFile attaches a photo or document of the fake; flags are messageMediaDocument's (voice, round, video, spoiler).
func WithFile(f *File, flags ...tl.Field) Msg {
	return func(m *message) { m.file, m.fileFlags = f, flags }
}

// ReplyTo makes the message a reply.
func ReplyTo(id int) Msg { return func(m *message) { m.replyTo = id } }

// Forwarded marks the message forwarded from name.
func Forwarded(name string) Msg { return func(m *message) { m.fwdName = name } }

// Post makes the message a channel's post: no sender, not the account's own.
func Post(m *message) { m.out, m.from, m.post = false, nil, true }

// NoForwards sets the message's own noforwards flag.
func NoForwards(m *message) { m.noForwards = true }

// Service makes the message a service message with the action (a messageAction* object).
func Service(action *tl.Object) Msg { return func(m *message) { m.action = action } }

// At dates the message.
func At(when time.Time) Msg { return func(m *message) { m.date = int(when.Unix()) } }

// Entities sets the message's formatting entities (messageEntity* objects).
func Entities(ents ...*tl.Object) Msg { return func(m *message) { m.entities = ents } }

// Deleted is a deletion the fake received and applied.
type Deleted struct {
	Account     int64
	Peer        tglite.Peer
	ID          int
	ForEveryone bool
}

// Forward is a forward the fake received and applied: one per message.
type Forward struct {
	Account    int64
	From, To   tglite.Peer
	ID         int // the message forwarded
	NewID      int // the new message in To
	DropAuthor bool
	Topic      int
	RandomID   int64
}

// Pinned is a pin or unpin the fake received and applied.
type Pinned struct {
	Peer   tglite.Peer
	ID     int
	Unpin  bool
	Silent bool
}

// Edited is an edit the fake received from a client (messages.editMessage) and applied.
type Edited struct {
	Account     int64
	Peer        tglite.Peer
	ID          int // the message edited
	Text        string
	NoWebpage   bool
	InvertMedia bool
}

// Sent is a message the fake received from a client.
type Sent struct {
	Account   int64
	Peer      tglite.Peer
	ID        int // the message's id
	Text      string
	ReplyTo   int
	Topic     int // the forum topic it went into (top_msg_id, or the reply target when that opened a topic)
	NoWebpage bool
	RandomID  int64
	// Media is how the media came: "" (none), "photo_url", "document_url", "uploaded_photo", "uploaded_document",
	// "photo" or "document" (a re-send of a file the fake has), "webpage".
	Media     string
	URL       string // photo_url, document_url, webpage
	Name      string // an uploaded document's file name
	MIME      string // an uploaded document's MIME type
	ForceFile bool   // an uploaded document's force_file
	Data      []byte // the uploaded bytes
	FileID    int64  // a re-sent file's id
}

// authKey is an auth key the fake knows, on one DC.
type authKey struct {
	key      crypto.AuthKey
	salt     int64
	dc       int
	user     int64 // the authorized user, 0 if none
	imported bool  // authorized by auth.importAuthorization, not by a login of its own
	from     int64 // the key id the import came from
	waitPwd  *Account
	srp      *challenge
}

// login is a login code sent to a phone.
type login struct {
	phone   string
	code    string
	key     int64 // the id of the auth key that asked for it
	expired bool
}

// export is an authorization exported for another DC.
type export struct {
	user int64
	dc   int
	from int64
	data []byte
}

// Telegram is the fake.
type Telegram struct {
	rsa    *rsa.PrivateKey
	cipher crypto.Cipher
	msgID  *proto.MessageIDGen

	mu          sync.Mutex
	now         func() time.Time
	nextID      int64
	accounts    map[string]*Account // by phone digits
	users       map[int64]*User
	chats       map[int64]*Chat // basic groups
	channels    map[int64]*Chat
	keys        map[int64]*authKey
	sessions    map[int64]bool // MTProto session ids seen
	logins      map[string]*login
	codes       map[string]string // the last code sent to each phone
	noSignup    map[string]bool
	fails       map[string][]error
	delays      map[string][]time.Duration
	hooks       map[string][]func()
	calls       []string
	sent        []Sent
	edits       []Edited
	deleted     []Deleted
	forwarded   []Forward
	pins        []Pinned
	files       map[int64]*File
	uploads     map[int64]*upload
	exports     map[int64]*export
	unreachable bool
	refused     int
	dials       int
	conns       map[*serverConn]bool
	exchanges   int
	inits       []Init
	faults      []error
}

// New returns an empty fake.
func New() *Telegram {
	return &Telegram{
		rsa:      serverKey(),
		cipher:   crypto.NewServerCipher(rand.Reader),
		msgID:    proto.NewMessageIDGen(time.Now),
		now:      time.Now,
		nextID:   1000,
		accounts: map[string]*Account{}, users: map[int64]*User{}, chats: map[int64]*Chat{},
		channels: map[int64]*Chat{}, keys: map[int64]*authKey{}, sessions: map[int64]bool{},
		logins: map[string]*login{}, codes: map[string]string{}, noSignup: map[string]bool{},
		fails: map[string][]error{}, delays: map[string][]time.Duration{}, hooks: map[string][]func(){},
		files: map[int64]*File{}, uploads: map[int64]*upload{},
		exports: map[int64]*export{}, conns: map[*serverConn]bool{},
	}
}

// SetNow sets the clock of message dates.
func (t *Telegram) SetNow(now func() time.Time) {
	t.mu.Lock()
	t.now = now
	t.mu.Unlock()
}

func (t *Telegram) id() int64 {
	t.nextID++
	return t.nextID
}

func randInt64() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return int64(binary.LittleEndian.Uint64(b[:]) >> 1)
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// digits keeps the digits of s.
func digits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// AddAccount adds an account with phone (any form; digits are kept) and an optional cloud password.
func (t *Telegram) AddAccount(phone, first, last, password string) *Account {
	t.mu.Lock()
	defer t.mu.Unlock()
	u := &User{ID: t.id(), AccessHash: randInt64(), FirstName: first, LastName: last, Phone: digits(phone)}
	t.users[u.ID] = u
	a := &Account{User: u, Phone: u.Phone, DC: 2, dialogs: map[tglite.Peer]*dialog{}, randomIDs: map[int64]int{}}
	if password != "" {
		a.password = newSRP([]byte(password))
	}
	t.accounts[a.Phone] = a
	return a
}

// SetDC moves account a to home DC dc.
func (t *Telegram) SetDC(a *Account, dc int) {
	t.mu.Lock()
	a.DC = dc
	t.mu.Unlock()
}

// SetCodeType sets how account a gets its login codes ("", "email", "setup_email" or "sms_word").
func (t *Telegram) SetCodeType(a *Account, typ string) {
	t.mu.Lock()
	a.CodeType = typ
	t.mu.Unlock()
}

// AddUnregistered makes phone a number without an account: codes are sent, then sign-up is required.
func (t *Telegram) AddUnregistered(phone string) {
	t.mu.Lock()
	t.noSignup[digits(phone)] = true
	t.mu.Unlock()
}

// AddUser adds a user who is not an account of the fake (a contact, a bot).
func (t *Telegram) AddUser(first, last string, bot bool) *User {
	t.mu.Lock()
	defer t.mu.Unlock()
	u := &User{ID: t.id(), AccessHash: randInt64(), FirstName: first, LastName: last, Bot: bot}
	t.users[u.ID] = u
	return u
}

// AddGroup adds a basic group.
func (t *Telegram) AddGroup(title string) *Chat {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := &Chat{Kind: tglite.PeerChat, ID: t.id(), Title: title}
	t.chats[c.ID] = c
	return c
}

// AddChannel adds a channel (broadcast) or a supergroup; canPost makes the accounts its creators, who may post.
func (t *Telegram) AddChannel(title string, broadcast, canPost bool) *Chat {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := &Chat{Kind: tglite.PeerChannel, ID: t.id(), AccessHash: randInt64(), Title: title, Broadcast: broadcast,
		Creator: canPost}
	t.channels[c.ID] = c
	return c
}

// SetNoForwards switches a group's or channel's "Restrict saving content".
func (t *Telegram) SetNoForwards(c *Chat, on bool) {
	t.mu.Lock()
	c.NoForwards = on
	t.mu.Unlock()
}

// SetPrivateNoForwards switches "Restrict saving content" of account a's private chat with user u: my as turned on
// by the account, peer as turned on by u. Telegram tells it only in users.getFullUser, not on the chat's messages.
func (t *Telegram) SetPrivateNoForwards(a *Account, u *User, my, peer bool) {
	t.mu.Lock()
	d := a.dialog(u.Peer())
	d.noforwardsMy, d.noforwardsPeer = my, peer
	t.mu.Unlock()
}

// Say adds a message to account a's dialog with peer, from user (nil: the account itself), and returns its id.
func (t *Telegram) Say(a *Account, peer tglite.Peer, from *User, text string, opts ...Msg) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	d := a.dialog(peer)
	a.nextMsg++
	m := &message{id: a.nextMsg, peer: peer.Key(), date: int(t.now().Unix()), text: text}
	if from == nil || from.ID == a.User.ID {
		m.out = true
		self := a.Peer()
		m.from = &self
	} else if peer.Kind != tglite.PeerUser {
		p := from.Peer()
		m.from = &p
	}
	for _, o := range opts {
		o(m)
	}
	d.messages = append(d.messages, m)
	return m.id
}

// Pin pins account a's dialog with peer.
func (t *Telegram) Pin(a *Account, peer tglite.Peer) {
	t.mu.Lock()
	a.dialog(peer).pinned = true
	t.mu.Unlock()
}

func (a *Account) dialog(peer tglite.Peer) *dialog {
	k := peer.Key()
	d, ok := a.dialogs[k]
	if !ok {
		d = &dialog{peer: k}
		a.dialogs[k] = d
	}
	return d
}

// Fail makes the next calls of method (a TL name, such as "auth.sendCode") fail with errs, one each: a *tgerr.Error
// goes to the client as Telegram's rpc_error.
func (t *Telegram) Fail(method string, errs ...error) {
	t.mu.Lock()
	t.fails[method] = append(t.fails[method], errs...)
	t.mu.Unlock()
}

// Code returns the last login code sent to phone.
func (t *Telegram) Code(phone string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.codes[digits(phone)]
}

// ExpireCodes makes every login code sent so far expired.
func (t *Telegram) ExpireCodes() {
	t.mu.Lock()
	for _, l := range t.logins {
		l.expired = true
	}
	t.mu.Unlock()
}

// Revoke ends every authorization of account a, as "Terminate all other sessions" does.
func (t *Telegram) Revoke(a *Account) {
	t.mu.Lock()
	for _, k := range t.keys {
		if k.user == a.User.ID {
			k.user = 0
		}
	}
	t.mu.Unlock()
}

// Authorizations counts the logins of account a: auth keys authorized by a login, not by an import to another DC.
func (t *Telegram) Authorizations(a *Account) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, k := range t.keys {
		if k.user == a.User.ID && !k.imported {
			n++
		}
	}
	return n
}

// Calls returns the TL names of the API methods called so far, in order (help.getConfig included).
func (t *Telegram) Calls() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.calls)
}

// Called counts the calls of method.
func (t *Telegram) Called(method string) int {
	n := 0
	for _, c := range t.Calls() {
		if c == method {
			n++
		}
	}
	return n
}

// Sent returns the messages sent so far.
func (t *Telegram) Sent() []Sent {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.sent)
}

// Deletions returns the deletions applied so far.
func (t *Telegram) Deletions() []Deleted {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.deleted)
}

// Forwards returns the forwards applied so far.
func (t *Telegram) Forwards() []Forward {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.forwarded)
}

// Pins returns the pins and unpins applied so far.
func (t *Telegram) Pins() []Pinned {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.pins)
}

// AddTopic opens a topic in the forum supergroup c of account a (the group becomes a forum): a service message
// whose id is the topic's.
func (t *Telegram) AddTopic(a *Account, c *Chat, title string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	c.Forum = true
	d := a.dialog(c.Peer())
	a.nextMsg++
	m := &message{id: a.nextMsg, peer: c.Peer(), date: int(t.now().Unix()), action: Object("messageActionTopicCreate",
		tl.F("title", title), tl.F("icon_color", 0))}
	d.messages = append(d.messages, m)
	c.topics = append(c.topics, topic{id: m.id, title: title})
	return m.id
}

// InTopic puts a message Say adds into forum topic id.
func InTopic(id int) Msg { return func(m *message) { m.topic = id } }

// ReadOutbox sets the other side's read mark of account a's dialog with peer: messages up to maxID are read.
func (t *Telegram) ReadOutbox(a *Account, peer tglite.Peer, maxID int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	a.dialog(peer).readOut = &maxID
}

// ReadAt records when the other user of a private chat read account a's message id; hidden hides read times.
func (t *Telegram) ReadAt(a *Account, peer tglite.Peer, id int, at time.Time, hidden bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	d := a.dialog(peer)
	if d.readDates == nil {
		d.readDates = map[int]int{}
	}
	d.readDates[id], d.hideRead = int(at.Unix()), hidden
}

// ReadBy records that user u of a group read account a's message id at at.
func (t *Telegram) ReadBy(a *Account, peer tglite.Peer, id int, u *User, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	d := a.dialog(peer)
	if d.readers == nil {
		d.readers = map[int][]reader{}
	}
	d.readers[id] = append(d.readers[id], reader{user: u.ID, date: int(at.Unix())})
}

// TooBig makes account a's group with peer too big for read receipts.
func (t *Telegram) TooBig(a *Account, peer tglite.Peer) {
	t.mu.Lock()
	a.dialog(peer).tooBig = true
	t.mu.Unlock()
}

// AllowReactions limits the reactions of account a's chat with peer to emojis.
func (t *Telegram) AllowReactions(a *Account, peer tglite.Peer, emojis ...string) {
	t.mu.Lock()
	a.dialog(peer).reactions = emojis
	t.mu.Unlock()
}

// React adds others' reaction emoji, n times, to account a's message id with peer.
func (t *Telegram) React(a *Account, peer tglite.Peer, id int, emoji string, n int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if m := a.dialog(peer).find(id); m != nil {
		m.reactions = append(m.reactions, reaction{emoji: emoji, others: n})
	}
}

// MyReaction returns account a's own reaction to its message id with peer, "" for none.
func (t *Telegram) MyReaction(a *Account, peer tglite.Peer, id int) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if m := a.dialog(peer).find(id); m != nil {
		return m.mine
	}
	return ""
}

func (d *dialog) find(id int) *message {
	for _, m := range d.messages {
		if m.id == id {
			return m
		}
	}
	return nil
}

// Edits returns the edits applied so far.
func (t *Telegram) Edits() []Edited {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.edits)
}

// Text returns the current text of account a's message id in its dialog with peer; ok is false when there is none.
func (t *Telegram) Text(a *Account, peer tglite.Peer, id int) (text string, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, m := range a.dialog(peer).messages {
		if m.id == id {
			return m.text, true
		}
	}
	return "", false
}

// EditText changes account a's message id with peer as if the person edited it in another app.
func (t *Telegram) EditText(a *Account, peer tglite.Peer, id int, text string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, m := range a.dialog(peer).messages {
		if m.id == id {
			m.text, m.editDate = text, int(t.now().Unix())
		}
	}
}

// Unread returns the unread count of account a's dialog with peer.
func (t *Telegram) Unread(a *Account, peer tglite.Peer) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return a.dialog(peer).unread()
}

// Exchanges counts the key exchanges the fake ran.
func (t *Telegram) Exchanges() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.exchanges
}

func (t *Telegram) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return fmt.Sprintf("tglitetest.Telegram(%d accounts)", len(t.accounts))
}

// Delay makes the next call of method wait d before the fake answers it (its connection's other requests wait too).
func (t *Telegram) Delay(method string, d time.Duration) {
	t.mu.Lock()
	t.delays[method] = append(t.delays[method], d)
	t.mu.Unlock()
}

// delayOf takes the delay of a call of method, 0 for none.
func (t *Telegram) delayOf(method string) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	ds := t.delays[method]
	if len(ds) == 0 {
		return 0
	}
	t.delays[method] = ds[1:]
	return ds[0]
}

// serverKey is the fake's RSA key for the key exchange: made once per process, never stored.
var serverKey = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

// Before makes the next call of method run f first, after its delay and before the fake answers it (or fails it, see
// Fail): a way to change the fake between two requests of a client, such as a message edited while a send is retried.
// f runs on the fake's connection, without the fake's lock.
func (t *Telegram) Before(method string, f func()) {
	t.mu.Lock()
	t.hooks[method] = append(t.hooks[method], f)
	t.mu.Unlock()
}

// hookOf takes the hook of a call of method, nil for none.
func (t *Telegram) hookOf(method string) func() {
	t.mu.Lock()
	defer t.mu.Unlock()
	hs := t.hooks[method]
	if len(hs) == 0 {
		return nil
	}
	t.hooks[method] = hs[1:]
	return hs[0]
}
