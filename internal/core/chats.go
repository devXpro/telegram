package core

import (
	"context"
	"regexp"

	"github.com/gotd/td/telegram/message/peer"
	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"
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

var reRef = regexp.MustCompile(`^[ugc][0-9]{1,20}$`)

// chat is one of the person's dialogs, as the tools show it and address it. Immutable once made.
type chat struct {
	ref     string // u<id>, g<id> or c<id>: stable, from telegram_chats
	kind    string
	title   string
	peer    tg.InputPeerClass // with the access hash of the person's account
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

// chatOf makes the chat of a dialog, nil for one the module cannot address (a folder, a forbidden chat).
func (s *Service) chatOf(e dialogs.Elem, me self) *chat {
	d, ok := e.Dialog.(*tg.Dialog)
	if !ok {
		return nil
	}
	if _, empty := e.Peer.(*tg.InputPeerEmpty); empty || e.Peer == nil {
		return nil
	}
	ch := &chat{ref: refOf(d.Peer), peer: e.Peer, unread: d.UnreadCount, top: d.TopMessage, pinned: d.Pinned,
		canPost: true}
	if d.UnreadMark && ch.unread == 0 {
		ch.unread = 1
	}
	describe(ch, d.Peer, e.Entities, me)
	if m, ok := e.Last.(*tg.Message); ok {
		if last, ok := s.message(m, e.Entities, me); ok {
			last.Text = clip(last.Text, previewRunes)
			ch.last = &last
		}
	}
	return ch
}

// describe sets the kind and title of ch, a chat with peer p.
func describe(ch *chat, p tg.PeerClass, ent peer.Entities, me self) {
	ch.title = peerName(ent, p, me)
	switch p := p.(type) {
	case *tg.PeerUser:
		ch.kind = KindPerson
		if p.UserID == me.ID {
			ch.title = "Saved Messages"
		} else if u, ok := ent.User(p.UserID); ok && u.Bot {
			ch.kind = KindBot
		}
	case *tg.PeerChat:
		ch.kind = KindGroup
	case *tg.PeerChannel:
		ch.kind = KindGroup
		if c, ok := ent.Channel(p.ChannelID); ok && c.Broadcast {
			ch.kind = KindChannel
			ch.canPost = c.Creator || c.AdminRights.PostMessages
		}
	}
}

// loadChats reads the person's chat list from Telegram (messages.getDialogs, 100 at a time, up to maxChats).
func (s *Service) loadChats(ctx context.Context, l *live) (*chatList, error) {
	it := dialogs.NewQueryBuilder(l.conn.API()).GetDialogs().BatchSize(100).Iter()
	list := &chatList{byRef: map[string]*chat{}}
	for it.Next(ctx) {
		if len(list.order) == maxChats {
			list.more = true
			break
		}
		ch := s.chatOf(it.Value(), l.self)
		if ch == nil || list.byRef[ch.ref] != nil {
			continue
		}
		list.byRef[ch.ref] = ch
		list.order = append(list.order, ch)
	}
	if err := it.Err(); err != nil {
		return nil, err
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
	if !reRef.MatchString(ref) {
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
func learn(p *person, l *live, msgs []tg.MessageClass, ent peer.Entities) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, msg := range msgs {
		m, ok := msg.(*tg.Message)
		if !ok {
			continue
		}
		ref := refOf(m.PeerID)
		if ref == "" || l.chats != nil && l.chats.byRef[ref] != nil || l.learned[ref] != nil {
			continue
		}
		in, err := ent.ExtractPeer(m.PeerID)
		if err != nil {
			continue
		}
		ch := &chat{ref: ref, peer: in, canPost: true}
		describe(ch, m.PeerID, ent, l.self)
		if l.learned == nil {
			l.learned = map[string]*chat{}
		}
		l.learned[ref] = ch
	}
}
