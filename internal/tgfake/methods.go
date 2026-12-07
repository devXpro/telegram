package tgfake

import (
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// methodName is the TL name of a request, e.g. "auth.sendCode".
func methodName(req bin.Encoder) string {
	if n, ok := req.(interface{ TypeName() string }); ok {
		return n.TypeName()
	}
	return fmt.Sprintf("%T", req)
}

// handle answers one request of auth key keyID, received on DC dc.
func (t *Telegram) handle(keyID int64, dc int, req bin.Encoder) (bin.Encoder, error) {
	name := methodName(req)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls = append(t.calls, name)
	if errs := t.fails[name]; len(errs) > 0 {
		t.fails[name] = errs[1:]
		return nil, errs[0]
	}
	k := t.key(keyID)
	switch r := req.(type) {
	case *tg.AuthSendCodeRequest:
		return t.sendCode(keyID, dc, r)
	case *tg.AuthSignInRequest:
		return t.signIn(keyID, k, r)
	case *tg.AccountGetPasswordRequest:
		return t.getPassword(k), nil
	case *tg.AuthCheckPasswordRequest:
		return t.checkPassword(k, r)
	case *tg.AuthLogOutRequest:
		if k.user == 0 {
			return nil, errUnauthorized
		}
		k.user = 0
		return &tg.AuthLoggedOut{}, nil
	}
	a := t.accountOf(k)
	if a == nil {
		return nil, errUnauthorized
	}
	switch r := req.(type) {
	case *tg.MessagesGetDialogsRequest:
		return t.getDialogs(a, r), nil
	case *tg.MessagesGetHistoryRequest:
		return t.getHistory(a, r)
	case *tg.MessagesSearchRequest:
		return t.search(a, r)
	case *tg.MessagesSearchGlobalRequest:
		return t.searchGlobal(a, r), nil
	case *tg.MessagesSendMessageRequest:
		return t.sendMessage(a, r)
	case *tg.MessagesReadHistoryRequest:
		return t.readHistory(a, r)
	case *tg.ChannelsReadHistoryRequest:
		return t.readChannel(a, r)
	}
	return nil, rpcErr(400, "FAKE_METHOD_UNKNOWN")
}

// handled are the methods the fake answers.
var handled = []uint32{
	tg.AuthSendCodeRequestTypeID, tg.AuthSignInRequestTypeID, tg.AccountGetPasswordRequestTypeID,
	tg.AuthCheckPasswordRequestTypeID, tg.AuthLogOutRequestTypeID, tg.MessagesGetDialogsRequestTypeID,
	tg.MessagesGetHistoryRequestTypeID, tg.MessagesSearchRequestTypeID, tg.MessagesSearchGlobalRequestTypeID,
	tg.MessagesSendMessageRequestTypeID, tg.MessagesReadHistoryRequestTypeID, tg.ChannelsReadHistoryRequestTypeID,
}

func (t *Telegram) accountOf(k *keyState) *Account {
	if k.user == 0 {
		return nil
	}
	for _, a := range t.accounts {
		if a.User.ID == k.user {
			return a
		}
	}
	return nil
}

func (t *Telegram) sendCode(keyID int64, dc int, r *tg.AuthSendCodeRequest) (bin.Encoder, error) {
	if r.APIID <= 0 || r.APIHash == "" {
		return nil, rpcErr(400, "API_ID_INVALID")
	}
	phone := digits(r.PhoneNumber)
	a := t.accounts[phone]
	if a == nil && !t.noSignup[phone] {
		return nil, rpcErr(400, "PHONE_NUMBER_INVALID")
	}
	if a != nil && dc != 0 && a.DC != dc {
		return nil, rpcErr(303, fmt.Sprintf("PHONE_MIGRATE_%d", a.DC))
	}
	code := fmt.Sprintf("%05d", randInt64()%100000)
	hash := hex.EncodeToString(randBytes(8))
	t.logins[hash] = &login{phone: phone, code: code, key: keyID}
	t.codes[phone] = code
	var typ tg.AuthSentCodeTypeClass = &tg.AuthSentCodeTypeApp{Length: 5}
	if a != nil {
		switch a.CodeType {
		case "email":
			typ = &tg.AuthSentCodeTypeEmailCode{EmailPattern: "t***@example.org", Length: 5}
		case "setup_email":
			typ = &tg.AuthSentCodeTypeSetUpEmailRequired{}
		}
	}
	return &tg.AuthSentCode{Type: typ, PhoneCodeHash: hash}, nil
}

func (t *Telegram) signIn(keyID int64, k *keyState, r *tg.AuthSignInRequest) (bin.Encoder, error) {
	l := t.logins[r.PhoneCodeHash]
	if l == nil || l.expired || l.key != keyID {
		// A code is bound to the auth key that asked for it.
		return nil, rpcErr(400, "PHONE_CODE_EXPIRED")
	}
	if digits(r.PhoneNumber) != l.phone {
		return nil, rpcErr(400, "PHONE_NUMBER_INVALID")
	}
	a := t.accounts[l.phone]
	code := r.PhoneCode
	if v, ok := r.GetEmailVerification(); ok {
		ec, isCode := v.(*tg.EmailVerificationCode)
		if !isCode || a == nil || a.CodeType != "email" {
			return nil, rpcErr(400, "EMAIL_CODE_INVALID")
		}
		code = ec.Code
	} else if a != nil && a.CodeType == "email" {
		return nil, rpcErr(400, "PHONE_CODE_INVALID")
	}
	switch {
	case code == "":
		return nil, rpcErr(400, "PHONE_CODE_EMPTY")
	case code != l.code:
		return nil, rpcErr(400, "PHONE_CODE_INVALID")
	}
	delete(t.logins, r.PhoneCodeHash)
	if a == nil {
		return &tg.AuthAuthorizationSignUpRequired{}, nil
	}
	if a.password != nil {
		k.waitPwd = a
		return nil, rpcErr(401, "SESSION_PASSWORD_NEEDED")
	}
	k.user = a.User.ID
	return &tg.AuthAuthorization{User: t.userFor(a, a.User)}, nil
}

func (t *Telegram) getPassword(k *keyState) bin.Encoder {
	a := k.waitPwd
	if a == nil {
		a = t.accountOf(k)
	}
	p := &tg.AccountPassword{NewAlgo: &tg.PasswordKdfAlgoUnknown{}, NewSecureAlgo: &tg.SecurePasswordKdfAlgoUnknown{},
		SecureRandom: randBytes(256)}
	if a != nil && a.password != nil {
		c := a.password.challenge()
		k.srp = c
		p.HasPassword, p.CurrentAlgo, p.SRPB, p.SRPID = true, a.password.algo(), c.gb, c.id
	}
	return p
}

func (t *Telegram) checkPassword(k *keyState, r *tg.AuthCheckPasswordRequest) (bin.Encoder, error) {
	a := k.waitPwd
	if a == nil || a.password == nil {
		return nil, rpcErr(400, "PASSWORD_HASH_INVALID")
	}
	in, ok := r.Password.(*tg.InputCheckPasswordSRP)
	if !ok || k.srp == nil || in.SRPID != k.srp.id {
		return nil, rpcErr(400, "SRP_ID_INVALID")
	}
	if !a.password.check(k.srp, in.A, in.M1) {
		k.srp = nil
		return nil, rpcErr(400, "PASSWORD_HASH_INVALID")
	}
	k.waitPwd, k.srp, k.user = nil, nil, a.User.ID
	return &tg.AuthAuthorization{User: t.userFor(a, a.User)}, nil
}

// userFor is u as account a sees it.
func (t *Telegram) userFor(a *Account, u *tg.User) *tg.User {
	c := *u
	c.Self = u.ID == a.User.ID
	if !c.Self {
		c.Phone = ""
	}
	return &c
}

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
		case x.top().Date != y.top().Date:
			return y.top().Date - x.top().Date
		}
		return y.top().ID - x.top().ID
	})
	return ds
}

