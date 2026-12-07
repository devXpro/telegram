package tglite

import (
	"context"
	"errors"
	"fmt"

	"github.com/gotd/td/bin"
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
}

// InvokeRaw sends a request to the home DC and decodes the answer into out, following migrations and flood waits
// and repeating it after failures as Config allows. Telegram's refusals come back as *tgerr.Error, or wrapped by
// ErrSessionRevoked, *FloodWaitError and *FileReferenceError; a Telegram that cannot be reached as ErrUnavailable.
// It works while Run runs, ErrNotRunning otherwise.
func (c *Client) InvokeRaw(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
	return c.invoke(ctx, request{in: in, out: out})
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
		dc      = req.dc
		retries int  // repeats after failures
		hops    int  // DC switches
		waited  bool // a flood wait was waited out
	)
	for {
		target := dc
		if target == 0 {
			target = c.homeDC()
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
			// A logged-in session cannot just move: its authorization stays on the old DC until it is exported
			// there and imported on the new one (phase B).
			if dc != 0 || hops >= maxHops || c.loggedIn() {
				return err
			}
			hops++
			c.switchHome(ctx, rs, v.dc)
		case actMigrateFile:
			if hops >= maxHops {
				return err
			}
			hops++
			dc = v.dc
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
			return revoked(v.rpc)
		case actFileReference:
			return &FileReferenceError{Err: v.rpc}
		case actRetryServer, actRetrySent:
			if req.once || retries >= c.cfg.MaxRetries {
				return unavailable(err)
			}
			retries++
			c.retries.Add(1)
			c.log.Debug("repeating a request", zap.Stringer("reason", v.act), zap.Int("retry", retries), errField(err))
			if err := c.wait(ctx, c.cfg.Backoff.delay(retries, c.rand)); err != nil {
				return err
			}
		default:
			return err
		}
	}
}

// send makes one attempt of req over a connection to dc.
func (c *Client) send(ctx context.Context, rs *runState, dc int, req request) (err error) {
	l, err := c.get(ctx, rs, dc)
	if err != nil {
		return err
	}
	defer func() { c.release(rs, l, err) }()

	in := req.in
	if !l.inited.Load() {
		// The first request of a connection carries wrapFirst; the others wait until it is answered. One that
		// fails leaves the wrapper to the next request.
		select {
		case <-l.first:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		if l.inited.Load() {
			l.first <- struct{}{}
		} else {
			in = c.wrapFirst(dc, req.in)
			defer func() {
				if err == nil {
					l.inited.Store(true)
				}
				l.first <- struct{}{}
			}()
		}
	}

	actx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if timeout := c.cfg.RequestTimeout; timeout > 0 && !req.once {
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
	if err != nil && ctx.Err() == nil && errors.Is(context.Cause(actx), errTimeout) {
		return fmt.Errorf("%w (%s)", errTimeout, c.cfg.RequestTimeout)
	}
	return err
}
