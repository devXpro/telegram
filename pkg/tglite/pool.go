package tglite

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/clock"
	"github.com/gotd/td/transport"
	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tglite/internal/mtproto"
)

// Causes of closing a connection on purpose.
var (
	errIdle    = errors.New("tglite: idle connection closed")
	errSuspect = errors.New("tglite: connection closed after a request got no answer in time")
	errBroken  = errors.New("tglite: connection closed after it failed under a request")
)

// runState is the state of one Client.Run: a connection slot per DC.
type runState struct {
	ctx context.Context // done when Run ends, with ErrNotRunning as the cause
	// kick asks saveLoop to save the session.
	kick chan struct{}
	wg   sync.WaitGroup

	mu     sync.Mutex
	dcs    map[int]*dcConn
	closed bool
	// imports holds a token per DC: one authorization import at a time.
	imports map[int]chan struct{}
	// refreshing is set while help.getConfig runs or after it succeeded in this run.
	refreshing bool
}

// importToken returns the token of the authorization imports to dc.
func (rs *runState) importToken(dc int) chan struct{} {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	t, ok := rs.imports[dc]
	if !ok {
		t = make(chan struct{}, 1)
		t <- struct{}{}
		rs.imports[dc] = t
	}
	return t
}

// isClosed reports whether Run is over.
func (rs *runState) isClosed() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.closed
}

// kickSave asks saveLoop to save the session, without waiting.
func (rs *runState) kickSave() {
	select {
	case rs.kick <- struct{}{}:
	default:
	}
}

// slot returns the connection slot of dc. rs.mu is held.
func (rs *runState) slot(dc int) *dcConn {
	d, ok := rs.dcs[dc]
	if !ok {
		d = &dcConn{id: dc, state: mtproto.NewSessionState()}
		rs.dcs[dc] = d
	}
	return d
}

// dcConn is the connection slot of one DC: at most one connection at a time. Guarded by runState.mu.
type dcConn struct {
	id int
	// state carries the server session from one connection of the DC to the next.
	state *mtproto.SessionState
	// link is the open or opening connection, nil when there is none.
	link *link
	// failures counts the connects in a row that failed or brought no answer; next is when the next may start.
	failures int
	next     time.Time
}

// link is one connection: an mtproto.Conn over one TCP connection.
type link struct {
	dc     *dcConn
	conn   conn
	cancel context.CancelCauseFunc
	// ready is closed when the connection is up, or when it failed before; err is the failure.
	ready chan struct{}
	err   error

	// Guarded by runState.mu.
	up       bool
	inflight int
	lastUsed time.Time
	answered bool  // a request got an answer over it
	closing  bool  // closed on purpose
	cause    error // why it was closed on purpose

	// first holds the one token of the request that carries initConnection; inited is set once such a request got a
	// result, and cleared when Telegram says it lost the connection's state.
	first  chan struct{}
	inited atomic.Bool
	// session is closed when the connection reported its session (auth key and salt) for the first time.
	session     chan struct{}
	sessionOnce sync.Once
}

// connectError is a request that did not go out because no connection came up: it may be repeated.
type connectError struct{ err error }

func (e *connectError) Error() string { return e.err.Error() }
func (e *connectError) Unwrap() error { return e.err }

