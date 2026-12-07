package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/devXpro/telegram/pkg/tglite"
)

// readDialogs finds A's chat in B's chat list.
func (h *Harness) readDialogs(ctx context.Context) (string, error) {
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	list, err := h.b.msgr.ListDialogs(ctx, 100)
	if err != nil {
		return "", fmt.Errorf("dialogs: %w", err)
	}
	for _, d := range list.Dialogs {
		if d.Peer.Kind == tglite.PeerUser && d.Peer.ID == h.a.self.ID {
			if d.Peer.AccessHash == 0 {
				return "", errors.New("the chat with A has no access hash")
			}
			h.peerA = d.Peer
			return fmt.Sprintf("%d chat(s); A's chat: %d unread", len(list.Dialogs), d.UnreadCount), nil
		}
	}
	return "", fmt.Errorf("the chat with A is not among B's %d chats", len(list.Dialogs))
}

// readHistory finds every message A sent in B's history, each once, and checks the reply and the media kinds.
func (h *Harness) readHistory(ctx context.Context) (string, error) {
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	page, err := h.b.msgr.History(ctx, h.peerA, tglite.HistoryQuery{Limit: 100})
	if err != nil {
		return "", fmt.Errorf("history: %w", err)
	}
	count := map[string]int{}
	for _, m := range page.Messages {
		if l := h.labelOf(m.Text); l != "" {
			count[l]++
			if _, seen := h.onB[l]; !seen {
				h.onB[l] = m
			}
		}
	}
	for _, l := range h.order {
		if count[l] != 1 {
			return "", fmt.Errorf("message %q is in B's history %d times, want once", l, count[l])
		}
	}
	reply, text := h.onB[lReply], h.onB[lText]
	if reply.ReplyTo == nil || reply.ReplyTo.MsgID != text.ID {
		return "", errors.New("the reply does not point at the text message")
	}
	for _, l := range []string{lPhotoURL, lPhotoUp} {
		if m, ok := h.onB[l]; ok && (m.Media == nil || m.Media.Kind != tglite.MediaPhoto || m.Media.Raw == nil) {
			return "", fmt.Errorf("message %q has no photo", l)
		}
	}
	for _, l := range []string{lFileSmall, lFile512K, lFile12M} {
		m := h.onB[l]
		if m.Media == nil || m.Media.Kind != tglite.MediaFile || m.Media.Raw == nil {
			return "", fmt.Errorf("message %q has no file", l)
		}
		if m.Media.Size != h.uploads[l].Size {
			return "", fmt.Errorf("file %q: size %d, sent %d", l, m.Media.Size, h.uploads[l].Size)
		}
	}
	if m := h.onB[lLinkOff]; m.Media != nil && m.Media.Kind == tglite.MediaWebPage {
		return "", errors.New("the link sent with no_webpage has a preview")
	}
	return fmt.Sprintf("%d messages of the run; preview on: %s; link card: %s",
		len(h.order), previewOf(h.onB[lLinkOn]), previewOf(h.onB[lLinkCard])), nil
}

// previewOf names what became of a link's preview.
func previewOf(m tglite.Message) string {
	switch {
	case m.Media == nil:
		return "none"
	case m.Media.Kind != tglite.MediaWebPage || m.Media.WebPage == nil:
		return string(m.Media.Kind)
	case m.Media.WebPage.Pending:
		return "pending"
	case m.Media.WebPage.Empty:
		return "empty"
	default:
		return "webpage " + m.Media.WebPage.Type
	}
}

