package tglite

import (
	"context"
	"errors"
	"time"

	"github.com/devXpro/telegram/pkg/tl"
)

// chatProtectedTTL is how long ChatProtected trusts what Telegram said of a private chat.
const chatProtectedTTL = time.Minute

// protection is what ChatProtected read of a private chat, and when.
type protection struct {
	on bool
	at time.Time
}

// ChatProtected reports whether a private chat restricts saving content. Telegram keeps that setting of a private
// chat in the other user's full profile (users.getFullUser: userFull.noforwards_my_enabled, turned on by the person,
// or noforwards_peer_enabled, turned on by the other side), not on the chat's messages, so Message.Protected cannot
// show it. Every message of such a chat is protected, as TDLib treats it (get_message_has_protected_content). The
// answer is cached for a minute per peer.
//
// A group's or channel's own flag comes with every answer that holds its messages (Message.Protected): for those,
// and for the person's own chat (Saved Messages), ChatProtected answers false without a request.
func (m *Messenger) ChatProtected(ctx context.Context, peer Peer) (bool, error) {
	if peer.Kind != PeerUser || peer.ID == m.peers.Self() && peer.ID != 0 {
		return false, nil
	}
	key := peer.Key()
	now := m.now()
	m.protMu.Lock()
	if p, ok := m.prot[key]; ok && now.Sub(p.at) < chatProtectedTTL && !now.Before(p.at) {
		m.protMu.Unlock()
		return p.on, nil
	}
	m.protMu.Unlock()

	in, err := m.peers.InputUser(ctx, peer)
	if err != nil {
		return false, err
	}
	v, err := m.call(ctx, "users.getFullUser", tl.F("id", in))
	if err != nil {
		return false, err
	}
	o, _ := v.(*tl.Object)
	full := objOf(o, "full_user")
	if !o.Is("users.userFull") || !full.Is("userFull") {
		return false, errors.New("tglite: users.getFullUser returned no userFull")
	}
	m.learn(ctx, entitiesOfAnswer(o), nil)
	on := flag(full, "noforwards_my_enabled") || flag(full, "noforwards_peer_enabled")
	m.protMu.Lock()
	if m.prot == nil {
		m.prot = map[Peer]protection{}
	}
	for k, p := range m.prot { // keep the cache small: drop what expired
		if now.Sub(p.at) >= chatProtectedTTL {
			delete(m.prot, k)
		}
	}
	m.prot[key] = protection{on: on, at: now}
	m.protMu.Unlock()
	return on, nil
}

// MediaProtected reports whether md may not be downloaded or sent on: its message, or its group or channel,
// restricts saving content (md.Protected), or its private chat does (ChatProtected). Callers check it before a
// Download; Send checks it itself for a re-send.
func (m *Messenger) MediaProtected(ctx context.Context, md *Media) (bool, error) {
	if md.Protected {
		return true, nil
	}
	return m.ChatProtected(ctx, md.Peer)
}
