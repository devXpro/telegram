package tglite

import (
	"context"
	"fmt"
	"time"

	"github.com/gotd/td/bin"
	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tl"
)

// Call says where a request goes and how the client may repeat it. The zero Call is a request to the home DC under
// Config's limits.
type Call struct {
	// DC sends the request to this DC rather than the home DC: files live on their own DCs (FILE_MIGRATE_X names
	// them). The session's authorization goes there first if it is logged in (see Client). Zero: the home DC, and only
	// then are DC migrations followed.
	DC int
	// Once marks a request that must not run twice, such as a login step or a send without a random id: it is never
	// sent again once it may have reached Telegram, waits out no flood wait, and has no response deadline (its
	// context bounds it).
	Once bool
	// Timeout replaces Config.RequestTimeout for this request; negative: no deadline.
	Timeout time.Duration
}

func (call Call) request(in bin.Encoder, out bin.Decoder) request {
	return request{in: in, out: out, dc: call.DC, once: call.Once, timeout: call.Timeout}
}

// Invoke calls a method of Telegram's API (TDLib's schema, layer tdlib.Layer) on the home DC and returns its result,
// decoded under Config.Limits.Decode (tl.DefaultLimits by default). See InvokeCall.
func (c *Client) Invoke(ctx context.Context, method string, args ...tl.Field) (tl.Value, error) {
	return c.InvokeCall(ctx, Call{}, method, args...)
}

// InvokeCall calls a method as call says. It follows DC migrations and flood waits and repeats the request after
// failures as Config allows. Errors:
//
//   - ErrNotRunning outside Run;
//   - the request's encoding error (an unknown method, a field that does not fit the schema);
//   - Telegram's refusals as *tgerr.Error, or wrapped by ErrSessionRevoked, *FloodWaitError and *FileReferenceError;
//   - ErrUnavailable when Telegram cannot be reached or keeps failing;
//   - a *tl.DecodeError for an answer that does not fit the schema or the limits.
//
// The answers of home-DC calls also tell the client about the login: an auth.authorization sets the session's user,
// auth.logOut clears it (both saved before InvokeCall returns).
func (c *Client) InvokeCall(ctx context.Context, call Call, method string, args ...tl.Field) (tl.Value, error) {
	if call.DC < 0 {
		return nil, fmt.Errorf("tglite: bad DC %d", call.DC)
	}
	req, err := c.schema.Request(method, args...)
	if err != nil {
		return nil, err
	}
	resp := req.Response(c.limits)
	if err := c.invoke(ctx, call.request(req, resp)); err != nil {
		return nil, err
	}
	if call.DC == 0 {
		c.observe(ctx, method, resp.Value)
	}
	return resp.Value, nil
}

// InvokeRaw is InvokeCall for a request and an answer of the caller's own encoding. The client wraps the request and
// applies the same policies, but does not read it: a login through InvokeRaw does not reach the session.
func (c *Client) InvokeRaw(ctx context.Context, call Call, in bin.Encoder, out bin.Decoder) error {
	if call.DC < 0 {
		return fmt.Errorf("tglite: bad DC %d", call.DC)
	}
	return c.invoke(ctx, call.request(in, out))
}

// call invokes a method for the client itself and returns its result, which must be an object.
func (c *Client) call(ctx context.Context, req request, method string, args ...tl.Field) (*tl.Object, error) {
	r, err := c.schema.Request(method, args...)
	if err != nil {
		return nil, err
	}
	resp := r.Response(c.limits)
	req.in, req.out = r, resp
	if err := c.invoke(ctx, req); err != nil {
		return nil, err
	}
	o, ok := resp.Object()
	if !ok {
		return nil, fmt.Errorf("tglite: %s returned no object", method)
	}
	return o, nil
}

// observe keeps what a home-DC answer says about the login: an auth.authorization carries the logged-in user,
// auth.logOut ends the login.
func (c *Client) observe(ctx context.Context, method string, v tl.Value) {
	if method == "auth.logOut" {
		c.setUser(ctx, 0)
		return
	}
	o, ok := v.(*tl.Object)
	if !ok || !o.Is("auth.authorization") {
		return
	}
	u, ok := o.Obj("user")
	if !ok {
		return
	}
	if id, ok := u.Long("id"); ok && id != 0 {
		c.setUser(ctx, id)
	}
}

// setUser records the logged-in user (0: none) and saves the session at once. A new user drops the imports of the
// old one.
func (c *Client) setUser(ctx context.Context, id int64) {
	c.mu.Lock()
	changed := c.sess.UserID != id
	if changed {
		c.sess.UserID = id
		for dc, a := range c.sess.DCs {
			a.Imported = false
			c.sess.DCs[dc] = a
		}
		c.version++
	}
	c.mu.Unlock()
	if !changed {
		return
	}
	c.log.Info("login changed", zap.Bool("logged_in", id != 0))
	if err := c.persist(ctx); err != nil {
		c.log.Warn("session not saved", errField(err))
		if rs := c.run.Load(); rs != nil {
			rs.kickSave()
		}
	}
}
