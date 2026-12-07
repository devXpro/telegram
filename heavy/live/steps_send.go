package live

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math/big"
	"strings"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
)

// findB makes B reachable for A: contacts.importContacts by B's phone gives B's access hash.
func (h *Harness) findB(ctx context.Context) (string, error) {
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	v, err := h.a.client.Invoke(ctx, "contacts.importContacts", tl.F("contacts", []*tl.Object{
		tl.Obj("inputPhoneContact",
			tl.F("client_id", int64(1)),
			tl.F("phone", h.b.phone),
			tl.F("first_name", h.b.first),
			tl.F("last_name", "L0")),
	}))
	if err != nil {
		return "", fmt.Errorf("contacts.importContacts: %w", err)
	}
	o, ok := v.(*tl.Object)
	if !ok {
		return "", errors.New("contacts.importContacts: no answer object")
	}
	users, _ := o.List("users")
	for _, u := range users {
		uo, ok := u.(*tl.Object)
		if !ok || !uo.Is("user") {
			continue
		}
		id, _ := uo.Long("id")
		hash, _ := uo.Long("access_hash")
		if id != h.b.self.ID || hash == 0 {
			continue
		}
		h.peerB = tglite.Peer{Kind: tglite.PeerUser, ID: id, AccessHash: hash}
		ent := tglite.Entities{Users: map[int64]*tglite.User{id: {ID: id, AccessHash: hash}}}
		if err := h.a.msgr.Peers().Learn(ctx, ent, nil); err != nil {
			return "", err
		}
		return "B found, with its access hash", nil
	}
	return "", errors.New("account B is not in the answer (its privacy settings, or not registered)")
}

// send sends a labelled message from A to B.
func (h *Harness) send(ctx context.Context, label string, out tglite.Outgoing) (tglite.Sent, error) {
	if err := h.pace(ctx); err != nil {
		return tglite.Sent{}, err
	}
	out.Text = h.text(label, out.Text)
	s, err := h.a.msgr.Send(ctx, h.peerB, out)
	if err != nil {
		return tglite.Sent{}, fmt.Errorf("send: %w", err)
	}
	if s.AlreadySent {
		return tglite.Sent{}, errors.New("send: AlreadySent for a new random id")
	}
	if s.ID == 0 {
		return tglite.Sent{}, errors.New("send: Telegram's answer names no message id")
	}
	h.sent[label] = sentItem{label: label, sent: s}
	h.order = append(h.order, label)
	return s, nil
}

func (h *Harness) sendText(ctx context.Context) (string, error) {
	s, err := h.send(ctx, lText, tglite.Outgoing{})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("message %d", s.ID), nil
}

func (h *Harness) sendReply(ctx context.Context) (string, error) {
	first, ok := h.sent[lText]
	if !ok {
		return "", errors.New("no text message to reply to")
	}
	s, err := h.send(ctx, lReply, tglite.Outgoing{ReplyTo: first.sent.ID})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("message %d, a reply to %d", s.ID, first.sent.ID), nil
}

func (h *Harness) sendLink(label string, noPreview bool) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		s, err := h.send(ctx, label, tglite.Outgoing{Text: h.cfg.LinkURL, NoPreview: noPreview})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("message %d, no_webpage=%t", s.ID, noPreview), nil
	}
}

func (h *Harness) sendLinkCard(ctx context.Context) (string, error) {
	media, err := tglite.InputMediaWebPage(h.cfg.LinkURL)
	if err != nil {
		return "", err
	}
	s, err := h.send(ctx, lLinkCard, tglite.Outgoing{Text: h.cfg.LinkURL, Media: media})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("message %d", s.ID), nil
}

