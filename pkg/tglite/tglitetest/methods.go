package tglitetest

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gotd/td/tgerr"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
)

func itoa(n int) string { return strconv.Itoa(n) }

var errUnauthorized = tgerr.New(401, "AUTH_KEY_UNREGISTERED")

// errUnknownMethod is a method the fake does not answer: a test's gap, kept as a fault.
var errUnknownMethod = errors.New("the fake does not answer this method")

// handle answers one request of key, received on dc.
func (t *Telegram) handle(key *authKey, dc int, req *tl.Object) (tl.Value, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	name := req.Name
	if errs := t.fails[name]; len(errs) > 0 {
		t.fails[name] = errs[1:]
		return nil, errs[0]
	}
	switch name {
	case "help.getConfig":
		return t.config(dc), nil
	case "auth.sendCode":
		return t.sendCode(key, dc, req)
	case "auth.signIn":
		return t.signIn(key, req)
	case "account.getPassword":
		return t.getPassword(key), nil
	case "auth.checkPassword":
		return t.checkPassword(key, req)
	case "auth.logOut":
		return t.logOut(key)
	case "auth.exportAuthorization":
		return t.exportAuthorization(key, req)
	case "auth.importAuthorization":
		return t.importAuthorization(key, dc, req)
	case "upload.saveFilePart":
		return t.savePart(req, false)
	case "upload.saveBigFilePart":
		return t.savePart(req, true)
	}
	a := t.accountOf(key)
	if a == nil {
		return nil, errUnauthorized
	}
	switch name {
	case "users.getFullUser":
		return t.getFullUser(a, req)
	case "users.getUsers":
		return t.getUsers(a, req), nil
	case "messages.getDialogs":
		return t.getDialogs(a, req), nil
	case "messages.getHistory":
		return t.getHistory(a, req)
	case "messages.search":
		return t.search(a, req)
	case "messages.searchGlobal":
		return t.searchGlobal(a, req), nil
	case "messages.getMessages":
		return t.getMessages(a, req), nil
	case "channels.getMessages":
		return t.getChannelMessages(a, req)
	case "messages.sendMessage":
		return t.send(a, req, false)
	case "messages.sendMedia":
		return t.send(a, req, true)
	case "messages.editMessage":
		return t.edit(a, req)
	case "messages.getPeerDialogs":
		return t.getPeerDialogs(a, req)
	case "messages.getOutboxReadDate":
		return t.getOutboxReadDate(a, req)
	case "messages.getMessageReadParticipants":
		return t.getReadParticipants(a, req)
	case "messages.sendReaction":
		return t.sendReaction(a, req)
	case "messages.deleteMessages":
		return t.deleteMessages(a, req)
	case "channels.deleteMessages":
		return t.deleteChannelMessages(a, req)
	case "messages.forwardMessages":
		return t.forward(a, req)
	case "messages.updatePinnedMessage":
		return t.pin(a, req)
	case "messages.getForumTopics":
		return t.getForumTopics(a, req)
	case "messages.readHistory":
		return t.readHistory(a, req)
	case "channels.readHistory":
		return t.readChannel(a, req)
	case "upload.getFile":
		return t.getFile(dc, req)
	}
	return nil, fmt.Errorf("%w: %s", errUnknownMethod, name)
}

func (t *Telegram) accountOf(k *authKey) *Account {
	if k == nil || k.user == 0 {
		return nil
	}
	for _, a := range t.accounts {
		if a.User.ID == k.user {
			return a
		}
	}
	return nil
}

func (t *Telegram) config(dc int) *tl.Object {
	opts := make([]*tl.Object, 0, len(DCs))
	for _, o := range t.dcOptions() {
		opts = append(opts, tl.Obj("dcOption", tl.F("id", o.ID), tl.F("ip_address", o.IP), tl.F("port", o.Port),
			tl.F("static", true)))
	}
	return Object("config", tl.F("date", int(time.Now().Unix())), tl.F("expires", int(time.Now().Add(time.Hour).Unix())),
		tl.F("test_mode", false), tl.F("this_dc", dc), tl.F("dc_options", opts))
}

// ---- login ----

func (t *Telegram) sendCode(key *authKey, dc int, req *tl.Object) (tl.Value, error) {
	if intOf(req, "api_id") <= 0 || strOf(req, "api_hash") == "" {
		return nil, tgerr.New(400, "API_ID_INVALID")
	}
	phone := digits(strOf(req, "phone_number"))
	a := t.accounts[phone]
	switch {
	case a == nil && !t.noSignup[phone]:
		return nil, tgerr.New(400, "PHONE_NUMBER_INVALID")
	case a != nil && a.DC != dc:
		return nil, tgerr.New(303, "PHONE_MIGRATE_"+itoa(a.DC))
	}
	code := fmt.Sprintf("%05d", randInt64()%100000)
	typ := Object("auth.sentCodeTypeApp", tl.F("length", 5))
	if a != nil {
		switch a.CodeType {
		case "email":
			typ = Object("auth.sentCodeTypeEmailCode", tl.F("email_pattern", "t***@example.org"), tl.F("length", 5))
		case "setup_email":
			typ = Object("auth.sentCodeTypeSetUpEmailRequired")
		case "sms_word":
			code = "Synthetic Word"
			typ = Object("auth.sentCodeTypeSmsWord")
		}
	}
	hash := hex.EncodeToString(randBytes(8))
	t.logins[hash] = &login{phone: phone, code: code, key: key.key.IntID()}
	t.codes[phone] = code
	return Object("auth.sentCode", tl.F("type", typ), tl.F("phone_code_hash", hash)), nil
}

func (t *Telegram) signIn(key *authKey, req *tl.Object) (tl.Value, error) {
	hash := strOf(req, "phone_code_hash")
	l := t.logins[hash]
	if l == nil || l.expired || l.key != key.key.IntID() {
		// A code is bound to the auth key that asked for it.
		return nil, tgerr.New(400, "PHONE_CODE_EXPIRED")
	}
	if digits(strOf(req, "phone_number")) != l.phone {
		return nil, tgerr.New(400, "PHONE_NUMBER_INVALID")
	}
	a := t.accounts[l.phone]
	code := strOf(req, "phone_code")
	if v := objOf(req, "email_verification"); v != nil {
		if !v.Is("emailVerificationCode") || a == nil || a.CodeType != "email" {
			return nil, tgerr.New(400, "EMAIL_CODE_INVALID")
		}
		code = strOf(v, "code")
	} else if a != nil && a.CodeType == "email" {
		return nil, tgerr.New(400, "PHONE_CODE_INVALID")
	}
	switch {
	case code == "":
		return nil, tgerr.New(400, "PHONE_CODE_EMPTY")
	case code != l.code:
		return nil, tgerr.New(400, "PHONE_CODE_INVALID")
	}
	delete(t.logins, hash)
	if a == nil {
		return Object("auth.authorizationSignUpRequired"), nil
	}
	if a.password != nil {
		key.waitPwd = a
		return nil, tgerr.New(401, "SESSION_PASSWORD_NEEDED")
	}
	key.user, key.imported = a.User.ID, false
	return Object("auth.authorization", tl.F("user", t.userObject(a, a.User))), nil
}

