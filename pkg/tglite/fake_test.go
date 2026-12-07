package tglite

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gotd/neo"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/rpc"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/devXpro/telegram/pkg/tglite/internal/mtproto"
	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// The request and answer of the tests: ids outside TDLib's schema.
const (
	testReqID  = 0x7e570001
	testRespID = 0x7e570002
)

type testReq struct{ N int64 }

func (r *testReq) Encode(b *bin.Buffer) error {
	b.PutID(testReqID)
	b.PutLong(r.N)
	return nil
}

func (r *testReq) Decode(b *bin.Buffer) error {
	if err := b.ConsumeID(testReqID); err != nil {
		return err
	}
	n, err := b.Long()
	r.N = n
	return err
}

type testResp struct{ N int64 }

func (r *testResp) Encode(b *bin.Buffer) error {
	b.PutID(testRespID)
	b.PutLong(r.N)
	return nil
}

func (r *testResp) Decode(b *bin.Buffer) error {
	if err := b.ConsumeID(testRespID); err != nil {
		return err
	}
	n, err := b.Long()
	r.N = n
	return err
}

// unwrap returns the test request inside in (nil for another query) and whether it carries initConnection.
func unwrap(in bin.Encoder) (*testReq, bool) {
	p, ok := in.(prefixed)
	if !ok {
		panic(fmt.Sprintf("the client sent an unwrapped %T", in))
	}
	r, _ := p.query.(*testReq)
	return r, p.inits()
}

// tlCall decodes the TL call inside in; nil if in carries no TL call.
func tlCall(in bin.Encoder) *tl.Object {
	p, ok := in.(prefixed)
	if !ok {
		return nil
	}
	r, ok := p.query.(*tl.Request)
	if !ok {
		return nil
	}
	var b bin.Buffer
	if err := r.Encode(&b); err != nil {
		panic(err)
	}
	o, err := tdlib.Schema().DecodeRequest(&b, tl.DefaultLimits)
	if err != nil {
		panic(err)
	}
	return o
}

// reply answers a TL call with the object o, through the wire format.
func reply(out bin.Decoder, o *tl.Object) error {
	var b bin.Buffer
	if err := tdlib.Schema().Encode(&b, o); err != nil {
		return err
	}
	return out.Decode(&b)
}

// echo answers a test request with its own number, through the wire format.
func echo(in bin.Encoder, out bin.Decoder) error {
	req, _ := unwrap(in)
	if req == nil {
		return fmt.Errorf("unexpected request %T", in.(prefixed).query)
	}
	var b bin.Buffer
	if err := (&testResp{N: req.N}).Encode(&b); err != nil {
		return err
	}
	return out.Decode(&b)
}

// sentReq is a request as a fake connection saw it.
type sentReq struct {
	dc      int
	conn    int    // the connection's number among all
	n       int64  // of a test request
	method  string // of a TL call
	wrapped bool   // initConnection came with it
}

// fakeNet makes the fake connections of a test client.
type fakeNet struct {
	// connect decides whether a connection comes up; nil: every one does.
	connect func(fc *fakeConn) error
	// answer answers a request; nil: echo.
	answer func(ctx context.Context, fc *fakeConn, in bin.Encoder, out bin.Decoder) error

	mu    sync.Mutex
	conns []*fakeConn
	sent  []sentReq
	// up gets every connection that came up.
	up chan *fakeConn
}

func newFakeNet() *fakeNet { return &fakeNet{up: make(chan *fakeConn, 100)} }

func (fn *fakeNet) newConn(dc int, _ mtproto.Dialer, opt mtproto.Options) conn {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	fc := &fakeConn{net: fn, dc: dc, n: len(fn.conns), opt: opt, dead: make(chan struct{}), drop: make(chan error, 1)}
	fn.conns = append(fn.conns, fc)
	return fc
}

// script makes the i-th request answer errs[i], and echo once the list runs out.
func (fn *fakeNet) script(errs ...error) {
	var (
		mu sync.Mutex
		i  int
	)
	fn.answer = func(_ context.Context, _ *fakeConn, in bin.Encoder, out bin.Decoder) error {
		mu.Lock()
		var err error
		if i < len(errs) {
			err = errs[i]
		}
		i++
		mu.Unlock()
		if err != nil {
			return err
		}
		return echo(in, out)
	}
}

func (fn *fakeNet) connCount() int {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	return len(fn.conns)
}

func (fn *fakeNet) conn(i int) *fakeConn {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	return fn.conns[i]
}

func (fn *fakeNet) requests() []sentReq {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	return append([]sentReq(nil), fn.sent...)
}

// fakeConn stands for an mtproto.Conn: it comes up (or not), reports its session as mtproto does, answers requests
// and breaks on demand.
type fakeConn struct {
	net  *fakeNet
	dc   int
	n    int
	opt  mtproto.Options
	dead chan struct{} // closed when Run returned
	drop chan error    // breaks the connection
}

// testSalt is the server salt a fake connection reports.
const testSalt = 0x5a17

func (fc *fakeConn) Run(ctx context.Context, f func(ctx context.Context) error) error {
	defer close(fc.dead)
	if fc.net.connect != nil {
		if err := fc.net.connect(fc); err != nil {
			return err
		}
	}
	// Like mtproto: a connection without a key makes one, and the session goes to the handler.
	key := fc.opt.Key
	if key.Zero() {
		key = testKey(byte(fc.dc)) //nolint:gosec // a DC id of the tests: small
	}
	if err := fc.opt.Handler.OnSession(mtproto.Session{ID: 1, Key: key, Salt: testSalt}); err != nil {
		return err
	}
	if err := f(ctx); err != nil {
		return err
	}
	fc.net.up <- fc
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-fc.drop:
		return err
	}
}

