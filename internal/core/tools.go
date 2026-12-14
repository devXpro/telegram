package core

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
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
		var (
			readOut int
			marks   string
		)
		if slices.ContainsFunc(page.Messages, func(m tglite.Message) bool { return m.Out }) {
			if readOut, marks, err = s.readMarks(ctx, l, ch); err != nil {
				return "", err
			}
		}
		head := struct {
			Chat       chatRef `json:"chat"`
			Order      string  `json:"order"`
			Times      string  `json:"times"`
			ReadStatus string  `json:"read_status"`
			ReadMarks  string  `json:"read_marks,omitempty"`
			Older      string  `json:"older,omitempty"`
		}{Chat: chatRef{Ref: ch.ref, Kind: ch.kind, Title: ch.title}, Order: "oldest first", Times: "Europe/Warsaw",
			ReadStatus: "unchanged: reading does not mark messages read", ReadMarks: marks}
		items := make([]message, 0, len(page.Messages))
		oldest := 0
		for _, msg := range slices.Backward(page.Messages) {
			if m, ok := s.message(msg, page.Entities, l.self); ok {
				if m.FromMe && marks != "" && msg.Kind == tglite.MessageRegular {
					read := msg.ID <= readOut
					m.Read = &read
				}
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
	// Topic is the forum topic to write into, its id from telegram_topics; 0 for none.
	Topic int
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
	topic     int    // the forum topic it goes into, 0 for none
	topicName string // its title, for the draft
	noPreview bool
	att       *attachment
	randomID  int64 // sent with the message: a send repeated after a lost answer is not doubled
	made      time.Time
	kind      draftKind
	// msg is the id of the message an edit or a deletion draft acts on (edit.go, delete.go).
	msg int
	// old is the edited message's text when the edit draft was made, invert its invert_media flag.
	old     string
	oldEdit time.Time // the message's edit date when the draft was made, zero if it was never edited
	invert  bool
	// everyone deletes for everyone (a deletion draft).
	everyone bool
	// from, fwd and dropAuthor are a forward draft's source chat, messages and copies-without-author flag.
	from       *chat
	fwd        []fwdItem
	dropAuthor bool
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
	case in.Topic < 0:
		return "", &Error{Code: "bad_topic", Words: "topic is a topic id from telegram_topics."}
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
			noPreview: in.NoPreview && att == nil, att: att, randomID: randomID(), made: s.now(), topic: in.Topic}
		if in.Topic > 0 {
			if d.topicName, err = s.openTopic(ctx, l, ch, in.Topic); err != nil {
				return "", err
			}
			if in.ReplyTo > 0 {
				m, _, err := s.inChat(ctx, l, ch, in.ReplyTo)
				if err != nil {
					return "", err
				}
				if m.TopicID() != in.Topic {
					return "", &Error{Code: "reply_elsewhere", Words: fmt.Sprintf("Message #%d is not in topic "+
						"#%d: reply to a message of the topic, or give the topic of the message replied to.",
						in.ReplyTo, in.Topic)}
				}
			}
		}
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

// Confirm is what telegram_send_prepared takes: a draft id and, copied verbatim from the draft's answer, what the
// person says yes to. The client's approval dialog of that call shows them; the send refuses unless they are the
// draft's. Its JSON form is the send's arguments as the draft's answer gives them.
type Confirm struct {
	Draft string `json:"draft"`
	// Chat is the recipient's ref, To their name as the draft shows it.
	Chat string `json:"chat"`
	To   string `json:"to"`
	// Topic is the forum topic as the draft gives it, 0 for none, TopicName its title as the draft shows it.
	Topic     int    `json:"topic,omitempty"`
	TopicName string `json:"topic_name,omitempty"`
	// Text is the text or caption as the draft shows it: an invisible character as ⟦U+…⟧, a literal ⟦ as ⟦U+27E6⟧.
	Text string `json:"text"`
	// Attachment is the attachment's identity (attachment.identity), "" for none.
	Attachment string `json:"attachment,omitempty"`
}

// confirm is the Confirm that sends d.
func (d *draft) confirm() Confirm {
	return Confirm{Draft: d.id, Chat: d.chat.ref, To: reveal(d.chat.title), Topic: d.topic,
		TopicName: reveal(d.topicName), Text: reveal(d.text), Attachment: d.att.identity()}
}

// sendArgs is d's Confirm as one line of JSON, the arguments of telegram_send_prepared.
func (d *draft) sendArgs() string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(d.confirm()) // strings only: it cannot fail
	return b.String()
}