func (t *Telegram) getPassword(key *authKey) tl.Value {
	a := key.waitPwd
	if a == nil {
		a = t.accountOf(key)
	}
	p := Object("account.password", tl.F("new_algo", Object("passwordKdfAlgoUnknown")),
		tl.F("new_secure_algo", Object("securePasswordKdfAlgoUnknown")), tl.F("secure_random", randBytes(256)))
	if a != nil && a.password != nil {
		c := a.password.challenge()
		key.srp = c
		p.Fields = append(p.Fields, tl.F("has_password", true), tl.F("current_algo", a.password.algo()),
			tl.F("srp_B", c.gb), tl.F("srp_id", c.id))
	}
	return p
}

func (t *Telegram) checkPassword(key *authKey, req *tl.Object) (tl.Value, error) {
	a := key.waitPwd
	if a == nil || a.password == nil {
		return nil, tgerr.New(400, "PASSWORD_HASH_INVALID")
	}
	in := objOf(req, "password")
	if !in.Is("inputCheckPasswordSRP") || key.srp == nil || longOf(in, "srp_id") != key.srp.id {
		return nil, tgerr.New(400, "SRP_ID_INVALID")
	}
	if !a.password.check(key.srp, bytesOf(in, "A"), bytesOf(in, "M1")) {
		key.srp = nil
		return nil, tgerr.New(400, "PASSWORD_HASH_INVALID")
	}
	key.waitPwd, key.srp, key.user, key.imported = nil, nil, a.User.ID, false
	return Object("auth.authorization", tl.F("user", t.userObject(a, a.User))), nil
}

func (t *Telegram) logOut(key *authKey) (tl.Value, error) {
	if key.user == 0 {
		return nil, errUnauthorized
	}
	id := key.key.IntID()
	key.user = 0
	for _, k := range t.keys {
		if k.imported && k.from == id {
			k.user = 0
		}
	}
	return Object("auth.loggedOut"), nil
}

func (t *Telegram) exportAuthorization(key *authKey, req *tl.Object) (tl.Value, error) {
	if key.user == 0 {
		return nil, errUnauthorized
	}
	dc := intOf(req, "dc_id")
	if !slices.Contains(DCs, dc) {
		return nil, tgerr.New(400, "DC_ID_INVALID")
	}
	id := randInt64()
	from := key.key.IntID()
	if key.imported {
		from = key.from
	}
	e := &export{user: key.user, dc: dc, from: from, data: randBytes(32)}
	t.exports[id] = e
	return Object("auth.exportedAuthorization", tl.F("id", id), tl.F("bytes", e.data)), nil
}

func (t *Telegram) importAuthorization(key *authKey, dc int, req *tl.Object) (tl.Value, error) {
	id := longOf(req, "id")
	e := t.exports[id]
	if e == nil || e.dc != dc || !bytes.Equal(e.data, bytesOf(req, "bytes")) {
		return nil, tgerr.New(400, "AUTH_BYTES_INVALID")
	}
	delete(t.exports, id)
	key.user, key.imported, key.from = e.user, true, e.from
	for _, a := range t.accounts {
		if a.User.ID == e.user {
			return Object("auth.authorization", tl.F("user", t.userObject(a, a.User))), nil
		}
	}
	return nil, tgerr.New(400, "AUTH_BYTES_INVALID")
}

// ---- objects as an account sees them ----

func (t *Telegram) userObject(a *Account, u *User) *tl.Object {
	o := tl.Obj("user", tl.F("id", u.ID), tl.F("access_hash", u.AccessHash), tl.F("first_name", u.FirstName))
	if u.LastName != "" {
		o.Fields = append(o.Fields, tl.F("last_name", u.LastName))
	}
	if u.Username != "" {
		o.Fields = append(o.Fields, tl.F("username", u.Username))
	}
	if u.Bot {
		o.Fields = append(o.Fields, tl.F("bot", true), tl.F("bot_info_version", 1))
	}
	if u.Deleted {
		o.Fields = append(o.Fields, tl.F("deleted", true))
	}
	if u.ID == a.User.ID {
		o.Fields = append(o.Fields, tl.F("self", true), tl.F("phone", u.Phone))
	}
	return o
}

func chatObject(c *Chat) *tl.Object {
	if c.Kind == tglite.PeerChat {
		o := Object("chat", tl.F("id", c.ID), tl.F("title", c.Title), tl.F("participants_count", 3),
			tl.F("version", 1))
		if c.NoForwards {
			o.Fields = append(o.Fields, tl.F("noforwards", true))
		}
		return o
	}
	o := Object("channel", tl.F("id", c.ID), tl.F("access_hash", c.AccessHash), tl.F("title", c.Title))
	if c.Broadcast {
		o.Fields = append(o.Fields, tl.F("broadcast", true))
	} else {
		o.Fields = append(o.Fields, tl.F("megagroup", true))
	}
	if c.Creator {
		o.Fields = append(o.Fields, tl.F("creator", true),
			tl.F("admin_rights", tl.Obj("chatAdminRights", tl.F("post_messages", true))))
	}
	if c.NoForwards {
		o.Fields = append(o.Fields, tl.F("noforwards", true))
	}
	if c.Forum {
		o.Fields = append(o.Fields, tl.F("forum", true))
	}
	return o
}

// entities are the users and chats of peers, as account a sees them.
func (t *Telegram) entities(a *Account, peers []tglite.Peer) (users, chats []*tl.Object) {
	seen := map[tglite.Peer]bool{}
	users, chats = []*tl.Object{}, []*tl.Object{}
	for _, p := range peers {
		p = p.Key()
		if p.IsZero() || seen[p] {
			continue
		}
		seen[p] = true
		switch p.Kind {
		case tglite.PeerUser:
			if u, ok := t.users[p.ID]; ok {
				users = append(users, t.userObject(a, u))
			}
		case tglite.PeerChat:
			if c, ok := t.chats[p.ID]; ok {
				chats = append(chats, chatObject(c))
			}
		case tglite.PeerChannel:
			if c, ok := t.channels[p.ID]; ok {
				chats = append(chats, chatObject(c))
			}
		}
	}
	return users, chats
}

