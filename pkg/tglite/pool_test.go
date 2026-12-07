package tglite

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gotd/neo"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"
)

func TestNewChecksConfig(t *testing.T) {
	store := &MemoryStore{}
	for name, cfg := range map[string]Config{
		"no app id":   {AppHash: "x", Store: store},
		"no app hash": {AppID: 1, Store: store},
		"no store":    {AppID: 1, AppHash: "x"},
		"bad env":     {AppID: 1, AppHash: "x", Store: store, Env: 5},
		"bad home DC": {AppID: 1, AppHash: "x", Store: store, HomeDC: -1},
		"nil key":     {AppID: 1, AppHash: "x", Store: store, PublicKeys: []*rsa.PublicKey{nil}},
	} {
		_, err := New(cfg)
		require.Error(t, err, name)
	}

	c, err := New(Config{AppID: 1, AppHash: "x", Store: store})
	require.NoError(t, err)
	require.Equal(t, DefaultHomeDC, c.cfg.HomeDC)
	require.Equal(t, DefaultIdleTimeout, c.cfg.IdleTimeout)
	require.Equal(t, DefaultConnectTimeout, c.cfg.ConnectTimeout)
	require.Equal(t, DefaultRequestTimeout, c.cfg.RequestTimeout)
	require.Equal(t, DefaultMaxRetries, c.cfg.MaxRetries)
	require.Equal(t, DefaultMaxFloodWait, c.cfg.Limits.MaxFloodWait)
	require.Equal(t, SeedDCs(Production), c.cfg.DCs)
	require.Equal(t, Session{HomeDC: 2}, c.Session())

	c, err = New(Config{
		AppID: 1, AppHash: "x", Store: store, Env: Test, HomeDC: 3,
		RequestTimeout: -1, MaxRetries: -1, Limits: Limits{MaxFloodWait: -1},
	})
	require.NoError(t, err)
	require.Zero(t, c.cfg.RequestTimeout)
	require.Zero(t, c.cfg.MaxRetries)
	require.Zero(t, c.cfg.Limits.MaxFloodWait)
	require.Equal(t, SeedDCs(Test), c.cfg.DCs)
	require.Equal(t, 10003, c.protoDC(3))
}

func TestLazyOpen(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)
	require.Zero(t, fn.connCount(), "nothing connects before a request")

	n, err := tc.ask(ctx, 7)
	require.NoError(t, err)
	require.Equal(t, int64(7), n)
	require.Equal(t, 1, fn.connCount())
	require.Equal(t, 2, fn.conn(0).dc, "the home DC first")

	_, err = tc.ask(ctx, 8)
	require.NoError(t, err)
	require.Equal(t, 1, fn.connCount(), "the connection is kept")

	// Another DC gets its own connection, on demand.
	n, err = tc.askCall(ctx, 9, Call{DC: 4})
	require.NoError(t, err)
	require.Equal(t, int64(9), n)
	require.Equal(t, 2, fn.connCount())
	require.Equal(t, 4, fn.conn(1).dc)
	_, err = tc.ask(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, 2, fn.connCount())
	require.Equal(t, []sentReq{
		{dc: 2, n: 7, wrapped: true}, {dc: 2, n: 8}, {dc: 4, conn: 1, n: 9, wrapped: true}, {dc: 2, n: 10},
	}, fn.requests())
	require.Equal(t, int64(2), tc.Stats().Connects)
}