func (h *Harness) sendPhotoURL(ctx context.Context) (string, error) {
	if h.cfg.ImageURL == "" {
		return "", skipf("no %s; the photo steps use the uploaded photo", EnvImageURL)
	}
	media, err := tglite.InputMediaPhotoExternal(h.cfg.ImageURL)
	if err != nil {
		return "", err
	}
	s, err := h.send(ctx, lPhotoURL, tglite.Outgoing{Media: media})
	if errors.Is(err, tglite.ErrContentRejected) {
		// Telegram could not fetch or read the image: the URL's fault, not the library's; the run goes on with the
		// uploaded photo.
		return "", warnf("Telegram refused the image URL (%v); the photo steps use the uploaded photo", err)
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("message %d", s.ID), nil
}

func (h *Harness) sendPhotoUpload(ctx context.Context) (string, error) {
	data, err := syntheticPNG(1600, 1200)
	if err != nil {
		return "", err
	}
	return h.upload(ctx, lPhotoUp, "l0-photo.png", "image/png", data, true)
}

func (h *Harness) sendFile(label string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		var (
			data []byte
			name = "l0-" + strings.TrimPrefix(label, "file-") + ".bin"
			mime = "application/octet-stream"
		)
		switch label {
		case lFileSmall:
			data = []byte(strings.Repeat("synthetic L0 text file line\n", 80))
			name, mime = "l0-small.txt", "text/plain"
		case lFile512K:
			data = make([]byte, size512K)
		default:
			data = make([]byte, size12M)
		}
		if label != lFileSmall {
			if _, err := rand.Read(data); err != nil {
				return "", err
			}
		}
		return h.upload(ctx, label, name, mime, data, false)
	}
}

// upload uploads data, checks what went up, and sends it as a photo or a file.
func (h *Harness) upload(ctx context.Context, label, name, mime string, data []byte, photo bool) (string, error) {
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	file, info, err := h.a.client.Upload(ctx, bytes.NewReader(data), int64(len(data)), name)
	if err != nil {
		return "", fmt.Errorf("upload: %w", err)
	}
	if info.Size != int64(len(data)) || info.SHA256 != sha256.Sum256(data) {
		return "", errors.New("upload: FileInfo differs from the bytes given")
	}
	parts := intField(file, "parts")
	wantBig := len(data) > 10<<20
	if file.Is("inputFileBig") != wantBig {
		return "", fmt.Errorf("upload: %s for %s", file.Name, sizeOf(int64(len(data))))
	}
	if want := (len(data) + size512K - 1) / size512K; parts != want {
		return "", fmt.Errorf("upload: %d parts, want %d", parts, want)
	}
	var media *tl.Object
	if photo {
		media, err = tglite.InputMediaUploadedPhoto(file)
	} else {
		media, err = tglite.InputMediaUploadedDocument(file, name, mime)
	}
	if err != nil {
		return "", err
	}
	h.uploads[label] = info
	s, err := h.send(ctx, label, tglite.Outgoing{Media: media})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("message %d; %s in %d part(s), %s", s.ID, sizeOf(info.Size), parts, file.Name), nil
}

// sendDuplicate sends one text twice with the same random id: the second is AlreadySent, nothing doubled.
func (h *Harness) sendDuplicate(ctx context.Context) (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		return "", err
	}
	rid := n.Int64() + 1
	first, err := h.send(ctx, lDup, tglite.Outgoing{RandomID: rid})
	if err != nil {
		return "", err
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	again, err := h.a.msgr.Send(ctx, h.peerB, tglite.Outgoing{Text: h.text(lDup, ""), RandomID: rid})
	if err != nil {
		return "", fmt.Errorf("the repeat: %w", err)
	}
	if !again.AlreadySent {
		return "", fmt.Errorf("the repeat was sent again as message %d", again.ID)
	}
	return fmt.Sprintf("message %d once; the repeat AlreadySent", first.ID), nil
}

// syntheticPNG draws a w×h gradient: big enough for Telegram's x (800) and y (1280) sizes.
func syntheticPNG(w, hgt int) ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, w, hgt))
	for y := range hgt {
		for x := range w {
			//nolint:gosec // each value is in 0..255 by construction
			img.Set(x, y, color.RGBA{R: uint8(x * 255 / w), G: uint8(y * 255 / hgt), B: uint8((x ^ y) & 0xff), A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// intField reads an int field of an object as decoded (int32) or as the library built it (a Go int).
func intField(o *tl.Object, name string) int {
	v, _ := o.Get(name)
	switch n := v.(type) {
	case int32:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	}
	return -1
}
