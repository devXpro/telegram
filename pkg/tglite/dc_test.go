package tglite

import (
	"context"
	"errors"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/transport"
	"github.com/stretchr/testify/require"
)

func TestSeedDCs(t *testing.T) {
	prod := SeedDCs(Production)
	test := SeedDCs(Test)
	ids := func(opts []DCOption) map[int]bool {
		out := map[int]bool{}
		for _, o := range opts {
			out[o.ID] = true
			require.Equal(t, 443, o.Port)
			require.NotNil(t, net.ParseIP(o.IP), o.IP)
			require.Equal(t, o.IPv6, net.ParseIP(o.IP).To4() == nil, o.IP)
		}
		return out
	}
	require.Equal(t, map[int]bool{1: true, 2: true, 3: true, 4: true, 5: true}, ids(prod))
	require.Equal(t, map[int]bool{1: true, 2: true, 3: true}, ids(test))

	// Callers get copies.
	prod[0].IP = "192.0.2.1"
	require.NotEqual(t, "192.0.2.1", SeedDCs(Production)[0].IP)
	require.Equal(t, "test", Test.String())
	require.Equal(t, "production", Production.String())
	require.Equal(t, "Env(7)", Env(7).String())
}

func addrs(opts []DCOption) []string {
	out := make([]string, 0, len(opts))
	for _, o := range opts {
		out = append(out, net.JoinHostPort(o.IP, strconv.Itoa(o.Port)))
	}
	return out
}

func TestCandidates(t *testing.T) {
	prod := newDCTable(SeedDCs(Production))
	require.Equal(t, []string{"149.154.175.53:443", "149.154.175.52:443", "[2001:0b28:f23d:f001:0000:0000:0000:000a]:443"},
		addrs(prod.candidates(1)))
	// The static copy of an address comes first and the plain one is dropped; media-only addresses are left out.
	require.Equal(t, []string{"149.154.167.41:443", "[2001:067c:04e8:f002:0000:0000:0000:000a]:443"},
		addrs(prod.candidates(2)))
	require.Equal(t, []string{"91.108.56.191:443", "[2001:0b28:f23f:f005:0000:0000:0000:000a]:443"},
		addrs(prod.candidates(5)))
	require.Empty(t, prod.candidates(6))

	test := newDCTable(SeedDCs(Test))
	require.Equal(t, []string{"149.154.167.40:443", "[2001:067c:04e8:f002:0000:0000:0000:000e]:443"},
		addrs(test.candidates(2)))

	custom := newDCTable([]DCOption{
		{ID: 7, IP: "192.0.2.10", Port: 1, CDN: true},
		{ID: 7, IP: "192.0.2.11", Port: 1, TCPOOnly: true},
		{ID: 7, IP: "2001:db8::1", Port: 1, IPv6: true, Static: true},
		{ID: 7, IP: "192.0.2.12", Port: 1},
		{ID: 7, IP: "192.0.2.13", Port: 1, Static: true},
		{ID: 7, IP: "192.0.2.12", Port: 2},
	})
	require.Equal(t, []string{"192.0.2.13:1", "192.0.2.12:1", "192.0.2.12:2", "[2001:db8::1]:1"},
		addrs(custom.candidates(7)))
}

// listenTransport accepts intermediate-transport connections on a loopback port.
func listenTransport(t *testing.T) (transport.Listener, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	tl := transport.ListenCodec(transport.Intermediate.Codec, ln)
	t.Cleanup(func() { _ = tl.Close() })
	return tl, ln.Addr().(*net.TCPAddr).Port
}

// closedPort is a loopback port nobody listens on.
func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func TestDialer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ln, port := listenTransport(t)
	table := newDCTable([]DCOption{
		{ID: 2, IP: "127.0.0.1", Port: closedPort(t)},
		{ID: 2, IP: "127.0.0.1", Port: port},
	})
	d := dialer{table: table, dial: (&net.Dialer{}).DialContext, perAddr: time.Second}

	accepted := make(chan transport.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	c, err := d.dialDC(ctx, 2)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	srv := <-accepted
	defer func() { _ = srv.Close() }()

	// The transport works both ways: the intermediate header went first.
	out := &bin.Buffer{}
	out.PutLong(42)
	require.NoError(t, c.Send(ctx, out))
	in := &bin.Buffer{}
	require.NoError(t, srv.Recv(ctx, in))
	v, err := in.Long()
	require.NoError(t, err)
	require.Equal(t, int64(42), v)

	_, err = d.dialDC(ctx, 3)
	require.ErrorIs(t, err, errUnknownDC)
}

func TestDialerAllFail(t *testing.T) {
	refused := errors.New("refused")
	var tried []string
	d := dialer{
		table: newDCTable([]DCOption{{ID: 1, IP: "192.0.2.1", Port: 1}, {ID: 1, IP: "192.0.2.2", Port: 1}}),
		dial: func(_ context.Context, network, address string) (net.Conn, error) {
			require.Equal(t, "tcp", network)
			tried = append(tried, address)
			return nil, refused
		},
		perAddr: time.Second,
	}
	_, err := d.dialDC(context.Background(), 1)
	require.ErrorIs(t, err, refused)
	require.Contains(t, err.Error(), "connect to DC 1")
	require.Equal(t, []string{"192.0.2.1:1", "192.0.2.2:1"}, tried)
}

func TestDialerPerAddressTimeout(t *testing.T) {
	_, port := listenTransport(t)
	var nd net.Dialer
	d := dialer{
		table: newDCTable([]DCOption{{ID: 1, IP: "192.0.2.1", Port: 1}, {ID: 1, IP: "127.0.0.1", Port: port}}),
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address == "192.0.2.1:1" {
				// An address that never answers.
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nd.DialContext(ctx, network, address)
		},
		perAddr: 500 * time.Millisecond, // the loopback address has as long to connect, under any load
	}
	start := time.Now()
	c, err := d.dialDC(context.Background(), 1)
	require.NoError(t, err)
	require.NoError(t, c.Close())
	require.Less(t, time.Since(start), waitBudget, "the dead address is left after its time")
}

func TestDialerStopsWithContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var tried int
	d := dialer{
		table: newDCTable([]DCOption{{ID: 1, IP: "192.0.2.1", Port: 1}, {ID: 1, IP: "192.0.2.2", Port: 1}}),
		dial: func(context.Context, string, string) (net.Conn, error) {
			tried++
			cancel()
			return nil, context.Canceled
		},
		perAddr: time.Second,
	}
	_, err := d.dialDC(ctx, 1)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, tried)
}
