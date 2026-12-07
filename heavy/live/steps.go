package live

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
)

// steps is the run, in order. A failure stops it; the cleanup (7.x) runs anyway.
func (h *Harness) steps() []step {
	return []step{
		{id: "1.1", name: "A: connect; help.getConfig must say test_mode", run: h.connect(h.a)},
		{id: "1.2", name: "A: log in (sign up when new)", run: h.loginStep(h.a)},
		{id: "1.3", name: "B: connect; help.getConfig must say test_mode", run: h.connect(h.b)},
		{id: "1.4", name: "B: log in (sign up when new)", run: h.loginStep(h.b)},
		{id: "2.1", name: "A: set a cloud password (gotd auth, setup only)", run: h.setPassword},
		{id: "2.2", name: "A: log out, drop the session", run: h.logOutA},
		{id: "2.3", name: "A: SendCode, SignIn = ErrPasswordNeeded, CheckPassword (SRP)", run: h.loginWithPassword},
		{id: "3.1", name: "A: find B by phone (contacts.importContacts)", run: h.findB},
		{id: "3.2", name: "A->B: plain text", run: h.sendText},
		{id: "3.3", name: "A->B: a reply", run: h.sendReply},
		{id: "3.4", name: "A->B: a link, preview on", run: h.sendLink(lLinkOn, false)},
		{id: "3.5", name: "A->B: a link card (inputMediaWebPage, optional)", run: h.sendLinkCard},
		{id: "3.6", name: "A->B: a link, preview off", run: h.sendLink(lLinkOff, true)},
		{id: "3.7", name: "A->B: a photo by URL (inputMediaPhotoExternal)", run: h.sendPhotoURL},
		{id: "3.8", name: "A->B: an uploaded photo (generated PNG)", run: h.sendPhotoUpload},
		{id: "3.9", name: "A->B: a small uploaded file", run: h.sendFile(lFileSmall)},
		{id: "3.10", name: "A->B: an uploaded file of exactly 512 KiB", run: h.sendFile(lFile512K)},
		{id: "3.11", name: "A->B: an uploaded 12 MiB file (saveBigFilePart)", run: h.sendFile(lFile12M)},
		{id: "3.12", name: "A->B: the same random id twice = AlreadySent", run: h.sendDuplicate},
		{id: "4.1", name: "B: dialogs (A's chat, with its access hash)", run: h.readDialogs},
		{id: "4.2", name: "B: history (each message of the run once)", run: h.readHistory},
		{id: "4.3", name: "B: search in the chat with A", run: h.search(false)},
		{id: "4.4", name: "B: global search", run: h.search(true)},
		{id: "4.5", name: "B: messages by id", run: h.readByID},
		{id: "4.6", name: "B: download the photos, sizes x and y", run: h.downloadPhotos},
		{id: "4.7", name: "B: download the small and 512 KiB files, SHA-256", run: h.downloadFiles(lFileSmall, lFile512K)},
		{id: "4.8", name: "B: download the 12 MiB file, SHA-256", run: h.downloadFiles(lFile12M)},
		{id: "4.9", name: "B->A: re-send the received photo (media_ref)", run: h.resendPhoto},
		{id: "4.10", name: "B: mark read; A sees its messages read", run: h.markRead},
		{id: "5.1", name: "health: client stats", run: h.stats},
		{id: "5.2", name: "health: the DCs that served the files", run: h.filesDCs},
		{id: "5.3", name: "health: the DC list after help.getConfig", run: h.dcList},
		{id: "6.1", name: "B: a group with A, protected (noforwards)", run: h.makeProtectedGroup},
		{id: "6.2", name: "B: a photo into the protected group", run: h.postProtected},
		{id: "6.3", name: "A: re-send from it refused locally (ErrProtectedContent)", run: h.refuseProtected},
		{id: "6.4", name: "A: restrict saving content in the private chat with B (toggle)", run: h.protectPrivate},
		{id: "6.5", name: "B: accept A's request (toggle with request_msg_id)", run: h.acceptPrivate},
		{id: "6.6", name: "B: the private chat is protected; download and re-send of A's photo refused locally", run: h.refusePrivate},
		{id: "7.1", name: "cleanup: B deletes the group", always: true, run: h.deleteGroup},
		{id: "7.2", name: "cleanup: the private chat's protection off", always: true, run: h.unprotectPrivate},
		{id: "7.3", name: "cleanup: A's cloud password removed (if the run set it)", always: true, run: h.removePassword},
		{id: "7.4", name: "cleanup: log A and B out", always: true, run: h.logOutAll},
		{id: "7.5", name: "cleanup: scratch directory (TGLITE_LIVE_CLEAN=1)", always: true, run: h.clean},
	}
}

