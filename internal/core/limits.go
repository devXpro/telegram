package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
)

// The module's own pace, per person, on top of Telegram's limits (LIB-PLAN §4): reads about one a second (each page
// of the chat list counts), sends at least SendGap apart in one chat, one download or upload at a time.

// errPaced is a read that could not wait its turn within its call's time.
var errPaced = errors.New("core: the person's reads are paced")

// pacedMethods are the reads the pace counts.
var pacedMethods = map[string]bool{
	"messages.getDialogs":   true,
	"messages.getHistory":   true,
	"messages.search":       true,
	"messages.searchGlobal": true,
	"messages.getMessages":  true,
	"channels.getMessages":  true,
	"users.getFullUser":     true,
}

// paced is the person's Telegram as their Messenger calls it: the reads wait their turn.
type paced struct {
	tglite.Invoker
	p *person
}

// InvokeCall implements tglite.Invoker.
func (pc paced) InvokeCall(ctx context.Context, call tglite.Call, method string, args ...tl.Field) (tl.Value, error) {
	if pacedMethods[method] {
		if err := pc.p.reads.Wait(ctx); err != nil {
			return nil, fmt.Errorf("%w: %w", errPaced, err)
		}
	}
	return pc.Invoker.InvokeCall(ctx, call, method, args...)
}

// sendTurn waits until the person may send into peer again (SendGap after their last send there), then takes the
// turn.
func (s *Service) sendTurn(ctx context.Context, p *person, peer tglite.Peer) error {
	for {
		p.mu.Lock()
		wait := s.cfg.SendGap - time.Since(p.sentAt[peer.Key()])
		if wait <= 0 {
			p.sentAt[peer.Key()] = time.Now()
			p.mu.Unlock()
			return nil
		}
		p.mu.Unlock()
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return fmt.Errorf("%w: %w", errPaced, ctx.Err())
		}
	}
}

// transfer takes the person's one slot for a download or an upload; call the returned function when done.
func (p *person) transfer(ctx context.Context) (func(), error) {
	select {
	case p.files <- struct{}{}:
		return func() { <-p.files }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", errPaced, ctx.Err())
	}
}
