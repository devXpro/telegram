package live

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
)

// maxUpdatesDropped is where the dropped updates stop being "about zero": every request asks for none.
const maxUpdatesDropped = 20

// stats reports both clients' counters.
func (h *Harness) stats(context.Context) (string, error) {
	var notes []string
	var many []string
	for _, acc := range []*account{h.a, h.b} {
		s := acc.client.Stats()
		notes = append(notes, fmt.Sprintf("%s: home DC %d, updates dropped %d, connects %d (failed %d), retries %d, "+
			"flood waits %d, config refreshes %d, auth imports %d", acc.name, acc.client.Session().HomeDC,
			s.UpdatesDropped, s.Connects, s.ConnectFailures, s.Retries, s.FloodWaits, s.ConfigRefreshes, s.AuthImports))
		if s.UpdatesDropped > maxUpdatesDropped {
			many = append(many, acc.name)
		}
	}
	note := strings.Join(notes, "; ")
	if len(many) > 0 {
		return note, warnf("updates dropped above %d for %s", maxUpdatesDropped, strings.Join(many, ", "))
	}
	return note, nil
}

// filesDCs says which DC each download came from, against the home DC.
func (h *Harness) filesDCs(context.Context) (string, error) {
	if len(h.fileDCs) == 0 {
		return "", errors.New("no downloads")
	}
	return fmt.Sprintf("B's home DC %d; %s", h.b.client.Session().HomeDC, strings.Join(h.fileDCs, ", ")), nil
}

// dcList summarizes help.getConfig's DC list: addresses per DC by kind, no addresses printed.
func (h *Harness) dcList(ctx context.Context) (string, error) {
	cfg, err := h.getConfig(ctx, h.b)
	if err != nil {
		return "", err
	}
	if mode, _ := cfg.Bool("test_mode"); !mode {
		return "", errors.New("help.getConfig no longer says test_mode")
	}
	opts, _ := cfg.List("dc_options")
	type count struct{ v4, v6, media, cdn, obfuscated int }
	per := map[int32]*count{}
	for _, v := range opts {
		o, ok := v.(*tl.Object)
		if !ok {
			continue
		}
		id, _ := o.Int("id")
		c := per[id]
		if c == nil {
			c = &count{}
			per[id] = c
		}
		if ipv6, _ := o.Bool("ipv6"); ipv6 {
			c.v6++
		} else {
			c.v4++
		}
		if m, _ := o.Bool("media_only"); m {
			c.media++
		}
		if m, _ := o.Bool("cdn"); m {
			c.cdn++
		}
		if m, _ := o.Bool("tcpo_only"); m {
			c.obfuscated++
		}
	}
	ids := make([]int32, 0, len(per))
	for id := range per {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		c := per[id]
		parts = append(parts, fmt.Sprintf("DC %d: %d v4 + %d v6 (%d media-only, %d cdn, %d obfuscated-only)",
			id, c.v4, c.v6, c.media, c.cdn, c.obfuscated))
	}
	this, _ := cfg.Int("this_dc")
	return fmt.Sprintf("test_mode, this_dc %d; %s", this, strings.Join(parts, "; ")), nil
}

// makeProtectedGroup has B make a basic group with A and turn on noforwards.
func (h *Harness) makeProtectedGroup(ctx context.Context) (string, error) {
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	v, err := h.b.client.Invoke(ctx, "messages.createChat",
		tl.F("users", []*tl.Object{tl.Obj("inputUser", tl.F("user_id", h.peerA.ID), tl.F("access_hash", h.peerA.AccessHash))}),
		tl.F("title", h.marker+" protected"))
	if err != nil {
		return "", skipf("Telegram refused the group: %v", err)
	}
	id, ok := createdChat(v)
	if !ok {
		return "", errors.New("messages.createChat: no chat in the answer")
	}
	h.group = tglite.Peer{Kind: tglite.PeerChat, ID: id}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	if _, err := h.b.client.Invoke(ctx, "messages.toggleNoForwards",
		tl.F("peer", tl.Obj("inputPeerChat", tl.F("chat_id", id))), tl.F("enabled", true)); err != nil {
		return "", skipf("Telegram refused noforwards on the group: %v", err)
	}
	return "group made, noforwards on", nil
}

// createdChat reads the new chat's id from messages.invitedUsers (or a bare Updates).
func createdChat(v tl.Value) (int64, bool) {
	o, ok := v.(*tl.Object)
	if !ok {
		return 0, false
	}
	if o.Is("messages.invitedUsers") {
		if o, ok = o.Obj("updates"); !ok {
			return 0, false
		}
	}
	chats, _ := o.List("chats")
	for _, c := range chats {
		if co, ok := c.(*tl.Object); ok && co.Is("chat") {
			id, _ := co.Long("id")
			return id, id != 0
		}
	}
	return 0, false
}

// postProtected has B re-send the received photo into the protected group.
func (h *Harness) postProtected(ctx context.Context) (string, error) {
	if h.group.IsZero() {
		return "", skipf("no protected group")
	}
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
	s, err := h.b.msgr.Send(ctx, h.group, tglite.Outgoing{Text: h.text(lProtected, ""), Media: media, Source: m.Media})
	if err != nil {
		return "", fmt.Errorf("send: %w", err)
	}
	return fmt.Sprintf("message %d", s.ID), nil
}