// inputKey is the dialog key an input peer names, checking its access hash; ok is false for an unknown peer.
func (t *Telegram) inputKey(a *Account, in tg.InputPeerClass) (peerKey, bool) {
	switch p := in.(type) {
	case *tg.InputPeerSelf:
		return peerKey{'u', a.User.ID}, true
	case *tg.InputPeerUser:
		u, ok := t.users[p.UserID]
		return peerKey{'u', p.UserID}, ok && u.AccessHash == p.AccessHash
	case *tg.InputPeerChat:
		_, ok := t.chats[p.ChatID]
		return peerKey{'g', p.ChatID}, ok
	case *tg.InputPeerChannel:
		c, ok := t.channels[p.ChannelID]
		return peerKey{'c', p.ChannelID}, ok && c.AccessHash == p.AccessHash
	}
	return peerKey{}, false
}

func (t *Telegram) dialogOf(a *Account, in tg.InputPeerClass) (*dialog, error) {
	k, ok := t.inputKey(a, in)
	if !ok {
		if k.kind == 'c' {
			return nil, rpcErr(400, "CHANNEL_INVALID")
		}
		return nil, rpcErr(400, "PEER_ID_INVALID")
	}
	d, ok := a.dialogs[k]
	if !ok {
		return nil, rpcErr(400, "PEER_ID_INVALID")
	}
	return d, nil
}

