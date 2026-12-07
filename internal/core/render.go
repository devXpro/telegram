package core

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gotd/td/telegram/message/peer"
	"github.com/gotd/td/tg"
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
func userName(u *tg.User) string {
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
func peerName(ent peer.Entities, p tg.PeerClass, me self) string {
	switch p := p.(type) {
	case *tg.PeerUser:
		if p.UserID == me.ID {
			return "You"
		}
		if u, ok := ent.User(p.UserID); ok {
			return userName(u)
		}
		return "user " + strconv.FormatInt(p.UserID, 10)
	case *tg.PeerChat:
		if ch, ok := ent.Chat(p.ChatID); ok {
			return oneLine(ch.Title)
		}
		return "group " + strconv.FormatInt(p.ChatID, 10)
	case *tg.PeerChannel:
		if ch, ok := ent.Channel(p.ChannelID); ok {
			return oneLine(ch.Title)
		}
		return "channel " + strconv.FormatInt(p.ChannelID, 10)
	}
	return "someone"
}

// refOf is the ref of a peer: u<id>, g<id> or c<id>.
func refOf(p tg.PeerClass) string {
	switch p := p.(type) {
	case *tg.PeerUser:
		return "u" + strconv.FormatInt(p.UserID, 10)
	case *tg.PeerChat:
		return "g" + strconv.FormatInt(p.ChatID, 10)
	case *tg.PeerChannel:
		return "c" + strconv.FormatInt(p.ChannelID, 10)
	}
	return ""
}

// isMe reports whether p is the person's own account.
func isMe(p tg.PeerClass, me self) bool {
	u, ok := p.(*tg.PeerUser)
	return ok && u.UserID == me.ID
}

// clock is a message time in Europe/Warsaw.
func (s *Service) clock(unix int) string {
	return time.Unix(int64(unix), 0).In(s.warsaw).Format("2006-01-02 15:04")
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
	Edited    bool     `json:"edited,omitempty"`
	Action    string   `json:"action,omitempty"` // a service message: "chat add user"
	Media     *media   `json:"media,omitempty"`
	Text      string   `json:"text,omitempty"`
}

// chatRef names a chat in an answer.
type chatRef struct {
	Ref   string `json:"ref"`
	Kind  string `json:"kind,omitempty"`
	Title string `json:"title"`
}

// media is a message's media in the answers.
type media struct {
	// Type is photo, voice, video_message, video, audio, sticker, gif, file, location, place, contact, poll, dice,
	// story or other.
	Type     string   `json:"type"`
	Name     string   `json:"name,omitempty"`     // a file's name, a place's title, a contact's name, a sticker's emoji
	Question string   `json:"question,omitempty"` // a poll's question
	Answers  []string `json:"answers,omitempty"`  // a poll's answers
}

// mediaOf is a message's media; nil for none and for a link preview (the link is in the text).
func mediaOf(m tg.MessageMediaClass) *media {
	switch m := m.(type) {
	case nil, *tg.MessageMediaEmpty, *tg.MessageMediaWebPage:
		return nil
	case *tg.MessageMediaPhoto:
		return &media{Type: "photo"}
	case *tg.MessageMediaDocument:
		return documentMedia(m)
	case *tg.MessageMediaGeo, *tg.MessageMediaGeoLive:
		return &media{Type: "location"}
	case *tg.MessageMediaVenue:
		return &media{Type: "place", Name: m.Title}
	case *tg.MessageMediaContact:
		return &media{Type: "contact", Name: strings.TrimSpace(m.FirstName + " " + m.LastName)}
	case *tg.MessageMediaPoll:
		p := &media{Type: "poll", Question: m.Poll.Question.Text}
		for _, a := range m.Poll.Answers {
			p.Answers = append(p.Answers, a.GetText().Text)
		}
		return p
	case *tg.MessageMediaDice:
		return &media{Type: "dice"}
	case *tg.MessageMediaStory:
		return &media{Type: "story"}
	}
	return &media{Type: "other"}
}

func documentMedia(m *tg.MessageMediaDocument) *media {
	doc, ok := m.Document.(*tg.Document)
	switch {
	case m.Voice:
		return &media{Type: "voice"}
	case m.Round:
		return &media{Type: "video_message"}
	case !ok:
		return &media{Type: "file"}
	}
	name, kind := "", "file"
	for _, a := range doc.Attributes {
		switch a := a.(type) {
		case *tg.DocumentAttributeAudio:
			kind = "audio"
			if a.Voice {
				return &media{Type: "voice"}
			}
		case *tg.DocumentAttributeVideo:
			kind = "video"
			if a.RoundMessage {
				return &media{Type: "video_message"}
			}
		case *tg.DocumentAttributeSticker:
			return &media{Type: "sticker", Name: a.Alt}
		case *tg.DocumentAttributeAnimated:
			return &media{Type: "gif"}
		case *tg.DocumentAttributeFilename:
			name = a.FileName
		}
	}
	if m.Video {
		kind = "video"
	}
	if kind == "file" {
		return &media{Type: kind, Name: name}
	}
	return &media{Type: kind}
}

// actionName names a service message's action: "messageActionChatAddUser" is "chat add user".
func actionName(a tg.MessageActionClass) string {
	name := strings.TrimPrefix(a.TypeName(), "messageAction")
	var b strings.Builder
	for i, r := range name {
		if unicode.IsUpper(r) && i > 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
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
func (m *message) from(p tg.PeerClass, ent peer.Entities, me self) {
	if isMe(p, me) {
		m.FromMe = true
		return
	}
	m.From, m.FromRef = peerName(ent, p, me), refOf(p)
}

// message makes the answer form of one message; false for an empty one.
func (s *Service) message(msg tg.MessageClass, ent peer.Entities, me self) (message, bool) {
	switch m := msg.(type) {
	case *tg.Message:
		out := message{ID: m.ID, Time: s.clock(m.Date), Text: m.Message, Media: mediaOf(m.Media), Edited: m.EditDate != 0}
		switch {
		case m.Out:
			out.FromMe = true
		case m.FromID != nil:
			out.from(m.FromID, ent, me)
		default: // a private chat's other side, or a channel's post
			out.from(m.PeerID, ent, me)
		}
		if fwd, ok := m.GetFwdFrom(); ok {
			out.Forwarded = oneLine(fwd.FromName)
			if fwd.FromID != nil {
				out.Forwarded = peerName(ent, fwd.FromID, me)
			}
			if out.Forwarded == "" {
				out.Forwarded = "someone"
			}
		}
		if h, ok := m.ReplyTo.(*tg.MessageReplyHeader); ok && h.ReplyToMsgID != 0 {
			out.ReplyTo = h.ReplyToMsgID
		}
		return out, true
	case *tg.MessageService:
		out := message{ID: m.ID, Time: s.clock(m.Date), Action: actionName(m.Action)}
		if m.FromID != nil {
			out.from(m.FromID, ent, me)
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