func TestConcurrentInvokes(t *testing.T) {
	const n = 20
	ctx := testCtx(t)
	fn := newFakeNet()
	var (
		mu       sync.Mutex
		inflight int
		all      = make(chan struct{})
	)
	// No request is answered before all of them are in flight on the connection (the one that inits it aside).
	fn.answer = func(ctx context.Context, _ *fakeConn, in bin.Encoder, out bin.Decoder) error {
		if _, wrapped := unwrap(in); wrapped {
			return echo(in, out)
		}
		mu.Lock()
		inflight++
		if inflight == n {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
		case <-ctx.Done():
			return ctx.Err()
		}
		return echo(in, out)
	}
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)
	_, err := tc.ask(ctx, -1)
	require.NoError(t, err)

	errs := make(chan error, n)
	for i := range n {
		go func() {
			got, err := tc.ask(ctx, int64(i))
			if err == nil && got != int64(i) {
				err = fmt.Errorf("request %d got %d", i, got)
			}
			errs <- err
		}()
	}
	for range n {
		require.NoError(t, <-errs)
	}
	require.Equal(t, 1, fn.connCount(), "one connection for all")
}

func TestIdleClose(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	release := make(chan struct{})
	fn.answer = func(_ context.Context, _ *fakeConn, in bin.Encoder, out bin.Decoder) error {
		if req, _ := unwrap(in); req != nil && req.N == 99 {
			<-release
		}
		return echo(in, out)
	}
	tc := newTestClient(t, fn, nil, Config{IdleTimeout: time.Minute})
	clk := neo.NewTime(time.Unix(1_800_000_000, 0))
	tc.clock = clk
	tc.start(t)
	rs := tc.run.Load()

	_, err := tc.ask(ctx, 1)
	require.NoError(t, err)
	first := fn.conn(0)

	clk.Travel(59 * time.Second)
	tc.closeIdle(rs)
	select {
	case <-first.dead:
		t.Fatal("closed before IdleTimeout")
	default:
	}

	// A request in flight keeps its connection however long it takes.
	done := make(chan error, 1)
	go func() {
		_, err := tc.ask(ctx, 99)
		done <- err
	}()
	eventually(t, func() bool { return len(fn.requests()) == 2 }, "request 99 sent")
	clk.Travel(5 * time.Minute)
	tc.closeIdle(rs)
	select {
	case <-first.dead:
		t.Fatal("closed with a request in flight")
	default:
	}
	close(release)
	require.NoError(t, <-done)

	// Idle for IdleTimeout after its last request: the janitor closes it on its next tick.
	clk.Travel(time.Minute)
	require.True(t, closed(first.dead), "idle connection closed")
	eventually(t, func() bool {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		return rs.dcs[2].link == nil
	}, "slot cleared")

	// The next request opens a new one.
	_, err = tc.ask(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, 2, fn.connCount())
	require.Empty(t, tc.waits.all(), "closing on purpose is no failure")
}

// slotFree waits until the connection slot of the home DC (2) is empty.
func slotFree(t *testing.T, tc *testClient) {
	t.Helper()
	rs := tc.run.Load()
	eventually(t, func() bool {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		d, ok := rs.dcs[DefaultHomeDC]
		return ok && d.link == nil
	}, "slot cleared")
}

func TestWriteFailureRetriedOnNewConnection(t *testing.T) {
	ctx := testCtx(t)
	pipe := &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}
	fn := newFakeNet()
	fn.answer = func(_ context.Context, fc *fakeConn, in bin.Encoder, out bin.Decoder) error {
		if req, _ := unwrap(in); req.N == 1 && fc.n == 0 {
			// The peer closed the connection: the write fails before mtproto notices.
			return fmt.Errorf("rpcDoRequest: retryUntilAck: send: write: %w", pipe)
		}
		return echo(in, out)
	}
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	n, err := tc.ask(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.True(t, closed(fn.conn(0).dead), "the failed connection is closed")
	require.Equal(t, 2, fn.connCount())
	require.Equal(t, int64(1), tc.Stats().Retries)

	// A request that may run once is not repeated: the failed write may have been a resend.
	tc2 := newTestClient(t, newFakeNet(), nil, Config{})
	tc2.net.answer = func(_ context.Context, _ *fakeConn, _ bin.Encoder, _ bin.Decoder) error {
		return fmt.Errorf("retryUntilAck: %w", pipe)
	}
	tc2.start(t)
	_, err = tc2.askCall(ctx, 2, Call{Once: true})
	require.ErrorIs(t, err, ErrUnavailable)
	require.ErrorIs(t, err, syscall.EPIPE)
	require.Len(t, tc2.net.requests(), 1)
}

