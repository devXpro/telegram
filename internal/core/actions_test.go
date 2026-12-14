package core_test

// Tests of deleting the person's own messages (a draft, their yes), forwarding (a draft, their yes), pinning (at
// once), and forum topics (telegram_topics, writing into a topic).

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/internal/core"
	"github.com/devXpro/telegram/pkg/tglite/tglitetest"
)

func lastJSON[T any](t *testing.T, out string) T {
	t.Helper()
	var v T
	require.NoError(t, json.Unmarshal([]byte(out[strings.LastIndexByte(out, '\n')+1:]), &v), out)
	return v
}

func (w *world) prepareDelete(chat string, id int, everyone bool) string {
	w.t.Helper()
	out, err := w.svc.PrepareDelete(w.ctx(), w.c, core.DeleteDraft{Chat: chat, Message: id, ForEveryone: everyone})
	require.NoError(w.t, err)
	return out
}

// TestDeleteOwnMessage: the draft shows the chat, the message, its text and for whom; nothing is deleted until the
// person's yes; then once, for everyone or only for them.
func TestDeleteOwnMessage(t *testing.T) {
	w := newWorld(t)
	id := w.own("wrong chat, sorry")
	draft := w.prepareDelete(w.bobRef, id, true)
	require.True(t, strings.HasPrefix(draft, "Deletion draft x_"), draft)
	require.Contains(t, draft, "Deleted for everyone: nobody in the chat sees it any more.")
	require.Contains(t, draft, "Text:\nwrong chat, sorry\n")
	in := lastJSON[core.DeleteConfirm](t, draft)
	require.Equal(t, core.DeleteConfirm{Draft: in.Draft, Chat: w.bobRef, To: "Bob Builder", Message: id,
		Text: "wrong chat, sorry", ForEveryone: true}, in)
	require.Empty(t, w.fake.Deletions())

	for name, wrong := range map[string]func(*core.DeleteConfirm){
		"message":      func(c *core.DeleteConfirm) { c.Message = w.first },
		"text":         func(c *core.DeleteConfirm) { c.Text = "something else" },
		"for_everyone": func(c *core.DeleteConfirm) { c.ForEveryone = false },
	} {
		got := in
		wrong(&got)
		_, err := w.svc.ApplyDelete(w.ctx(), w.c, got)
		require.Equal(t, "mismatch", refusal(t, err), name)
		require.Contains(t, err.Error(), "the "+name+" of this call is not deletion draft", name)
	}
	require.Empty(t, w.fake.Deletions())

	out, err := w.svc.ApplyDelete(w.ctx(), w.c, in)
	require.NoError(t, err)
	require.Equal(t, "Deleted message #"+strconv.Itoa(id)+" in chat "+w.bobRef+" for everyone.", out)
	require.Equal(t, []tglitetest.Deleted{{Account: w.a.User.ID, Peer: w.bob.Peer(), ID: id, ForEveryone: true}},
		w.fake.Deletions())
	_, err = w.svc.ApplyDelete(w.ctx(), w.c, in)
	require.Equal(t, "no_draft", refusal(t, err))

	// Only for the person.
	id = w.own("just for me")
	draft = w.prepareDelete(w.bobRef, id, false)
	require.Contains(t, draft, "Deleted only for you: the others in the chat still see it.")
	_, err = w.svc.ApplyDelete(w.ctx(), w.c, lastJSON[core.DeleteConfirm](t, draft))
	require.NoError(t, err)
	require.False(t, w.fake.Deletions()[1].ForEveryone)
}

