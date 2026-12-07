package tglite

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
)

// Failure paths of the real client (mtproto, transport, pkg/tl) against a loopback server that misbehaves.

// rawAnswer is an answer of arbitrary bytes.
type rawAnswer []byte

func (r rawAnswer) Encode(b *bin.Buffer) error {
	b.Put(r)
	return nil
}

func TestFailureServerClosesKeyExchange(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	srv.mu.Lock()
	srv.refuseExchange = true
	srv.mu.Unlock()
	c := e2eClient(t, logs, &MemoryStore{}, Production, srv)
	startClient(t, c)

	_, err := e2eCall(ctx, c, 1)
	require.ErrorIs(t, err, ErrUnavailable)
	require.Equal(t, int64(3), c.Stats().ConnectFailures, "the attempt and MaxRetries repeats")
	require.Zero(t, c.Stats().Connects)
}

func TestFailureUnknownServerKey(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	c, err := New(Config{
		AppID: 1, AppHash: "0123456789abcdef", Store: &MemoryStore{}, DCs: []DCOption{srv.option()},
		PublicKeys: []*rsa.PublicKey{&other.PublicKey}, Logger: logs.logger(),
		Backoff: Backoff{Min: 10 * time.Millisecond, Max: 20 * time.Millisecond},
	})
	require.NoError(t, err)
	startClient(t, c)

	// The server's key is not one the client trusts: no key exchange, no connection.
	_, err = e2eCall(ctx, c, 1)
	require.ErrorIs(t, err, ErrUnavailable)
	exchanges, reqs := srv.stats()
	require.Zero(t, exchanges)
	require.Empty(t, reqs)
}

func TestFailureSilentServer(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	swallowed := make(chan struct{}, 3)
	srv.setHook(func(_ context.Context, _ *srvConn, _ int64, method string) bool {
		if method != "test" {
			return false
		}
		swallowed <- struct{}{}
		return true // never answered
	})
	c := e2eClient(t, logs, sharedStore(srv), Production, srv)
	const timeout = 100 * time.Millisecond
	clk := newManualTimers(timeout)
	c.clock = clk
	startClient(t, c)

	// Each attempt's deadline passes once the server has swallowed its request.
	go func() {
		for range 3 {
			<-swallowed
			clk.fire()
		}
	}()
	var resp testResp
	err := c.InvokeRaw(ctx, Call{Timeout: timeout}, &testReq{N: 1}, &resp)
	require.ErrorIs(t, err, ErrUnavailable)
	require.ErrorIs(t, err, errTimeout)
	// Each attempt on a new connection, the silent one closed.
	_, reqs := srv.stats()
	require.Equal(t, []int64{1, 1, 1}, reqs)
	require.Equal(t, int64(3), c.Stats().Connects)
	require.Contains(t, logs.String(), "no answer in time, reconnecting")
}

func TestFailureMalformedAnswer(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	srv.setHook(func(ctx context.Context, sc *srvConn, msgID int64, method string) bool {
		if method != "help.getNearestDc" {
			return false
		}
		// An unknown constructor where nearestDc belongs.
		_ = sc.result(ctx, msgID, rawAnswer{0x0d, 0xf0, 0xad, 0x0b, 1, 2, 3, 4})
		return true
	})
	c := e2eClient(t, logs, sharedStore(srv), Production, srv)
	startClient(t, c)

	_, err := c.Invoke(ctx, "help.getNearestDc")
	require.ErrorIs(t, err, tl.ErrUnknownID)
	var de *tl.DecodeError
	require.ErrorAs(t, err, &de)
	// Not a connection failure: the next request goes over the same connection.
	n, err := e2eCall(ctx, c, 2)
	require.NoError(t, err)
	require.Equal(t, int64(2), n)
	require.Equal(t, int64(1), c.Stats().Connects)
}

func TestFailureGarbagePacket(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	var sent atomic.Bool
	garbled := make(chan struct{}, 1)
	srv.setHook(func(ctx context.Context, sc *srvConn, _ int64, method string) bool {
		if method != "test" || sent.Swap(true) {
			return false
		}
		// The session's key id, then bytes that do not decrypt: mtproto gives up on the connection.
		garbage := make([]byte, 72)
		copy(garbage, sc.key.key.ID[:])
		_, _ = rand.Read(garbage[8:])
		_ = sc.conn.Send(ctx, &bin.Buffer{Buf: garbage})
		garbled <- struct{}{}
		return true
	})
	c := e2eClient(t, logs, sharedStore(srv), Production, srv)
	const timeout = 500 * time.Millisecond
	clk := newManualTimers(timeout)
	c.clock = clk
	startClient(t, c)

	// mtproto stops reading the connection only at the next packet, so the request hears nothing: its deadline
	// (passed once the garbage went out) takes the connection for dead, and it goes again on a new one, whose deadline
	// never passes.
	go func() {
		<-garbled
		clk.fire()
	}()
	var resp testResp
	err := c.InvokeRaw(ctx, Call{Timeout: timeout}, &testReq{N: 1}, &resp)
	require.NoError(t, err)
	require.Equal(t, int64(1), resp.N)
	require.Equal(t, int64(2), c.Stats().Connects)
	requireNoSecrets(t, logs, Session{DCs: map[int]DCAuth{2: srv.shareKey(100)}})
}