func TestReconnect(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	_, err := tc.ask(ctx, 1)
	require.NoError(t, err)
	first := fn.conn(0)
	first.drop <- io.ErrUnexpectedEOF
	require.True(t, closed(first.dead))
	slotFree(t, tc)

	// It had answered, so the next request reconnects at once.
	n, err := tc.ask(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, int64(2), n)
	require.Equal(t, 2, fn.connCount())
	require.Empty(t, tc.waits.all())
	require.Equal(t, int64(2), tc.Stats().Connects)
}

func TestReconnectAfterSilentConnection(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = func(ctx context.Context, fc *fakeConn, in bin.Encoder, out bin.Decoder) error {
		if fc.n == 0 {
			return fc.block(ctx)
		}
		return echo(in, out)
	}
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	// The first connection comes up but answers nothing, then breaks.
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	_, err := tc.ask(short, 1)
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	first := fn.conn(0)
	first.drop <- io.ErrUnexpectedEOF
	require.True(t, closed(first.dead))
	slotFree(t, tc)

	// That counts as a failed connect: the next one waits a backoff first.
	_, err = tc.ask(ctx, 2)
	require.NoError(t, err)
	got := tc.waits.all()
	require.Len(t, got, 1)
	require.GreaterOrEqual(t, got[0], DefaultMinBackoff/2)
	require.LessOrEqual(t, got[0], DefaultMinBackoff)
}

func TestConnectFailures(t *testing.T) {
	ctx := testCtx(t)
	refused := errors.New("refused")
	fn := newFakeNet()
	fn.connect = func(fc *fakeConn) error {
		if fc.n < 2 {
			return refused
		}
		return nil
	}
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	n, err := tc.ask(ctx, 5)
	require.NoError(t, err)
	require.Equal(t, int64(5), n)
	require.Equal(t, 3, fn.connCount())
	got := tc.waits.all()
	require.Len(t, got, 2, "a backoff before each new connect")
	require.GreaterOrEqual(t, got[0], 500*time.Millisecond)
	require.GreaterOrEqual(t, got[1], time.Second)
	st := tc.Stats()
	require.Equal(t, int64(2), st.ConnectFailures)
	require.Equal(t, int64(2), st.Retries)
	require.Equal(t, int64(1), st.Connects)
}

func TestConnectFailuresExhausted(t *testing.T) {
	ctx := testCtx(t)
	refused := errors.New("refused")
	fn := newFakeNet()
	fn.connect = func(fc *fakeConn) error {
		if fc.dc == 9 {
			return fmt.Errorf("dial failed: %w 9", errUnknownDC)
		}
		return refused
	}
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	_, err := tc.ask(ctx, 5)
	require.ErrorIs(t, err, ErrUnavailable)
	require.ErrorIs(t, err, refused)
	require.Equal(t, 3, fn.connCount(), "the attempt and MaxRetries repeats")

	// Nothing went out, so a request that may run once is repeated too.
	_, err = tc.askCall(ctx, 6, Call{Once: true})
	require.ErrorIs(t, err, ErrUnavailable)
	require.Equal(t, 6, fn.connCount())
	require.Empty(t, fn.requests())

	// A DC without addresses is not tried again.
	_, err = tc.askCall(ctx, 7, Call{DC: 9})
	require.ErrorIs(t, err, ErrUnavailable)
	require.ErrorIs(t, err, errUnknownDC)
	require.Equal(t, 7, fn.connCount())
}

