package core

import (
	"context"
	"errors"
	"sync"

	"github.com/devXpro/family-hub/pkg/contract"
	"go.uber.org/zap"

	"github.com/devXpro/telegram/internal/store"
)

// erase ends c's Telegram session (a log out on Telegram's side: best effort, bounded) and forgets everything of
// them: the pending login, the client, the drafts, and the stored record with the wrapped key, the session and the
// peer cache. Called with p.setup held.
func (s *Service) erase(ctx context.Context, c Caller, p *person) error {
	p.start.Lock()
	defer p.start.Unlock()
	s.dropLogin(p)
	p.mu.Lock()
	l := p.live
	p.live = nil
	p.drafts = map[string]*draft{}
	p.fail = ""
	p.mu.Unlock()

	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), logoutTimeout)
	defer cancel()
	switch {
	case l != nil && !l.dead():
		if err := l.conn.LogOut(lctx); err != nil {
			s.log.Warn("a log out failed", zap.Error(err))
		}
		l.conn.Close()
	default:
		if l != nil {
			l.conn.Close()
		}
		s.logOutStored(lctx, c, p)
	}
	return s.st.Delete(ctx, c.Acc, c.Sub)
}

// logOutStored starts a client with c's stored session only to log it out. Called with p.start held: the client is
// the person's one client while it runs.
func (s *Service) logOutStored(ctx context.Context, c Caller, p *person) {
	if s.cfg.Dialer == nil {
		return
	}
	rec, err := s.st.Get(ctx, c.Acc, c.Sub)
	if err != nil || rec.State != store.StateConnected || len(rec.Session) == 0 {
		return
	}
	box, err := s.box(c, rec.Key)
	if err != nil {
		s.log.Warn("a stored session cannot be opened to log it out", zap.Error(err))
		return
	}
	data, err := box.Open(rec.Session, fieldSession)
	if err != nil {
		s.log.Warn("a stored session cannot be opened to log it out", zap.Error(err))
		return
	}
	conn, err := s.startClient(ctx, p, &sessionStore{data: data}) // memory only: the record goes next
	if err != nil {
		s.log.Warn("a client to log out did not start", zap.Error(err))
		return
	}
	defer conn.Close()
	if err := conn.LogOut(ctx); err != nil {
		s.log.Warn("a log out failed", zap.Error(err))
	}
}

// DeletePerson erases a person the hub removed or deactivated (DELETE /hub/v1/person/{person}).
func (s *Service) DeletePerson(ctx context.Context, account, person string) error {
	c := Caller{Acc: account, Sub: person}
	p := s.person(c)
	p.setup.Lock()
	defer p.setup.Unlock()
	if err := s.erase(ctx, c, p); err != nil {
		return err
	}
	s.mu.Lock()
	if s.people[c] == p { // another deletion may have dropped it already
		delete(s.people, c)
	}
	s.mu.Unlock()
	return nil
}

// current reports whether p is still c's record: false once the hub deleted the person (DeletePerson).
func (s *Service) current(c Caller, p *person) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.people[c] == p
}

// DeleteAccount erases every person of an account (DELETE /hub/v1/account): the module was switched off for the
// family, or the family was deleted.
func (s *Service) DeleteAccount(ctx context.Context, account string) error {
	stored, err := s.st.People(ctx, account)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, sub := range stored {
		seen[sub] = true
	}
	s.mu.Lock()
	for c := range s.people {
		if c.Acc == account {
			seen[c.Sub] = true
		}
	}
	s.mu.Unlock()
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for sub := range seen {
		wg.Go(func() {
			if err := s.DeletePerson(ctx, account, sub); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return s.st.DeleteAccount(ctx, account)
}

// Status answers GET /hub/v1/status for the person who looks: their own connection. The detail holds no personal
// data.
func (s *Service) Status(ctx context.Context, c Caller) contract.Status {
	if err := s.st.Ping(ctx); err != nil {
		return contract.Status{Detail: "The database does not answer."}
	}
	rec, err := s.st.Get(ctx, c.Acc, c.Sub)
	connected := err == nil && rec.State == store.StateConnected
	switch {
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return contract.Status{Detail: "The database does not answer."}
	case !s.Configured():
		return contract.Status{Configured: connected, Detail: "Telegram is not set up on this hub: the module runs " +
			"without its Telegram app (TG_API_ID, TG_API_HASH)."}
	case err != nil:
		return contract.Status{Healthy: true, Detail: "Not connected."}
	case rec.State == store.StateRevoked:
		return contract.Status{Detail: "The session was ended in Telegram: connect again."}
	}
	p := s.peek(c)
	fail := ""
	if p != nil {
		p.mu.Lock()
		fail = p.fail
		p.mu.Unlock()
	}
	if fail != "" {
		return contract.Status{Configured: true, Detail: "Connected; Telegram did not answer the last request."}
	}
	return contract.Status{Configured: true, Healthy: true, Detail: "Connected."}
}
