package tglite

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/gotd/td/transport"
)

// Env selects Telegram's production DCs or its test DCs.
type Env int

const (
	// Production is Telegram itself.
	Production Env = iota
	// Test is Telegram's test DCs: separate accounts, separate auth keys.
	Test
)

func (e Env) String() string {
	switch e {
	case Production:
		return "production"
	case Test:
		return "test"
	default:
		return fmt.Sprintf("Env(%d)", int(e))
	}
}

// DCOption is one address of a Telegram DC, as help.getConfig lists them (dcOption).
type DCOption struct {
	ID   int
	IP   string
	Port int
	// IPv6 marks an IPv6 address.
	IPv6 bool
	// MediaOnly, CDN and TCPOOnly (obfuscated transport only) addresses are not used for normal connections.
	MediaOnly bool
	CDN       bool
	TCPOOnly  bool
	// Static marks an address Telegram does not change.
	Static bool
}

// The seed addresses, as data from gotd v0.179.0 telegram/dcs (prod.go, test.go), which takes them from Telegram
// Desktop. help.getConfig refreshes them once connected.
var (
	productionDCs = []DCOption{
		{ID: 1, IP: "149.154.175.52", Port: 443},
		{ID: 1, IP: "149.154.175.53", Port: 443, Static: true},
		{ID: 1, IP: "2001:0b28:f23d:f001:0000:0000:0000:000a", Port: 443, IPv6: true},
		{ID: 2, IP: "149.154.167.41", Port: 443},
		{ID: 2, IP: "149.154.167.41", Port: 443, Static: true},
		{ID: 2, IP: "149.154.167.222", Port: 443, MediaOnly: true},
		{ID: 2, IP: "2001:067c:04e8:f002:0000:0000:0000:000a", Port: 443, IPv6: true},
		{ID: 2, IP: "2001:067c:04e8:f002:0000:0000:0000:000b", Port: 443, IPv6: true, MediaOnly: true},
		{ID: 3, IP: "149.154.175.100", Port: 443},
		{ID: 3, IP: "149.154.175.100", Port: 443, Static: true},
		{ID: 3, IP: "2001:0b28:f23d:f003:0000:0000:0000:000a", Port: 443, IPv6: true},
		{ID: 4, IP: "149.154.167.91", Port: 443},
		{ID: 4, IP: "149.154.167.91", Port: 443, Static: true},
		{ID: 4, IP: "2001:067c:04e8:f004:0000:0000:0000:000a", Port: 443, IPv6: true},
		{ID: 4, IP: "149.154.166.120", Port: 443, MediaOnly: true},
		{ID: 4, IP: "2001:067c:04e8:f004:0000:0000:0000:000b", Port: 443, IPv6: true, MediaOnly: true},
		{ID: 5, IP: "2001:0b28:f23f:f005:0000:0000:0000:000a", Port: 443, IPv6: true},
		{ID: 5, IP: "91.108.56.191", Port: 443},
		{ID: 5, IP: "91.108.56.191", Port: 443, Static: true},
	}
	testDCs = []DCOption{
		{ID: 1, IP: "149.154.175.10", Port: 443},
		{ID: 1, IP: "2001:0b28:f23d:f001:0000:0000:0000:000e", Port: 443, IPv6: true},
		{ID: 2, IP: "149.154.167.40", Port: 443},
		{ID: 2, IP: "2001:067c:04e8:f002:0000:0000:0000:000e", Port: 443, IPv6: true},
		{ID: 3, IP: "149.154.175.117", Port: 443},
		{ID: 3, IP: "2001:0b28:f23d:f003:0000:0000:0000:000e", Port: 443, IPv6: true},
	}
)

// SeedDCs returns a copy of the built-in addresses of env.
func SeedDCs(env Env) []DCOption {
	if env == Test {
		return slices.Clone(testDCs)
	}
	return slices.Clone(productionDCs)
}

// errUnknownDC is a DC the table has no usable address of.
var errUnknownDC = errors.New("tglite: no address for the DC")

// dcTable is the client's list of DC addresses: the seeds, then what help.getConfig says.
type dcTable struct {
	mu   sync.RWMutex
	opts []DCOption
	// expires is when Telegram wants the list asked for again; zero for the seeds.
	expires time.Time
}

func newDCTable(opts []DCOption) *dcTable {
	return &dcTable{opts: slices.Clone(opts)}
}

// replace takes a new list from help.getConfig.
func (t *dcTable) replace(opts []DCOption, expires time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.opts = slices.Clone(opts)
	t.expires = expires
}

// fresh reports whether the list came from a config that has not expired at now.
func (t *dcTable) fresh(now time.Time) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return now.Before(t.expires)
}

// candidates are the addresses of DC id for a normal connection, in the order to try: no media-only, CDN or
// obfuscated-only addresses; IPv4 before IPv6, static before others (as gotd), otherwise in list order; no
// duplicates.
func (t *dcTable) candidates(id int) []DCOption {
	t.mu.RLock()
	out := usable(t.opts, id)
	t.mu.RUnlock()
	return out
}

// usable are the addresses of DC id in opts for a normal connection, in the order to try (see candidates).
func usable(opts []DCOption, id int) []DCOption {
	var out []DCOption
	for _, o := range opts {
		if o.ID == id && !o.MediaOnly && !o.CDN && !o.TCPOOnly {
			out = append(out, o)
		}
	}
	rank := func(o DCOption) int {
		r := 0
		if o.IPv6 {
			r += 2
		}
		if !o.Static {
			r++
		}
		return r
	}
	slices.SortStableFunc(out, func(a, b DCOption) int { return rank(a) - rank(b) })
	seen := map[string]bool{}
	return slices.DeleteFunc(out, func(o DCOption) bool {
		addr := net.JoinHostPort(o.IP, strconv.Itoa(o.Port))
		dup := seen[addr]
		seen[addr] = true
		return dup
	})
}

// DialFunc opens a TCP connection, like net.Dialer.DialContext.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// dialer connects to the addresses of a DC with the intermediate transport, as gotd's default plain resolver does,
// but one address after another (IPv4 first) instead of all at once.
type dialer struct {
	table   *dcTable
	dial    DialFunc
	perAddr time.Duration // bound of one TCP connect
}

// dialDC returns a transport connection to DC id: the first address that answers.
func (d dialer) dialDC(ctx context.Context, id int) (transport.Conn, error) {
	cands := d.table.candidates(id)
	if len(cands) == 0 {
		return nil, fmt.Errorf("%w %d", errUnknownDC, id)
	}
	var errs []error
	for _, o := range cands {
		c, err := d.dialAddr(ctx, net.JoinHostPort(o.IP, strconv.Itoa(o.Port)))
		if err == nil {
			return c, nil
		}
		errs = append(errs, err)
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("tglite: connect to DC %d: %w", id, errors.Join(errs...))
}

func (d dialer) dialAddr(ctx context.Context, addr string) (transport.Conn, error) {
	actx, cancel := context.WithTimeout(ctx, d.perAddr)
	defer cancel()
	nc, err := d.dial(actx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	// The intermediate transport's 4-byte header; the reads and writes after it are bounded by gotd's transport
	// (per-call deadlines) and by Config.ConnectTimeout over the key exchange.
	c, err := transport.Intermediate.Handshake(nc)
	if err != nil {
		_ = nc.Close()
		return nil, err
	}
	return c, nil
}