func TestNotRunning(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = func(ctx context.Context, fc *fakeConn, in bin.Encoder, out bin.Decoder) error {
		if req, _ := unwrap(in); req != nil && req.N == 7 {
			return fc.block(ctx)
		}
		return echo(in, out)
	}
	tc := newTestClient(t, fn, nil, Config{})
	_, err := tc.ask(ctx, 1)
	require.ErrorIs(t, err, ErrNotRunning)

	stop := tc.start(t)
	require.ErrorIs(t, tc.Run(ctx, func(context.Context) error { return nil }), errAlreadyRunning)

	// A request in flight when Run ends is cut short.
	done := make(chan error, 1)
	go func() {
		_, err := tc.ask(ctx, 7)
		done <- err
	}()
	eventually(t, func() bool { return len(fn.requests()) == 1 }, "request 7 sent")
	require.NoError(t, stop())
	require.ErrorIs(t, <-done, ErrNotRunning)
	require.True(t, closed(fn.conn(0).dead), "Run closed its connection")
	_, err = tc.ask(ctx, 1)
	require.ErrorIs(t, err, ErrNotRunning)

	// It runs again, with new connections.
	tc.start(t)
	n, err := tc.ask(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, int64(2), n)
	require.Equal(t, 2, fn.connCount())
}

func TestRunReturnsFError(t *testing.T) {
	fn := newFakeNet()
	tc := newTestClient(t, fn, nil, Config{})
	boom := errors.New("boom")
	require.ErrorIs(t, tc.Run(testCtx(t), func(context.Context) error { return boom }), boom)
	require.False(t, tc.running.Load())
}

func TestFirstRequestWrapped(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	release := make(chan struct{})
	fn.answer = func(_ context.Context, _ *fakeConn, in bin.Encoder, out bin.Decoder) error {
		if req, wrapped := unwrap(in); wrapped && req.N == 1 {
			<-release
		}
		return echo(in, out)
	}
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	// The first request carries initConnection; the others wait for its answer.
	errs := make(chan error, 5)
	go func() {
		_, err := tc.ask(ctx, 1)
		errs <- err
	}()
	eventually(t, func() bool { return len(fn.requests()) == 1 }, "request 1 sent")
	for i := 2; i <= 5; i++ {
		go func() {
			_, err := tc.ask(ctx, int64(i))
			errs <- err
		}()
	}
	time.Sleep(50 * time.Millisecond)
	require.Len(t, fn.requests(), 1, "nothing else goes out before the first answer")
	close(release)
	for range 5 {
		require.NoError(t, <-errs)
	}
	reqs := fn.requests()
	require.Equal(t, sentReq{dc: 2, n: 1, wrapped: true}, reqs[0])
	for _, r := range reqs[1:] {
		require.False(t, r.wrapped)
	}

	// Every new connection wraps its first request again.
	fn.conn(0).drop <- io.EOF
	slotFree(t, tc)
	_, err := tc.ask(ctx, 6)
	require.NoError(t, err)
	_, err = tc.ask(ctx, 7)
	require.NoError(t, err)
	reqs = fn.requests()
	require.Equal(t, []sentReq{{dc: 2, conn: 1, n: 6, wrapped: true}, {dc: 2, conn: 1, n: 7}}, reqs[5:])
}

func TestFirstRequestFailedWrapsAgain(t *testing.T) {
	ctx := testCtx(t)
	invalid := tgerr.New(400, "PEER_ID_INVALID")
	fn := newFakeNet()
	fn.script(invalid)
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	// An error is no result: the next request carries initConnection again.
	_, err := tc.ask(ctx, 1)
	require.Same(t, invalid, err)
	for _, n := range []int64{2, 3} {
		_, err = tc.ask(ctx, n)
		require.NoError(t, err)
	}
	require.Equal(t, []sentReq{{dc: 2, n: 1, wrapped: true}, {dc: 2, n: 2, wrapped: true}, {dc: 2, n: 3}},
		fn.requests())
}

