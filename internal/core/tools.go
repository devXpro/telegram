package core

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gotd/td/telegram/message/peer"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Limits of the tools.
const (
	maxText       = 4096 // Telegram's longest message
	readDefault   = 30
	readMax       = 100
	searchDefault = 20
	searchMax     = 50
	chatsDefault  = 50
	chatsMax      = 200
	previewRunes  = 100
)

// ChatsQuery filters telegram_chats.
type ChatsQuery struct {
	UnreadOnly bool
	Kind       string // KindPerson, KindBot, KindGroup, KindChannel or ""
	Name       string // a part of the chat's name, any case
	Limit      int
}

// chatItem is one chat in the answer of telegram_chats.
type chatItem struct {
	chatRef
	Pinned bool     `json:"pinned,omitempty"`
	Unread int      `json:"unread,omitempty"`
	Last   *message `json:"last,omitempty"`
}

// Chats lists the person's chats, pinned first, then newest first, as JSON.
func (s *Service) Chats(ctx context.Context, c Caller, q ChatsQuery) (string, error) {
	switch q.Kind {
	case "", KindPerson, KindBot, KindGroup, KindChannel:
	default:
		return "", &Error{Code: "bad_kind", Words: "kind is person, bot, group or channel."}
	}
	limit := bound(q.Limit, chatsDefault, chatsMax)
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		list, err := s.chats(ctx, p, l, true)
		if err != nil {
			return "", err
		}
		name := strings.ToLower(strings.TrimSpace(q.Name))
		var match []*chat
		for _, ch := range list.order {
			if q.UnreadOnly && ch.unread == 0 || q.Kind != "" && ch.kind != q.Kind ||
				name != "" && !strings.Contains(strings.ToLower(ch.title), name) {
				continue
			}
			match = append(match, ch)
		}
		head := struct {
			Account  string `json:"account"`
			Order    string `json:"order"`
			Times    string `json:"times"`
			Listed   int    `json:"listed"`
			Matching int    `json:"matching"`
			Total    int    `json:"total"`
			Note     string `json:"note,omitempty"`
		}{Account: nameOr(l.self), Order: "pinned first, then newest first", Times: "Europe/Warsaw",
			Listed: min(len(match), limit), Matching: len(match), Total: len(list.order)}
		if list.more {
			head.Note = fmt.Sprintf("only the %d most recent chats are listed; telegram_search finds messages in "+
				"older ones", maxChats)
		}
		items := make([]chatItem, 0, head.Listed)
		for _, ch := range match[:head.Listed] {
			items = append(items, chatItem{chatRef: chatRef{Ref: ch.ref, Kind: ch.kind, Title: ch.title},
				Pinned: ch.pinned, Unread: ch.unread, Last: ch.last})
		}
		return listing(head, "chats", items), nil
	})
}

func nameOr(me self) string {
	if me.Name == "" {
		return "the connected account"
	}
	return me.Name
}

func bound(n, def, maxN int) int {
	switch {
	case n <= 0:
		return def
	case n > maxN:
		return maxN
	}
	return n
}

// result is the messages of a history or search answer, with their entities.
func result(r tg.MessagesMessagesClass) ([]tg.MessageClass, peer.Entities) {
	m, ok := r.AsModified()
	if !ok {
		return nil, peer.NewEntities(nil, nil, nil)
	}
	users, chats := tg.UserClassArray(m.GetUsers()), tg.ChatClassArray(m.GetChats())
	return m.GetMessages(), peer.NewEntities(users.UserToMap(), chats.ChatToMap(), chats.ChannelToMap())
}

// Read returns a chat's messages, oldest first: the latest limit, or the limit before message id before. Reading
// never marks anything read.
func (s *Service) Read(ctx context.Context, c Caller, ref string, before, limit int) (string, error) {
	limit = bound(limit, readDefault, readMax)
	if before < 0 {
		return "", &Error{Code: "bad_before", Words: "before is a message id from an earlier answer."}
	}
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		ch, err := s.chat(ctx, p, l, ref)
		if err != nil {
			return "", err
		}
		r, err := l.conn.API().MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: ch.peer, OffsetID: before,
			Limit: limit})
		if err != nil {
			return "", err
		}
		msgs, ent := result(r)
		head := struct {
			Chat       chatRef `json:"chat"`
			Order      string  `json:"order"`
			Times      string  `json:"times"`
			ReadStatus string  `json:"read_status"`
			Older      string  `json:"older,omitempty"`
		}{Chat: chatRef{Ref: ch.ref, Kind: ch.kind, Title: ch.title}, Order: "oldest first", Times: "Europe/Warsaw",
			ReadStatus: "unchanged: reading does not mark messages read"}
		items := make([]message, 0, len(msgs))
		oldest := 0
		for _, msg := range slices.Backward(msgs) {
			if m, ok := s.message(msg, ent, l.self); ok {
				items = append(items, m)
			}
			if id := msg.GetID(); oldest == 0 || id < oldest {
				oldest = id
			}
		}
		if len(msgs) == limit {
			head.Older = fmt.Sprintf("telegram_read with before=%d", oldest)
		}
		return listing(head, "messages", items), nil
	})
}

