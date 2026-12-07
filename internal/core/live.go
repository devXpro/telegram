package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"

	"github.com/devXpro/telegram/internal/store"
	"github.com/devXpro/telegram/internal/tgclient"
	"github.com/devXpro/telegram/internal/vault"
	"github.com/devXpro/telegram/pkg/tglite"
)

// live is a person's running client, started on their first call and stopped after IdleStop without one, with the
// person's Messenger over it (the person's peer cache, the module's pace).
type live struct {
	conn  tgclient.Conn
	msgr  *tglite.Messenger
	self  self
	inUse int
	last  time.Time
	// chats is the person's chat list, loaded on first need (nil until then); learned are the chats met in search
	// results beyond it. Both in memory only, under person.mu.
	chats   *chatList
	learned map[string]*chat
}

func (l *live) dead() bool {
	select {
	case <-l.conn.Done():
		return true
	default:
		return false
	}
}

// use takes p's live client for a call, nil when there is none running.
func (p *person) use(now time.Time) (l *live, stale *live) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l = p.live
	switch {
	case l == nil:
		return nil, nil
	case l.dead():
		p.live = nil
		return nil, l
	}
	l.inUse++
	l.last = now
	return l, nil
}

func (p *person) release(l *live, now time.Time) {
	p.mu.Lock()
	l.inUse--
	l.last = now
	p.mu.Unlock()
}

// box opens a person's data key.
func (s *Service) box(c Caller, wrapped []byte) (*vault.Box, error) {
	key, err := vault.Unwrap(s.cfg.KEK, wrapped, c.Acc, c.Sub)
	if err != nil {
		return nil, err
	}
	return vault.NewBox(key, c.Acc, c.Sub)
}

// writeThrough stores every later session save of a connected person, sealed. A failed write is logged and does
// not stop the client: the session in its memory stays right, and the next save stores it.
func (s *Service) writeThrough(c Caller, box *vault.Box) func(context.Context, []byte) error {
	return func(ctx context.Context, data []byte) error {
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := s.st.SetSession(wctx, c.Acc, c.Sub, box.Seal(data, fieldSession)); err != nil {
			s.log.Warn("a session write could not be stored", zap.Error(err))
		}
		return nil
	}
}

// newLive makes the live client of a connected person over conn: their Messenger with their peer cache.
func (s *Service) newLive(c Caller, p *person, conn tgclient.Conn, box *vault.Box, me self) *live {
	peers := tglite.NewPeers(&peerStore{s: s, c: c, box: box})
	if me.ID != 0 {
		peers.SetSelf(me.ID)
	}
	msgr := tglite.NewMessenger(paced{Invoker: conn, p: p}, peers, s.log.Named("tglite"))
	msgr.SetClock(s.now) // a private chat's protection is trusted a minute of the module's clock
	return &live{conn: conn, self: me, last: s.now(), msgr: msgr}
}

// Refusals of the tools.
func (s *Service) notSetUp() error {
	return &Error{Code: "not_set_up", Words: "Telegram is not set up on this Family Hub yet: its owner has to deploy " +
		"the module with the hub's Telegram app (TG_API_ID and TG_API_HASH)."}
}

func (s *Service) notConnected() error {
	return &Error{Code: "not_connected", Words: "Your Telegram is not connected. Connect it in the Family Hub: " +
		s.connectURL() + " (the Telegram card)."}
}

func (s *Service) ended() error {
	return &Error{Code: "session_ended", Words: "Your Telegram session has ended: it was closed in Telegram's list of " +
		"devices, or by Telegram. Connect again in the Family Hub: " + s.connectURL() + " (the Telegram card)."}
}

func unreachable() error {
	return &Error{Code: "unavailable", Words: "Telegram did not answer. Try again in a minute."}
}

func protected() error {
	return &Error{Code: "protected", Words: "This chat or message restricts saving content (Telegram's \"Restrict " +
		"saving content\"): its media cannot be downloaded or sent on, and the module respects that."}
}