func (fc *fakeConn) Invoke(ctx context.Context, in bin.Encoder, out bin.Decoder) error {
	req, wrapped := unwrap(in)
	s := sentReq{dc: fc.dc, conn: fc.n, wrapped: wrapped}
	if req != nil {
		s.n = req.N
	} else if call := tlCall(in); call != nil {
		s.method = call.Name
	}
	fc.net.mu.Lock()
	fc.net.sent = append(fc.net.sent, s)
	fc.net.mu.Unlock()
	select {
	case <-fc.dead:
		return fmt.Errorf("fake: %w", rpc.ErrEngineClosed)
	default:
	}
	if fc.net.answer != nil {
		return fc.net.answer(ctx, fc, in, out)
	}
	return echo(in, out)
}

// block waits as an unanswered request does: until its context is done or the connection is.
func (fc *fakeConn) block(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-fc.dead:
		return fmt.Errorf("fake: %w", rpc.ErrEngineClosed)
	}
}

// waits records the client's sleeps instead of sleeping.
type waits struct {
	mu  sync.Mutex
	got []time.Duration
}

func (w *waits) wait(ctx context.Context, d time.Duration) error {
	w.mu.Lock()
	w.got = append(w.got, d)
	w.mu.Unlock()
	return ctxErr(ctx)
}

func (w *waits) all() []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]time.Duration(nil), w.got...)
}

// testClient is a client over a fakeNet, with its logs in logs.
type testClient struct {
	*Client
	net   *fakeNet
	waits *waits
	logs  *syncBuffer
}

// newTestClient makes a client over fn; a nil store is an empty MemoryStore.
func newTestClient(t *testing.T, fn *fakeNet, store SessionStore, cfg Config) *testClient {
	t.Helper()
	if store == nil {
		store = &MemoryStore{}
	}
	logs := &syncBuffer{}
	cfg.AppID, cfg.AppHash, cfg.Store = 1, "0123456789abcdef", store
	cfg.Logger = zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewDevelopmentEncoderConfig()), logs,
		zap.DebugLevel))
	c, err := New(cfg)
	require.NoError(t, err)
	w := &waits{}
	c.newConn = fn.newConn
	c.wait = w.wait
	// No help.getConfig unless a test asks for it (stale).
	c.dcs.replace(c.cfg.DCs, farFuture)
	return &testClient{Client: c, net: fn, waits: w, logs: logs}
}

// farFuture keeps a DC list from expiring during a test.
var farFuture = time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)

// stale makes the client's DC list expired, so the first connection to the home DC asks for a new one.
func (tc *testClient) stale() { tc.dcs.replace(tc.cfg.DCs, time.Time{}) }

// syncBuffer is a log sink for concurrent writers.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) Sync() error { return nil }

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// start runs the client until the test stops it; stop returns Run's error.
func (tc *testClient) start(t *testing.T) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- tc.Run(ctx, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return nil
		})
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("Run returned early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not start")
	}
	var (
		once sync.Once
		err  error
	)
	stop = func() error {
		once.Do(func() {
			cancel()
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				err = fmt.Errorf("run did not stop")
			}
		})
		return err
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

// call sends a test request and returns the answer's number.
func (tc *testClient) ask(ctx context.Context, n int64) (int64, error) {
	var resp testResp
	err := tc.InvokeRaw(ctx, Call{}, &testReq{N: n}, &resp)
	return resp.N, err
}

// askCall sends a test request as call describes it.
func (tc *testClient) askCall(ctx context.Context, n int64, call Call) (int64, error) {
	var resp testResp
	err := tc.InvokeRaw(ctx, call, &testReq{N: n}, &resp)
	return resp.N, err
}

// eventually waits for cond, failing the test after half a minute: a budget for a loaded machine under -race, which
// costs nothing when cond comes true.
func eventually(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	require.Eventually(t, cond, waitBudget, 5*time.Millisecond, msg)
}

// closed reports whether ch is closed, waiting for it up to half a minute.
func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-time.After(waitBudget):
		return false
	}
}

// waitBudget bounds a wait for something that does happen; only a broken test waits it out.
const waitBudget = 30 * time.Second

// testCtx is a test's context: two minutes, or less when the test binary's deadline is nearer. The e2e tests run key
// exchanges, safe-prime checks and SRP under -race, which take seconds on a loaded machine; the budget is for a test
// that hangs, never a pace any test must keep.
func testCtx(t *testing.T) context.Context {
	t.Helper()
	budget := 2 * time.Minute
	if dl, ok := t.Deadline(); ok {
		budget = min(budget, time.Until(dl)-5*time.Second)
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	t.Cleanup(cancel)
	return ctx
}

// manualTimers is a clock whose timers of one duration fire only when the test says so (fire); every other timer, the
// tickers and Now are the system's. A test gives a request that duration as its deadline and fires it once the server
// has the request, so the deadline passes when the test means it to and never under load by accident: a repeat on a
// new connection, made after the fire, has a deadline that never passes.
type manualTimers struct {
	d   time.Duration
	sim *neo.Time
}

func newManualTimers(d time.Duration) *manualTimers {
	return &manualTimers{d: d, sim: neo.NewTime(time.Now())}
}

func (m *manualTimers) Now() time.Time { return clock.System.Now() }

func (m *manualTimers) Ticker(d time.Duration) clock.Ticker { return clock.System.Ticker(d) }

func (m *manualTimers) Timer(d time.Duration) clock.Timer {
	if d == m.d {
		return m.sim.Timer(d)
	}
	return clock.System.Timer(d)
}

// fire makes every manual timer made so far pass.
func (m *manualTimers) fire() { m.sim.Travel(m.d) }