// gotdInvoker lets gotd's tg and auth packages call Telegram over a tglite client (InvokeRaw): the setup steps
// use them, never the library.
type gotdInvoker struct{ c *tglite.Client }

func (g gotdInvoker) Invoke(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
	return g.c.InvokeRaw(ctx, tglite.Call{Once: true}, in, out)
}

// connect starts the account's client and refuses to go on unless the server says it is a test DC.
func (h *Harness) connect(acc *account) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		if err := h.start(acc); err != nil {
			return "", err
		}
		cfg, err := h.getConfig(ctx, acc)
		if err != nil {
			return "", err
		}
		if mode, _ := cfg.Bool("test_mode"); !mode {
			h.unsafe = true
			h.a.halt()
			h.b.halt()
			return "", errors.New("the server does not say test_mode: stopped, nothing more is sent")
		}
		dc, _ := cfg.Int("this_dc")
		return fmt.Sprintf("test_mode, this_dc %d, home DC %d", dc, acc.client.Session().HomeDC), nil
	}
}

// getConfig calls help.getConfig.
func (h *Harness) getConfig(ctx context.Context, acc *account) (*tl.Object, error) {
	if err := h.pace(ctx); err != nil {
		return nil, err
	}
	v, err := acc.client.Invoke(ctx, "help.getConfig")
	if err != nil {
		return nil, fmt.Errorf("help.getConfig: %w", err)
	}
	o, ok := v.(*tl.Object)
	if !ok || !o.Is("config") {
		return nil, errors.New("help.getConfig: not a config")
	}
	return o, nil
}

func (h *Harness) loginStep(acc *account) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		pw := ""
		if acc == h.a {
			var err error
			if pw, err = h.knownPassword(); err != nil {
				return "", err
			}
		}
		note, err := h.login(ctx, acc, pw)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s; home DC %d", note, acc.client.Session().HomeDC), nil
	}
}

// login logs acc in: the stored session if it still works, else a code, a sign-up for a new number (test DCs only,
// through the generic Invoke: the library never signs up) and the cloud password when the account has one.
func (h *Harness) login(ctx context.Context, acc *account, password string) (string, error) {
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	self, err := acc.client.Self(ctx)
	if err == nil {
		acc.self = self
		return "the stored session is logged in", nil
	}
	if !errors.Is(err, tglite.ErrSessionRevoked) {
		return "", fmt.Errorf("self: %w", err)
	}
	sent, err := acc.client.SendCode(ctx, acc.phone)
	if err != nil {
		return "", fmt.Errorf("send code: %w", err)
	}
	if sent.Self != nil {
		acc.self = *sent.Self
		return "logged in without a code", nil
	}
	note := "code via " + sent.Type.String()
	self, err = acc.client.SignIn(ctx, acc.phone, sent, loginCode(acc.phone, sent.Length))
	switch {
	case err == nil:
	case errors.Is(err, tglite.ErrSignUpRequired):
		if self, err = h.signUp(ctx, acc, sent); err != nil {
			return "", err
		}
		note += ", signed up"
	case errors.Is(err, tglite.ErrPasswordNeeded):
		if password == "" {
			return "", fmt.Errorf("account %s has a cloud password the harness does not know: set %s, or use other "+
				"test accounts", acc.name, EnvPassword)
		}
		if self, err = acc.client.CheckPassword(ctx, []byte(password)); err != nil {
			return "", fmt.Errorf("check password: %w", err)
		}
		note += ", cloud password"
	case errors.Is(err, tglite.ErrCodeInvalid):
		return "", fmt.Errorf("sign in: %w (the test DCs may no longer provision this number: use pre-registered "+
			"test accounts, README)", err)
	default:
		return "", fmt.Errorf("sign in: %w", err)
	}
	acc.self = self
	return note, nil
}