// mismatch refuses a send whose arguments are not d's: the person said yes to what the call shows, so that is what
// must go out. Nil when they all match.
func (d *draft) mismatch(in Confirm) error {
	want := d.confirm()
	var bad []string
	for _, f := range []struct {
		name      string
		got, want string
	}{{"chat", in.Chat, want.Chat}, {"to", in.To, want.To},
		{"topic", strconv.Itoa(in.Topic), strconv.Itoa(want.Topic)}, {"topic_name", in.TopicName, want.TopicName},
		{"text", in.Text, want.Text},
		{"attachment", in.Attachment, want.Attachment}} {
		if f.got != f.want {
			bad = append(bad, f.name)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	verb := "is"
	if len(bad) > 1 {
		verb = "are"
	}
	words := fmt.Sprintf("Refused (mismatch): the %s of this call %s not draft %s's, so nothing was sent; the "+
		"draft stays. Copy chat, to, topic, text and attachment verbatim from the send arguments at the end of the draft's "+
		"answer, and send only what the person said yes to.", strings.Join(bad, ", "), verb, d.id)
	if in.Text != want.Text && in.Text == d.text {
		words += " The text was given with its raw characters: give it as the draft shows it, with its ⟦U+…⟧ escapes."
	}
	return &Error{Code: "mismatch", Words: words}
}

// draftText shows the person a draft: the recipient, the text and the attachment, exactly as they go out, and the
// send's arguments that carry them.
func (s *Service) draftText(d *draft) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Draft %s, not sent.\nTo: %s (%s, %s)\n", d.id, reveal(d.chat.title), d.chat.kind, d.chat.ref)
	b.WriteString(hiddenWarning("the recipient's name", d.chat.title))
	if d.topic > 0 {
		fmt.Fprintf(&b, "Into the forum topic #%d: %s\n", d.topic, reveal(d.topicName))
		b.WriteString(hiddenWarning("the topic's name", d.topicName))
	}
	if d.replyTo > 0 {
		fmt.Fprintf(&b, "As a reply to message #%d\n", d.replyTo)
	}
	if d.noPreview {
		b.WriteString("Link preview: off\n")
	}
	what := "recipient and text"
	if d.att != nil {
		what = "recipient, text and attachment"
		b.WriteString("Attachment: " + d.att.describe() + "\n")
		b.WriteString(d.att.warnings())
		b.WriteString(d.att.content())
		if d.text == "" {
			b.WriteString("Text: none, the attachment goes without a caption\n\n")
		} else {
			b.WriteString(hiddenWarning("the caption", d.text))
			b.WriteString("Text (the caption):\n" + reveal(d.text) + "\n\n")
		}
	} else {
		b.WriteString(hiddenWarning("the text", d.text))
		b.WriteString("Text:\n" + reveal(d.text) + "\n\n")
	}
	fmt.Fprintf(&b, "Show the person this %s exactly. Only after their yes, call telegram_send_prepared with these "+
		"arguments, copied verbatim (the text as shown here, with its ⟦U+…⟧ escapes); the draft expires in %d "+
		"minutes:\n%s", what, int(s.cfg.DraftTTL.Minutes()), d.sendArgs())
	return strings.TrimSuffix(b.String(), "\n")
}

// takeDraft finds the person's draft of a new message in.Draft and checks that the send's arguments are its own.
func (s *Service) takeDraft(p *person, in Confirm) (*draft, error) {
	d, _, err := s.take(p, in.Draft, kindMessage, func(d *draft) error { return d.mismatch(in) })
	return d, err
}

// draftKind is what a draft does once the person said yes: send a new message, edit, delete or forward.
type draftKind uint8

const (
	kindMessage draftKind = iota
	kindEdit
	kindDelete
	kindForward
)

// kindTools are the name of each kind of draft and the tools that prepare and apply it.
var kindTools = map[draftKind]struct{ name, prepare, apply string }{
	kindMessage: {"new message", "telegram_prepare_message", "telegram_send_prepared"},
	kindEdit:    {"edit", "telegram_prepare_edit", "telegram_edit_prepared"},
	kindDelete:  {"deletion", "telegram_prepare_delete", "telegram_delete_prepared"},
	kindForward: {"forward", "telegram_prepare_forward", "telegram_forward_prepared"},
}

// article is name with "a" or "an" before it.
func article(name string) string {
	if strings.IndexByte("aeiou", name[0]) >= 0 {
		return "an " + name
	}
	return "a " + name
}

// take finds the person's draft id of kind and checks it with mismatch; a draft lives DraftTTL. Sends, edits,
// deletions and forwards share the hourly limit: at is the send counted, for refund. A refusal leaves the draft as it
// is and counts nothing.
func (s *Service) take(p *person, id string, kind draftKind, mismatch func(*draft) error) (d *draft, at time.Time, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	d = p.drafts[id]
	if d != nil && s.now().Sub(d.made) >= s.cfg.DraftTTL {
		delete(p.drafts, id)
		d = nil
	}
	want := kindTools[kind]
	switch {
	case d == nil:
		return nil, at, &Error{Code: "no_draft", Words: fmt.Sprintf("There is no %s draft %s: drafts live %d minutes "+
			"and are used once. Prepare it again with %s.", want.name, id, int(s.cfg.DraftTTL.Minutes()), want.prepare)}
	case d.kind != kind:
		got := kindTools[d.kind]
		return nil, at, &Error{Code: "wrong_draft", Words: fmt.Sprintf("Draft %s is %s draft, not %s draft: "+
			"nothing was done. Use %s for it, after the person's yes.", id, article(got.name), article(want.name),
			got.apply)}
	}
	if err := mismatch(d); err != nil {
		return nil, at, err
	}
	now := s.now()
	p.sends = recent(p.sends, now)
	if len(p.sends) >= s.cfg.SendsPerHour {
		wait := time.Hour - now.Sub(p.sends[0])
		return nil, at, &Error{Code: "send_limit", Words: fmt.Sprintf("%d messages were sent or edited through the "+
			"assistant in the last hour, the most it allows. The next one can go in %d minutes.", s.cfg.SendsPerHour,
			int(wait.Minutes())+1)}
	}
	p.sends = append(p.sends, now)
	return d, now, nil
}

// refund gives back the send counted at at: the call did not reach Telegram.
func (p *person) refund(at time.Time) {
	p.mu.Lock()
	p.sends = forget(p.sends, at)
	p.mu.Unlock()
}

func (p *person) dropDraft(id string) {
	p.mu.Lock()
	delete(p.drafts, id)
	p.mu.Unlock()
}

// Send sends a draft the person said yes to: its text, its attachment, once (its random id); only when the call's
// recipient, text and attachment are the draft's (in).
func (s *Service) Send(ctx context.Context, c Caller, in Confirm) (string, error) {
	id := in.Draft
	timeout := callTimeout
	if p := s.peek(c); p != nil {
		p.mu.Lock()
		if d := p.drafts[id]; d != nil && d.att != nil {
			timeout = fileTimeout
		}
		p.mu.Unlock()
	}
	return run(ctx, s, c, timeout, func(ctx context.Context, p *person, l *live) (string, error) {
		d, err := s.takeDraft(p, in)
		if err != nil {
			return "", err
		}
		if err := s.sendTurn(ctx, p, d.chat.peer); err != nil {
			return "", err
		}
		out := tglite.Outgoing{Text: d.text, ReplyTo: d.replyTo, Topic: d.topic, NoPreview: d.noPreview,
			RandomID: d.randomID}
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