func messagePeers(ms []*message) []tglite.Peer {
	var ps []tglite.Peer
	for _, m := range ms {
		ps = append(ps, m.peer)
		if m.from != nil {
			ps = append(ps, *m.from)
		}
	}
	return ps
}

func (t *Telegram) messageObject(m *message) *tl.Object {
	if m.action != nil {
		o := tl.Obj("messageService", tl.F("id", m.id), tl.F("peer_id", peerObject(m.peer)), tl.F("date", m.date),
			tl.F("action", m.action))
		if m.out {
			o.Fields = append(o.Fields, tl.F("out", true))
		}
		if m.from != nil {
			o.Fields = append(o.Fields, tl.F("from_id", peerObject(*m.from)))
		}
		return o
	}
	o := tl.Obj("message", tl.F("id", m.id), tl.F("peer_id", peerObject(m.peer)), tl.F("date", m.date),
		tl.F("message", m.text))
	if m.out {
		o.Fields = append(o.Fields, tl.F("out", true))
	}
	if m.post {
		o.Fields = append(o.Fields, tl.F("post", true))
	}
	if m.noForwards {
		o.Fields = append(o.Fields, tl.F("noforwards", true))
	}
	if m.from != nil {
		o.Fields = append(o.Fields, tl.F("from_id", peerObject(*m.from)))
	}
	switch {
	case m.topic != 0 && (m.replyTo == 0 || m.replyTo == m.topic):
		o.Fields = append(o.Fields, tl.F("reply_to", tl.Obj("messageReplyHeader", tl.F("forum_topic", true),
			tl.F("reply_to_msg_id", m.topic))))
	case m.topic != 0:
		o.Fields = append(o.Fields, tl.F("reply_to", tl.Obj("messageReplyHeader", tl.F("forum_topic", true),
			tl.F("reply_to_msg_id", m.replyTo), tl.F("reply_to_top_id", m.topic))))
	case m.replyTo != 0:
		o.Fields = append(o.Fields, tl.F("reply_to", tl.Obj("messageReplyHeader", tl.F("reply_to_msg_id", m.replyTo))))
	}
	if m.pinned {
		o.Fields = append(o.Fields, tl.F("pinned", true))
	}
	if m.fwdName != "" {
		o.Fields = append(o.Fields, tl.F("fwd_from", tl.Obj("messageFwdHeader", tl.F("from_name", m.fwdName),
			tl.F("date", m.date))))
	}
	if m.editDate != 0 {
		o.Fields = append(o.Fields, tl.F("edit_date", m.editDate))
	}
	if len(m.entities) > 0 {
		o.Fields = append(o.Fields, tl.F("entities", m.entities))
	}
	if rs := m.reactionObject(); rs != nil {
		o.Fields = append(o.Fields, tl.F("reactions", rs))
	}
	switch {
	case m.file != nil:
		o.Fields = append(o.Fields, tl.F("media", m.file.media(m.fileFlags)))
	case m.media != nil:
		o.Fields = append(o.Fields, tl.F("media", m.media))
	}
	return o
}

func (t *Telegram) messageObjects(ms []*message) []*tl.Object {
	out := make([]*tl.Object, 0, len(ms))
	for _, m := range ms {
		out = append(out, t.messageObject(m))
	}
	return out
}

// ---- peers ----

// inputKey is the dialog key an input peer names, checking its access hash; ok is false for an unknown peer.
func (t *Telegram) inputKey(a *Account, in *tl.Object) (tglite.Peer, bool) {
	switch in.Name {
	case "inputPeerSelf":
		return a.Peer(), true
	case "inputPeerUser":
		id := longOf(in, "user_id")
		u, ok := t.users[id]
		return tglite.Peer{Kind: tglite.PeerUser, ID: id}, ok && u.AccessHash == longOf(in, "access_hash")
	case "inputPeerChat":
		id := longOf(in, "chat_id")
		_, ok := t.chats[id]
		return tglite.Peer{Kind: tglite.PeerChat, ID: id}, ok
	case "inputPeerChannel", "inputChannel":
		id := longOf(in, "channel_id")
		c, ok := t.channels[id]
		return tglite.Peer{Kind: tglite.PeerChannel, ID: id}, ok && c.AccessHash == longOf(in, "access_hash")
	case "inputPeerUserFromMessage":
		id := longOf(in, "user_id")
		_, ok := t.users[id]
		return tglite.Peer{Kind: tglite.PeerUser, ID: id}, ok
	case "inputPeerChannelFromMessage", "inputChannelFromMessage":
		id := longOf(in, "channel_id")
		_, ok := t.channels[id]
		return tglite.Peer{Kind: tglite.PeerChannel, ID: id}, ok
	}
	return tglite.Peer{}, false
}

func (t *Telegram) dialogOf(a *Account, in *tl.Object) (*dialog, error) {
	k, ok := t.inputKey(a, in)
	if !ok {
		if k.Kind == tglite.PeerChannel {
			return nil, tgerr.New(400, "CHANNEL_INVALID")
		}
		return nil, tgerr.New(400, "PEER_ID_INVALID")
	}
	d, ok := a.dialogs[k]
	if !ok {
		return nil, tgerr.New(400, "PEER_ID_INVALID")
	}
	return d, nil
}

// ---- reading ----

// sorted is a's dialogs as Telegram lists them: pinned first, then by their last message, newest first.
func (a *Account) sorted() []*dialog {
	ds := make([]*dialog, 0, len(a.dialogs))
	for _, d := range a.dialogs {
		if d.top() != nil {
			ds = append(ds, d)
		}
	}
	slices.SortFunc(ds, func(x, y *dialog) int {
		switch {
		case x.pinned != y.pinned:
			if x.pinned {
				return -1
			}
			return 1
		case x.top().date != y.top().date:
			return y.top().date - x.top().date
		}
		return y.top().id - x.top().id
	})
	return ds
}

func (t *Telegram) getDialogs(a *Account, req *tl.Object) tl.Value {
	ds := a.sorted()
	if intOf(req, "folder_id") != 0 {
		ds = nil // nothing is archived in the fake
	}
	start := 0
	if k, ok := t.inputKey(a, objOf(req, "offset_peer")); ok {
		for i, d := range ds {
			if d.peer == k {
				start = i + 1
			}
		}
	}
	limit := intOf(req, "limit")
	if limit <= 0 {
		limit = 100
	}
	end := min(start+limit, len(ds))
	start = min(start, end)
	page := ds[start:end]
	dialogs := make([]*tl.Object, 0, len(page))
	tops := make([]*message, 0, len(page))
	var peers []tglite.Peer
	for _, d := range page {
		top := d.top()
		dialogs = append(dialogs, d.object())
		tops = append(tops, top)
		peers = append(peers, d.peer)
	}
	users, chats := t.entities(a, append(peers, messagePeers(tops)...))
	fields := []tl.Field{tl.F("dialogs", dialogs), tl.F("messages", t.messageObjects(tops)), tl.F("chats", chats),
		tl.F("users", users)}
	if start == 0 && end == len(ds) {
		return tl.Obj("messages.dialogs", fields...)
	}
	return tl.Obj("messages.dialogsSlice", append(fields, tl.F("count", len(ds)))...)
}

