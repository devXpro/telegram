package core

import (
	"context"
	"errors"

	"go.uber.org/zap"

	"github.com/devXpro/telegram/internal/tgclient"
	"github.com/devXpro/telegram/pkg/tglite"
)

// The registry of clients: every client of a person starts through startClient, with person.start held, so that
//
//   - a person has at most one client at a time, its last one (person.conn): a new one starts only after the last
//     one's Done is closed, whoever stopped it (an idle sweep, a revoked session, a new login, an erasure). Two
//     clients over one session would make Telegram end it (AUTH_KEY_DUPLICATED);
//   - at most MaxClients people have a client running or starting; a new one stops the least recently used idle
//     live client of someone else first, or is refused with errBusy when every client is busy.

// errBusy is a client start refused because MaxClients people use Telegram right now.
var errBusy = errors.New("core: every Telegram client of the module is busy")

func busy() error {
	return &Error{Code: "busy", Words: "Telegram is busy on this hub: too many people use it right now. Try again " +
		"in a minute."}
}

// running reports whether a client of p runs or starts; call with p.mu held.
func (p *person) running() bool {
	if p.dialing {
		return true
	}
	if p.conn == nil {
		return false
	}
	select {
	case <-p.conn.Done():
		return false
	default:
		return true
	}
}

// startClient starts a client of p with store, once p's last client has stopped. Call with p.start held.
func (s *Service) startClient(ctx context.Context, p *person, store tglite.SessionStore) (tgclient.Conn, error) {
	p.mu.Lock()
	last := p.conn
	p.mu.Unlock()
	if last != nil {
		select {
		case <-last.Done():
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := s.reserve(p); err != nil {
		return nil, err
	}
	conn, err := s.cfg.Dialer.Dial(ctx, store)
	p.mu.Lock()
	p.dialing = false
	if err == nil {
		p.conn = conn
	}
	p.mu.Unlock()
	return conn, err
}

// reserve counts p's client against MaxClients, first stopping the least recently used idle live client of someone
// else when the module is at the limit. errBusy when nobody's client can be stopped.
func (s *Service) reserve(p *person) error {
	for range s.cfg.MaxClients + 1 {
		s.mu.Lock()
		running := 0
		var (
			victim     *person
			victimLive *live
		)
		for _, q := range s.people {
			if q == p {
				continue
			}
			q.mu.Lock()
			if q.running() {
				running++
				if l := q.live; l != nil && l.inUse == 0 && q.login == nil && !q.dialing && l.conn == q.conn &&
					(victimLive == nil || l.last.Before(victimLive.last)) {
					victim, victimLive = q, l
				}
			}
			q.mu.Unlock()
		}
		if running < s.cfg.MaxClients {
			p.mu.Lock()
			p.dialing = true
			p.mu.Unlock()
			s.mu.Unlock()
			return nil
		}
		if victim == nil {
			s.mu.Unlock()
			s.log.Warn("a Telegram client was refused: every client is busy", zap.Int("max", s.cfg.MaxClients))
			return errBusy
		}
		victim.mu.Lock()
		if victim.live == victimLive && victimLive.inUse == 0 {
			victim.live = nil
		} else {
			victimLive = nil // taken meanwhile: count again
		}
		victim.mu.Unlock()
		s.mu.Unlock()
		if victimLive != nil {
			s.log.Info("an idle Telegram client was stopped for another person's")
			victimLive.conn.Close()
		}
	}
	return errBusy
}