// get returns an open connection to dc, opening one if there is none, and counts the caller's request on it. The
// caller hands it back with release.
func (c *Client) get(ctx context.Context, rs *runState, dc int) (*link, error) {
	paced := false // the backoff after failed connects was waited out
	for {
		rs.mu.Lock()
		if rs.closed {
			rs.mu.Unlock()
			return nil, ErrNotRunning
		}
		d := rs.slot(dc)
		l := d.link
		if l == nil {
			if wait := d.next.Sub(c.clock.Now()); wait > 0 && !paced {
				rs.mu.Unlock()
				if err := c.wait(ctx, wait); err != nil {
					return nil, err
				}
				paced = true
				continue
			}
			l = c.open(rs, d)
		}
		if l.up {
			l.inflight++
			l.lastUsed = c.clock.Now()
			rs.mu.Unlock()
			return l, nil
		}
		rs.mu.Unlock()
		select {
		case <-l.ready:
			if l.err != nil {
				if errors.Is(l.err, ErrNotRunning) {
					return nil, ErrNotRunning
				}
				return nil, &connectError{err: l.err}
			}
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
}

// open starts a connection in slot d. rs.mu is held.
func (c *Client) open(rs *runState, d *dcConn) *link {
	lctx, cancel := context.WithCancelCause(rs.ctx)
	l := &link{
		dc: d, cancel: cancel, ready: make(chan struct{}), first: make(chan struct{}, 1),
		session: make(chan struct{}),
	}
	l.first <- struct{}{}
	dc := d.id
	dial := func(ctx context.Context) (transport.Conn, error) { return c.dial.dialDC(ctx, dc) }
	l.conn = c.newConn(dc, dial, c.connOptions(rs, d, l))
	d.link = l
	rs.wg.Add(1)
	go c.runLink(lctx, rs, l)
	return l
}

// runLink runs the connection until it breaks or is closed.
func (c *Client) runLink(ctx context.Context, rs *runState, l *link) {
	defer rs.wg.Done()
	err := l.conn.Run(ctx, func(context.Context) error {
		c.linkUp(rs, l)
		return nil
	})
	c.linkDown(rs, l, err)
}

// linkUp marks the connection open: the transport is connected and the auth key is there. The first connection to
// the home DC in a run also asks for the DC list, unless the last one has not expired yet.
func (c *Client) linkUp(rs *runState, l *link) {
	rs.mu.Lock()
	l.up = true
	l.lastUsed = c.clock.Now()
	close(l.ready)
	refresh := !rs.closed && !rs.refreshing && l.dc.id == c.homeDC() && !c.dcs.fresh(c.clock.Now())
	if refresh {
		rs.refreshing = true
		rs.wg.Add(1)
	}
	rs.mu.Unlock()
	c.connects.Add(1)
	c.log.Debug("connected", zap.Int("dc", l.dc.id))
	if refresh {
		go c.refreshDCs(rs)
	}
}

// linkDown clears the slot of a connection that ended and paces the next connect.
func (c *Client) linkDown(rs *runState, l *link, err error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	d := l.dc
	if d.link == l {
		d.link = nil
	}
	switch {
	case !l.up:
		switch {
		case rs.closed:
			l.err = ErrNotRunning
		case err == nil:
			l.err = errors.New("tglite: the connection ended before it was up")
		default:
			l.err = err
		}
		if !rs.closed {
			c.failed(d)
			c.connectFailures.Add(1)
			c.log.Warn("connect failed", zap.Int("dc", d.id), zap.Int("failures", d.failures), errField(l.err))
		}
		close(l.ready)
	case l.closing || rs.closed:
		c.log.Debug("connection closed", zap.Int("dc", d.id), errField(l.cause))
	case l.answered:
		// It worked, then broke: the next request connects again at once.
		d.failures, d.next = 0, time.Time{}
		c.log.Info("connection lost", zap.Int("dc", d.id), errField(err))
	default:
		// It came up but never answered: it counts as a failed connect.
		c.failed(d)
		c.log.Warn("connection lost before any answer", zap.Int("dc", d.id), zap.Int("failures", d.failures),
			errField(err))
	}
}

// failed counts a failed connect of d and sets the earliest next one. rs.mu is held.
func (c *Client) failed(d *dcConn) {
	d.failures++
	d.next = c.clock.Now().Add(c.cfg.Backoff.delay(d.failures, c.rand))
}

// release hands back a connection the caller's request used; err is the request's outcome.
func (c *Client) release(rs *runState, l *link, err error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	l.inflight--
	l.lastUsed = c.clock.Now()
	if isAnswer(err) {
		// Telegram answered: the connection and the DC work.
		l.answered = true
		if l.dc.link == l {
			l.dc.failures, l.dc.next = 0, time.Time{}
		}
	}
}

// closeLink closes a connection on purpose; the next request to its DC opens a new one. rs.mu is held.
func (c *Client) closeLink(l *link, cause error) {
	if l.closing {
		return
	}
	l.closing, l.cause = true, cause
	if l.dc.link == l {
		l.dc.link = nil
	}
	l.cancel(cause)
}

// suspect closes a connection a request got no answer over in time.
func (c *Client) suspect(rs *runState, l *link) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if !l.closing {
		c.log.Warn("no answer in time, reconnecting", zap.Int("dc", l.dc.id))
	}
	c.closeLink(l, errSuspect)
}

// broken closes a connection that failed under a request, so that the repeat does not find it again before mtproto
// notices.
func (c *Client) broken(rs *runState, l *link) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	c.closeLink(l, errBroken)
}

// closeIdleLoop closes idle connections on every tick.
func (c *Client) closeIdleLoop(rs *runState, tick clock.Ticker) {
	defer rs.wg.Done()
	defer tick.Stop()
	for {
		select {
		case <-rs.ctx.Done():
			return
		case <-tick.C():
			c.closeIdle(rs)
		}
	}
}

// closeIdle closes the open connections that carried no request for IdleTimeout.
func (c *Client) closeIdle(rs *runState) {
	now := c.clock.Now()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, d := range rs.dcs {
		l := d.link
		if l == nil || !l.up || l.inflight > 0 || now.Sub(l.lastUsed) < c.cfg.IdleTimeout {
			continue
		}
		c.log.Debug("closing an idle connection", zap.Int("dc", d.id))
		c.closeLink(l, errIdle)
	}
}
