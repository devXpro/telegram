package tglite

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
)

func TestInvoke(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = (&authDCs{t: t}).answer
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	v, err := tc.Invoke(ctx, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, int32(2), nearestDC(t, v))
	require.Equal(t, []sentReq{{dc: 2, method: "help.getNearestDc", wrapped: true}}, fn.requests())

	_, err = tc.Invoke(ctx, "help.noSuchMethod")
	require.ErrorContains(t, err, "no function")
	_, err = tc.Invoke(ctx, "help.getNearestDc", tl.F("unknown", 1))
	require.Error(t, err)
	_, err = tc.InvokeCall(ctx, Call{DC: -1}, "help.getNearestDc")
	require.ErrorContains(t, err, "bad DC")
	require.ErrorContains(t, tc.InvokeRaw(ctx, Call{DC: -1}, &testReq{}, &testResp{}), "bad DC")
	require.Len(t, fn.requests(), 1, "nothing went out")
}

// TestInvokeDecodeLimits: Config.Limits.Decode bounds every answer; its zero fields keep tl.DefaultLimits'.
func TestInvokeDecodeLimits(t *testing.T) {
	ctx := testCtx(t)
	for _, c := range []struct {
		limits tl.Limits
		ok     bool
	}{{tl.Limits{}, true}, {tl.Limits{MaxNodes: 64}, true}, {tl.Limits{MaxNodes: 2}, false}} {
		fn := newFakeNet()
		fn.answer = (&authDCs{t: t}).answer
		tc := newTestClient(t, fn, nil, Config{Limits: Limits{Decode: c.limits}})
		tc.start(t)
		_, err := tc.Invoke(ctx, "help.getNearestDc") // nearestDc: an object and three fields
		if c.ok {
			require.NoError(t, err, c.limits)
			continue
		}
		require.ErrorIs(t, err, tl.ErrLimit, c.limits)
	}
}

func TestInvokeBadAnswer(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	// An answer of another type than the method's result.
	fn.answer = func(_ context.Context, _ *fakeConn, _ bin.Encoder, out bin.Decoder) error {
		return reply(out, zeroObject("auth.loggedOut"))
	}
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	_, err := tc.Invoke(ctx, "help.getNearestDc")
	var de *tl.DecodeError
	require.ErrorAs(t, err, &de)
	require.ErrorIs(t, err, tl.ErrWrongType)
}

func TestInvokeNotRunning(t *testing.T) {
	fn := newFakeNet()
	tc := newTestClient(t, fn, nil, Config{})
	_, err := tc.Invoke(testCtx(t), "help.getNearestDc")
	require.ErrorIs(t, err, ErrNotRunning)
}

func TestCallTimeout(t *testing.T) {
	ctx := testCtx(t)
	const timeout = 50 * time.Millisecond
	clk := newManualTimers(timeout)
	silent, slow, answer := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	fn := newFakeNet()
	fn.answer = func(ctx context.Context, fc *fakeConn, in bin.Encoder, out bin.Decoder) error {
		req, _ := unwrap(in)
		switch {
		case req.N == 1 && fc.n == 0:
			silent <- struct{}{}
			return fc.block(ctx) // silent
		case req.N == 2:
			slow <- struct{}{} // slower than the per-call timeout of request 1
			<-answer
		}
		return echo(in, out)
	}
	tc := newTestClient(t, fn, nil, Config{RequestTimeout: time.Hour})
	tc.clock = clk
	tc.start(t)

	// The call's own timeout, not Config's hour: its timer is the one the test fires, once the silent connection has
	// the request.
	go func() {
		<-silent
		clk.fire()
	}()
	n, err := tc.askCall(ctx, 1, Call{Timeout: timeout})
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.True(t, closed(fn.conn(0).dead), "taken for dead after the call's timeout")

	// A negative timeout: no deadline at all.
	go func() {
		<-slow
		clk.fire()
		close(answer)
	}()
	n, err = tc.askCall(ctx, 2, Call{Timeout: -1})
	require.NoError(t, err)
	require.Equal(t, int64(2), n)
}

// configDCs answers help.getConfig with opts and the test request with echo; a failure set with setFail makes
// getConfig fail.
type configDCs struct {
	opts []DCOption
	test bool

	mu    sync.Mutex
	fail  error
	calls int
}

func (c *configDCs) setFail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fail = err
}

