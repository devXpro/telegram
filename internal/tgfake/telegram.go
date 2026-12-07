// Package tgfake is a fake of Telegram's servers for the module's tests. It answers the TL methods the module
// calls the way Telegram documents them: login codes bound to the auth key that asked for them, cloud passwords
// checked with real SRP (the same math as Telegram's), authorizations bound to auth keys, dialogs, history,
// search, sending and read marks. It records every call, so tests can tell what was (and was not) asked.
//
// Two ways in: Dialer gives the module clients whose requests go straight to the fake (tg.Invoker), and Register
// serves the fake from gotd's in-process MTProto test servers (tgtest), so the real gotd client runs against it.
// Nothing ever leaves the process.
package tgfake

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Account is a Telegram account a test can log in to.
type Account struct {
	User  *tg.User
	Phone string // digits only
	// DC is the account's home DC; a login code asked for on another DC gets PHONE_MIGRATE (default 2).
	DC int
	// CodeType is how the code is sent: "" (to the Telegram app), "email" (an e-mail code) or "setup_email"
	// (Telegram asks to set up a login e-mail first).
	CodeType string
	password *srpParams
	dialogs  map[peerKey]*dialog
	randomID map[int64]bool // random_ids of sent messages, for RANDOM_ID_DUPLICATE
	nextMsg  int
}

// Peer is the account's own user as a peer (its Saved Messages).
func (a *Account) Peer() tg.PeerClass { return &tg.PeerUser{UserID: a.User.ID} }

type peerKey struct {
	kind byte // 'u', 'g', 'c'
	id   int64
}

func keyOf(p tg.PeerClass) peerKey {
	switch p := p.(type) {
	case *tg.PeerUser:
		return peerKey{'u', p.UserID}
	case *tg.PeerChat:
		return peerKey{'g', p.ChatID}
	case *tg.PeerChannel:
		return peerKey{'c', p.ChannelID}
	}
	return peerKey{}
}

type dialog struct {
	peer     tg.PeerClass
	messages []*tg.Message // ascending ids
	readIn   int           // read_inbox_max_id
	pinned   bool
}

func (d *dialog) top() *tg.Message {
	if len(d.messages) == 0 {
		return nil
	}
	return d.messages[len(d.messages)-1]
}

func (d *dialog) unread() int {
	n := 0
	for _, m := range d.messages {
		if !m.Out && m.ID > d.readIn {
			n++
		}
	}
	return n
}

// login is a login code sent to a phone.
type login struct {
	phone   string
	code    string
	key     int64 // the auth key that asked for it
	expired bool
}

// keyState is what the fake knows of an auth key.
type keyState struct {
	user    int64    // the authorized user, 0 if none
	waitPwd *Account // a correct code was given and the account has a cloud password
	srp     *challenge
}

// Sent is a message the module sent.
type Sent struct {
	Account int64
	Peer    tg.PeerClass
	Text    string
	ReplyTo int
}

// Telegram is the fake.
type Telegram struct {
	mu       sync.Mutex
	now      func() time.Time
	nextID   int64
	accounts map[string]*Account // by phone
	users    map[int64]*tg.User
	chats    map[int64]*tg.Chat
	channels map[int64]*tg.Channel
	keys     map[int64]*keyState
	logins   map[string]*login // by phone_code_hash
	codes    map[string]string // the last code sent to each phone
	noSignup map[string]bool   // phones without an account: the code works, then sign-up is required
	fails    map[string][]error
	calls    []string
	sent     []Sent
}