// page is the messages of ms, newest first, below offsetID (0: from the newest), matching keep, at most limit.
func page(ms []*message, offsetID, limit int, keep func(*message) bool) []*message {
	if limit <= 0 {
		limit = 20
	}
	var out []*message
	for i := len(ms) - 1; i >= 0 && len(out) < limit; i-- {
		m := ms[i]
		if offsetID > 0 && m.id >= offsetID {
			continue
		}
		if keep == nil || keep(m) {
			out = append(out, m)
		}
	}
	return out
}

func (t *Telegram) messagesResult(a *Account, d *dialog, ms []*message, total int) tl.Value {
	users, chats := t.entities(a, append([]tglite.Peer{d.peer}, messagePeers(ms)...))
	fields := []tl.Field{tl.F("messages", t.messageObjects(ms)), tl.F("topics", []*tl.Object{}), tl.F("chats", chats),
		tl.F("users", users)}
	switch {
	case d.peer.Kind == tglite.PeerChannel:
		return tl.Obj("messages.channelMessages", append(fields, tl.F("pts", 1), tl.F("count", total))...)
	case len(ms) == total:
		return tl.Obj("messages.messages", fields...)
	}
	return tl.Obj("messages.messagesSlice", append(fields, tl.F("count", total))...)
}

func (t *Telegram) getHistory(a *Account, req *tl.Object) (tl.Value, error) {
	d, err := t.dialogOf(a, objOf(req, "peer"))
	if err != nil {
		return nil, err
	}
	ms := page(d.messages, intOf(req, "offset_id"), intOf(req, "limit"), nil)
	return t.messagesResult(a, d, ms, len(d.messages)), nil
}

func matches(q string) func(*message) bool {
	q = strings.ToLower(q)
	return func(m *message) bool { return q != "" && strings.Contains(strings.ToLower(m.text), q) }
}

func (t *Telegram) search(a *Account, req *tl.Object) (tl.Value, error) {
	d, err := t.dialogOf(a, objOf(req, "peer"))
	if err != nil {
		return nil, err
	}
	keep := matches(strOf(req, "q"))
	total := 0
	for _, m := range d.messages {
		if keep(m) {
			total++
		}
	}
	ms := page(d.messages, intOf(req, "offset_id"), intOf(req, "limit"), keep)
	return t.messagesResult(a, d, ms, total), nil
}

func (t *Telegram) searchGlobal(a *Account, req *tl.Object) tl.Value {
	keep := matches(strOf(req, "q"))
	var all []*message
	for _, d := range a.dialogs {
		for _, m := range d.messages {
			if keep(m) {
				all = append(all, m)
			}
		}
	}
	slices.SortFunc(all, func(x, y *message) int {
		if x.date != y.date {
			return y.date - x.date
		}
		return y.id - x.id
	})
	limit := intOf(req, "limit")
	if limit <= 0 {
		limit = 20
	}
	ms := all[:min(limit, len(all))]
	users, chats := t.entities(a, messagePeers(ms))
	return tl.Obj("messages.messagesSlice", tl.F("count", len(all)), tl.F("messages", t.messageObjects(ms)),
		tl.F("topics", []*tl.Object{}), tl.F("chats", chats), tl.F("users", users))
}

// byID finds account a's messages by id in the dialogs keep accepts; a missing one is messageEmpty.
func (t *Telegram) byID(a *Account, ids []*tl.Object, keep func(*dialog) bool) ([]*tl.Object, []*message) {
	var (
		out   []*tl.Object
		found []*message
	)
	for _, in := range ids {
		id := intOf(in, "id")
		var hit *message
		for _, d := range a.dialogs {
			if !keep(d) {
				continue
			}
			for _, m := range d.messages {
				if m.id == id {
					hit = m
				}
			}
		}
		if hit == nil {
			out = append(out, tl.Obj("messageEmpty", tl.F("id", id)))
			continue
		}
		out = append(out, t.messageObject(hit))
		found = append(found, hit)
	}
	return out, found
}

func (t *Telegram) getMessages(a *Account, req *tl.Object) tl.Value {
	msgs, found := t.byID(a, objsOf(req, "id"), func(d *dialog) bool { return d.peer.Kind != tglite.PeerChannel })
	users, chats := t.entities(a, messagePeers(found))
	return tl.Obj("messages.messages", tl.F("messages", msgs), tl.F("topics", []*tl.Object{}), tl.F("chats", chats),
		tl.F("users", users))
}

func (t *Telegram) getChannelMessages(a *Account, req *tl.Object) (tl.Value, error) {
	d, err := t.dialogOf(a, objOf(req, "channel"))
	if err != nil {
		return nil, err
	}
	msgs, found := t.byID(a, objsOf(req, "id"), func(x *dialog) bool { return x == d })
	users, chats := t.entities(a, append([]tglite.Peer{d.peer}, messagePeers(found)...))
	return tl.Obj("messages.channelMessages", tl.F("pts", 1), tl.F("count", len(msgs)), tl.F("messages", msgs),
		tl.F("topics", []*tl.Object{}), tl.F("chats", chats), tl.F("users", users)), nil
}

func (d *dialog) markRead(maxID int) {
	top := d.top()
	if top == nil {
		return
	}
	if maxID <= 0 || maxID > top.id {
		maxID = top.id
	}
	d.readIn = max(d.readIn, maxID)
}

func (t *Telegram) readHistory(a *Account, req *tl.Object) (tl.Value, error) {
	in := objOf(req, "peer")
	if in.Is("inputPeerChannel") {
		return nil, tgerr.New(400, "PEER_ID_INVALID")
	}
	d, err := t.dialogOf(a, in)
	if err != nil {
		return nil, err
	}
	d.markRead(intOf(req, "max_id"))
	return tl.Obj("messages.affectedMessages", tl.F("pts", 1), tl.F("pts_count", 1)), nil
}

func (t *Telegram) readChannel(a *Account, req *tl.Object) (tl.Value, error) {
	d, err := t.dialogOf(a, objOf(req, "channel"))
	if err != nil {
		return nil, err
	}
	d.markRead(intOf(req, "max_id"))
	return true, nil
}

