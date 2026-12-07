package tglite

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"go.uber.org/zap"
)

// request is one call to Telegram with what the policies need to know of it.
type request struct {
	in  bin.Encoder
	out bin.Decoder
	// dc is the DC to send it to; 0 is the home DC (and only a request to the home DC follows *_MIGRATE_X).
	dc int
	// once marks a request that may run at most once (a login step): it is never sent again once it may have
	// reached Telegram, so it gets no response deadline either.
	once bool
	// timeout replaces Config.RequestTimeout when it is not zero; negative: no deadline.
	timeout time.Duration
	// noAuth skips the authorization import to dc: the export and the import themselves.
	noAuth bool
}

// invoke runs a request under the error policies.
func (c *Client) invoke(ctx context.Context, req request) error {
	rs := c.run.Load()
	if rs == nil {
		return ErrNotRunning
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := context.AfterFunc(rs.ctx, func() { cancel(ErrNotRunning) })
	defer stop()

	var (
		dc         = req.dc
		retries    int  // repeats after failures
		hops       int  // DC switches
		waited     bool // a flood wait was waited out
		reinited   bool // initConnection sent again after Telegram lost the connection's state
		reimported bool // the authorization imported again after a DC refused it
	)
	for {
		target := dc
		if target == 0 {
			target = c.homeDC()
		}
		if !req.noAuth {
			if err := c.authorize(ctx, rs, target); err != nil {
				return err
			}
		}
		err := c.send(ctx, rs, target, req)
		if err == nil {
			return nil
		}
		if cerr := ctxErr(ctx); cerr != nil {
			return cerr
		}
		if rs.isClosed() {
			// Run is over: its connections are closed, whatever this attempt saw.
			return ErrNotRunning
		}
		var connErr *connectError
		if errors.As(err, &connErr) {
			// Nothing went out, so even a request that may run once can be repeated; get waits out the backoff.
			if retries >= c.cfg.MaxRetries || errors.Is(err, errUnknownDC) {
				return unavailable(connErr.err)
			}
			retries++
			c.retries.Add(1)
			continue
		}
		v := classify(err)
		switch v.act {
		case actMigrateHome:
			if dc != 0 || hops >= maxHops {
				return err
			}
			hops++
			if c.loggedIn() {
				// The authorization lives on the old home DC: it moves to the new one first.
				if err := c.authorize(ctx, rs, v.dc); err != nil {
					return err
				}
			}
			c.switchHome(ctx, rs, v.dc)
		case actMigrateFile:
			if hops >= maxHops {
				return err
			}
			hops++
			dc = v.dc
		case actReinit:
			// Telegram refused the request, so it can go again, now behind initConnection (send saw to that).
			if reinited {
				return err
			}
			reinited = true
		case actFloodWait:
			if req.once || waited || v.wait > c.cfg.Limits.MaxFloodWait {
				return &FloodWaitError{Wait: v.wait, Err: v.rpc}
			}
			waited = true
			c.floodWaits.Add(1)
			c.log.Info("flood wait", zap.String("type", v.rpc.Type), zap.Duration("wait", v.wait))
			if err := c.wait(ctx, v.wait); err != nil {
				return err
			}
		case actRevoked:
			if !req.noAuth && !reimported && target != c.homeDC() && c.loggedIn() {
				// Another DC than the home DC refuses the key: its copy of the authorization is gone (or the import
				// never happened). Import it again, once; the home DC says whether the login itself is gone.
				reimported = true
				c.forgetImport(rs, target)
				continue
			}
			return revoked(v.rpc)
		case actFileReference:
			return &FileReferenceError{Err: v.rpc}
		case actRetryServer, actRetrySent:
			if req.once || retries >= c.cfg.MaxRetries {
				return unavailable(err)
			}
			retries++
			c.retries.Add(1)
			c.log.Debug("repeating a request", zap.String("reason", v.act.String()), zap.Int("retry", retries),
				errField(err))
			if err := c.wait(ctx, c.cfg.Backoff.delay(retries, c.rand)); err != nil {
				return err
			}
		default:
			return err
		}
	}
}

// send makes one attempt of req over a connection to dc, wrapped as wrap.go describes.
func (c *Client) send(ctx context.Context, rs *runState, dc int, req request) (err error) {
	l, err := c.get(ctx, rs, dc)
	if err != nil {
		return err
	}
	defer func() { c.release(rs, l, err) }()

	in := prefixed{prefix: noUpdatesPrefix, query: req.in}
	initing := false
	if !l.inited.Load() {
		// The request that finds the connection not inited carries initConnection; the others wait for its answer.
		// One that gets no result leaves initConnection to the next request.
		select {
		case <-l.first:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		if l.inited.Load() {
			l.first <- struct{}{}
		} else {
			initing = true
			in.prefix = c.initPrefix
			defer func() {
				if err == nil {
					l.inited.Store(true)
				}
				l.first <- struct{}{}
			}()
		}
	}

	timeout := c.cfg.RequestTimeout
	if req.timeout != 0 {
		timeout = max(req.timeout, 0)
	}
	actx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if timeout > 0 && !req.once {
		t := c.clock.Timer(timeout)
		go func() {
			defer t.Stop()
			select {
			case <-t.C():
				if actx.Err() != nil {
					return
				}
				cancel(errTimeout)
				// The connection is taken for dead; closing it also ends mtproto's wait for rpc_drop_answer.
				c.suspect(rs, l)
			case <-actx.Done():
			}
		}()
	}
	err = l.conn.Invoke(actx, in, req.out)
	switch {
	case err == nil:
		if initing {
			c.awaitSession(ctx, l)
		}
		return nil
	case !isAnswer(err) && ctx.Err() == nil && errors.Is(context.Cause(actx), errTimeout):
		return fmt.Errorf("%w (%s)", errTimeout, timeout)
	case ctx.Err() == nil && isTransport(err):
		c.broken(rs, l)
	case !initing && isNotInited(err):
		// Telegram lost the connection's state: the next request on it carries initConnection again.
		l.inited.Store(false)
	}
	return err
}

// awaitSession waits for a new connection to report its session. Its auth key comes with new_session_created, which
// mtproto handles apart from the answer it precedes: once the first answer is in, what it leads to (a login, an
// imported authorization) must find the key in the session.
func (c *Client) awaitSession(ctx context.Context, l *link) {
	t := c.clock.Timer(sessionWait)
	defer clock.StopTimer(t)
	select {
	case <-l.session:
	case <-ctx.Done():
	case <-t.C():
		c.log.Debug("no session report after the first answer", zap.Int("dc", l.dc.id))
	}
}