// search looks for the run's marker in A's chat, or in all of B's chats; Telegram's index may lag, hence the tries.
func (h *Harness) search(global bool) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		q := tglite.SearchQuery{Query: h.marker, Limit: 50}
		if !global {
			q.Peer = h.peerA
		}
		start := time.Now()
		for try := 1; ; try++ {
			if err := h.pace(ctx); err != nil {
				return "", err
			}
			page, err := h.b.msgr.Search(ctx, q)
			if err != nil {
				return "", fmt.Errorf("search: %w", err)
			}
			found := 0
			for _, m := range page.Messages {
				if h.labelOf(m.Text) != "" {
					found++
				}
			}
			if found > 0 {
				return fmt.Sprintf("%d of the run's messages found (try %d)", found, try), nil
			}
			if try >= h.target.SearchTries {
				return "", warnf("nothing found after %d tries in %s: Telegram's index may lag",
					try, time.Since(start).Round(time.Second))
			}
			if err := sleep(ctx, h.target.SearchWait); err != nil {
				return "", err
			}
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// readByID reads the run's messages again by id.
func (h *Harness) readByID(ctx context.Context) (string, error) {
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	ids := make([]int, 0, len(h.onB))
	for _, m := range h.onB {
		ids = append(ids, m.ID)
	}
	slices.Sort(ids)
	page, err := h.b.msgr.Messages(ctx, h.peerA, ids)
	if err != nil {
		return "", fmt.Errorf("messages: %w", err)
	}
	got := map[int]tglite.Message{}
	for _, m := range page.Messages {
		got[m.ID] = m
	}
	for l, m := range h.onB {
		g, ok := got[m.ID]
		if !ok || g.Kind != tglite.MessageRegular || g.Text != m.Text {
			return "", fmt.Errorf("message %q is not the same by id", l)
		}
	}
	return fmt.Sprintf("%d messages", len(ids)), nil
}

// photoLabel is the photo the read steps use: the one by URL, else the uploaded one.
func (h *Harness) photoLabel() (string, error) {
	for _, l := range []string{lPhotoURL, lPhotoUp} {
		if _, ok := h.onB[l]; ok {
			return l, nil
		}
	}
	return "", errors.New("no photo arrived")
}

// downloadPhotos downloads each photo in sizes x and y.
func (h *Harness) downloadPhotos(ctx context.Context) (string, error) {
	var notes []string
	for _, l := range []string{lPhotoURL, lPhotoUp} {
		m, ok := h.onB[l]
		if !ok {
			continue
		}
		for _, want := range []string{"x", "y"} {
			loc, err := tglite.PhotoLocation(m.Media.Raw, want)
			if err != nil {
				return "", fmt.Errorf("%s %s: %w", l, want, err)
			}
			refresh := h.refresher(m.ID, func(fresh *tglite.Media) (tglite.FileLocation, error) {
				return tglite.PhotoLocation(fresh.Raw, want)
			})
			if err := h.pace(ctx); err != nil {
				return "", err
			}
			var buf bytes.Buffer
			info, err := h.b.client.Download(ctx, loc, &buf, 10<<20, refresh)
			if err != nil {
				return "", fmt.Errorf("download %s %s: %w", l, want, err)
			}
			if !strings.HasPrefix(info.MIME, "image/") || int64(buf.Len()) != info.Size {
				return "", fmt.Errorf("download %s %s: %s, not an image", l, want, info.MIME)
			}
			h.fileDCs = append(h.fileDCs, fmt.Sprintf("%s %s: DC %d", l, loc.Thumb, loc.DC))
			notes = append(notes, fmt.Sprintf("%s %s->%s %dx%d %s %s", l, want, loc.Thumb, loc.W, loc.H,
				sizeOf(info.Size), info.MIME))
		}
	}
	if len(notes) == 0 {
		return "", errors.New("no photo arrived")
	}
	return strings.Join(notes, "; "), nil
}

// refresher fetches B's message id again for a new file reference.
func (h *Harness) refresher(id int, locate func(*tglite.Media) (tglite.FileLocation, error),
) func(context.Context) (tglite.FileLocation, error) {
	return func(ctx context.Context) (tglite.FileLocation, error) {
		page, err := h.b.msgr.Messages(ctx, h.peerA, []int{id})
		if err != nil {
			return tglite.FileLocation{}, err
		}
		if len(page.Messages) != 1 || page.Messages[0].Media == nil {
			return tglite.FileLocation{}, errors.New("the message has no media any more")
		}
		return locate(page.Messages[0].Media)
	}
}

// downloadFiles downloads files and compares their SHA-256 with what A uploaded.
func (h *Harness) downloadFiles(labels ...string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		var notes []string
		for _, l := range labels {
			m := h.onB[l]
			loc, err := tglite.DocumentLocation(m.Media.Raw)
			if err != nil {
				return "", fmt.Errorf("%s: %w", l, err)
			}
			refresh := h.refresher(m.ID, func(fresh *tglite.Media) (tglite.FileLocation, error) {
				return tglite.DocumentLocation(fresh.Raw)
			})
			if err := h.pace(ctx); err != nil {
				return "", err
			}
			start := time.Now()
			info, err := h.b.client.Download(ctx, loc, discard{}, loc.Size+1<<20, refresh)
			if err != nil {
				return "", fmt.Errorf("download %s: %w", l, err)
			}
			up := h.uploads[l]
			if info.Size != up.Size || info.SHA256 != up.SHA256 {
				return "", fmt.Errorf("download %s: %s, SHA-256 equal %t; sent %s", l, sizeOf(info.Size),
					info.SHA256 == up.SHA256, sizeOf(up.Size))
			}
			h.fileDCs = append(h.fileDCs, fmt.Sprintf("%s: DC %d", l, loc.DC))
			notes = append(notes, fmt.Sprintf("%s %s SHA-256 equal in %s", l, sizeOf(info.Size),
				time.Since(start).Round(time.Millisecond)))
		}
		return strings.Join(notes, "; "), nil
	}
}