func (t *Telegram) getUsers(a *Account, req *tl.Object) tl.Value {
	out := []tl.Value{}
	for _, in := range objsOf(req, "id") {
		switch in.Name {
		case "inputUserSelf":
			out = append(out, t.userObject(a, a.User))
		case "inputUser":
			if u, ok := t.users[longOf(in, "user_id")]; ok && u.AccessHash == longOf(in, "access_hash") {
				out = append(out, t.userObject(a, u))
			}
		}
	}
	return out
}

// getFullUser answers users.getFullUser with what the fake knows: the private chat's noforwards flags.
func (t *Telegram) getFullUser(a *Account, req *tl.Object) (tl.Value, error) {
	in, _ := req.Obj("id")
	u := a.User
	if in.Is("inputUser") {
		var ok bool
		if u, ok = t.users[longOf(in, "user_id")]; !ok || u.AccessHash != longOf(in, "access_hash") {
			return nil, tgerr.New(400, "USER_ID_INVALID")
		}
	} else if !in.Is("inputUserSelf") {
		return nil, tgerr.New(400, "USER_ID_INVALID")
	}
	full := tl.Obj("userFull", tl.F("id", u.ID), tl.F("settings", tl.Obj("peerSettings")),
		tl.F("notify_settings", tl.Obj("peerNotifySettings")), tl.F("common_chats_count", 0))
	if d, ok := a.dialogs[u.Peer().Key()]; ok && u != a.User {
		if d.noforwardsMy {
			full.Fields = append(full.Fields, tl.F("noforwards_my_enabled", true))
		}
		if d.noforwardsPeer {
			full.Fields = append(full.Fields, tl.F("noforwards_peer_enabled", true))
		}
	}
	return tl.Obj("users.userFull", tl.F("full_user", full), tl.F("chats", []*tl.Object{}),
		tl.F("users", []*tl.Object{t.userObject(a, u)})), nil
}

// ---- sending ----

// maxCaption is Telegram's default caption limit (caption_length_limit_default).
const maxCaption = 1024

func (t *Telegram) send(a *Account, req *tl.Object, media bool) (tl.Value, error) {
	d, err := t.dialogOf(a, objOf(req, "peer"))
	if err != nil {
		return nil, err
	}
	text, rid := strOf(req, "message"), longOf(req, "random_id")
	switch {
	case !media && text == "":
		return nil, tgerr.New(400, "MESSAGE_EMPTY")
	case !media && utf8.RuneCountInString(text) > 4096:
		return nil, tgerr.New(400, "MESSAGE_TOO_LONG")
	case media && utf8.RuneCountInString(text) > maxCaption:
		return nil, tgerr.New(400, "MEDIA_CAPTION_TOO_LONG")
	case a.randomIDs[rid] != 0:
		return nil, tgerr.New(400, "RANDOM_ID_DUPLICATE")
	}
	if d.peer.Kind == tglite.PeerChannel {
		if c := t.channels[d.peer.ID]; c.Broadcast && !c.Creator {
			return nil, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
		}
	}
	s := Sent{Account: a.User.ID, Peer: d.peer, Text: text, RandomID: rid, NoWebpage: flagOf(req, "no_webpage")}
	a.nextMsg++
	self := a.Peer()
	m := &message{id: a.nextMsg, out: true, peer: d.peer, from: &self, date: int(t.now().Unix()), text: text}
	if rt := objOf(req, "reply_to"); rt.Is("inputReplyToMessage") {
		s.ReplyTo = intOf(rt, "reply_to_msg_id")
		m.replyTo = s.ReplyTo
		s.Topic = intOf(rt, "top_msg_id")
		if s.Topic == 0 {
			if c := t.channels[d.peer.ID]; d.peer.Kind == tglite.PeerChannel && c != nil && c.topicOf(s.ReplyTo) != nil {
				s.Topic = s.ReplyTo
			} else if r := d.find(s.ReplyTo); r != nil {
				s.Topic = r.topic
			}
		}
		if s.Topic != 0 {
			c := t.channels[d.peer.ID]
			tp := c.topicOf(s.Topic)
			switch {
			case d.peer.Kind != tglite.PeerChannel || c == nil || !c.Forum || tp == nil:
				a.nextMsg--
				return nil, tgerr.New(400, "TOPIC_ID_INVALID")
			case tp.closed:
				a.nextMsg--
				return nil, tgerr.New(400, "TOPIC_CLOSED")
			}
		}
		m.topic = s.Topic
	}
	if media {
		if err := t.sendMedia(objOf(req, "media"), m, &s); err != nil {
			a.nextMsg--
			return nil, err
		}
	}
	s.ID = m.id
	a.randomIDs[rid] = m.id
	d.messages = append(d.messages, m)
	t.sent = append(t.sent, s)
	if !media && d.peer.Kind == tglite.PeerUser {
		return tl.Obj("updateShortSentMessage", tl.F("out", true), tl.F("id", m.id), tl.F("pts", 1),
			tl.F("pts_count", 1), tl.F("date", m.date)), nil
	}
	users, chats := t.entities(a, []tglite.Peer{d.peer, self})
	upd := tl.Obj("updateNewMessage", tl.F("message", t.messageObject(m)), tl.F("pts", 1), tl.F("pts_count", 1))
	if d.peer.Kind == tglite.PeerChannel {
		upd.Name = "updateNewChannelMessage"
	}
	return tl.Obj("updates", tl.F("updates", []*tl.Object{
		tl.Obj("updateMessageID", tl.F("id", m.id), tl.F("random_id", rid)), upd,
	}), tl.F("users", users), tl.F("chats", chats), tl.F("date", m.date), tl.F("seq", 0)), nil
}

// object is the TL dialog of d.
func (d *dialog) object() *tl.Object {
	top := d.top()
	readOut := top.id
	if d.readOut != nil {
		readOut = *d.readOut
	}
	o := Object("dialog", tl.F("peer", peerObject(d.peer)), tl.F("top_message", top.id),
		tl.F("read_inbox_max_id", d.readIn), tl.F("read_outbox_max_id", readOut), tl.F("unread_count", d.unread()))
	if d.pinned {
		o.Fields = append(o.Fields, tl.F("pinned", true))
	}
	return o
}