// TestDeleteRefusals: only the person's own message, in a supergroup only for everyone; one edited since its draft
// is kept; one already gone counts as done.
func TestDeleteRefusals(t *testing.T) {
	w := newWorld(t)
	group := w.fake.AddChannel("Parents", false, false)
	inGroup := w.fake.Say(w.a, group.Peer(), nil, "mine in a supergroup")
	_, err := w.svc.Chats(w.ctx(), w.c, core.ChatsQuery{})
	require.NoError(t, err)
	for name, c := range map[string]struct {
		chat     string
		id       int
		everyone bool
		code     string
		words    string
	}{
		"someone else's":    {w.bobRef, w.first, true, "not_yours", "only your own messages"},
		"supergroup for me": {group.Ref(), inGroup, false, "only_for_everyone", "deleted for everyone or not at all"},
		"no such message":   {w.bobRef, 9999, true, "no_message", "There is no message #9999"},
		"another chat's id": {w.famRef, w.first, true, "no_message", "its id is from another chat"},
		"no id":             {w.bobRef, 0, true, "bad_message", "message is the id"},
	} {
		_, err := w.svc.PrepareDelete(w.ctx(), w.c, core.DeleteDraft{Chat: c.chat, Message: c.id,
			ForEveryone: c.everyone})
		require.Equal(t, c.code, refusal(t, err), name)
		require.Contains(t, err.Error(), c.words, name)
	}
	w.prepareDelete(group.Ref(), inGroup, true) // for everyone is fine there

	id := w.own("old text")
	draft := w.prepareDelete(w.bobRef, id, true)
	w.clk.Advance(time.Minute)
	w.fake.EditText(w.a, w.bob.Peer(), id, "new text")
	_, err = w.svc.ApplyDelete(w.ctx(), w.c, lastJSON[core.DeleteConfirm](t, draft))
	require.Equal(t, "changed", refusal(t, err))
	require.Empty(t, w.fake.Deletions())

	id = w.own("gone soon")
	draft = w.prepareDelete(w.bobRef, id, true)
	w.applyGone(id)
	out, err := w.svc.ApplyDelete(w.ctx(), w.c, lastJSON[core.DeleteConfirm](t, draft))
	require.NoError(t, err)
	require.Contains(t, out, "is already gone")
}

// applyGone deletes the person's message id with Bob through another draft, as if from another app.
func (w *world) applyGone(id int) {
	w.t.Helper()
	_, err := w.svc.ApplyDelete(w.ctx(), w.c, lastJSON[core.DeleteConfirm](w.t, w.prepareDelete(w.bobRef, id, false)))
	require.NoError(w.t, err)
}

func (w *world) prepareForward(in core.ForwardDraft) string {
	w.t.Helper()
	out, err := w.svc.PrepareForward(w.ctx(), w.c, in)
	require.NoError(w.t, err)
	return out
}

// TestForward: the draft shows where from, where to and each message (after "| "); the forward carries them and
// refuses anything else; then the messages go once, with or without their author.
func TestForward(t *testing.T) {
	w := newWorld(t)
	draft := w.prepareForward(core.ForwardDraft{From: w.bobRef, Messages: []int{w.house, w.first}, To: w.famRef})
	require.True(t, strings.HasPrefix(draft, "Forward draft f_"), draft)
	require.Contains(t, draft, "From: Bob Builder (person, "+w.bobRef+")\nTo: Family chat (group, "+w.famRef+")\n")
	require.Contains(t, draft, "With \"Forwarded from\" and the original sender\n")
	require.Contains(t, draft, "Message #"+strconv.Itoa(w.first)+" from Bob Builder:\n| Hi Anna\n")
	require.Contains(t, draft, "| [photo] our house\n")
	in := lastJSON[core.ForwardConfirm](t, draft)
	require.Equal(t, []int{w.first, w.house}, in.Messages, "in order")
	require.Equal(t, []string{"#" + strconv.Itoa(w.first) + " Bob Builder: Hi Anna",
		"#" + strconv.Itoa(w.house) + " Bob Builder: [photo] our house"}, in.What)
	require.Empty(t, w.fake.Forwards())

	for name, wrong := range map[string]func(*core.ForwardConfirm){
		"chat":     func(c *core.ForwardConfirm) { c.Chat = w.bobRef },
		"messages": func(c *core.ForwardConfirm) { c.Messages = []int{w.first} },
		"what":     func(c *core.ForwardConfirm) { c.What = []string{"#1 Bob: hi"} },
		"from":     func(c *core.ForwardConfirm) { c.From = w.famRef },
	} {
		got := in
		wrong(&got)
		_, err := w.svc.ApplyForward(w.ctx(), w.c, got)
		require.Equal(t, "mismatch", refusal(t, err), name)
	}
	require.Empty(t, w.fake.Forwards())

	out, err := w.svc.ApplyForward(w.ctx(), w.c, in)
	require.NoError(t, err)
	require.Equal(t, "Forwarded 2 message(s) from chat "+w.bobRef+" to chat "+w.famRef+".", out)
	fw := w.fake.Forwards()
	require.Len(t, fw, 2)
	require.Equal(t, w.family.Peer(), fw[0].To)
	require.False(t, fw[0].DropAuthor)
	_, err = w.svc.ApplyForward(w.ctx(), w.c, in)
	require.Equal(t, "no_draft", refusal(t, err), "once")

	draft = w.prepareForward(core.ForwardDraft{From: w.bobRef, Messages: []int{w.first}, To: w.famRef,
		DropAuthor: true})
	require.Contains(t, draft, "As copies: without \"Forwarded from\"\n")
	_, err = w.svc.ApplyForward(w.ctx(), w.c, lastJSON[core.ForwardConfirm](t, draft))
	require.NoError(t, err)
	require.True(t, w.fake.Forwards()[2].DropAuthor)
}

