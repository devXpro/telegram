package tgfake

import (
	"context"
	"errors"
	"net"
	"sync/atomic"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tgtest/cluster"
	"github.com/gotd/td/transport"
)

// Served is the fake served over MTProto by gotd's in-process test cluster (DCs 1 and 2, loopback only).
type Served struct {
	list    dcs.List
	refused atomic.Int64
}

// errNotLoopback refuses a dial that would leave the machine.
var errNotLoopback = errors.New("tgfake: a client dialed an address off the loopback interface")

// Serve starts the cluster until ctx ends and returns once it listens. Point a gotd client at it with Options.
func (t *Telegram) Serve(ctx context.Context) (*Served, func(*telegram.Options), error) {
	c := cluster.NewCluster(cluster.Options{Protocol: transport.Intermediate})
	t.Register(c, 1, 2)
	errc := make(chan error, 1)
	go func() { errc <- c.Up(ctx) }()
	select {
	case <-c.Ready():
	case err := <-errc:
		return nil, nil, err
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	s := &Served{list: c.List()}
	keys := c.Keys()
	options := func(o *telegram.Options) {
		o.PublicKeys = keys
		o.DCList = s.list
		o.DC = 2
		o.Resolver = dcs.Plain(dcs.PlainOptions{Protocol: transport.Intermediate, Dial: s.dial})
	}
	return s, options, nil
}

// dial connects only to the loopback interface: a client of the tests never reaches Telegram.
func (s *Served) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		s.refused.Add(1)
		return nil, errNotLoopback
	}
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

// Refused counts the dials refused for leaving the loopback interface: a test checks it is 0.
func (s *Served) Refused() int64 { return s.refused.Load() }