func (c *configDCs) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *configDCs) answer(_ context.Context, fc *fakeConn, in bin.Encoder, out bin.Decoder) error {
	call := tlCall(in)
	if call == nil {
		return echo(in, out)
	}
	c.mu.Lock()
	c.calls++
	fail := c.fail
	c.mu.Unlock()
	if fail != nil {
		return fail
	}
	objs := make([]*tl.Object, 0, len(c.opts))
	for _, o := range c.opts {
		objs = append(objs, tl.Obj("dcOption", tl.F("id", o.ID), tl.F("ip_address", o.IP), tl.F("port", o.Port),
			tl.F("media_only", o.MediaOnly), tl.F("cdn", o.CDN), tl.F("tcpo_only", o.TCPOOnly), tl.F("static", o.Static)))
	}
	return reply(out, zeroObject("config", tl.F("dc_options", objs), tl.F("this_dc", fc.dc), tl.F("test_mode", c.test),
		tl.F("expires", int(time.Now().Add(time.Hour).Unix()))))
}

func TestRefreshDCs(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	cfg := &configDCs{opts: []DCOption{
		{ID: 2, IP: "192.0.2.20", Port: 443},
		{ID: 7, IP: "192.0.2.70", Port: 443},
		{ID: 7, IP: "192.0.2.71", Port: 443, MediaOnly: true},
	}}
	fn.answer = cfg.answer
	tc := newTestClient(t, fn, nil, Config{})
	tc.stale()
	tc.start(t)
	require.Empty(t, tc.dcs.candidates(7))

	// The first connection to the home DC asks for the DC list.
	_, err := tc.ask(ctx, 1)
	require.NoError(t, err)
	eventually(t, func() bool { return tc.Stats().ConfigRefreshes == 1 }, "list refreshed")
	require.Equal(t, []DCOption{{ID: 7, IP: "192.0.2.70", Port: 443}}, tc.dcs.candidates(7))
	require.True(t, tc.dcs.fresh(time.Now()))

	// Not again in this run, even after a reconnect.
	fn.conn(0).drop <- io.EOF
	slotFree(t, tc)
	_, err = tc.ask(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, 1, cfg.count())
	require.Contains(t, tc.logs.String(), "DC list refreshed")
}

func TestRefreshDCsFails(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	cfg := &configDCs{opts: []DCOption{{ID: 2, IP: "192.0.2.20", Port: 443}}}
	cfg.setFail(tgerr.New(400, "SOMETHING_WRONG"))
	fn.answer = cfg.answer
	tc := newTestClient(t, fn, nil, Config{})
	tc.stale()
	tc.start(t)

	_, err := tc.ask(ctx, 1)
	require.NoError(t, err)
	eventually(t, func() bool { return cfg.count() == 1 && !refreshing(tc) }, "refresh failed")
	require.Zero(t, tc.Stats().ConfigRefreshes)
	require.Equal(t, SeedDCs(Production), tc.dcs.opts, "the list stays")

	// The next connection to the home DC tries again.
	cfg.setFail(nil)
	fn.conn(0).drop <- io.EOF
	slotFree(t, tc)
	_, err = tc.ask(ctx, 2)
	require.NoError(t, err)
	eventually(t, func() bool { return tc.Stats().ConfigRefreshes == 1 }, "list refreshed")
}

func TestRefreshDCsRefusesForeignLists(t *testing.T) {
	for name, cfg := range map[string]*configDCs{
		"other environment": {opts: []DCOption{{ID: 2, IP: "192.0.2.20", Port: 443}}, test: true},
		"no home address":   {opts: []DCOption{{ID: 3, IP: "192.0.2.30", Port: 443}}},
		"only media":        {opts: []DCOption{{ID: 2, IP: "192.0.2.20", Port: 443, MediaOnly: true}}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := testCtx(t)
			fn := newFakeNet()
			fn.answer = cfg.answer
			tc := newTestClient(t, fn, nil, Config{})
			tc.stale()
			tc.start(t)
			_, err := tc.ask(ctx, 1)
			require.NoError(t, err)
			eventually(t, func() bool { return cfg.count() == 1 && !refreshing(tc) }, "refresh done")
			require.Zero(t, tc.Stats().ConfigRefreshes)
			require.Equal(t, SeedDCs(Production), tc.dcs.opts)
			require.Contains(t, tc.logs.String(), "DC list not refreshed")
		})
	}
}

// refreshing reports whether a help.getConfig of the run is in flight or done.
func refreshing(tc *testClient) bool {
	rs := tc.run.Load()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.refreshing
}