// TestForwardRefusals: protected content, a channel the person cannot post in, wrong ids, too many messages.
func TestForwardRefusals(t *testing.T) {
	w := newWorld(t)
	secret := w.fake.Say(w.a, w.bob.Peer(), w.bob, "do not share", tglitetest.NoForwards)
	many := make([]int, 11)
	for i := range many {
		many[i] = i + 1
	}
	for name, c := range map[string]struct {
		in    core.ForwardDraft
		code  string
		words string
	}{
		"protected":      {core.ForwardDraft{From: w.bobRef, Messages: []int{secret}, To: w.famRef}, "protected", "restricts saving content"},
		"a channel":      {core.ForwardDraft{From: w.bobRef, Messages: []int{w.first}, To: w.newsRef}, "cannot_post", "cannot post"},
		"another chat's": {core.ForwardDraft{From: w.famRef, Messages: []int{w.first}, To: w.bobRef}, "no_message", "There is no message"},
		"none":           {core.ForwardDraft{From: w.bobRef, To: w.famRef}, "bad_messages", "1 to 10"},
		"too many":       {core.ForwardDraft{From: w.bobRef, Messages: many, To: w.famRef}, "bad_messages", "1 to 10"},
		"twice the same": {core.ForwardDraft{From: w.bobRef, Messages: []int{w.first, w.first}, To: w.famRef}, "bad_messages", "distinct"},
		"not a forum":    {core.ForwardDraft{From: w.bobRef, Messages: []int{w.first}, To: w.famRef, Topic: 5}, "not_forum", "not a forum"},
	} {
		_, err := w.svc.PrepareForward(w.ctx(), w.c, c.in)
		require.Equal(t, c.code, refusal(t, err), name)
		require.Contains(t, err.Error(), c.words, name)
	}
	require.Empty(t, w.fake.Forwards())
}

// TestPin: a pin goes at once, silently unless asked; an unpin; a pin of a pinned message changes nothing; a group
// without the right refuses.
func TestPin(t *testing.T) {
	w := newWorld(t)
	out, err := w.svc.Pin(w.ctx(), w.c, w.bobRef, w.first, false, false)
	require.NoError(t, err)
	require.Contains(t, out, `"done":"pinned","notified":false`)
	require.Equal(t, []tglitetest.Pinned{{Peer: w.bob.Peer(), ID: w.first, Silent: true}}, w.fake.Pins())

	out, err = w.svc.Pin(w.ctx(), w.c, w.bobRef, w.first, false, true)
	require.NoError(t, err)
	require.Contains(t, out, "unchanged: the message was already pinned")

	_, err = w.svc.Pin(w.ctx(), w.c, w.bobRef, w.first, true, false)
	require.NoError(t, err)
	id := w.own("everyone read this")
	out, err = w.svc.Pin(w.ctx(), w.c, w.bobRef, id, false, true)
	require.NoError(t, err)
	require.Contains(t, out, `"notified":true`)
	pins := w.fake.Pins()
	require.True(t, pins[1].Unpin)
	require.False(t, pins[2].Silent)

	post := w.fake.Say(w.a, w.neighbours.Peer(), w.bob, "lost cat")
	_, err = w.svc.Pin(w.ctx(), w.c, w.neighRef, post, false, false)
	require.Equal(t, "cannot_pin", refusal(t, err))
	require.NotContains(t, err.Error(), "Neighbours", "no chat names in the words")
}