// entities are the users and chats messages and dialogs name.
func (t *Telegram) entities(a *Account, peers []tg.PeerClass) ([]tg.UserClass, []tg.ChatClass) {
	seen := map[peerKey]bool{}
	var users []tg.UserClass
	var chats []tg.ChatClass
	for _, p := range peers {
		if p == nil {
			continue
		}
		k := keyOf(p)
		if seen[k] {
			continue
		}
		seen[k] = true
		switch k.kind {
		case 'u':
			if u, ok := t.users[k.id]; ok {
				users = append(users, t.userFor(a, u))
			}
		case 'g':
			if c, ok := t.chats[k.id]; ok {
				cc := *c
				chats = append(chats, &cc)
			}
		case 'c':
			if c, ok := t.channels[k.id]; ok {
				cc := *c
				chats = append(chats, &cc)
			}
		}
	}
	return users, chats
}

func messagePeers(ms []*tg.Message) []tg.PeerClass {
	var ps []tg.PeerClass
	for _, m := range ms {
		ps = append(ps, m.PeerID, m.FromID, m.FwdFrom.FromID)
	}
	return ps
}

func asClasses(ms []*tg.Message) []tg.MessageClass {
	out := make([]tg.MessageClass, 0, len(ms))
	for _, m := range ms {
		c := *m
		out = append(out, &c)
	}
	return out
}

func (t *Telegram) getDialogs(a *Account, r *tg.MessagesGetDialogsRequest) bin.Encoder {
	ds := a.sorted()
	start := 0
	if r.OffsetPeer != nil {
		if k, ok := t.inputKey(a, r.OffsetPeer); ok {
			for i, d := range ds {
				if keyOf(d.peer) == k {
					start = i + 1
				}
			}
		}
	}
	limit := r.Limit
	if limit <= 0 {
		limit = 100
	}
	end := min(start+limit, len(ds))
	if start > end {
		start = end
	}
	page := ds[start:end]
	dialogs := make([]tg.DialogClass, 0, len(page))
	var tops []*tg.Message
	var peers []tg.PeerClass
	for _, d := range page {
		top := d.top()
		dialogs = append(dialogs, &tg.Dialog{Pinned: d.pinned, Peer: d.peer, TopMessage: top.ID, ReadInboxMaxID: d.readIn,
			ReadOutboxMaxID: top.ID, UnreadCount: d.unread()})
		tops = append(tops, top)
		peers = append(peers, d.peer)
	}
	users, chats := t.entities(a, append(peers, messagePeers(tops)...))
	if start == 0 && end == len(ds) {
		return &tg.MessagesDialogs{Dialogs: dialogs, Messages: asClasses(tops), Chats: chats, Users: users}
	}
	return &tg.MessagesDialogsSlice{Count: len(ds), Dialogs: dialogs, Messages: asClasses(tops), Chats: chats,
		Users: users}
}

// page is the messages of d, newest first, below offsetID (0: from the newest), matching keep, at most limit.
func page(ms []*tg.Message, offsetID, limit int, keep func(*tg.Message) bool) []*tg.Message {
	if limit <= 0 {
		limit = 20
	}
	var out []*tg.Message
	for i := len(ms) - 1; i >= 0 && len(out) < limit; i-- {
		m := ms[i]
		if offsetID > 0 && m.ID >= offsetID {
			continue
		}
		if keep == nil || keep(m) {
			out = append(out, m)
		}
	}
	return out
}

func (t *Telegram) messagesResult(a *Account, d *dialog, ms []*tg.Message, total int) bin.Encoder {
	users, chats := t.entities(a, append([]tg.PeerClass{d.peer}, messagePeers(ms)...))
	if _, ok := d.peer.(*tg.PeerChannel); ok {
		return &tg.MessagesChannelMessages{Pts: 1, Count: total, Messages: asClasses(ms), Chats: chats, Users: users}
	}
	if len(ms) == total {
		return &tg.MessagesMessages{Messages: asClasses(ms), Chats: chats, Users: users}
	}
	return &tg.MessagesMessagesSlice{Count: total, Messages: asClasses(ms), Chats: chats, Users: users}
}

func (t *Telegram) getHistory(a *Account, r *tg.MessagesGetHistoryRequest) (bin.Encoder, error) {
	d, err := t.dialogOf(a, r.Peer)
	if err != nil {
		return nil, err
	}
	ms := page(d.messages, r.OffsetID, r.Limit, nil)
	return t.messagesResult(a, d, ms, len(d.messages)), nil
}

func matches(q string) func(*tg.Message) bool {
	q = strings.ToLower(q)
	return func(m *tg.Message) bool { return q != "" && strings.Contains(strings.ToLower(m.Message), q) }
}