func TestDCOptionsOf(t *testing.T) {
	opt := func(fields ...tl.Field) *tl.Object { return tl.Obj("dcOption", fields...) }
	cfg := zeroObject("config", tl.F("expires", 1_800_000_000), tl.F("dc_options", []*tl.Object{
		opt(tl.F("id", 1), tl.F("ip_address", "192.0.2.1"), tl.F("port", 443), tl.F("static", true)),
		// IPv6 is told by the address, whatever the flag says.
		opt(tl.F("id", 1), tl.F("ip_address", "2001:db8::1"), tl.F("port", 443)),
		opt(tl.F("id", 2), tl.F("ip_address", "192.0.2.2"), tl.F("port", 80), tl.F("ipv6", true),
			tl.F("media_only", true), tl.F("cdn", true), tl.F("tcpo_only", true)),
		// Not addresses.
		opt(tl.F("id", 0), tl.F("ip_address", "192.0.2.3"), tl.F("port", 443)),
		opt(tl.F("id", 3), tl.F("ip_address", "not an ip"), tl.F("port", 443)),
		opt(tl.F("id", 3), tl.F("ip_address", "192.0.2.3"), tl.F("port", 70000)),
		opt(tl.F("id", 3), tl.F("ip_address", "192.0.2.3"), tl.F("port", 0)),
	}))
	opts, expires, err := dcOptionsOf(wire(t, cfg), Production)
	require.NoError(t, err)
	require.Equal(t, time.Unix(1_800_000_000, 0), expires)
	require.Equal(t, []DCOption{
		{ID: 1, IP: "192.0.2.1", Port: 443, Static: true},
		{ID: 1, IP: "2001:db8::1", Port: 443, IPv6: true},
		{ID: 2, IP: "192.0.2.2", Port: 80, MediaOnly: true, CDN: true, TCPOOnly: true},
	}, opts)

	_, _, err = dcOptionsOf(wire(t, cfg), Test)
	require.ErrorContains(t, err, "other environment")
	// Two-sided: a test client refuses a config without test_mode at all (the field dropped after decoding), and a
	// production client refuses one that says it.
	bare := wire(t, cfg)
	bare.Fields = slices.DeleteFunc(bare.Fields, func(f tl.Field) bool { return f.Name == "test_mode" })
	_, ok := bare.Bool("test_mode")
	require.False(t, ok)
	_, _, err = dcOptionsOf(bare, Test)
	require.ErrorContains(t, err, "other environment")
	_, _, err = dcOptionsOf(bare, Production)
	require.NoError(t, err)
	testCfg := zeroObject("config", tl.F("test_mode", true), tl.F("dc_options", []*tl.Object{
		opt(tl.F("id", 1), tl.F("ip_address", "192.0.2.1"), tl.F("port", 443))}))
	_, _, err = dcOptionsOf(wire(t, testCfg), Production)
	require.ErrorContains(t, err, "other environment")
	_, _, err = dcOptionsOf(wire(t, testCfg), Test)
	require.NoError(t, err)
	_, _, err = dcOptionsOf(wire(t, zeroObject("config")), Production)
	require.ErrorContains(t, err, "no DC address")
	_, _, err = dcOptionsOf(wire(t, zeroObject("auth.loggedOut")), Production)
	require.ErrorContains(t, err, "no config")
	_, _, err = dcOptionsOf(nil, Production)
	require.Error(t, err)

	opts, expires, err = dcOptionsOf(wire(t, zeroObject("config", tl.F("dc_options", []*tl.Object{
		opt(tl.F("id", 1), tl.F("ip_address", "192.0.2.1"), tl.F("port", 443)),
	}))), Production)
	require.NoError(t, err)
	require.Len(t, opts, 1)
	require.True(t, expires.IsZero(), "no expiry: asked again next run")
}

func TestObserveIgnoresOtherAnswers(t *testing.T) {
	fn := newFakeNet()
	tc := newTestClient(t, fn, nil, Config{})
	ctx := testCtx(t)
	tc.observe(ctx, "auth.signIn", zeroObject("auth.authorizationSignUpRequired"))
	tc.observe(ctx, "help.getNearestDc", tl.Obj("nearestDc"))
	tc.observe(ctx, "auth.signIn", []tl.Value{})
	tc.observe(ctx, "auth.signIn", zeroObject("auth.authorization", tl.F("user", tl.Obj("userEmpty", tl.F("id", int64(0))))))
	require.Zero(t, tc.Session().UserID)
	require.ErrorIs(t, errors.Join(nil, ErrNotRunning), ErrNotRunning)
}