// TestTopics: a forum group's topics, writing into one (and replying inside it), the topic of a message in
// telegram_read; a closed or unknown topic is refused.
func TestTopics(t *testing.T) {
	w := newWorld(t)
	forum := w.fake.AddChannel("School parents", false, false)
	trip := w.fake.AddTopic(w.a, forum, "Trip to the zoo")
	lunch := w.fake.AddTopic(w.a, forum, "Lunch menu")
	q := w.fake.Say(w.a, forum.Peer(), w.bob, "who pays?", tglitetest.InTopic(trip))
	_, err := w.svc.Chats(w.ctx(), w.c, core.ChatsQuery{})
	require.NoError(t, err)

	out, err := w.svc.Topics(w.ctx(), w.c, forum.Ref())
	require.NoError(t, err)
	require.Contains(t, out, `{"id":`+strconv.Itoa(lunch)+`,"title":"Lunch menu"}`)
	require.Contains(t, out, `{"id":`+strconv.Itoa(trip)+`,"title":"Trip to the zoo"}`)

	a := decode(t, func() string {
		s, err := w.svc.Read(w.ctx(), w.c, forum.Ref(), 0, 0)
		require.NoError(t, err)
		return s
	}())
	for _, m := range a.Messages {
		if m.ID == q {
			require.Equal(t, trip, m.Topic)
			require.Zero(t, m.ReplyTo, "the topic is no reply")
		}
	}

	draft, err := w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: forum.Ref(), Text: "I pay", Topic: trip})
	require.NoError(t, err)
	require.Contains(t, draft, "Into the forum topic #"+strconv.Itoa(trip)+": Trip to the zoo\n")
	in := confirm(t, draft)
	require.Equal(t, trip, in.Topic)
	wrong := in
	wrong.Topic = lunch
	_, err = w.svc.Send(w.ctx(), w.c, wrong)
	require.Equal(t, "mismatch", refusal(t, err))
	w.send(draft)
	draft, err = w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: forum.Ref(), Text: "me too", Topic: trip, ReplyTo: q})
	require.NoError(t, err)
	w.send(draft)
	sent := w.fake.Sent()
	require.Equal(t, trip, sent[0].Topic)
	require.Equal(t, trip, sent[1].Topic)
	require.Equal(t, q, sent[1].ReplyTo)

	_, err = w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: forum.Ref(), Text: "x", Topic: 9999})
	require.Equal(t, "no_topic", refusal(t, err))
	_, err = w.svc.Topics(w.ctx(), w.c, w.famRef)
	require.Equal(t, "not_forum", refusal(t, err))

	// Forwarding into a topic.
	fd := w.prepareForward(core.ForwardDraft{From: w.bobRef, Messages: []int{w.first}, To: forum.Ref(), Topic: lunch})
	require.Contains(t, fd, "Into the forum topic #"+strconv.Itoa(lunch)+": Lunch menu\n")
	_, err = w.svc.ApplyForward(w.ctx(), w.c, lastJSON[core.ForwardConfirm](t, fd))
	require.NoError(t, err)
	require.Equal(t, lunch, w.fake.Forwards()[0].Topic)
}

// TestActionsKeepNoSecrets: texts of deletions and forwards reach no log.
func TestActionsKeepNoSecrets(t *testing.T) {
	w := newWorld(t)
	id := w.own("synthetic-delete-marker-2b7e")
	_, err := w.svc.ApplyDelete(w.ctx(), w.c, lastJSON[core.DeleteConfirm](t, w.prepareDelete(w.bobRef, id, true)))
	require.NoError(t, err)
	fwd := w.fake.Say(w.a, w.bob.Peer(), w.bob, "synthetic-forward-marker-6d0a")
	_, err = w.svc.ApplyForward(w.ctx(), w.c, lastJSON[core.ForwardConfirm](t, w.prepareForward(core.ForwardDraft{
		From: w.bobRef, Messages: []int{fwd}, To: w.famRef})))
	require.NoError(t, err)
	w.noSecrets("synthetic-delete-marker-2b7e", "synthetic-forward-marker-6d0a")
}