// client returns c's running client, starting one with the stored session when there is none; call release when
// the call is done.
func (s *Service) client(ctx context.Context, c Caller, p *person) (l *live, release func(), err error) {
	if l, stale := p.use(s.now()); l != nil {
		return l, func() { p.release(l, s.now()) }, nil
	} else if stale != nil {
		stale.conn.Close()
	}
	p.start.Lock()
	defer p.start.Unlock()
	if l, _ := p.use(s.now()); l != nil { // another call started it meanwhile
		return l, func() { p.release(l, s.now()) }, nil
	}
	if s.cfg.Dialer == nil {
		return nil, nil, s.notSetUp()
	}
	rec, err := s.st.Get(ctx, c.Acc, c.Sub)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, nil, s.notConnected()
	case err != nil:
		return nil, nil, err
	case rec.State != store.StateConnected || len(rec.Session) == 0:
		return nil, nil, s.ended()
	}
	box, err := s.box(c, rec.Key)
	if err != nil {
		return nil, nil, err
	}
	data, err := box.Open(rec.Session, fieldSession)
	if err != nil {
		return nil, nil, err
	}
	var me self
	if raw, err := box.Open(rec.Self, fieldSelf); err == nil && raw != nil {
		_ = json.Unmarshal(raw, &me)
	}
	sctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	conn, err := s.startClient(sctx, p, &sessionStore{data: data, persist: s.writeThrough(c, box)})
	switch {
	case errors.Is(err, errBusy):
		return nil, nil, busy()
	case err != nil:
		s.log.Warn("a client did not start", zap.Error(err))
		p.failed("unreachable")
		return nil, nil, unreachable()
	}
	l = s.newLive(c, p, conn, box, me)
	l.inUse = 1
	p.mu.Lock()
	p.live = l
	p.mu.Unlock()
	return l, func() { p.release(l, s.now()) }, nil
}

func (p *person) failed(why string) {
	p.mu.Lock()
	p.fail = why
	p.mu.Unlock()
}

// call runs f with c's client within callTimeout and turns what fails into the words the person hears.
func (s *Service) call(ctx context.Context, c Caller, f func(ctx context.Context, p *person, l *live) (string, error)) (string, error) {
	return run(ctx, s, c, callTimeout, f)
}

// run runs f with c's client within timeout and turns what fails into the words the person hears.
func run[T any](ctx context.Context, s *Service, c Caller, timeout time.Duration,
	f func(ctx context.Context, p *person, l *live) (T, error),
) (T, error) {
	var zero T
	p := s.person(c)
	l, release, err := s.client(ctx, c, p)
	if err != nil {
		return zero, err
	}
	defer release()
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := f(cctx, p, l)
	if err != nil {
		return zero, s.telegramErr(c, p, err)
	}
	p.failed("")
	return out, nil
}

// telegramErr turns the error of a Telegram call into a refusal; a session that Telegram ended is marked revoked.
func (s *Service) telegramErr(c Caller, p *person, err error) error {
	var (
		e     *Error
		flood *tglite.FloodWaitError
	)
	switch {
	case errors.As(err, &e):
		return e
	case errors.Is(err, tglite.ErrSessionRevoked):
		if errors.Is(err, tglite.ErrAuthKeyDuplicated) {
			s.log.Error("Telegram saw a person's session used from two places at once and ended it")
		}
		s.revoke(c, p)
		return s.ended()
	case errors.As(err, &flood):
		return &Error{Code: "flood_wait", Words: fmt.Sprintf("Telegram asks to wait %s before more requests like "+
			"this one. Try again then.", flood.Wait.Round(time.Second))}
	case errors.Is(err, errPaced):
		return &Error{Code: "busy", Words: "Too many Telegram requests at once. Try again in a few seconds."}
	case errors.Is(err, tglite.ErrProtectedContent):
		return protected()
	case errors.Is(err, tglite.ErrUnknownPeer):
		return &Error{Code: "unknown_chat", Words: "Telegram does not know that chat for your account now. List your " +
			"chats with telegram_chats and use a ref it shows."}
	}
	if rpc, ok := tgerr.As(err); ok {
		return &Error{Code: "telegram_refused", Words: "Telegram refused the request (" + rpc.Type + ")."}
	}
	s.log.Warn("a Telegram call failed", zap.Error(err))
	p.failed("unreachable")
	return unreachable()
}

// revoke marks c's session as ended by Telegram and stops its client.
func (s *Service) revoke(c Caller, p *person) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.st.Revoke(ctx, c.Acc, c.Sub, s.now().UnixMilli()); err != nil {
		s.log.Error("an ended session could not be marked", zap.Error(err))
	}
	p.mu.Lock()
	l := p.live
	p.live = nil
	p.drafts = map[string]*draft{}
	p.mu.Unlock()
	if l != nil {
		go l.conn.Close()
	}
	s.log.Info("a person's Telegram session was ended in Telegram")
}