// Search finds messages with query in one chat (ref) or in all the person's chats (ref "").
func (s *Service) Search(ctx context.Context, c Caller, query, ref string, limit int) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", &Error{Code: "bad_query", Words: "Give the words to search for."}
	}
	limit = bound(limit, searchDefault, searchMax)
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		var (
			r   tg.MessagesMessagesClass
			err error
		)
		head := struct {
			In    string   `json:"in"`
			Chat  *chatRef `json:"chat,omitempty"`
			Order string   `json:"order"`
			Times string   `json:"times"`
		}{In: "all chats", Order: "newest first", Times: "Europe/Warsaw"}
		if ref != "" {
			ch, cerr := s.chat(ctx, p, l, ref)
			if cerr != nil {
				return "", cerr
			}
			head.In, head.Chat = "one chat", &chatRef{Ref: ch.ref, Kind: ch.kind, Title: ch.title}
			r, err = l.conn.API().MessagesSearch(ctx, &tg.MessagesSearchRequest{Peer: ch.peer, Q: query,
				Filter: &tg.InputMessagesFilterEmpty{}, Limit: limit})
		} else {
			r, err = l.conn.API().MessagesSearchGlobal(ctx, &tg.MessagesSearchGlobalRequest{Q: query,
				Filter: &tg.InputMessagesFilterEmpty{}, OffsetPeer: &tg.InputPeerEmpty{}, Limit: limit})
		}
		if err != nil {
			return "", err
		}
		msgs, ent := result(r)
		learn(p, l, msgs, ent)
		items := make([]message, 0, len(msgs))
		for _, msg := range msgs {
			m, ok := s.message(msg, ent, l.self)
			if !ok {
				continue
			}
			if ref == "" {
				if pm, isMsg := msg.(*tg.Message); isMsg {
					m.Chat = &chatRef{Ref: refOf(pm.PeerID), Title: peerName(ent, pm.PeerID, l.self)}
				}
			}
			items = append(items, m)
		}
		return listing(head, "messages", items), nil
	})
}

// draft is a message prepared for one person, sent only on their yes. In memory only.
type draft struct {
	id       string
	chat     *chat
	text     string
	replyTo  int
	randomID int64 // sent with the message: a send repeated after a lost answer is not doubled
	made     time.Time
}

func randomID() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return int64(binary.LittleEndian.Uint64(b[:]) >> 1) // 63 random bits: never negative
}

// Prepare makes a draft of a new message or a reply into one of the person's chats.
func (s *Service) Prepare(ctx context.Context, c Caller, ref, text string, replyTo int) (string, error) {
	switch {
	case strings.TrimSpace(text) == "":
		return "", &Error{Code: "empty", Words: "The message has no text."}
	case utf8.RuneCountInString(text) > maxText:
		return "", &Error{Code: "too_long", Words: fmt.Sprintf("A Telegram message has at most %d characters.", maxText)}
	case replyTo < 0:
		return "", &Error{Code: "bad_reply", Words: "reply_to is a message id from telegram_read."}
	}
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		ch, err := s.chat(ctx, p, l, ref)
		if err != nil {
			return "", err
		}
		if !ch.canPost {
			return "", &Error{Code: "cannot_post", Words: "You cannot post in the channel " + ch.title + "."}
		}
		d := &draft{id: "d_" + strings.ToLower(rand.Text()[:10]), chat: ch, text: text, replyTo: replyTo,
			randomID: randomID(), made: s.now()}
		p.mu.Lock()
		if len(p.drafts) >= maxDrafts {
			var oldest *draft
			for _, o := range p.drafts {
				if oldest == nil || o.made.Before(oldest.made) {
					oldest = o
				}
			}
			delete(p.drafts, oldest.id)
		}
		p.drafts[d.id] = d
		p.mu.Unlock()
		var b strings.Builder
		fmt.Fprintf(&b, "Draft %s, not sent.\nTo: %s (%s, %s)\n", d.id, ch.title, ch.kind, ch.ref)
		if replyTo > 0 {
			fmt.Fprintf(&b, "As a reply to message #%d\n", replyTo)
		}
		b.WriteString("Text:\n" + text + "\n\n")
		fmt.Fprintf(&b, "Show the person this recipient and text exactly, and call telegram_send_prepared with draft "+
			"%s only after they say yes. The draft expires in %d minutes.", d.id, int(s.cfg.DraftTTL.Minutes()))
		return b.String(), nil
	})
}

