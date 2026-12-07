package core

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gotd/td/tgerr"

	"github.com/devXpro/telegram/pkg/tglite"
)

// Limits of the tools.
const (
	maxText       = 4096 // Telegram's longest message
	maxCaption    = 1024 // Telegram's longest caption of a photo or file (caption_length_limit_default)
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
		page, err := l.msgr.History(ctx, ch.peer, tglite.HistoryQuery{OffsetID: before, Limit: limit})
		if err != nil {
			return "", err
		}
		s.markProtected(ctx, l, ch.peer, page.Messages)
		head := struct {
			Chat       chatRef `json:"chat"`
			Order      string  `json:"order"`
			Times      string  `json:"times"`
			ReadStatus string  `json:"read_status"`
			Older      string  `json:"older,omitempty"`
		}{Chat: chatRef{Ref: ch.ref, Kind: ch.kind, Title: ch.title}, Order: "oldest first", Times: "Europe/Warsaw",
			ReadStatus: "unchanged: reading does not mark messages read"}
		items := make([]message, 0, len(page.Messages))
		oldest := 0
		for _, msg := range slices.Backward(page.Messages) {
			if m, ok := s.message(msg, page.Entities, l.self); ok {
				items = append(items, m)
			}
			if oldest == 0 || msg.ID < oldest {
				oldest = msg.ID
			}
		}
		if len(page.Messages) == limit {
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
		head := struct {
			In    string   `json:"in"`
			Chat  *chatRef `json:"chat,omitempty"`
			Order string   `json:"order"`
			Times string   `json:"times"`
		}{In: "all chats", Order: "newest first", Times: "Europe/Warsaw"}
		q := tglite.SearchQuery{Query: query, Limit: limit}
		if ref != "" {
			ch, err := s.chat(ctx, p, l, ref)
			if err != nil {
				return "", err
			}
			head.In, head.Chat = "one chat", &chatRef{Ref: ch.ref, Kind: ch.kind, Title: ch.title}
			q.Peer = ch.peer
		}
		page, err := l.msgr.Search(ctx, q)
		if err != nil {
			return "", err
		}
		if ref != "" { // a search of all chats leaves it to telegram_media and media_ref, which always ask
			s.markProtected(ctx, l, q.Peer, page.Messages)
		}
		learn(p, l, page.Messages, page.Entities)
		items := make([]message, 0, len(page.Messages))
		for _, msg := range page.Messages {
			m, ok := s.message(msg, page.Entities, l.self)
			if !ok {
				continue
			}
			if ref == "" && msg.Kind == tglite.MessageRegular {
				m.Chat = &chatRef{Ref: msg.Peer.Ref(), Title: peerName(page.Entities, msg.Peer, l.self)}
			}
			items = append(items, m)
		}
		return listing(head, "messages", items), nil
	})
}

// Draft is a message to prepare: telegram_prepare_message.
type Draft struct {
	Chat    string // the chat's ref
	Text    string // the message, or the attachment's caption
	ReplyTo int
	// NoPreview sends a text without a link preview (link_preview false).
	NoPreview bool
	// Attach is the attachment, nil for none.
	Attach *Attach
}

// draft is a message prepared for one person, sent only on their yes. In memory only, with its attachment.
type draft struct {
	id        string
	chat      *chat
	text      string
	replyTo   int
	noPreview bool
	att       *attachment
	randomID  int64 // sent with the message: a send repeated after a lost answer is not doubled
	made      time.Time
}

func randomID() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return int64(binary.LittleEndian.Uint64(b[:]) >> 1) // 63 random bits: never negative
}

// Prepare makes a draft of a new message or a reply, with an attachment or not, into one of the person's chats.
func (s *Service) Prepare(ctx context.Context, c Caller, in Draft) (string, error) {
	text := in.Text
	limit, what := maxText, "A Telegram message"
	if in.Attach != nil {
		limit, what = maxCaption, "The caption of a photo or file"
	}
	switch {
	case in.Attach == nil && strings.TrimSpace(text) == "":
		return "", &Error{Code: "empty", Words: "The message has no text."}
	case utf8.RuneCountInString(text) > limit:
		return "", &Error{Code: "too_long", Words: fmt.Sprintf("%s has at most %d characters.", what, limit)}
	case in.ReplyTo < 0:
		return "", &Error{Code: "bad_reply", Words: "reply_to is a message id from telegram_read."}
	case hasTags(text):
		return "", tagsRefused("The text")
	}
	att, err := s.checkAttach(in.Attach)
	if err != nil {
		return "", err
	}
	return s.call(ctx, c, func(ctx context.Context, p *person, l *live) (string, error) {
		ch, err := s.chat(ctx, p, l, in.Chat)
		if err != nil {
			return "", err
		}
		if !ch.canPost {
			return "", &Error{Code: "cannot_post", Words: "You cannot post in the channel " + ch.title + "."}
		}
		if att != nil && att.kind == attachMediaRef {
			if err := s.resolveSource(ctx, p, l, att); err != nil {
				return "", err
			}
		}
		d := &draft{id: "d_" + strings.ToLower(rand.Text()[:10]), chat: ch, text: text, replyTo: in.ReplyTo,
			noPreview: in.NoPreview && att == nil, att: att, randomID: randomID(), made: s.now()}
		p.keepDraft(d)
		return s.draftText(d), nil
	})
}