// reactionObject is m's messageReactions, nil for none.
func (m *message) reactionObject() *tl.Object {
	var results []*tl.Object
	mineDone := false
	for _, r := range m.reactions {
		n, mine := r.others, r.emoji == m.mine
		if mine {
			n, mineDone = n+1, true
		}
		rc := tl.Obj("reactionCount", tl.F("reaction", tl.Obj("reactionEmoji", tl.F("emoticon", r.emoji))),
			tl.F("count", n))
		if mine {
			rc.Fields = append(rc.Fields, tl.F("chosen_order", 0))
		}
		results = append(results, rc)
	}
	if m.mine != "" && !mineDone {
		results = append(results, tl.Obj("reactionCount", tl.F("chosen_order", 0),
			tl.F("reaction", tl.Obj("reactionEmoji", tl.F("emoticon", m.mine))), tl.F("count", 1)))
	}
	if len(results) == 0 {
		return nil
	}
	return tl.Obj("messageReactions", tl.F("results", results))
}

func (c *Chat) topicOf(id int) *topic {
	if c == nil {
		return nil
	}
	for i := range c.topics {
		if c.topics[i].id == id {
			return &c.topics[i]
		}
	}
	return nil
}

func affected() *tl.Object {
	return tl.Obj("messages.affectedMessages", tl.F("pts", 1), tl.F("pts_count", 1))
}

// remove deletes message id from d.
func (d *dialog) remove(id int) {
	d.messages = slices.DeleteFunc(d.messages, func(m *message) bool { return m.id == id })
}

func (t *Telegram) deleteMessages(a *Account, req *tl.Object) (tl.Value, error) {
	revoke := flagOf(req, "revoke")
	for _, id := range intsOf(req, "id") {
		for _, d := range a.dialogs {
			if d.peer.Kind == tglite.PeerChannel {
				continue
			}
			m := d.find(id)
			if m == nil {
				continue
			}
			if revoke && !m.out && d.peer.Kind == tglite.PeerChat {
				return nil, tgerr.New(403, "MESSAGE_DELETE_FORBIDDEN")
			}
			d.remove(id)
			t.deleted = append(t.deleted, Deleted{Account: a.User.ID, Peer: d.peer, ID: id, ForEveryone: revoke})
		}
	}
	return affected(), nil
}

func (t *Telegram) deleteChannelMessages(a *Account, req *tl.Object) (tl.Value, error) {
	d, err := t.dialogOf(a, objOf(req, "channel"))
	if err != nil {
		return nil, err
	}
	c := t.channels[d.peer.ID]
	for _, id := range intsOf(req, "id") {
		m := d.find(id)
		if m == nil {
			continue
		}
		if !m.out && !c.Creator {
			return nil, tgerr.New(403, "MESSAGE_DELETE_FORBIDDEN")
		}
		d.remove(id)
		t.deleted = append(t.deleted, Deleted{Account: a.User.ID, Peer: d.peer, ID: id, ForEveryone: true})
	}
	return affected(), nil
}

func (t *Telegram) forward(a *Account, req *tl.Object) (tl.Value, error) {
	from, err := t.dialogOf(a, objOf(req, "from_peer"))
	if err != nil {
		return nil, err
	}
	to, err := t.dialogOf(a, objOf(req, "to_peer"))
	if err != nil {
		return nil, err
	}
	ids, rids := intsOf(req, "id"), longsOf(req, "random_id")
	if len(ids) == 0 || len(ids) != len(rids) {
		return nil, tgerr.New(400, "RANDOM_ID_INVALID")
	}
	topic := intOf(req, "top_msg_id")
	if to.peer.Kind == tglite.PeerChannel {
		if c := t.channels[to.peer.ID]; c.Broadcast && !c.Creator {
			return nil, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
		} else if topic != 0 && c.topicOf(topic) == nil {
			return nil, tgerr.New(400, "TOPIC_ID_INVALID")
		}
	}
	var srcs []*message
	for i, id := range ids {
		m := from.find(id)
		switch {
		case m == nil || m.action != nil:
			return nil, tgerr.New(400, "MESSAGE_ID_INVALID")
		case m.noForwards || t.chatNoForwards(from.peer) || from.noforwardsMy || from.noforwardsPeer:
			return nil, tgerr.New(400, "CHAT_FORWARDS_RESTRICTED")
		case a.randomIDs[rids[i]] != 0:
			return nil, tgerr.New(400, "RANDOM_ID_DUPLICATE")
		}
		srcs = append(srcs, m)
	}
	self := a.Peer()
	var upds []*tl.Object
	for i, src := range srcs {
		a.nextMsg++
		m := &message{id: a.nextMsg, out: true, peer: to.peer, from: &self, date: int(t.now().Unix()), text: src.text,
			media: src.media, file: src.file, fileFlags: src.fileFlags, topic: topic}
		if !flagOf(req, "drop_author") {
			m.fwdName = "someone"
			switch {
			case src.from == nil && !src.out && from.peer.Kind == tglite.PeerUser && t.users[from.peer.ID] != nil:
				m.fwdName = t.users[from.peer.ID].FirstName
			case src.from != nil && t.users[src.from.ID] != nil:
				m.fwdName = t.users[src.from.ID].FirstName
			case src.out:
				m.fwdName = a.User.FirstName
			}
		}
		to.messages = append(to.messages, m)
		a.randomIDs[rids[i]] = m.id
		t.forwarded = append(t.forwarded, Forward{Account: a.User.ID, From: from.peer, To: to.peer, ID: src.id,
			NewID: m.id, DropAuthor: flagOf(req, "drop_author"), Topic: topic, RandomID: rids[i]})
		upds = append(upds, tl.Obj("updateMessageID", tl.F("id", m.id), tl.F("random_id", rids[i])))
	}
	users, chats := t.entities(a, []tglite.Peer{from.peer, to.peer, self})
	return tl.Obj("updates", tl.F("updates", upds), tl.F("users", users), tl.F("chats", chats),
		tl.F("date", int(t.now().Unix())), tl.F("seq", 0)), nil
}

// chatNoForwards reports a group's or channel's "Restrict saving content".
func (t *Telegram) chatNoForwards(p tglite.Peer) bool {
	switch p.Kind {
	case tglite.PeerChat:
		return t.chats[p.ID] != nil && t.chats[p.ID].NoForwards
	case tglite.PeerChannel:
		return t.channels[p.ID] != nil && t.channels[p.ID].NoForwards
	}
	return false
}

func (t *Telegram) pin(a *Account, req *tl.Object) (tl.Value, error) {
	d, err := t.dialogOf(a, objOf(req, "peer"))
	if err != nil {
		return nil, err
	}
	if d.peer.Kind == tglite.PeerChannel && !t.channels[d.peer.ID].Creator {
		return nil, tgerr.New(400, "CHAT_ADMIN_REQUIRED")
	}
	m := d.find(intOf(req, "id"))
	if m == nil || m.action != nil {
		return nil, tgerr.New(400, "MESSAGE_ID_INVALID")
	}
	unpin := flagOf(req, "unpin")
	if m.pinned == !unpin {
		return nil, tgerr.New(400, "MESSAGE_NOT_MODIFIED")
	}
	m.pinned = !unpin
	t.pins = append(t.pins, Pinned{Peer: d.peer, ID: m.id, Unpin: unpin, Silent: flagOf(req, "silent")})
	users, chats := t.entities(a, []tglite.Peer{d.peer})
	return tl.Obj("updates", tl.F("updates", []*tl.Object{}), tl.F("users", users), tl.F("chats", chats),
		tl.F("date", int(t.now().Unix())), tl.F("seq", 0)), nil
}