// refuseProtected has A read the protected group and try to re-send its photo: both the builder and Send refuse
// before any request.
func (h *Harness) refuseProtected(ctx context.Context) (string, error) {
	if h.group.IsZero() {
		return "", skipf("no protected group")
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	page, err := h.a.msgr.History(ctx, h.group, tglite.HistoryQuery{Limit: 20})
	if err != nil {
		return "", fmt.Errorf("account A reads the group: %w", err)
	}
	var m *tglite.Message
	for i := range page.Messages {
		if h.labelOf(page.Messages[i].Text) == lProtected {
			m = &page.Messages[i]
		}
	}
	if m == nil || m.Media == nil || m.Media.Raw == nil {
		return "", errors.New("account A does not see the group's photo")
	}
	if !m.Protected || !m.Media.Protected {
		return "", errors.New("the group's photo is not marked protected")
	}
	if _, err := tglite.InputMediaPhoto(m.Media.Raw, m.Media.Protected); !errors.Is(err, tglite.ErrProtectedContent) {
		return "", wantProtected("InputMediaPhoto", err)
	}
	forged, err := tglite.InputMediaPhoto(m.Media.Raw, false)
	if err != nil {
		return "", err
	}
	_, err = h.a.msgr.Send(ctx, h.peerB, tglite.Outgoing{Text: h.text("forbidden", ""), Media: forged, Source: m.Media})
	if !errors.Is(err, tglite.ErrProtectedContent) {
		return "", wantProtected("Send", err)
	}
	return "InputMediaPhoto and Send both refused", nil
}

// deleteGroup has B delete the protected group.
func (h *Harness) deleteGroup(ctx context.Context) (string, error) {
	switch {
	case h.unsafe:
		return "", skipf("not a test server: nothing sent")
	case h.group.IsZero():
		return "", skipf("no group")
	case h.b.client == nil:
		return "", warnf("B is not running; the group stays")
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	if _, err := h.b.client.Invoke(ctx, "messages.deleteChat", tl.F("chat_id", h.group.ID)); err != nil {
		return "", warnf("messages.deleteChat: %v", err)
	}
	return "deleted", nil
}

// removePassword removes the cloud password the run set, so the account is as it was.
func (h *Harness) removePassword(ctx context.Context) (string, error) {
	switch {
	case h.unsafe:
		return "", skipf("not a test server: nothing sent")
	case !h.passwordSet:
		return "", skipf("the run set no password")
	case h.a.client == nil:
		return "", warnf("A is not running; the password stays (kept in the scratch directory)")
	}
	pw, err := h.knownPassword()
	if err != nil {
		return "", err
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	api := tg.NewClient(gotdInvoker{h.a.client})
	p, err := api.AccountGetPassword(ctx)
	if err != nil {
		return "", warnf("account.getPassword: %v", err)
	}
	if !p.HasPassword {
		return "no password any more", nil
	}
	old, err := auth.PasswordHash([]byte(pw), p.SRPID, p.SRPB, p.SecureRandom, p.CurrentAlgo)
	if err != nil {
		return "", warnf("the password proof: %v", err)
	}
	if err := h.pace(ctx); err != nil {
		return "", err
	}
	if _, err := api.AccountUpdatePasswordSettings(ctx, &tg.AccountUpdatePasswordSettingsRequest{
		Password: old,
		NewSettings: tg.AccountPasswordInputSettings{
			NewAlgo:         &tg.PasswordKdfAlgoUnknown{},
			NewPasswordHash: []byte{},
		},
	}); err != nil {
		return "", warnf("account.updatePasswordSettings: %v", err)
	}
	h.passwordSet = false
	if h.cfg.Password == "" {
		if err := os.Remove(filepath.Join(h.cfg.Dir, passwordFile)); err != nil {
			return "", warnf("removed; the password file stays: %v", err)
		}
	}
	return "removed", nil
}

// logOutAll logs out the accounts whose clients run and stops them.
func (h *Harness) logOutAll(ctx context.Context) (string, error) {
	if h.unsafe {
		return "", skipf("not a test server: nothing sent")
	}
	var notes, bad []string
	for _, acc := range []*account{h.a, h.b} {
		if acc.client == nil {
			notes = append(notes, acc.name+" not running")
			continue
		}
		if err := h.pace(ctx); err != nil {
			return "", err
		}
		if err := acc.client.LogOut(ctx); err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", acc.name, err))
		} else {
			notes = append(notes, acc.name+" logged out")
		}
		acc.halt()
	}
	if len(bad) > 0 {
		return strings.Join(notes, ", "), warnf("log out: %s", strings.Join(bad, "; "))
	}
	return strings.Join(notes, ", "), nil
}

// clean removes the scratch directory when asked.
func (h *Harness) clean(context.Context) (string, error) {
	if !h.cfg.Clean {
		return "", skipf("kept (set %s=1 to remove it)", EnvClean)
	}
	if h.passwordSet {
		return "", warnf("kept: it holds A's password, which is still set")
	}
	if err := cleanDir(h.cfg.Dir); err != nil {
		return "", warnf("%v", err)
	}
	return "removed", nil
}

// wantProtected is the failure of a call that should have refused with ErrProtectedContent.
func wantProtected(what string, err error) error {
	if err == nil {
		return fmt.Errorf("%s: want ErrProtectedContent, it went through", what)
	}
	return fmt.Errorf("%s: want ErrProtectedContent, got: %w", what, err)
}