func TestReinitWhenTelegramLostTheConnection(t *testing.T) {
	for _, typ := range []string{"CONNECTION_NOT_INITED", "CONNECTION_LAYER_INVALID"} {
		t.Run(typ, func(t *testing.T) {
			ctx := testCtx(t)
			fn := newFakeNet()
			fn.script(nil, tgerr.New(400, typ))
			tc := newTestClient(t, fn, nil, Config{})
			tc.start(t)

			_, err := tc.ask(ctx, 1)
			require.NoError(t, err)
			// The server lost the connection's state: the request goes again, once, behind initConnection.
			n, err := tc.askCall(ctx, 2, Call{Once: true})
			require.NoError(t, err)
			require.Equal(t, int64(2), n)
			_, err = tc.ask(ctx, 3)
			require.NoError(t, err)
			require.Equal(t, []sentReq{
				{dc: 2, n: 1, wrapped: true}, {dc: 2, n: 2}, {dc: 2, n: 2, wrapped: true}, {dc: 2, n: 3},
			}, fn.requests())
			require.Empty(t, tc.waits.all())
		})
	}
}

func TestReinitOnce(t *testing.T) {
	ctx := testCtx(t)
	notInited := tgerr.New(400, "CONNECTION_NOT_INITED")
	fn := newFakeNet()
	fn.script(notInited, notInited)
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	_, err := tc.ask(ctx, 1)
	require.Same(t, notInited, err)
	require.Len(t, fn.requests(), 2)
}

func TestRequestTimeout(t *testing.T) {
	ctx := testCtx(t)
	const timeout = 50 * time.Millisecond
	clk := newManualTimers(timeout)
	silent, slow, answer := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	fn := newFakeNet()
	fn.answer = func(ctx context.Context, fc *fakeConn, in bin.Encoder, out bin.Decoder) error {
		req, _ := unwrap(in)
		switch {
		case fc.n == 0:
			silent <- struct{}{}
			return fc.block(ctx) // a connection that went silent
		case req.N == 4:
			slow <- struct{}{} // slower than the deadline: it passes while the request waits
			<-answer
		}
		return echo(in, out)
	}
	tc := newTestClient(t, fn, nil, Config{RequestTimeout: timeout})
	tc.clock = clk
	tc.start(t)

	// No answer in time: the connection is taken for dead, closed, and the request goes out on a new one. The
	// deadline passes once the silent connection has the request; the repeat's never does, however slow the machine.
	go func() {
		<-silent
		clk.fire()
	}()
	n, err := tc.ask(ctx, 3)
	require.NoError(t, err)
	require.Equal(t, int64(3), n)
	require.True(t, closed(fn.conn(0).dead))
	require.Equal(t, 2, fn.connCount())
	require.Len(t, tc.waits.all(), 1, "a backoff before the repeat")
	require.Equal(t, int64(1), tc.Stats().Retries)
	require.Contains(t, tc.logs.String(), "no answer in time, reconnecting")

	// A request that may run once has no deadline: it waits for its answer, here past the deadline's time.
	go func() {
		<-slow
		clk.fire()
		close(answer)
	}()
	n, err = tc.askCall(ctx, 4, Call{Once: true})
	require.NoError(t, err)
	require.Equal(t, int64(4), n)
	require.Equal(t, 2, fn.connCount())
}

func TestRequestTimeoutOnce(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = func(ctx context.Context, fc *fakeConn, _ bin.Encoder, _ bin.Decoder) error {
		return fc.block(ctx)
	}
	tc := newTestClient(t, fn, nil, Config{RequestTimeout: time.Millisecond})
	tc.start(t)

	// With no deadline of its own, a request that may run once ends with its context.
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, err := tc.askCall(short, 1, Call{Once: true})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, 1, fn.connCount())
	require.Len(t, fn.requests(), 1)
}

func TestUpdatesDropped(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = func(_ context.Context, fc *fakeConn, in bin.Encoder, out bin.Decoder) error {
		// Telegram pushes updates on the connection along with answers.
		for range 3 {
			if err := fc.opt.Handler.OnMessage(&bin.Buffer{Buf: []byte{1, 2, 3, 4}}); err != nil {
				return err
			}
		}
		return echo(in, out)
	}
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)
	_, err := tc.ask(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, int64(3), tc.Stats().UpdatesDropped)
}