func (t *Telegram) getForumTopics(a *Account, req *tl.Object) (tl.Value, error) {
	d, err := t.dialogOf(a, objOf(req, "peer"))
	if err != nil {
		return nil, err
	}
	c := t.channels[d.peer.ID]
	if d.peer.Kind != tglite.PeerChannel || c == nil || !c.Forum {
		return nil, tgerr.New(400, "CHANNEL_FORUM_MISSING")
	}
	topics := []*tl.Object{}
	for _, tp := range slices.Backward(c.topics) {
		o := Object("forumTopic", tl.F("id", tp.id), tl.F("title", tp.title), tl.F("peer", peerObject(d.peer)),
			tl.F("from_id", peerObject(a.Peer())), tl.F("notify_settings", Object("peerNotifySettings")))
		if tp.closed {
			o.Fields = append(o.Fields, tl.F("closed", true))
		}
		topics = append(topics, o)
	}
	users, chats := t.entities(a, []tglite.Peer{d.peer})
	return tl.Obj("messages.forumTopics", tl.F("count", len(topics)), tl.F("topics", topics),
		tl.F("messages", []*tl.Object{}), tl.F("chats", chats), tl.F("users", users), tl.F("pts", 1)), nil
}

// readWindow is how long Telegram keeps read times and read receipts: 7 days.
const readWindow = 7 * 24 * 60 * 60

func (t *Telegram) getPeerDialogs(a *Account, req *tl.Object) (tl.Value, error) {
	var (
		dialogs []*tl.Object
		tops    []*message
		peers   []tglite.Peer
	)
	for _, in := range objsOf(req, "peers") {
		d, err := t.dialogOf(a, objOf(in, "peer"))
		if err != nil {
			return nil, err
		}
		dialogs = append(dialogs, d.object())
		tops = append(tops, d.top())
		peers = append(peers, d.peer)
	}
	users, chats := t.entities(a, append(peers, messagePeers(tops)...))
	return tl.Obj("messages.peerDialogs", tl.F("dialogs", dialogs), tl.F("messages", t.messageObjects(tops)),
		tl.F("chats", chats), tl.F("users", users), tl.F("state", tl.Obj("updates.state", tl.F("pts", 1),
			tl.F("qts", 0), tl.F("date", int(t.now().Unix())), tl.F("seq", 0), tl.F("unread_count", 0)))), nil
}

// ownMessage is account a's own message msg_id of the dialog peer names, or Telegram's refusal.
func (t *Telegram) ownMessage(a *Account, req *tl.Object) (*dialog, *message, error) {
	d, err := t.dialogOf(a, objOf(req, "peer"))
	if err != nil {
		return nil, nil, err
	}
	m := d.find(intOf(req, "msg_id"))
	if m == nil || !m.out {
		return nil, nil, tgerr.New(400, "MSG_ID_INVALID")
	}
	return d, m, nil
}

func (t *Telegram) getOutboxReadDate(a *Account, req *tl.Object) (tl.Value, error) {
	d, m, err := t.ownMessage(a, req)
	switch {
	case err != nil:
		return nil, err
	case d.peer.Kind != tglite.PeerUser:
		return nil, tgerr.New(400, "PEER_ID_INVALID")
	case d.hideRead:
		return nil, tgerr.New(403, "USER_PRIVACY_RESTRICTED")
	case int(t.now().Unix())-m.date > readWindow:
		return nil, tgerr.New(400, "MESSAGE_TOO_OLD")
	}
	date := d.readDates[m.id]
	if date == 0 { // read by the dialog's mark, when it was sent; or not read yet
		readOut := d.top().id
		if d.readOut != nil {
			readOut = *d.readOut
		}
		if m.id > readOut {
			return nil, tgerr.New(400, "MESSAGE_NOT_READ_YET")
		}
		date = m.date
	}
	return tl.Obj("outboxReadDate", tl.F("date", date)), nil
}

func (t *Telegram) getReadParticipants(a *Account, req *tl.Object) (tl.Value, error) {
	d, m, err := t.ownMessage(a, req)
	switch {
	case err != nil:
		return nil, err
	case d.peer.Kind == tglite.PeerUser:
		return nil, tgerr.New(400, "PEER_ID_INVALID")
	case d.tooBig:
		return nil, tgerr.New(400, "CHAT_TOO_BIG")
	case int(t.now().Unix())-m.date > readWindow:
		return nil, tgerr.New(400, "MSG_TOO_OLD")
	}
	out := []tl.Value{}
	for _, r := range d.readers[m.id] {
		out = append(out, tl.Obj("readParticipantDate", tl.F("user_id", r.user), tl.F("date", r.date)))
	}
	return out, nil
}

func (t *Telegram) sendReaction(a *Account, req *tl.Object) (tl.Value, error) {
	d, err := t.dialogOf(a, objOf(req, "peer"))
	if err != nil {
		return nil, err
	}
	m := d.find(intOf(req, "msg_id"))
	if m == nil || m.action != nil {
		return nil, tgerr.New(400, "MESSAGE_ID_INVALID")
	}
	emoji := ""
	if rs := objsOf(req, "reaction"); len(rs) > 0 {
		if len(rs) > 1 || !rs[0].Is("reactionEmoji") || strOf(rs[0], "emoticon") == "" {
			return nil, tgerr.New(400, "REACTION_INVALID")
		}
		emoji = strOf(rs[0], "emoticon")
	}
	if emoji != "" && d.reactions != nil && !slices.Contains(d.reactions, emoji) {
		return nil, tgerr.New(400, "REACTION_INVALID")
	}
	if emoji == m.mine {
		return nil, tgerr.New(400, "MESSAGE_NOT_MODIFIED")
	}
	m.mine = emoji
	users, chats := t.entities(a, []tglite.Peer{d.peer})
	upd := tl.Obj("updateMessageReactions", tl.F("peer", peerObject(d.peer)), tl.F("msg_id", m.id),
		tl.F("reactions", m.reactionObjectOrEmpty()))
	return tl.Obj("updates", tl.F("updates", []*tl.Object{upd}), tl.F("users", users), tl.F("chats", chats),
		tl.F("date", int(t.now().Unix())), tl.F("seq", 0)), nil
}

