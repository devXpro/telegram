// Package tgclient starts and stops the module's Telegram clients (package pkg/tglite): one client per person,
// started with that person's session store, run until the module stops it.
//
// The client shows itself honestly in Telegram's Devices list (device model "Family Hub", system "Linux", the
// module's version, never an imitation of an official app) and asks Telegram for no updates: it reads on demand. A
// FLOOD_WAIT of up to MaxFloodWait is waited out once; a longer one goes back to the caller. Login steps are never
// repeated (tglite sends them at most once).
package tgclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
)

// MaxFloodWait is the longest FLOOD_WAIT a client waits out by itself.
const MaxFloodWait = 15 * time.Second

// MaxNodes bounds the values one answer of Telegram may decode into, a quarter of the default (tl.DefaultLimits): a
// page of 100 messages with entities and photos, 100 users and 100 channels decodes into about 7,500, and up to 32
// people's clients share the container's memory.
const MaxNodes = 256 << 10

// ErrNotReached is in the chain of a request's error when no connection to Telegram could even be opened: nothing of
// the request went out (a login code request that never reached Telegram costs no code).
var ErrNotReached = errors.New("tgclient: Telegram was not reached")

// Conn is one running client. Its methods are safe for concurrent use until Close.
type Conn interface {
	// Invoker calls any method of Telegram's API; the module's Messenger reads and sends through it.
	tglite.Invoker
	// The login steps (tglite.Client's).
	SendCode(ctx context.Context, phone string) (tglite.SentCode, error)
	SignIn(ctx context.Context, phone string, sent tglite.SentCode, code string) (tglite.Self, error)
	CheckPassword(ctx context.Context, password []byte) (tglite.Self, error)
	// LogOut ends the authorization on Telegram's side; a session Telegram already ended counts as logged out.
	LogOut(ctx context.Context) error
	// Download and Upload move files (tglite.Client's).
	Download(ctx context.Context, loc tglite.FileLocation, w io.Writer, maxBytes int64,
		refresh func(ctx context.Context) (tglite.FileLocation, error)) (tglite.FileInfo, error)
	Upload(ctx context.Context, r io.Reader, size int64, name string) (*tl.Object, tglite.FileInfo, error)
	// Close stops the client and waits until it stopped: its connections are closed and its session saved.
	Close()
	// Done is closed once the client stopped.
	Done() <-chan struct{}
}

// Dialer starts clients.
type Dialer interface {
	// Dial starts a client with the session in store and returns once it runs. Connections open on its first
	// request.
	Dial(ctx context.Context, store tglite.SessionStore) (Conn, error)
}

// Config is a Dialer's configuration.
type Config struct {
	AppID   int    // TG_API_ID
	AppHash string // TG_API_HASH
	// Version is the module's version, shown as the app version in Telegram's Devices list.
	Version string
	Log     *zap.Logger
	// Options adjusts each client's configuration before the client is made: tests point it at an in-memory
	// Telegram (tglitetest). Nil in production.
	Options func(*tglite.Config)
}

// New returns a Dialer for the app of cfg.
func New(cfg Config) (*TgliteDialer, error) {
	if cfg.AppID <= 0 || cfg.AppHash == "" {
		return nil, errors.New("tgclient: the Telegram app id and hash are required")
	}
	if cfg.Log == nil {
		cfg.Log = zap.NewNop()
	}
	return &TgliteDialer{cfg: cfg}, nil
}

// TgliteDialer is the Dialer of real clients.
type TgliteDialer struct{ cfg Config }

var _ Dialer = (*TgliteDialer)(nil)

// Device is how the module shows itself in Telegram's Devices list.
func Device(version string) tglite.Device {
	return tglite.Device{Model: "Family Hub", System: "Linux", AppVersion: version, LangCode: "en"}
}

// config is the client configuration of the module for store.
func (d *TgliteDialer) config(store tglite.SessionStore) tglite.Config {
	cfg := tglite.Config{
		AppID:   d.cfg.AppID,
		AppHash: d.cfg.AppHash,
		Device:  Device(d.cfg.Version),
		Store:   store,
		Logger:  d.cfg.Log,
		Limits:  tglite.Limits{MaxFloodWait: MaxFloodWait, Decode: tl.Limits{MaxNodes: MaxNodes}},
	}
	if d.cfg.Options != nil {
		d.cfg.Options(&cfg)
	}
	cfg.Dial = markDial(cfg.Dial)
	return cfg
}

// Dial implements Dialer.
func (d *TgliteDialer) Dial(ctx context.Context, store tglite.SessionStore) (Conn, error) {
	client, err := tglite.New(d.config(store))
	if err != nil {
		return nil, err
	}
	c := &conn{Client: client, stop: make(chan struct{}), done: make(chan struct{})}
	running := make(chan struct{})
	go func() {
		defer close(c.done)
		// The client lives until Close, not as long as ctx: ctx bounds only the start.
		c.err = client.Run(context.WithoutCancel(ctx), func(context.Context) error {
			close(running)
			<-c.stop
			return nil
		})
	}()
	select {
	case <-running:
		return c, nil
	case <-c.done:
		return nil, fmt.Errorf("tgclient: the client did not start: %w", c.err)
	case <-ctx.Done():
		c.Close()
		return nil, ctx.Err()
	}
}

// conn is a running tglite client.
type conn struct {
	*tglite.Client
	stop chan struct{}
	done chan struct{}
	once sync.Once
	err  error // why Run returned, set before done is closed
}

func (c *conn) Done() <-chan struct{} { return c.done }

// Close implements Conn. Run then closes the connections and saves the session (bounded by tglite).
func (c *conn) Close() {
	c.once.Do(func() { close(c.stop) })
	<-c.done
}

// dialError marks a connection that could not be opened.
type dialError struct{ err error }

func (e *dialError) Error() string        { return e.err.Error() }
func (e *dialError) Unwrap() error        { return e.err }
func (e *dialError) Is(target error) bool { return target == ErrNotReached }

// markDial wraps dial (a net.Dialer when nil) so that its failures are ErrNotReached.
func markDial(dial tglite.DialFunc) tglite.DialFunc {
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, &dialError{err: err}
		}
		return c, nil
	}
}
