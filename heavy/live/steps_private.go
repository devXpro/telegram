package live

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
)

// Content protection of the private chat of A and B (SR-tglite H1): Telegram keeps it in the other user's full
// profile (users.getFullUser: noforwards_my_enabled, noforwards_peer_enabled), not on the chat's messages.

// inputUserPeer is the InputPeer of a user peer with its access hash.
func inputUserPeer(p tglite.Peer) *tl.Object {
	return tl.Obj("inputPeerUser", tl.F("user_id", p.ID), tl.F("access_hash", p.AccessHash))
}

// protectPrivate has A turn "Restrict saving content" on in the private chat with B (messages.toggleNoForwards).
func (h *Harness) protectPrivate(ctx context.Context) (string, error) {
	if h.peerB.IsZero() {
		return "", skipf("A does not reach B")
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	if _, err := h.a.client.Invoke(ctx, "messages.toggleNoForwards", tl.F("peer", inputUserPeer(h.peerB)),
		tl.F("enabled", true)); err != nil {
		return "", skipf("Telegram refused noforwards in a private chat: %v", err)
	}
	h.privateProtected = true
	return "toggled on", nil
}

// acceptPrivate has B accept A's request, when A's toggle made one (messageActionNoForwardsRequest).
func (h *Harness) acceptPrivate(ctx context.Context) (string, error) {
	if !h.privateProtected {
		return "", skipf("A's toggle did not go through")
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	page, err := h.b.msgr.History(ctx, h.peerA, tglite.HistoryQuery{Limit: 20})
	if err != nil {
		return "", fmt.Errorf("history of account B: %w", err)
	}
	req := 0
	var seen []string
	for _, m := range page.Messages { // newest first
		if m.Kind != tglite.MessageService || !strings.HasPrefix(m.Action, "messageActionNoForwards") {
			continue
		}
		seen = append(seen, strings.TrimPrefix(m.Action, "messageAction"))
		if m.Action == "messageActionNoForwardsRequest" && req == 0 {
			if expired, _ := actionOf(m).Bool("expired"); !expired {
				req = m.ID
			}
		}
	}
	if req == 0 {
		return "", skipf("no request to accept in the chat (service messages seen: %s): A's toggle needed none",
			listOr(seen))
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	if _, err := h.b.client.Invoke(ctx, "messages.toggleNoForwards", tl.F("peer", inputUserPeer(h.peerA)),
		tl.F("enabled", true), tl.F("request_msg_id", req)); err != nil {
		return "", skipf("Telegram refused B's acceptance: %v", err)
	}
	h.privateAccepted = true
	return fmt.Sprintf("accepted request message %d (seen: %s)", req, listOr(seen)), nil
}

// refusePrivate checks that B's library sees the private chat as protected and refuses, before any request, to hand
// the photo A sent there to a download or to send it on.
func (h *Harness) refusePrivate(ctx context.Context) (string, error) {
	if !h.privateProtected {
		return "", skipf("the private chat was not protected")
	}
	l, err := h.photoLabel()
	if err != nil {
		return "", err
	}
	// A Messenger of its own: the run's one may hold the chat's protection of a minute ago in its cache.
	msgr := tglite.NewMessenger(h.b.client, h.b.msgr.Peers(), nil)
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	page, err := msgr.History(ctx, h.peerA, tglite.HistoryQuery{Limit: 50})
	if err != nil {
		return "", fmt.Errorf("history of account B: %w", err)
	}
	var m *tglite.Message
	for i := range page.Messages {
		if h.labelOf(page.Messages[i].Text) == l && page.Messages[i].Media != nil && page.Messages[i].Media.Raw != nil {
			m = &page.Messages[i]
		}
	}
	if m == nil {
		return "", errors.New("account B no longer sees A's photo")
	}
	notes := []string{fmt.Sprintf("the photo message says noforwards: %t", m.NoForwards)}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	on, err := msgr.ChatProtected(ctx, h.peerA)
	if err != nil {
		return "", fmt.Errorf("users.getFullUser of A: %w", err)
	}
	if !on {
		return strings.Join(notes, "; "), errors.New("users.getFullUser says neither noforwards flag after the toggle")
	}
	switch on, err = msgr.MediaProtected(ctx, m.Media); {
	case err != nil:
		return "", fmt.Errorf("MediaProtected: %w", err)
	case !on:
		return "", errors.New("MediaProtected: the photo is not protected")
	}
	notes = append(notes, "users.getFullUser says protected", "download: MediaProtected refuses it")
	forged, err := tglite.InputMediaPhoto(m.Media.Raw, false) // as if the caller forgot to check
	if err != nil {
		return "", err
	}
	_, err = msgr.Send(ctx, h.peerA, tglite.Outgoing{Text: h.text("forbidden", ""), Media: forged, Source: m.Media})
	var refused *tglite.RefusedError
	switch {
	case errors.As(err, &refused):
		return "", fmt.Errorf("the send went to Telegram, which refused it (%s): want a local refusal", refused.Err.Type)
	case !errors.Is(err, tglite.ErrProtectedContent):
		return "", wantProtected("Send", err)
	}
	notes = append(notes, "re-send: Send refused locally")
	return strings.Join(notes, "; "), nil
}

// unprotectPrivate turns the private chat's protection off again, on both sides that turned it on: the next run
// re-sends a photo in it.
func (h *Harness) unprotectPrivate(ctx context.Context) (string, error) {
	switch {
	case h.unsafe:
		return "", skipf("not a test server: nothing sent")
	case !h.privateProtected:
		return "", skipf("the private chat was not protected")
	}
	var notes, bad []string
	sides := []struct {
		acc  *account
		peer tglite.Peer
		on   bool
	}{{h.a, h.peerB, true}, {h.b, h.peerA, h.privateAccepted}}
	for _, s := range sides {
		if !s.on {
			continue
		}
		if s.acc.client == nil {
			bad = append(bad, s.acc.name+" is not running")
			continue
		}
		if err := h.pace(ctx); err != nil {
			return "", err
		}
		if _, err := s.acc.client.Invoke(ctx, "messages.toggleNoForwards", tl.F("peer", inputUserPeer(s.peer)),
			tl.F("enabled", false)); err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", s.acc.name, err))
			continue
		}
		notes = append(notes, s.acc.name+" toggled off")
	}
	if h.b.client != nil {
		if err := h.pace(ctx); err != nil {
			return "", err
		}
		on, err := tglite.NewMessenger(h.b.client, h.b.msgr.Peers(), nil).ChatProtected(ctx, h.peerA)
		switch {
		case err != nil:
			bad = append(bad, fmt.Sprintf("users.getFullUser: %v", err))
		case on:
			bad = append(bad, "the chat is still protected")
		default:
			notes = append(notes, "the chat is open again")
		}
	}
	if len(bad) > 0 {
		return strings.Join(notes, ", "), warnf("%s", strings.Join(bad, "; "))
	}
	return strings.Join(notes, ", "), nil
}

// actionOf is a service message's action object.
func actionOf(m tglite.Message) *tl.Object {
	a, _ := m.Raw.Obj("action")
	return a
}

func listOr(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}