func (m *message) reactionObjectOrEmpty() *tl.Object {
	if o := m.reactionObject(); o != nil {
		return o
	}
	return tl.Obj("messageReactions", tl.F("results", []*tl.Object{}))
}

// editTimeLimit is Telegram's default edit_time_limit: 48 hours, except in Saved Messages and broadcast channels.
const editTimeLimit = 48 * 60 * 60

// broadcast reports whether peer is a broadcast channel: its posts have no edit time limit.
func (t *Telegram) broadcast(peer tglite.Peer) bool {
	c := t.channels[peer.ID]
	return peer.Kind == tglite.PeerChannel && c != nil && c.Broadcast
}

// edit answers messages.editMessage: a text or a caption of the account's own message, as Telegram allows it.
func (t *Telegram) edit(a *Account, req *tl.Object) (tl.Value, error) {
	d, err := t.dialogOf(a, objOf(req, "peer"))
	if err != nil {
		return nil, err
	}
	id := intOf(req, "id")
	var m *message
	for _, x := range d.messages {
		if x.id == id {
			m = x
		}
	}
	text := strOf(req, "message")
	captioned := m != nil && (m.file != nil || m.media != nil)
	switch {
	case m == nil, m.action != nil:
		return nil, tgerr.New(400, "MESSAGE_ID_INVALID")
	case !m.out:
		return nil, tgerr.New(403, "MESSAGE_AUTHOR_REQUIRED")
	case d.peer != a.Peer().Key() && !t.broadcast(d.peer) && int(t.now().Unix())-m.date > editTimeLimit:
		return nil, tgerr.New(400, "MESSAGE_EDIT_TIME_EXPIRED")
	case !captioned && text == "":
		return nil, tgerr.New(400, "MESSAGE_EMPTY")
	case !captioned && utf8.RuneCountInString(text) > 4096:
		return nil, tgerr.New(400, "MESSAGE_TOO_LONG")
	case captioned && utf8.RuneCountInString(text) > maxCaption:
		return nil, tgerr.New(400, "MEDIA_CAPTION_TOO_LONG")
	case text == m.text && len(m.entities) == 0:
		return nil, tgerr.New(400, "MESSAGE_NOT_MODIFIED")
	}
	if d.peer.Kind == tglite.PeerChannel {
		if c := t.channels[d.peer.ID]; c.Broadcast && !c.Creator {
			return nil, tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
		}
	}
	m.text, m.entities, m.editDate = text, nil, int(t.now().Unix())
	t.edits = append(t.edits, Edited{Account: a.User.ID, Peer: d.peer, ID: id, Text: text,
		NoWebpage: flagOf(req, "no_webpage"), InvertMedia: flagOf(req, "invert_media")})
	self := a.Peer()
	users, chats := t.entities(a, []tglite.Peer{d.peer, self})
	upd := tl.Obj("updateEditMessage", tl.F("message", t.messageObject(m)), tl.F("pts", 1), tl.F("pts_count", 1))
	if d.peer.Kind == tglite.PeerChannel {
		upd.Name = "updateEditChannelMessage"
	}
	return tl.Obj("updates", tl.F("updates", []*tl.Object{upd}), tl.F("users", users), tl.F("chats", chats),
		tl.F("date", m.editDate), tl.F("seq", 0)), nil
}

// sendMedia turns the InputMedia of a send into the message's media and records how it came.
func (t *Telegram) sendMedia(in *tl.Object, m *message, s *Sent) error {
	switch in.Name {
	case "inputMediaPhotoExternal", "inputMediaDocumentExternal", "inputMediaWebPage":
		raw := strOf(in, "url")
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" {
			return tgerr.New(400, "WEBPAGE_CURL_FAILED")
		}
		s.URL = raw
		switch in.Name {
		case "inputMediaPhotoExternal":
			s.Media = "photo_url"
			m.file = t.newFile(true, "", "", syntheticJPEG)
		case "inputMediaDocumentExternal":
			s.Media = "document_url"
			m.file = t.newFile(false, path.Base(u.Path), "application/octet-stream", []byte("fetched by Telegram"))
		default:
			s.Media = "webpage"
			m.media = tl.Obj("messageMediaWebPage", tl.F("webpage", Object("webPagePending", tl.F("url", raw))))
		}
	case "inputMediaUploadedPhoto":
		data, err := t.uploaded(objOf(in, "file"))
		if err != nil {
			return err
		}
		s.Media, s.Data = "uploaded_photo", data
		m.file = t.newFile(true, "", "", data)
	case "inputMediaUploadedDocument":
		data, err := t.uploaded(objOf(in, "file"))
		if err != nil {
			return err
		}
		s.Media, s.Data, s.MIME, s.ForceFile = "uploaded_document", data, strOf(in, "mime_type"), flagOf(in, "force_file")
		for _, a := range objsOf(in, "attributes") {
			if a.Is("documentAttributeFilename") {
				s.Name = strOf(a, "file_name")
			}
		}
		m.file = t.newFile(false, s.Name, s.MIME, data)
	case "inputMediaPhoto", "inputMediaDocument":
		ref := objOf(in, "id")
		f := t.files[longOf(ref, "id")]
		photo := in.Name == "inputMediaPhoto"
		switch {
		case f == nil || f.Photo != photo || f.AccessHash != longOf(ref, "access_hash"):
			return tgerr.New(400, "MEDIA_INVALID")
		case !bytes.Equal(f.ref, bytesOf(ref, "file_reference")):
			return tgerr.New(400, "FILE_REFERENCE_EXPIRED")
		}
		s.Media, s.FileID = "document", f.ID
		if photo {
			s.Media = "photo"
		}
		m.file = f
	default:
		return tgerr.New(400, "MEDIA_INVALID")
	}
	return nil
}

// newFile stores a file a send made; call with t.mu held.
func (t *Telegram) newFile(photo bool, name, mime string, data []byte) *File {
	f := &File{ID: t.id(), AccessHash: randInt64(), DC: 2, Photo: photo, Name: name, MIME: mime,
		ref: randBytes(16), date: int(t.now().Unix())}
	if photo {
		f.Sizes = []PhotoSize{{Type: "x", W: 800, H: 600, Data: bytes.Clone(data)}}
	} else {
		f.Data = bytes.Clone(data)
	}
	t.files[f.ID] = f
	return f
}

// syntheticJPEG is the photo the fake "fetches" for inputMediaPhotoExternal: a JPEG's magic, not a real image.
var syntheticJPEG = []byte("\xff\xd8\xff\xe0synthetic photo")