func TestNewSessionSaved(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	store := &MemoryStore{}
	tc := newTestClient(t, fn, store, Config{})
	stop := tc.start(t)

	_, err := tc.ask(ctx, 1)
	require.NoError(t, err)
	// The new key is saved while Run runs, not only at its end.
	eventually(t, func() bool { return store.Saves() == 1 }, "key saved")
	s, err := store.Load(ctx)
	require.NoError(t, err)
	want := Session{HomeDC: 2, DCs: map[int]DCAuth{2: dcAuthOf(testKey(2), testSalt)}}
	require.Equal(t, want, s)
	require.Equal(t, want, tc.Session())
	require.Equal(t, testKey(2), authKeyOf(s.DCs[2]))

	require.NoError(t, stop())
	require.Equal(t, 1, store.Saves(), "nothing changed since")
	require.Contains(t, tc.logs.String(), "new auth key")
	for _, secret := range secretForms(s) {
		require.NotContains(t, tc.logs.String(), secret)
	}
}

func TestStoredSessionUsed(t *testing.T) {
	ctx := testCtx(t)
	stored := Session{HomeDC: 4, UserID: 5, DCs: map[int]DCAuth{4: dcAuthOf(testKey(40), testSalt)}}
	store := NewMemoryStore(stored)
	fn := newFakeNet()
	tc := newTestClient(t, fn, store, Config{})
	stop := tc.start(t)

	_, err := tc.ask(ctx, 1)
	require.NoError(t, err)
	opt := fn.conn(0).opt
	require.Equal(t, 4, fn.conn(0).dc, "the stored home DC")
	require.Equal(t, 4, opt.DC)
	require.Equal(t, testKey(40), opt.Key)
	require.Equal(t, int64(testSalt), opt.Salt)
	require.NotNil(t, opt.SessionState)

	require.NoError(t, stop())
	require.Zero(t, store.Saves(), "same key and salt: nothing to save")
	for _, secret := range secretForms(stored) {
		require.NotContains(t, tc.logs.String(), secret)
	}
}

func TestTestDCsShifted(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	tc := newTestClient(t, fn, nil, Config{Env: Test})
	tc.start(t)
	_, err := tc.ask(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, 10002, fn.conn(0).opt.DC)
}

// saveFailingStore loads like a MemoryStore and fails to save.
type saveFailingStore struct {
	MemoryStore
	err error
}

func (s *saveFailingStore) Save(context.Context, Session) error { return s.err }

func TestSessionSaveFails(t *testing.T) {
	ctx := testCtx(t)
	broken := errors.New("store down")
	fn := newFakeNet()
	tc := newTestClient(t, fn, &saveFailingStore{err: broken}, Config{})
	stop := tc.start(t)

	_, err := tc.ask(ctx, 1)
	require.NoError(t, err, "a failed save does not fail requests")
	require.ErrorIs(t, stop(), broken)
	require.Contains(t, tc.logs.String(), "session not saved")
}

func TestBadStoredSession(t *testing.T) {
	fn := newFakeNet()
	store := NewMemoryStore(Session{HomeDC: 2, DCs: map[int]DCAuth{2: {Key: []byte{1, 2}}}})
	tc := newTestClient(t, fn, store, Config{})
	called := false
	err := tc.Run(testCtx(t), func(context.Context) error {
		called = true
		return nil
	})
	require.Error(t, err)
	require.False(t, called)
	require.Zero(t, fn.connCount())
}

func TestSessionStateOnePerSlot(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)
	_, err := tc.ask(ctx, 1)
	require.NoError(t, err)
	_, err = tc.askCall(ctx, 2, Call{DC: 3})
	require.NoError(t, err)
	a, b := fn.conn(0).opt.SessionState, fn.conn(1).opt.SessionState
	require.NotNil(t, a)
	require.NotNil(t, b)
	require.NotSame(t, a, b, "each DC continues its own server session")
}
