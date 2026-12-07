// Package tgclient starts and stops the MTProto clients of the module (gotd/td): one client per person, started on
// demand with that person's session storage, run until the module stops it.
//
// The client shows itself honestly in Telegram's Devices list (DeviceModel "Family Hub", never an imitation of an
// official app), runs without updates (no update handler, no background polling, never account.updateStatus),
// honours FLOOD_WAIT (floodwait) and paces its requests (ratelimit). The login requests are exempt from the flood
// waiter: a login code is requested once and never sent again behind the person's back.
package tgclient

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/contrib/middleware/ratelimit"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"go.uber.org/zap"
	"golang.org/x/time/rate"

	"github.com/devXpro/telegram/internal/logx"
)

// Conn is one running client.
type Conn interface {
	// API is the raw API; safe for concurrent calls.
	API() *tg.Client
	// Auth is the login API (SendCode, SignIn, PasswordWith).
	Auth() *auth.Client
	// LogOut ends the authorization on Telegram's side and wipes the stored session (StoreSession(nil)). A session
	// Telegram already ended counts as logged out.
	LogOut(ctx context.Context) error
	// Close stops the client and waits for it.
	Close()
	// Done is closed once the client stopped, by Close or by itself (e.g. its authorization was lost).
	Done() <-chan struct{}
}

// Dialer starts clients.
type Dialer interface {
	// Dial starts a client with the session in storage and returns once it is connected. ctx bounds only the
	// start: the client runs until Close.
	Dial(ctx context.Context, storage session.Storage) (Conn, error)
}

// Defaults of a Dialer.
const (
	DefaultReadyTimeout = 30 * time.Second
	floodMaxWait        = 15 * time.Second
	floodMaxRetries     = 2
	stopTimeout         = 10 * time.Second
)

// ErrNotReady is returned when a client does not connect within the ready timeout.
var ErrNotReady = errors.New("tgclient: Telegram did not answer in time")

// Config is a Dialer's configuration.
type Config struct {
	AppID   int    // TG_API_ID
	AppHash string // TG_API_HASH
	// Version is the module's version, shown as the app version in Telegram's Devices list.
	Version string
	Log     *zap.Logger
	// ReadyTimeout bounds a start (DefaultReadyTimeout when 0).
	ReadyTimeout time.Duration
	// Options adjusts the client options before the client is made: tests point the client at a local fake
	// cluster with it. Nil in production.
	Options func(*telegram.Options)
}

// New returns a Dialer for the app of cfg.
func New(cfg Config) (*GotdDialer, error) {
	if cfg.AppID <= 0 || cfg.AppHash == "" {
		return nil, errors.New("tgclient: the Telegram app id and hash are required")
	}
	if cfg.Log == nil {
		cfg.Log = zap.NewNop()
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = DefaultReadyTimeout
	}
	return &GotdDialer{cfg: cfg}, nil
}

// GotdDialer is the Dialer of real clients.
type GotdDialer struct{ cfg Config }

var _ Dialer = (*GotdDialer)(nil)

// Device is how the module shows itself in Telegram's Devices list.
func Device(version string) telegram.DeviceConfig {
	return telegram.DeviceConfig{
		DeviceModel:    "Family Hub",
		SystemVersion:  "Linux",
		AppVersion:     version,
		SystemLangCode: "en",
		LangCode:       "en",
	}
}

// loginMethods are never retried by the flood waiter: a FLOOD_WAIT on them goes back to the person as is.
var loginMethods = []uint32{
	tg.AuthSendCodeRequestTypeID,
	tg.AuthResendCodeRequestTypeID,
	tg.AuthSignInRequestTypeID,
	tg.AuthCheckPasswordRequestTypeID,
}

// Options returns the client options of the module for storage, without the middlewares.
func (d *GotdDialer) options(storage session.Storage) telegram.Options {
	return telegram.Options{
		SessionStorage: storage,
		Logger:         logx.Gotd(d.cfg.Log),
		Device:         Device(d.cfg.Version),
		NoUpdates:      true,
		// A lost authorization (the session was ended from another device) stops the client; the module sees the
		// error of the request and asks the person to connect again.
		OnAuthLost: func(_ context.Context, err error) error { return err },
	}
}

// Dial implements Dialer.
func (d *GotdDialer) Dial(ctx context.Context, storage session.Storage) (Conn, error) {
	waiter := floodwait.NewWaiter().WithMaxWait(floodMaxWait).WithMaxRetries(floodMaxRetries).WithExempt(loginMethods...)
	opts := d.options(storage)
	opts.Middlewares = []telegram.Middleware{waiter, ratelimit.New(rate.Every(300*time.Millisecond), 2)}
	if d.cfg.Options != nil {
		d.cfg.Options(&opts)
	}
	client := telegram.NewClient(d.cfg.AppID, d.cfg.AppHash, opts)

	runCtx, cancel := context.WithCancel(context.Background())
	c := &conn{client: client, cancel: cancel, stop: make(chan struct{}), done: make(chan struct{})}
	ready := make(chan struct{})
	go func() {
		defer close(c.done)
		defer cancel()
		c.err = waiter.Run(runCtx, func(ctx context.Context) error {
			return client.Run(ctx, func(ctx context.Context) error {
				close(ready)
				select {
				case <-c.stop:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		})
	}()

	timer := time.NewTimer(d.cfg.ReadyTimeout)
	defer timer.Stop()
	select {
	case <-ready:
		return c, nil
	case <-c.done:
		return nil, fmt.Errorf("tgclient: the client stopped before it connected: %w", c.err)
	case <-ctx.Done():
		c.abort()
		return nil, ctx.Err()
	case <-timer.C:
		c.abort()
		return nil, ErrNotReady
	}
}

// conn is a running gotd client.
type conn struct {
	client *telegram.Client
	cancel context.CancelFunc
	stop   chan struct{}
	done   chan struct{}
	once   sync.Once
	err    error // why Run returned, set before done is closed
}

func (c *conn) API() *tg.Client       { return c.client.API() }
func (c *conn) Auth() *auth.Client    { return c.client.Auth() }
func (c *conn) Done() <-chan struct{} { return c.done }
func (c *conn) LogOut(ctx context.Context) error {
	_, err := c.client.LogOut(ctx)
	return err
}

// abort stops a client that never connected.
func (c *conn) abort() {
	c.cancel()
	<-c.done
}

// Close implements Conn: the client returns from its Run callback; if it does not stop in time, its context is
// cancelled.
func (c *conn) Close() {
	c.once.Do(func() { close(c.stop) })
	t := time.NewTimer(stopTimeout)
	defer t.Stop()
	select {
	case <-c.done:
	case <-t.C:
		c.cancel()
		<-c.done
	}
}
