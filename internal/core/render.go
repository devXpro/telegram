package core

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devXpro/telegram/pkg/tglite"
)

// oneLine makes a name written by others (a user's or a chat's name, a forward's author) safe for one line of an
// answer: line breaks (CR, LF, CR LF, VT, FF, NEL, U+2028, U+2029) become "⏎", a tab a space, and every other
// control character is dropped. Text that may hold lines (messages, captions, polls, file names) is only ever
// answered inside JSON strings.
func oneLine(s string) string {
	var b strings.Builder
	cr := false
	for _, r := range s {
		switch {
		case r == '\n' && cr: // the LF of a CR LF
		case r == '\r', r == '\n', r == '\v', r == '\f', r == '\u0085', r == '\u2028', r == '\u2029':
			b.WriteString("⏎")
		case r == '\t':
			b.WriteByte(' ')
		case unicode.IsControl(r):
		default:
			b.WriteRune(r)
		}
		cr = r == '\r'
	}
	return b.String()
}

// userName is how a user is named in answers.
func userName(u *tglite.User) string {
	n := strings.TrimSpace(oneLine(u.FirstName + " " + u.LastName))
	switch {
	case n != "":
		return n
	case u.Username != "":
		return "@" + oneLine(u.Username)
	case u.Deleted:
		return "Deleted account"
	}
	return "user " + strconv.FormatInt(u.ID, 10)
}

// peerName names a peer from the entities of an answer: "You" for the person.
func peerName(ent tglite.Entities, p tglite.Peer, me self) string {
	switch p.Kind {
	case tglite.PeerUser:
		if p.ID == me.ID {
			return "You"
		}
		if u, ok := ent.User(p.ID); ok {
			return userName(u)
		}
		return "user " + strconv.FormatInt(p.ID, 10)
	case tglite.PeerChat:
		if ch, ok := ent.Chat(p.ID); ok {
			return oneLine(ch.Title)
		}
		return "group " + strconv.FormatInt(p.ID, 10)
	case tglite.PeerChannel:
		if ch, ok := ent.Channel(p.ID); ok {
			return oneLine(ch.Title)
		}
		return "channel " + strconv.FormatInt(p.ID, 10)
	}
	return "someone"
}

// isMe reports whether p is the person's own account.
func isMe(p tglite.Peer, me self) bool { return p.Kind == tglite.PeerUser && p.ID == me.ID }

// clock is a message time in Europe/Warsaw.
func (s *Service) clock(t time.Time) string {
	if t.IsZero() {
		t = time.Unix(0, 0)
	}
	return t.In(s.warsaw).Format("2006-01-02 15:04")
}

// message is one message in the JSON answers. Its strings, but the time, the refs and the kinds, are written by
// others: from (a display name anyone can choose), forwarded_from, text, and the media's name, question and answers.
// Only from_me marks the person's own messages.
type message struct {
	ID        int      `json:"id"`
	Time      string   `json:"time"`
	Chat      *chatRef `json:"chat,omitempty"` // in a search of all chats
	FromMe    bool     `json:"from_me,omitempty"`
	From      string   `json:"from,omitempty"`
	FromRef   string   `json:"from_ref,omitempty"`
	Forwarded string   `json:"forwarded_from,omitempty"`
	ReplyTo   int      `json:"reply_to,omitempty"`
	Topic     int      `json:"topic,omitempty"` // the forum topic it is in (telegram_topics)
	Edited    bool     `json:"edited,omitempty"`
	Action    string   `json:"action,omitempty"` // a service message: "chat add user"
	Media     *media   `json:"media,omitempty"`
	Text      string   `json:"text,omitempty"`
	// Read is set on the person's own messages in telegram_read: the other side read it (in a group: someone did).
	Read *bool `json:"read,omitempty"`
	// Reactions are the reactions on the message.
	Reactions []reactionOut `json:"reactions,omitempty"`
}

// reactionOut is one reaction on a message: its emoji (or "custom emoji", "paid"), how many chose it, and whether
// the person did.
type reactionOut struct {
	Emoji string `json:"emoji"`
	Count int    `json:"count"`
	Mine  bool   `json:"mine,omitempty"`
}

// reactionsOf maps a message's reactions for the answers.
func reactionsOf(rs []tglite.Reaction) []reactionOut {
	var out []reactionOut
	for _, r := range rs {
		e := r.Emoji
		switch r.Kind {
		case "custom":
			e = "custom emoji"
		case "paid":
			e = "paid (Stars)"
		}
		out = append(out, reactionOut{Emoji: e, Count: r.Count, Mine: r.Mine})
	}
	return out
}

// chatRef names a chat in an answer.
type chatRef struct {
	Ref   string `json:"ref"`
	Kind  string `json:"kind,omitempty"`
	Title string `json:"title"`
}

// media is a message's media in the answers. The fields of v1.0.0 (type, name, question, answers) keep their order;
// the file fields are there only for media with a file, so the other media answer as before.
type media struct {
	// Type is photo, voice, video_message, video, audio, sticker, gif, file, location, place, contact, poll, dice,
	// story or other.
	Type string `json:"type"`
	// Ref names the media for telegram_media and for an attachment that sends it again (media_ref): a photo or a
	// document. Opaque to the assistant.
	Ref string `json:"ref,omitempty"`
	// Name is a file's name, a place's title, a contact's name or a sticker's emoji.
	Name string `json:"name,omitempty"`
	// MIME, Size (bytes), W and H (pixels) are what the media declares; HasThumb says it has a thumbnail; Protected
	// says its chat or message restricts saving content, so it cannot be downloaded or sent again.
	MIME      string   `json:"mime,omitempty"`
	Size      int64    `json:"size,omitempty"`
	W         int      `json:"w,omitempty"`
	H         int      `json:"h,omitempty"`
	HasThumb  bool     `json:"has_thumb,omitempty"`
	Protected bool     `json:"protected,omitempty"`
	Question  string   `json:"question,omitempty"` // a poll's question
	Answers   []string `json:"answers,omitempty"`  // a poll's answers
}