// discard is io.Discard with a type of its own (Download hashes what it writes).
type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// resendPhoto re-sends the photo B received to A without uploading it, then reads it on A's side.
func (h *Harness) resendPhoto(ctx context.Context) (string, error) {
	l, err := h.photoLabel()
	if err != nil {
		return "", err
	}
	m := h.onB[l]
	media, err := tglite.InputMediaPhoto(m.Media.Raw, m.Media.Protected)
	if err != nil {
		return "", err
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	s, err := h.b.msgr.Send(ctx, h.peerA, tglite.Outgoing{Text: h.text(lResend, ""), Media: media, Source: m.Media})
	if err != nil {
		return "", fmt.Errorf("re-send: %w", err)
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	page, err := h.a.msgr.History(ctx, h.peerB, tglite.HistoryQuery{Limit: 20})
	if err != nil {
		return "", fmt.Errorf("history of account A: %w", err)
	}
	for _, got := range page.Messages {
		if h.labelOf(got.Text) == lResend {
			if got.Media == nil || got.Media.Kind != tglite.MediaPhoto {
				return "", errors.New("account A got the re-send without its photo")
			}
			return fmt.Sprintf("B's message %d; A sees a photo (%s re-sent)", s.ID, l), nil
		}
	}
	return "", errors.New("account A does not see the re-sent photo")
}

// markRead marks A's chat read on B's side; A's chat list then shows its messages read.
func (h *Harness) markRead(ctx context.Context) (string, error) {
	maxID := 0
	for _, m := range h.onB {
		maxID = max(maxID, m.ID)
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	if err := h.b.msgr.MarkRead(ctx, h.peerA, maxID); err != nil {
		return "", fmt.Errorf("mark read: %w", err)
	}
	lastSent := 0
	for _, s := range h.sent {
		lastSent = max(lastSent, s.sent.ID)
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	list, err := h.a.msgr.ListDialogs(ctx, 100)
	if err != nil {
		return "", fmt.Errorf("dialogs of account A: %w", err)
	}
	for _, d := range list.Dialogs {
		if d.Peer.Kind == tglite.PeerUser && d.Peer.ID == h.b.self.ID {
			if d.ReadOutboxMaxID < lastSent {
				return "", warnf("A's chat shows read up to %d, its last message is %d", d.ReadOutboxMaxID, lastSent)
			}
			return fmt.Sprintf("read up to B's %d; A sees read up to %d", maxID, d.ReadOutboxMaxID), nil
		}
	}
	return "", errors.New("the chat with B is not in A's chat list")
}
