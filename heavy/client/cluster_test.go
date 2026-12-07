package client

import (
	"context"
	"crypto/rsa"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/testutil"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgtest"
	"github.com/gotd/td/tgtest/services"
	"github.com/gotd/td/tgtest/services/config"
	"github.com/gotd/td/transport"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tglite"
)

// cluster is two tgtest servers, DC 1 and DC 2, on loopback. Every request first passes record, which reads the
// generic wrappers off it as a Telegram server does and keeps them, then the DC's dispatcher answers the method:
// help.getConfig from the cluster's config, other methods as the test registers them.
type cluster struct {
	t        *testing.T
	key      *rsa.PrivateKey
	servers  map[int]*tgtest.Server
	dispatch map[int]*tgtest.Dispatcher
	accepts  map[int]*atomic.Int32
	opts     []tglite.DCOption
	cfg      tg.Config

	mu    sync.Mutex
	calls []call
}

// call is a request as a server read it.
type call struct {
	dc       int
	session  int64
	wrappers []uint32 // the generic calls around the method, outermost first
	layer    int
	init     *tg.InitConnectionRequest
	method   uint32
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	c := &cluster{
		t:        t,
		key:      testutil.RSAPrivateKey(),
		servers:  map[int]*tgtest.Server{},
		dispatch: map[int]*tgtest.Dispatcher{},
		accepts:  map[int]*atomic.Int32{},
	}
	listeners := map[int]net.Listener{}
	for _, dc := range []int{1, 2} {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		accepts := &atomic.Int32{}
		listeners[dc] = countListener{Listener: ln, n: accepts}
		c.accepts[dc] = accepts
		port := ln.Addr().(*net.TCPAddr).Port
		c.opts = append(c.opts, tglite.DCOption{ID: dc, IP: "127.0.0.1", Port: port})
		c.cfg.DCOptions = append(c.cfg.DCOptions, tg.DCOption{ID: dc, IPAddress: "127.0.0.1", Port: port, Static: true})
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for dc, ln := range listeners {
		d := tgtest.NewDispatcher()
		config.NewService(&c.cfg, &tg.CDNConfig{}).Register(d)
		d.Fallback(services.NotImplemented)
		srv := tgtest.NewServer(tgtest.NewPrivateKey(c.key), c.record(dc, d), tgtest.ServerOptions{DC: dc})
		c.servers[dc], c.dispatch[dc] = srv, d
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = srv.Serve(ctx, transport.ListenCodec(nil, ln))
		}()
	}
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	return c
}

// countListener counts the connections it accepts.
type countListener struct {
	net.Listener
	n *atomic.Int32
}

func (l countListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.n.Add(1)
	}
	return conn, err
}

// peek stands for the query of a generic call while it is decoded: it reads nothing, leaving the buffer at the query.
type peek struct{}

func (peek) Decode(*bin.Buffer) error { return nil }
func (peek) Encode(*bin.Buffer) error { return errors.New("peek is never encoded") }

// record reads the generic wrappers off a request, keeps what it read, and hands the method to next.
func (c *cluster) record(dc int, next tgtest.Handler) tgtest.Handler {
	return tgtest.HandlerFunc(func(srv *tgtest.Server, req *tgtest.Request) error {
		rec := call{dc: dc, session: req.Session.ID}
		for {
			id, err := req.Buf.PeekID()
			if err != nil {
				return err
			}
			switch id {
			case tg.InvokeWithLayerRequestTypeID:
				w := tg.InvokeWithLayerRequest{Query: peek{}}
				if err := w.Decode(req.Buf); err != nil {
					return err
				}
				rec.layer = w.Layer
			case tg.InitConnectionRequestTypeID:
				w := tg.InitConnectionRequest{Query: peek{}}
				if err := w.Decode(req.Buf); err != nil {
					return err
				}
				rec.init = &w
			case tg.InvokeWithoutUpdatesRequestTypeID:
				w := tg.InvokeWithoutUpdatesRequest{Query: peek{}}
				if err := w.Decode(req.Buf); err != nil {
					return err
				}
			default:
				rec.method = id
				c.mu.Lock()
				c.calls = append(c.calls, rec)
				c.mu.Unlock()
				return next.OnMessage(srv, req)
			}
			rec.wrappers = append(rec.wrappers, id)
		}
	})
}

// received returns the requests the servers read, in order.
func (c *cluster) received() []call {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]call(nil), c.calls...)
}

// count returns how many requests of method DC dc read.
func (c *cluster) count(dc int, method uint32) int {
	n := 0
	for _, r := range c.received() {
		if r.dc == dc && r.method == method {
			n++
		}
	}
	return n
}

// testDevice is the synthetic device the clients describe.
var testDevice = tglite.Device{Model: "Synthetic Model", System: "Synthetic OS", AppVersion: "9.8.7", LangCode: "pl"}

// client returns a client of the cluster with the test device, its home at DC 2.
func (c *cluster) client(store tglite.SessionStore, cfg tglite.Config) *tglite.Client {
	c.t.Helper()
	cfg.AppID, cfg.AppHash, cfg.Store, cfg.Device = 4321, "0123456789abcdef", store, testDevice
	cfg.DCs = c.opts
	cfg.PublicKeys = []*rsa.PublicKey{&c.key.PublicKey}
	if cfg.Backoff == (tglite.Backoff{}) {
		cfg.Backoff = tglite.Backoff{Min: 10 * time.Millisecond, Max: 100 * time.Millisecond}
	}
	cl, err := tglite.New(cfg)
	require.NoError(c.t, err)
	return cl
}

// run runs cl until the test stops it; stop returns Run's error.
func run(t *testing.T, cl *tglite.Client) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- cl.Run(ctx, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return nil
		})
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("Run returned early: %v", err)
	}
	var (
		once sync.Once
		err  error
	)
	stop = func() error {
		once.Do(func() {
			cancel()
			err = <-done
		})
		return err
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// nearest answers help.getNearestDc with the DC's own number.
func nearest(dc int) tgtest.HandlerFunc {
	return func(srv *tgtest.Server, req *tgtest.Request) error {
		var r tg.HelpGetNearestDCRequest
		if err := r.Decode(req.Buf); err != nil {
			return err
		}
		return srv.SendResult(req, &tg.NearestDC{Country: "XX", ThisDC: dc, NearestDC: dc})
	}
}