// takeDraft finds the person's draft id; a draft lives DraftTTL.
func (s *Service) takeDraft(p *person, id string) (*draft, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	d := p.drafts[id]
	if d != nil && s.now().Sub(d.made) >= s.cfg.DraftTTL {
		delete(p.drafts, id)
		d = nil
	}
	if d == nil {
		return nil, &Error{Code: "no_draft", Words: fmt.Sprintf("There is no draft %s: drafts live %d minutes and "+
			"are sent once. Prepare the message again with telegram_prepare_message.", id, int(s.cfg.DraftTTL.Minutes()))}
	}
	now := s.now()
	p.sends = recent(p.sends, now)
	if len(p.sends) >= s.cfg.SendsPerHour {
		wait := time.Hour - now.Sub(p.sends[0])
		return nil, &Error{Code: "send_limit", Words: fmt.Sprintf("%d messages were sent through the assistant in "+
			"the last hour, the most it sends. The next one can go in %d minutes.", s.cfg.SendsPerHour,
			int(wait.Minutes())+1)}
	}
	p.sends = append(p.sends, now)
	return d, nil
}

func (p *person) dropDraft(id string) {
	p.mu.Lock()
	delete(p.drafts, id)
	p.mu.Unlock()
}

// Send sends a draft the person said yes to.
func (s *Service) Send(ctx context.Context, c Caller, id string) (string, error) {
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		d, err := s.takeDraft(p, id)
		if err != nil {
			return "", err
		}
		req := &tg.MessagesSendMessageRequest{Peer: d.chat.peer, Message: d.text, RandomID: d.randomID}
		if d.replyTo > 0 {
			req.SetReplyTo(&tg.InputReplyToMessage{ReplyToMsgID: d.replyTo})
		}
		upd, err := l.conn.API().MessagesSendMessage(ctx, req)
		switch {
		case tgerr.Is(err, "RANDOM_ID_DUPLICATE"):
			p.dropDraft(id)
			return "Draft " + id + " was already sent to " + d.chat.title + ".", nil
		case err != nil:
			if rpc, ok := tgerr.As(err); ok && rpc.Code < 500 && rpc.Type != tgerr.ErrFloodWait {
				p.dropDraft(id) // Telegram refused this message for good
			}
			return "", err
		}
		p.dropDraft(id)
		msg := "Sent to " + d.chat.title + " (" + d.chat.ref + ")"
		if mid := sentID(upd, d.randomID); mid != 0 {
			msg += " as message #" + strconv.Itoa(mid)
		}
		return msg + ".", nil
	})
}

// sentID is the id of the message a send made, 0 when the answer does not say.
func sentID(u tg.UpdatesClass, rid int64) int {
	switch u := u.(type) {
	case *tg.UpdateShortSentMessage:
		return u.ID
	case *tg.Updates:
		for _, x := range u.Updates {
			if m, ok := x.(*tg.UpdateMessageID); ok && m.RandomID == rid {
				return m.ID
			}
		}
	}
	return 0
}

// MarkRead marks a chat read up to its last message: the senders see the read ticks.
func (s *Service) MarkRead(ctx context.Context, c Caller, ref string) (string, error) {
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		if _, err := s.chat(ctx, p, l, ref); err != nil {
			return "", err
		}
		list, err := s.chats(ctx, p, l, true) // the chat's last message now
		if err != nil {
			return "", err
		}
		ch := list.byRef[ref]
		if ch == nil {
			p.mu.Lock()
			ch = l.learned[ref]
			p.mu.Unlock()
		}
		if ch == nil {
			return "", &Error{Code: "unknown_chat", Words: "There is no chat " + ref + " among your chats."}
		}
		if in, ok := ch.peer.(*tg.InputPeerChannel); ok {
			_, err = l.conn.API().ChannelsReadHistory(ctx, &tg.ChannelsReadHistoryRequest{
				Channel: &tg.InputChannel{ChannelID: in.ChannelID, AccessHash: in.AccessHash}, MaxID: ch.top})
		} else {
			_, err = l.conn.API().MessagesReadHistory(ctx, &tg.MessagesReadHistoryRequest{Peer: ch.peer, MaxID: ch.top})
		}
		if err != nil {
			return "", err
		}
		return "Marked " + ch.title + " (" + ch.ref + ") read: the senders see their messages as read.", nil
	})
}