// signUp registers a new test account (auth.signUp through the generic Invoke).
func (h *Harness) signUp(ctx context.Context, acc *account, sent tglite.SentCode) (tglite.Self, error) {
	if err := h.pace(ctx); err != nil {
		return tglite.Self{}, err
	}
	v, err := acc.client.InvokeCall(ctx, tglite.Call{Once: true}, "auth.signUp",
		tl.F("no_joined_notifications", true),
		tl.F("phone_number", acc.phone),
		tl.F("phone_code_hash", sent.Hash),
		tl.F("first_name", acc.first),
		tl.F("last_name", "L0"))
	if err != nil {
		return tglite.Self{}, fmt.Errorf("sign up: %w", err)
	}
	o, ok := v.(*tl.Object)
	if !ok || !o.Is("auth.authorization") {
		return tglite.Self{}, errors.New("sign up: no authorization")
	}
	self, err := acc.client.Self(ctx)
	if err != nil {
		return tglite.Self{}, fmt.Errorf("self after sign up: %w", err)
	}
	return self, nil
}

// setPassword gives A a cloud password with gotd's auth package, unless A has one the run knows.
func (h *Harness) setPassword(ctx context.Context) (string, error) {
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	api := tg.NewClient(gotdInvoker{h.a.client})
	p, err := api.AccountGetPassword(ctx)
	if err != nil {
		return "", fmt.Errorf("account.getPassword: %w", err)
	}
	known, err := h.knownPassword()
	if err != nil {
		return "", err
	}
	if p.HasPassword {
		if known == "" {
			return "", fmt.Errorf("account A already has a cloud password the harness does not know: set %s", EnvPassword)
		}
		return "A already has the known password", nil
	}
	pw := h.cfg.Password
	if pw == "" {
		raw := make([]byte, 16)
		if _, err := rand.Read(raw); err != nil {
			return "", err
		}
		pw = hex.EncodeToString(raw)
		// Kept before it is set: a run that stops halfway still knows it.
		if err := writeSecret(filepath.Join(h.cfg.Dir, passwordFile), []byte(pw)); err != nil {
			return "", err
		}
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	if err := auth.NewClient(api, rand.Reader, 0, "").UpdatePassword(ctx, pw, auth.UpdatePasswordOptions{}); err != nil {
		return "", fmt.Errorf("set the password: %w", err)
	}
	h.passwordSet = true
	if h.cfg.Password == "" {
		return "set; a generated password, kept in the scratch directory", nil
	}
	return "set; the password from " + EnvPassword, nil
}

// logOutA logs A out and drops its session, so the next login makes a new auth key.
func (h *Harness) logOutA(ctx context.Context) (string, error) {
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	if err := h.a.client.LogOut(ctx); err != nil {
		return "", fmt.Errorf("log out: %w", err)
	}
	if id := h.a.client.Session().UserID; id != 0 {
		return "", errors.New("the session still has a user after the logout")
	}
	h.a.halt()
	if err := h.a.store.remove(); err != nil {
		return "", err
	}
	return "logged out; session dropped", nil
}

// loginWithPassword logs A in again through the library's whole password flow.
func (h *Harness) loginWithPassword(ctx context.Context) (string, error) {
	before := h.a.self.ID
	if err := h.start(h.a); err != nil {
		return "", err
	}
	pw, err := h.knownPassword()
	if err != nil {
		return "", err
	}
	if pw == "" {
		return "", errors.New("no known password")
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	sent, err := h.a.client.SendCode(ctx, h.a.phone)
	if err != nil {
		return "", fmt.Errorf("send code: %w", err)
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	_, err = h.a.client.SignIn(ctx, h.a.phone, sent, loginCode(h.a.phone, sent.Length))
	if !errors.Is(err, tglite.ErrPasswordNeeded) {
		return "", fmt.Errorf("sign in: want ErrPasswordNeeded, got %w", err)
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	self, err := h.a.client.CheckPassword(ctx, []byte(pw))
	if err != nil {
		return "", fmt.Errorf("check password: %w", err)
	}
	if self.ID != before {
		return "", errors.New("CheckPassword logged in another user")
	}
	h.a.self = self
	return fmt.Sprintf("logged in by SRP; home DC %d", h.a.client.Session().HomeDC), nil
}