// mediaOf is a message's media; nil for none and for a link preview (the link is in the text).
func mediaOf(m tglite.Message) *media {
	md := m.Media
	if md == nil || md.Kind == tglite.MediaWebPage {
		return nil
	}
	out := &media{Type: string(md.Kind)}
	switch md.Kind {
	case tglite.MediaOther, tglite.MediaUnsupported:
		out.Type = "other"
	case tglite.MediaFile:
		out.Name = md.FileName
	case tglite.MediaSticker:
		out.Name = md.Emoji
	case tglite.MediaVenue:
		if md.Venue != nil {
			out.Name = md.Venue.Title
		}
	case tglite.MediaContact:
		if c := md.Contact; c != nil {
			out.Name = strings.TrimSpace(c.FirstName + " " + c.LastName)
		}
	case tglite.MediaPoll:
		if p := md.Poll; p != nil {
			out.Question, out.Answers = p.Question, p.Answers
		}
	}
	if md.Raw != nil && !m.Peer.IsZero() {
		out.Ref = mediaRef(m.Peer.Ref(), m.ID)
		out.MIME, out.Size, out.W, out.H = md.MIME, md.Size, md.W, md.H
		out.HasThumb, out.Protected = md.HasThumb, md.Protected
	}
	return out
}

// actionName names a service message's action: "messageActionChatAddUser" is "chat add user".
func actionName(tlName string) string {
	name := strings.TrimPrefix(tlName, "messageAction")
	var b strings.Builder
	for i, r := range name {
		if unicode.IsUpper(r) && i > 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// actionText says what a service message did: the actions that restrict saving content in a private chat say what
// they changed ("saving content restricted"), the others are named by actionName.
func actionText(m tglite.Message) string {
	a, _ := m.Raw.Obj("action")
	on, _ := a.Bool("new_value")
	switch m.Action {
	case "messageActionNoForwardsToggle":
		if on {
			return "saving content restricted"
		}
		return "saving content allowed"
	case "messageActionNoForwardsRequest":
		what := "asks to allow saving content"
		if on {
			what = "asks to restrict saving content"
		}
		if expired, _ := a.Bool("expired"); expired {
			what += " (the request expired)"
		}
		return what
	}
	return actionName(m.Action)
}

// clip shortens text to n characters on one line.
func clip(text string, n int) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) <= n {
		return text
	}
	r := []rune(text)
	return string(r[:n]) + "…"
}

// from sets who wrote a message: the person (from_me), or a user, group or channel by name and ref.
func (m *message) from(p tglite.Peer, ent tglite.Entities, me self) {
	if isMe(p, me) {
		m.FromMe = true
		return
	}
	m.From, m.FromRef = peerName(ent, p, me), p.Ref()
}

// message makes the answer form of one message; false for an empty one.
func (s *Service) message(m tglite.Message, ent tglite.Entities, me self) (message, bool) {
	switch m.Kind {
	case tglite.MessageRegular:
		out := message{ID: m.ID, Time: s.clock(m.Date), Text: m.Text, Media: mediaOf(m), Edited: !m.EditDate.IsZero(),
			Reactions: reactionsOf(m.Reactions)}
		switch {
		case m.Out:
			out.FromMe = true
		case m.From != nil:
			out.from(*m.From, ent, me)
		default: // a private chat's other side, or a channel's post
			out.from(m.Peer, ent, me)
		}
		if fwd := m.Forward; fwd != nil {
			out.Forwarded = oneLine(fwd.FromName)
			if fwd.From != nil {
				out.Forwarded = peerName(ent, *fwd.From, me)
			}
			if out.Forwarded == "" {
				out.Forwarded = "someone"
			}
		}
		out.Topic = m.TopicID()
		if m.ReplyTo != nil && m.ReplyTo.MsgID != 0 && m.ReplyTo.MsgID != out.Topic {
			out.ReplyTo = m.ReplyTo.MsgID
		}
		return out, true
	case tglite.MessageService:
		out := message{ID: m.ID, Time: s.clock(m.Date), Action: actionText(m)}
		if m.From != nil {
			out.from(*m.From, ent, me)
		}
		return out, true
	}
	return message{}, false
}

// encode is v as compact JSON. Every string in it is escaped: control characters, U+2028 and U+2029 by
// encoding/json, NEL here, so no text written by others can start a line of the answer.
func encode(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v) // the answer types always encode
	return strings.ReplaceAll(strings.TrimSuffix(b.String(), "\n"), "\u0085", `\u0085`)
}

// listing is the JSON object head with items as its last member, key, one item per line.
func listing[T any](head any, key string, items []T) string {
	h := encode(head)
	var b strings.Builder
	b.WriteString(strings.TrimSuffix(h, "}"))
	if h != "{}" {
		b.WriteByte(',')
	}
	b.WriteString(strconv.Quote(key) + ":[")
	for i, it := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("\n" + encode(it))
	}
	b.WriteString("\n]}")
	return b.String()
}