// New returns an empty fake.
func New() *Telegram {
	return &Telegram{now: time.Now, nextID: 1000, accounts: map[string]*Account{}, users: map[int64]*tg.User{},
		chats: map[int64]*tg.Chat{}, channels: map[int64]*tg.Channel{}, keys: map[int64]*keyState{},
		logins: map[string]*login{}, codes: map[string]string{}, noSignup: map[string]bool{}, fails: map[string][]error{}}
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

// AddAccount adds an account with phone (any form; digits are kept) and an optional cloud password.
func (t *Telegram) AddAccount(phone, first, last, password string) *Account {
	t.mu.Lock()
	defer t.mu.Unlock()
	u := &tg.User{ID: t.id(), AccessHash: randInt64(), FirstName: first, LastName: last}
	t.users[u.ID] = u
	a := &Account{User: u, Phone: digits(phone), DC: 2, dialogs: map[peerKey]*dialog{}, randomID: map[int64]bool{}}
	u.Phone = a.Phone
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

// SetCodeType sets how account a gets its login codes ("", "email" or "setup_email").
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
func (t *Telegram) AddUser(first, last string, bot bool) *tg.User {
	t.mu.Lock()
	defer t.mu.Unlock()
	u := &tg.User{ID: t.id(), AccessHash: randInt64(), FirstName: first, LastName: last, Bot: bot}
	t.users[u.ID] = u
	return u
}

// AddGroup adds a basic group.
func (t *Telegram) AddGroup(title string) *tg.Chat {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := &tg.Chat{ID: t.id(), Title: title, ParticipantsCount: 3, Version: 1, Photo: &tg.ChatPhotoEmpty{}}
	t.chats[c.ID] = c
	return c
}

// AddChannel adds a channel: broadcast or a supergroup; canPost gives the accounts admin rights to post.
func (t *Telegram) AddChannel(title string, broadcast, canPost bool) *tg.Channel {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := &tg.Channel{ID: t.id(), AccessHash: randInt64(), Title: title, Broadcast: broadcast, Megagroup: !broadcast,
		Photo: &tg.ChatPhotoEmpty{}}
	if canPost {
		c.Creator = true
		c.AdminRights = tg.ChatAdminRights{PostMessages: true}
	}
	t.channels[c.ID] = c
	return c
}

// Msg adjusts a message Say adds.
type Msg func(m *tg.Message)

// Media sets the message's media.
func Media(media tg.MessageMediaClass) Msg { return func(m *tg.Message) { m.Media = media } }

// ReplyTo makes the message a reply.
func ReplyTo(id int) Msg {
	return func(m *tg.Message) { m.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: id} }
}

// Forwarded marks the message forwarded from name.
func Forwarded(name string) Msg {
	return func(m *tg.Message) { m.FwdFrom = tg.MessageFwdHeader{FromName: name, Date: m.Date} }
}

// Post makes the message a channel's post: no sender, not the account's own.
func Post(m *tg.Message) { m.Out, m.FromID, m.Post = false, nil, true }

// At dates the message.
func At(when time.Time) Msg { return func(m *tg.Message) { m.Date = int(when.Unix()) } }

// Say adds a message to account a's dialog with peer, from user (nil: the account itself), and returns its id.
func (t *Telegram) Say(a *Account, peer tg.PeerClass, from *tg.User, text string, opts ...Msg) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	d := a.dialog(peer)
	a.nextMsg++
	m := &tg.Message{ID: a.nextMsg, PeerID: peer, Date: int(t.now().Unix()), Message: text}
	if from == nil || from.ID == a.User.ID {
		m.Out = true
		m.FromID = &tg.PeerUser{UserID: a.User.ID}
	} else if _, private := peer.(*tg.PeerUser); !private {
		m.FromID = &tg.PeerUser{UserID: from.ID}
	}
	for _, o := range opts {
		o(m)
	}
	d.messages = append(d.messages, m)
	return m.ID
}

// Pin pins account a's dialog with peer.
func (t *Telegram) Pin(a *Account, peer tg.PeerClass) {
	t.mu.Lock()
	a.dialog(peer).pinned = true
	t.mu.Unlock()
}

func (a *Account) dialog(peer tg.PeerClass) *dialog {
	k := keyOf(peer)
	d, ok := a.dialogs[k]
	if !ok {
		d = &dialog{peer: peer}
		a.dialogs[k] = d
	}
	return d
}

// Fail makes the next calls of method (a TL name, e.g. "auth.sendCode") fail with errs, one each.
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

// Authorizations counts the auth keys authorized for account a.
func (t *Telegram) Authorizations(a *Account) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, k := range t.keys {
		if k.user == a.User.ID {
			n++
		}
	}
	return n
}

// Calls returns the TL names of the methods called so far, in order.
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

// Unread returns the unread count of account a's dialog with peer.
func (t *Telegram) Unread(a *Account, peer tg.PeerClass) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return a.dialog(peer).unread()
}

func digits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// rpcErr is a Telegram RPC error.
func rpcErr(code int, msg string) error { return tgerr.New(code, msg) }

var errUnauthorized = rpcErr(401, "AUTH_KEY_UNREGISTERED")

func (t *Telegram) key(id int64) *keyState {
	k, ok := t.keys[id]
	if !ok {
		k = &keyState{}
		t.keys[id] = k
	}
	return k
}

// authorized reports whether auth key id is authorized.
func (t *Telegram) authorized(id int64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.key(id).user != 0
}

// NewKey registers a fresh, unauthorized auth key and returns its id.
func (t *Telegram) NewKey() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	id := randInt64()
	t.key(id)
	return id
}

func (t *Telegram) String() string {
	return fmt.Sprintf("tgfake.Telegram(%d accounts)", len(t.accounts))
}