// keepDraft keeps d among p's drafts: the oldest goes first beyond maxDrafts, and beyond maxFileDrafts drafts that
// hold a file's bytes.
func (p *person) keepDraft(d *draft) {
	p.mu.Lock()
	defer p.mu.Unlock()
	oldest := func(match func(*draft) bool) *draft {
		var o *draft
		for _, x := range p.drafts {
			if match(x) && (o == nil || x.made.Before(o.made)) {
				o = x
			}
		}
		return o
	}
	if d.att.holdsBytes() {
		files := 0
		for _, x := range p.drafts {
			if x.att.holdsBytes() {
				files++
			}
		}
		if files >= maxFileDrafts {
			delete(p.drafts, oldest(func(x *draft) bool { return x.att.holdsBytes() }).id)
		}
	}
	if len(p.drafts) >= maxDrafts {
		delete(p.drafts, oldest(func(*draft) bool { return true }).id)
	}
	p.drafts[d.id] = d
}

// draftText shows the person a draft: the recipient, the text and the attachment, exactly as they go out.
func (s *Service) draftText(d *draft) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Draft %s, not sent.\nTo: %s (%s, %s)\n", d.id, d.chat.title, d.chat.kind, d.chat.ref)
	if d.replyTo > 0 {
		fmt.Fprintf(&b, "As a reply to message #%d\n", d.replyTo)
	}
	if d.noPreview {
		b.WriteString("Link preview: off\n")
	}
	if d.att != nil {
		b.WriteString("Attachment: " + d.att.describe() + "\n")
		b.WriteString(d.att.warnings())
		if d.text == "" {
			b.WriteString("Text: none, the attachment goes without a caption\n\n")
		} else {
			b.WriteString(hiddenWarning("the caption", d.text))
			b.WriteString("Text (the caption):\n" + reveal(d.text) + "\n\n")
		}
		fmt.Fprintf(&b, "Show the person this recipient, text and attachment exactly, and call "+
			"telegram_send_prepared with draft %s only after they say yes. The draft expires in %d minutes.", d.id,
			int(s.cfg.DraftTTL.Minutes()))
		return b.String()
	}
	b.WriteString(hiddenWarning("the text", d.text))
	b.WriteString("Text:\n" + reveal(d.text) + "\n\n")
	fmt.Fprintf(&b, "Show the person this recipient and text exactly, and call telegram_send_prepared with draft "+
		"%s only after they say yes. The draft expires in %d minutes.", d.id, int(s.cfg.DraftTTL.Minutes()))
	return b.String()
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

// Send sends a draft the person said yes to: its text, its attachment, once (its random id).
func (s *Service) Send(ctx context.Context, c Caller, id string) (string, error) {
	timeout := callTimeout
	if p := s.peek(c); p != nil {
		p.mu.Lock()
		if d := p.drafts[id]; d != nil && d.att != nil {
			timeout = fileTimeout
		}
		p.mu.Unlock()
	}
	return run(ctx, s, c, timeout, func(ctx context.Context, p *person, l *live) (string, error) {
		d, err := s.takeDraft(p, id)
		if err != nil {
			return "", err
		}
		if err := s.sendTurn(ctx, p, d.chat.peer); err != nil {
			return "", err
		}
		out := tglite.Outgoing{Text: d.text, ReplyTo: d.replyTo, NoPreview: d.noPreview, RandomID: d.randomID}
		var sent tglite.Sent
		if d.att != nil {
			sent, err = s.sendAttached(ctx, p, l, d, out)
		} else {
			sent, err = l.msgr.Send(ctx, d.chat.peer, out)
		}
		switch {
		case err == nil && sent.AlreadySent:
			p.dropDraft(id)
			return "Draft " + id + " was already sent to " + d.chat.title + ".", nil
		case err != nil:
			if final(err) {
				p.dropDraft(id) // this message will not go through as it is
			}
			return "", err
		}
		p.dropDraft(id)
		msg := "Sent to " + d.chat.title + " (" + d.chat.ref + ")"
		if sent.ID != 0 {
			msg += " as message #" + strconv.Itoa(sent.ID)
		}
		return msg + ".", nil
	})
}

// final reports whether a send's error is for good: Telegram refused the message (not a flood wait, not its own
// failure), or the module refused what it would send. Other errors leave the draft for another try.
func final(err error) bool {
	var (
		e     *Error
		flood *tglite.FloodWaitError
	)
	switch {
	case errors.As(err, &e), errors.Is(err, tglite.ErrProtectedContent), errors.Is(err, tglite.ErrResendSource):
		return true
	case errors.As(err, &flood):
		return false
	}
	rpc, ok := tgerr.As(err)
	return ok && rpc.Code < 500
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
		if err := l.msgr.MarkRead(ctx, ch.peer, ch.top); err != nil {
			return "", err
		}
		return "Marked " + ch.title + " (" + ch.ref + ") read: the senders see their messages as read.", nil
	})
}
