package core

import (
	"context"

	"github.com/devXpro/telegram/pkg/tglite"
)

// Chat kinds as the tools show them.
const (
	KindPerson  = "person"
	KindBot     = "bot"
	KindGroup   = "group"
	KindChannel = "channel"
)

// maxChats bounds the chat list the module loads: the person's most recent chats.
const maxChats = 500

// chat is one of the person's dialogs, as the tools show it and address it. Immutable once made.
type chat struct {
	ref     string // u<id>, g<id> or c<id>: stable, from telegram_chats
	kind    string
	title   string
	peer    tglite.Peer // with the access hash of the person's account
	unread  int
	top     int // the id of the chat's last message
	pinned  bool
	canPost bool     // false for a channel the person may not post in
	last    *message // the last message, its text clipped
}

// chatList is the person's chats as Telegram lists them: pinned first, then by their last message.
type chatList struct {
	order []*chat
	byRef map[string]*chat
	more  bool // the list stops at maxChats
}

// reachable reports whether the module can address peer: a basic group, the person's own account, or a user or
// channel the answer gave a usable access hash.
func reachable(peer tglite.Peer, me self) bool {
	return peer.Kind == tglite.PeerChat || peer.AccessHash != 0 || peer.Kind == tglite.PeerUser && peer.ID == me.ID
}

// chatOf makes the chat of a dialog, nil for one the module cannot address.
func (s *Service) chatOf(d tglite.Dialog, ent tglite.Entities, me self) *chat {
	if d.Peer.IsZero() || !reachable(d.Peer, me) {
		return nil
	}
	ch := &chat{ref: d.Peer.Ref(), peer: d.Peer, unread: d.UnreadCount, top: d.TopMessage, pinned: d.Pinned,
		canPost: true}
	if d.UnreadMark && ch.unread == 0 {
		ch.unread = 1
	}
	describe(ch, d.Peer, ent, me)
	if d.Last != nil && d.Last.Kind == tglite.MessageRegular {
		if last, ok := s.message(*d.Last, ent, me); ok {
			last.Text = clip(last.Text, previewRunes)
			ch.last = &last
		}
	}
	return ch
}

// describe sets the kind and title of ch, a chat with peer p.
func describe(ch *chat, p tglite.Peer, ent tglite.Entities, me self) {
	ch.title = peerName(ent, p, me)
	switch p.Kind {
	case tglite.PeerUser:
		ch.kind = KindPerson
		if p.ID == me.ID {
			ch.title = "Saved Messages"
		} else if u, ok := ent.User(p.ID); ok && u.Bot {
			ch.kind = KindBot
		}
	case tglite.PeerChat:
		ch.kind = KindGroup
	case tglite.PeerChannel:
		ch.kind = KindGroup
		if c, ok := ent.Channel(p.ID); ok && c.Broadcast {
			ch.kind = KindChannel
			ch.canPost = c.CanPost()
		}
	}
}

// loadChats reads the person's chat list from Telegram (messages.getDialogs, 100 at a time, up to maxChats).
func (s *Service) loadChats(ctx context.Context, l *live) (*chatList, error) {
	dl, err := l.msgr.ListDialogs(ctx, maxChats)
	if err != nil {
		return nil, err
	}
	list := &chatList{byRef: map[string]*chat{}, more: dl.More}
	for _, d := range dl.Dialogs {
		ch := s.chatOf(d, dl.Entities, l.self)
		if ch == nil || list.byRef[ch.ref] != nil {
			continue
		}
		list.byRef[ch.ref] = ch
		list.order = append(list.order, ch)
	}
	return list, nil
}

// chats returns the person's chat list: loaded from Telegram when fresh is set or none is loaded yet.
func (s *Service) chats(ctx context.Context, p *person, l *live, fresh bool) (*chatList, error) {
	p.mu.Lock()
	list := l.chats
	p.mu.Unlock()
	if list != nil && !fresh {
		return list, nil
	}
	list, err := s.loadChats(ctx, l)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	l.chats = list
	p.mu.Unlock()
	return list, nil
}

// chat finds the chat ref among the person's chats: their chat list, or the chats their searches met.
func (s *Service) chat(ctx context.Context, p *person, l *live, ref string) (*chat, error) {
	if _, err := tglite.ParseRef(ref); err != nil {
		return nil, &Error{Code: "bad_chat", Words: "A chat is named by its ref from telegram_chats, like u123, g45 or c678."}
	}
	list, err := s.chats(ctx, p, l, false)
	if err != nil {
		return nil, err
	}
	if ch := list.byRef[ref]; ch != nil {
		return ch, nil
	}
	p.mu.Lock()
	ch := l.learned[ref]
	p.mu.Unlock()
	if ch != nil {
		return ch, nil
	}
	// The list may be older than the chat: read it again once.
	if list, err = s.chats(ctx, p, l, true); err != nil {
		return nil, err
	}
	if ch := list.byRef[ref]; ch != nil {
		return ch, nil
	}
	return nil, &Error{Code: "unknown_chat", Words: "There is no chat " + ref + " among your chats. List them with " +
		"telegram_chats and use a ref it shows."}
}

// learn keeps the chats of search results that the chat list does not have (older chats, archived ones), so their
// refs work in the other tools. Only chats the person is in reach a search.
func learn(p *person, l *live, msgs []tglite.Message, ent tglite.Entities) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range msgs {
		if m.Kind != tglite.MessageRegular || m.Peer.IsZero() || !reachable(m.Peer, l.self) {
			continue
		}
		ref := m.Peer.Ref()
		if l.chats != nil && l.chats.byRef[ref] != nil || l.learned[ref] != nil {
			continue
		}
		ch := &chat{ref: ref, peer: m.Peer, canPost: true}
		describe(ch, m.Peer, ent, l.self)
		if l.learned == nil {
			l.learned = map[string]*chat{}
		}
		l.learned[ref] = ch
	}
}