func (t *Telegram) search(a *Account, r *tg.MessagesSearchRequest) (bin.Encoder, error) {
	d, err := t.dialogOf(a, r.Peer)
	if err != nil {
		return nil, err
	}
	keep := matches(r.Q)
	total := 0
	for _, m := range d.messages {
		if keep(m) {
			total++
		}
	}
	ms := page(d.messages, r.OffsetID, r.Limit, keep)
	return t.messagesResult(a, d, ms, total), nil
}

func (t *Telegram) searchGlobal(a *Account, r *tg.MessagesSearchGlobalRequest) bin.Encoder {
	keep := matches(r.Q)
	var all []*tg.Message
	for _, d := range a.dialogs {
		for _, m := range d.messages {
			if keep(m) {
				all = append(all, m)
			}
		}
	}
	slices.SortFunc(all, func(x, y *tg.Message) int {
		if x.Date != y.Date {
			return y.Date - x.Date
		}
		return y.ID - x.ID
	})
	limit := r.Limit
	if limit <= 0 {
		limit = 20
	}
	ms := all[:min(limit, len(all))]
	users, chats := t.entities(a, messagePeers(ms))
	return &tg.MessagesMessagesSlice{Count: len(all), Messages: asClasses(ms), Chats: chats, Users: users}
}

func (t *Telegram) sendMessage(a *Account, r *tg.MessagesSendMessageRequest) (bin.Encoder, error) {
	d, err := t.dialogOf(a, r.Peer)
	if err != nil {
		return nil, err
	}
	switch {
	case r.Message == "":
		return nil, rpcErr(400, "MESSAGE_EMPTY")
	case utf8.RuneCountInString(r.Message) > 4096:
		return nil, rpcErr(400, "MESSAGE_TOO_LONG")
	case a.randomID[r.RandomID]:
		return nil, rpcErr(400, "RANDOM_ID_DUPLICATE")
	}
	if p, ok := d.peer.(*tg.PeerChannel); ok {
		c := t.channels[p.ChannelID]
		if c.Broadcast && !c.Creator && !c.AdminRights.PostMessages {
			return nil, rpcErr(403, "CHAT_WRITE_FORBIDDEN")
		}
	}
	a.randomID[r.RandomID] = true
	a.nextMsg++
	m := &tg.Message{ID: a.nextMsg, Out: true, PeerID: d.peer, FromID: &tg.PeerUser{UserID: a.User.ID},
		Date: int(t.now().Unix()), Message: r.Message}
	replyTo := 0
	if rt, ok := r.ReplyTo.(*tg.InputReplyToMessage); ok {
		replyTo = rt.ReplyToMsgID
		m.ReplyTo = &tg.MessageReplyHeader{ReplyToMsgID: replyTo}
	}
	d.messages = append(d.messages, m)
	t.sent = append(t.sent, Sent{Account: a.User.ID, Peer: d.peer, Text: r.Message, ReplyTo: replyTo})
	if _, ok := d.peer.(*tg.PeerUser); ok {
		return &tg.UpdateShortSentMessage{Out: true, ID: m.ID, Date: m.Date}, nil
	}
	users, chats := t.entities(a, []tg.PeerClass{d.peer, m.FromID})
	var upd tg.UpdateClass = &tg.UpdateNewMessage{Message: m, Pts: 1, PtsCount: 1}
	if _, ok := d.peer.(*tg.PeerChannel); ok {
		upd = &tg.UpdateNewChannelMessage{Message: m, Pts: 1, PtsCount: 1}
	}
	return &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateMessageID{ID: m.ID, RandomID: r.RandomID}, upd},
		Users: users, Chats: chats, Date: m.Date}, nil
}

func (d *dialog) markRead(maxID int) {
	top := d.top()
	if top == nil {
		return
	}
	if maxID <= 0 || maxID > top.ID {
		maxID = top.ID
	}
	d.readIn = max(d.readIn, maxID)
}

func (t *Telegram) readHistory(a *Account, r *tg.MessagesReadHistoryRequest) (bin.Encoder, error) {
	if _, ok := r.Peer.(*tg.InputPeerChannel); ok {
		return nil, rpcErr(400, "PEER_ID_INVALID")
	}
	d, err := t.dialogOf(a, r.Peer)
	if err != nil {
		return nil, err
	}
	d.markRead(r.MaxID)
	return &tg.MessagesAffectedMessages{Pts: 1, PtsCount: 1}, nil
}

func (t *Telegram) readChannel(a *Account, r *tg.ChannelsReadHistoryRequest) (bin.Encoder, error) {
	in, ok := r.Channel.(*tg.InputChannel)
	if !ok {
		return nil, rpcErr(400, "CHANNEL_INVALID")
	}
	d, err := t.dialogOf(a, &tg.InputPeerChannel{ChannelID: in.ChannelID, AccessHash: in.AccessHash})
	if err != nil {
		return nil, err
	}
	d.markRead(r.MaxID)
	return &tg.BoolTrue{}, nil
}