// TestActionsReviewFixes: a private chat that restricts saving content forwards nothing; a message edited after its
// forward draft is not forwarded; the General topic is written into without one; a reply must be in its topic; the
// topic's name is bound in the arguments; drafts of one kind are refused by the others' tools; an old message of a
// basic group warns before a deletion for everyone.
func TestActionsReviewFixes(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPrivateNoForwards(w.a, w.bob, false, true)
	_, err := w.svc.PrepareForward(w.ctx(), w.c, core.ForwardDraft{From: w.bobRef, Messages: []int{w.first}, To: w.famRef})
	require.Equal(t, "protected", refusal(t, err))
	w.fake.SetPrivateNoForwards(w.a, w.bob, false, false)
	w.clk.Advance(2 * time.Minute) // past the protection cache

	id := w.fake.Say(w.a, w.bob.Peer(), w.bob, "the address is X")
	draft := w.prepareForward(core.ForwardDraft{From: w.bobRef, Messages: []int{id}, To: w.famRef})
	w.fake.EditText(w.a, w.bob.Peer(), id, "the address is Y")
	_, err = w.svc.ApplyForward(w.ctx(), w.c, lastJSON[core.ForwardConfirm](t, draft))
	require.Equal(t, "changed", refusal(t, err))
	require.Empty(t, w.fake.Forwards())

	forum := w.fake.AddChannel("School parents", false, false)
	trip := w.fake.AddTopic(w.a, forum, "Trip")
	other := w.fake.AddTopic(w.a, forum, "Other")
	q := w.fake.Say(w.a, forum.Peer(), w.bob, "who pays?", tglitetest.InTopic(other))
	_, err = w.svc.Chats(w.ctx(), w.c, core.ChatsQuery{})
	require.NoError(t, err)
	_, err = w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: forum.Ref(), Text: "x", Topic: 1})
	require.Equal(t, "general_topic", refusal(t, err))
	_, err = w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: forum.Ref(), Text: "x", Topic: trip, ReplyTo: q})
	require.Equal(t, "reply_elsewhere", refusal(t, err))
	d, err := w.svc.Prepare(w.ctx(), w.c, core.Draft{Chat: forum.Ref(), Text: "x", Topic: trip})
	require.NoError(t, err)
	in := confirm(t, d)
	require.Equal(t, "Trip", in.TopicName)
	in.TopicName = "Other"
	_, err = w.svc.Send(w.ctx(), w.c, in)
	require.Equal(t, "mismatch", refusal(t, err))

	// Kinds.
	mine := w.own("mine")
	del := lastJSON[core.DeleteConfirm](t, w.prepareDelete(w.bobRef, mine, true))
	_, err = w.svc.ApplyForward(w.ctx(), w.c, core.ForwardConfirm{Draft: del.Draft})
	require.Equal(t, "wrong_draft", refusal(t, err))
	require.Contains(t, err.Error(), "is a deletion draft, not a forward draft")
	_, err = w.svc.Send(w.ctx(), w.c, core.Confirm{Draft: del.Draft})
	require.Equal(t, "wrong_draft", refusal(t, err))
	fwd := lastJSON[core.ForwardConfirm](t, w.prepareForward(core.ForwardDraft{From: w.bobRef, Messages: []int{w.first},
		To: w.famRef}))
	_, err = w.svc.ApplyDelete(w.ctx(), w.c, core.DeleteConfirm{Draft: fwd.Draft})
	require.Equal(t, "wrong_draft", refusal(t, err))
	require.Empty(t, w.fake.Deletions())
	require.Empty(t, w.fake.Forwards())

	old := w.fake.Say(w.a, w.family.Peer(), nil, "old in the group")
	w.clk.Advance(49 * time.Hour)
	require.Contains(t, w.prepareDelete(w.famRef, old, true), "In a basic group Telegram may then delete it only for you")
}
