package tglite

import (
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/clock"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/proto"
	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tglite/internal/mtproto"
	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// Defaults of a Config.
const (
	DefaultHomeDC         = 2
	DefaultIdleTimeout    = 10 * time.Minute
	DefaultConnectTimeout = 30 * time.Second
	DefaultRequestTimeout = 30 * time.Second
	DefaultMaxRetries     = 2
	DefaultMaxFloodWait   = 30 * time.Second
)

// Defaults of a Device.
const (
	DefaultDeviceModel = "Family Hub"
	DefaultSystem      = "Linux"
	DefaultAppVersion  = "1.0"
	DefaultLangCode    = "en"
)

const (
	// dialPerAddress bounds the TCP connect to one address of a DC.
	dialPerAddress = 10 * time.Second
	// maxHops bounds the DC switches (migrations) of one request.
	maxHops = 3
	// saveTimeout bounds the last save of the session when Run returns.
	saveTimeout = 10 * time.Second
	// sessionWait bounds the wait, after the first answer on a new connection, for its auth key to reach the session
	// (new_session_created and the answer are handled concurrently).
	sessionWait = time.Second
	// testDCShift is added to the DC id in the key exchange with Telegram's test DCs (as gotd and MTProxy do).
	testDCShift = 10000
)

// Config of a Client.
type Config struct {
	// AppID and AppHash identify the application (my.telegram.org). Required.
	AppID   int
	AppHash string
	// Device describes the client to Telegram, in the initConnection that starts every connection. Its empty fields
	// take the defaults (DefaultDeviceModel and the others).
	Device Device
	// Env selects Telegram's production or test DCs. Default Production.
	Env Env
	// Store keeps the session between runs. Required.
	Store SessionStore
	// Logger gets the client's logs; none of them carries a key, salt, phone number or message. Default: none.
	Logger *zap.Logger
	// Limits bound what the client accepts from Telegram.
	Limits Limits

	// HomeDC is the DC a new session starts at; Telegram moves it with PHONE_MIGRATE_X and the like. Default 2.
	HomeDC int
	// DCs replaces the built-in seed addresses of Env (SeedDCs), e.g. with a test server's.
	DCs []DCOption
	// PublicKeys replaces Telegram's RSA keys built into the mtproto package, e.g. with a test server's.
	PublicKeys []*rsa.PublicKey
	// Dial opens TCP connections. Default: a net.Dialer.
	Dial DialFunc

	// IdleTimeout closes a connection that carried no request for this long. Default 10 min.
	IdleTimeout time.Duration
	// ConnectTimeout bounds opening a connection: TCP, transport and key exchange. Default 30 s.
	ConnectTimeout time.Duration
	// RequestTimeout is how long a repeatable request waits for its answer on an open connection. When it passes,
	// the connection is taken for dead: it is closed and the request is sent again on a new one (it counts against
	// MaxRetries). Default 30 s; negative: no limit. A request that may run at most once waits as long as its
	// context allows.
	RequestTimeout time.Duration
	// MaxRetries bounds the repeats of one request after a failed connect, a broken connection, a missing answer
	// or an internal error of Telegram (5xx, -503). Default 2; negative: none.
	MaxRetries int
	// Backoff paces reconnects and repeats.
	Backoff Backoff
}

// Device describes the client to Telegram in initConnection; Telegram shows it in the account's list of sessions.
type Device struct {
	// Model is device_model. Default "Family Hub".
	Model string
	// System is system_version. Default "Linux".
	System string
	// AppVersion is app_version: the module's version. Default "1.0".
	AppVersion string
	// LangCode is lang_code and system_lang_code (lang_pack stays empty). Default "en".
	LangCode string
}

func (d Device) withDefaults() Device {
	if d.Model == "" {
		d.Model = DefaultDeviceModel
	}
	if d.System == "" {
		d.System = DefaultSystem
	}
	if d.AppVersion == "" {
		d.AppVersion = DefaultAppVersion
	}
	if d.LangCode == "" {
		d.LangCode = DefaultLangCode
	}
	return d
}

// Limits bound what the client accepts from Telegram.
type Limits struct {
	// MaxFloodWait is the longest FLOOD_WAIT the client waits out by itself (once per request); a longer one comes
	// back as *FloodWaitError. Default 30 s; negative: never wait.
	MaxFloodWait time.Duration
	// Decode bounds the decoding of every answer: depth, values (MaxNodes) and bytes. Its zero fields take
	// tl.DefaultLimits' values; an answer beyond them fails its request.
	Decode tl.Limits
}

// Stats are counters of a Client since New.
type Stats struct {
	// UpdatesDropped counts what Telegram pushed on its own (updates): dropped unread.
	UpdatesDropped int64
	// Connects counts the connections that came up; ConnectFailures the ones that did not.
	Connects        int64
	ConnectFailures int64
	// Retries counts the repeats of requests after failures (not migrations or flood waits).
	Retries int64
	// FloodWaits counts the flood waits the client waited out.
	FloodWaits int64
	// ConfigRefreshes counts the DC lists taken from help.getConfig.
	ConfigRefreshes int64
	// AuthImports counts the authorizations exported from the home DC and imported on another.
	AuthImports int64
}

// errAlreadyRunning is a second Run while one runs.
var errAlreadyRunning = errors.New("tglite: Run is already running")

// conn is what the client needs of an mtproto.Conn; tests replace it.
type conn interface {
	Run(ctx context.Context, f func(ctx context.Context) error) error
	Invoke(ctx context.Context, in bin.Encoder, out bin.Decoder) error
}

// Client is one person's Telegram client. Its methods are safe for concurrent use; requests go out only while Run
// runs.
type Client struct {
	cfg   Config
	log   *zap.Logger
	dcs   *dcTable
	dial  dialer
	keys  []exchange.PublicKey
	clock clock.Clock
	// rand returns a number in [0, 1) for the backoff's jitter.
	rand func() float64
	// wait sleeps d unless ctx is done first; tests replace it.
	wait func(ctx context.Context, d time.Duration) error
	// serverTime and msgID are shared by the connections, as mtproto advises.
	serverTime *mtproto.ServerTime
	msgID      *proto.MessageIDGen
	// newConn makes the connection of a DC; tests replace it.
	newConn func(dc int, dial mtproto.Dialer, opt mtproto.Options) conn
	// schema is TDLib's API schema (layer tdlib.Layer); limits bound the decoding of answers.
	schema *tl.Schema
	limits tl.Limits
	// initPrefix starts the first request of every connection (see wrap.go).
	initPrefix []byte

	running atomic.Bool
	run     atomic.Pointer[runState]

	mu      sync.Mutex
	sess    Session
	version uint64 // bumped on every change of sess
	saved   uint64 // the version the store holds
	saveMu  sync.Mutex

	updatesDropped  atomic.Int64
	connects        atomic.Int64
	connectFailures atomic.Int64
	retries         atomic.Int64
	floodWaits      atomic.Int64
	configRefreshes atomic.Int64
	authImports     atomic.Int64
}

// New checks cfg and returns a client; nothing connects before Run.
func New(cfg Config) (*Client, error) {
	switch {
	case cfg.AppID <= 0 || cfg.AppID > math.MaxInt32 || cfg.AppHash == "":
		return nil, errors.New("tglite: the app id and hash are required")
	case cfg.Store == nil:
		return nil, errors.New("tglite: a session store is required")
	case cfg.Env != Production && cfg.Env != Test:
		return nil, fmt.Errorf("tglite: unknown %s", cfg.Env)
	case cfg.HomeDC < 0:
		return nil, fmt.Errorf("tglite: bad home DC %d", cfg.HomeDC)
	}
	cfg = cfg.withDefaults()
	keys := make([]exchange.PublicKey, 0, len(cfg.PublicKeys))
	for _, k := range cfg.PublicKeys {
		if k == nil {
			return nil, errors.New("tglite: a nil public key")
		}
		keys = append(keys, exchange.PublicKey{RSA: k})
	}
	schema, err := tdlib.Load()
	if err != nil {
		return nil, fmt.Errorf("tglite: load the API schema: %w", err)
	}
	c := &Client{
		cfg:   cfg,
		log:   cfg.Logger.Named("tglite"),
		dcs:   newDCTable(cfg.DCs),
		keys:  keys,
		clock: clock.System,
		rand:  rand.Float64, // the jitter of a backoff: no secret, so not crypto/rand
		newConn: func(_ int, dial mtproto.Dialer, opt mtproto.Options) conn {
			return mtproto.New(dial, opt)
		},
		schema:     schema,
		limits:     cfg.Limits.Decode, // zero fields: tl.DefaultLimits' values
		initPrefix: initPrefix(cfg.AppID, cfg.Device),
	}
	c.dial = dialer{table: c.dcs, dial: cfg.Dial, perAddr: dialPerAddress}
	c.wait = c.sleep
	c.serverTime = mtproto.NewServerTime(c.clock, 0)
	c.msgID = proto.NewMessageIDGen(c.serverTime.Now)
	c.sess = Session{HomeDC: cfg.HomeDC}
	return c, nil
}

func (cfg Config) withDefaults() Config {
	if cfg.Logger == nil {
		cfg.Logger = zap.NewNop()
	}
	cfg.Device = cfg.Device.withDefaults()
	if cfg.HomeDC == 0 {
		cfg.HomeDC = DefaultHomeDC
	}
	if cfg.DCs == nil {
		cfg.DCs = SeedDCs(cfg.Env)
	}
	if cfg.Dial == nil {
		cfg.Dial = (&net.Dialer{}).DialContext
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = DefaultIdleTimeout
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = DefaultConnectTimeout
	}
	switch {
	case cfg.RequestTimeout == 0:
		cfg.RequestTimeout = DefaultRequestTimeout
	case cfg.RequestTimeout < 0:
		cfg.RequestTimeout = 0
	}
	switch {
	case cfg.MaxRetries == 0:
		cfg.MaxRetries = DefaultMaxRetries
	case cfg.MaxRetries < 0:
		cfg.MaxRetries = 0
	}
	switch {
	case cfg.Limits.MaxFloodWait == 0:
		cfg.Limits.MaxFloodWait = DefaultMaxFloodWait
	case cfg.Limits.MaxFloodWait < 0:
		cfg.Limits.MaxFloodWait = 0
	}
	cfg.Backoff = cfg.Backoff.withDefaults()
	return cfg
}

// Run loads the session, calls f, and keeps the connections f's requests need while f runs. When f returns, it
// closes them, saves the session if it changed, and returns f's error (joined with the save's, if that failed).
// The connections live as long as f, not as long as ctx: a canceled ctx ends Run only through f. Requests made
// after Run returns, or still in flight then, fail with ErrNotRunning. A client runs once at a time; it may run
// again later.
func (c *Client) Run(ctx context.Context, f func(ctx context.Context) error) error {
	if !c.running.CompareAndSwap(false, true) {
		return errAlreadyRunning
	}
	defer c.running.Store(false)

	sess, err := loadSession(ctx, c.cfg.Store, c.cfg.HomeDC)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.sess = sess
	c.version, c.saved = 0, 0
	c.mu.Unlock()

	// The run's context ends only here, after f: a ctx canceled while f winds down must not break the connections
	// under requests that are still finishing, nor let them reconnect.
	rctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	rs := &runState{ctx: rctx, dcs: map[int]*dcConn{}, kick: make(chan struct{}, 1), imports: map[int]chan struct{}{}}
	tick := c.clock.Ticker(max(c.cfg.IdleTimeout/4, time.Second))
	rs.wg.Add(2)
	go c.closeIdleLoop(rs, tick)
	go c.saveLoop(rs)
	c.run.Store(rs)
	c.log.Debug("run", zap.Int("home_dc", sess.HomeDC), zap.Bool("logged_in", sess.UserID != 0),
		zap.Ints("dcs", sess.dcList()))

	err = f(ctx)

	c.run.Store(nil)
	rs.mu.Lock()
	rs.closed = true
	for _, d := range rs.dcs {
		if d.link != nil {
			c.closeLink(d.link, ErrNotRunning)
		}
	}
	rs.mu.Unlock()
	cancel(ErrNotRunning)
	rs.wg.Wait()

	sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer scancel()
	if serr := c.persist(sctx); serr != nil {
		c.log.Warn("session not saved", errField(serr))
		return errors.Join(err, serr)
	}
	return err
}

// Session returns a copy of the session as the client holds it.
func (c *Client) Session() Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sess.Clone()
}

// Stats returns the client's counters.
func (c *Client) Stats() Stats {
	return Stats{
		UpdatesDropped:  c.updatesDropped.Load(),
		Connects:        c.connects.Load(),
		ConnectFailures: c.connectFailures.Load(),
		Retries:         c.retries.Load(),
		FloodWaits:      c.floodWaits.Load(),
		ConfigRefreshes: c.configRefreshes.Load(),
		AuthImports:     c.authImports.Load(),
	}
}

// sleep waits d on the client's clock unless ctx is done first.
func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctxErr(ctx)
	}
	t := c.clock.Timer(d)
	defer clock.StopTimer(t)
	select {
	case <-t.C():
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// protoDC is the DC id of the key exchange: Telegram's test DCs are told apart by a shift.
func (c *Client) protoDC(dc int) int {
	if c.cfg.Env == Test {
		return dc + testDCShift
	}
	return dc
}

// connOptions are the mtproto options of a new connection l in slot d.
func (c *Client) connOptions(rs *runState, d *dcConn, l *link) mtproto.Options {
	c.mu.Lock()
	a := c.sess.DCs[d.id]
	c.mu.Unlock()
	opt := mtproto.Options{
		DC:          c.protoDC(d.id),
		PublicKeys:  c.keys,
		Logger:      newGotdLog(c.log.Named("mtproto").With(zap.Int("dc", d.id))),
		Handler:     connHandler{c: c, rs: rs, l: l},
		DialTimeout: c.cfg.ConnectTimeout,
		Clock:       c.clock,
		ServerTime:  c.serverTime,
		MessageID:   c.msgID,
		Key:         authKeyOf(a),
		Salt:        a.Salt,
	}
	// The connections of a DC continue one server session, one at a time, like TDLib and Telegram Desktop. A
	// connection opened while the previous one still closes starts a new session.
	if d.state.TryAcquire() {
		opt.SessionState = d.state
	}
	return opt
}

// connHandler gets what connection l receives besides answers.
type connHandler struct {
	c  *Client
	rs *runState
	l  *link
}

// OnMessage drops what Telegram pushes on its own (updates): the client reads on demand. Only the count is kept;
// every request asks for no updates, so the count should stay near zero.
func (h connHandler) OnMessage(*bin.Buffer) error {
	h.c.updatesDropped.Add(1)
	return nil
}

// OnSession takes the connection's auth key and salt into the session.
func (h connHandler) OnSession(s mtproto.Session) error {
	h.c.onSession(h.rs, h.l.dc.id, s)
	h.l.sessionOnce.Do(func() { close(h.l.session) })
	return nil
}

// onSession records the auth key and salt of dc and has them saved when they changed.
func (c *Client) onSession(rs *runState, dc int, s mtproto.Session) {
	if s.Key.Zero() {
		return
	}
	a := dcAuthOf(s.Key, s.Salt)
	c.mu.Lock()
	old, had := c.sess.DCs[dc]
	newKey := !had || old.KeyID != a.KeyID
	if !newKey {
		a.Imported = old.Imported
	}
	changed := newKey || !old.equal(a)
	if changed {
		if c.sess.DCs == nil {
			c.sess.DCs = map[int]DCAuth{}
		}
		c.sess.DCs[dc] = a
		c.version++
	}
	c.mu.Unlock()
	if newKey {
		c.log.Info("new auth key", zap.Int("dc", dc))
	}
	if changed {
		rs.kickSave()
	}
}

// homeDC is the session's home DC.
func (c *Client) homeDC() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sess.HomeDC
}

// loggedIn reports whether the session has a logged-in user.
func (c *Client) loggedIn() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sess.UserID != 0
}

// switchHome moves the session's home DC to dc and saves it before the request is repeated there. A failed save is
// logged and left to the next one: the worst case is one more migration after a restart.
func (c *Client) switchHome(ctx context.Context, rs *runState, dc int) {
	c.mu.Lock()
	from := c.sess.HomeDC
	changed := from != dc
	if changed {
		c.sess.HomeDC = dc
		c.version++
	}
	c.mu.Unlock()
	if !changed {
		return
	}
	c.log.Info("home DC moved", zap.Int("from", from), zap.Int("to", dc))
	if err := c.persist(ctx); err != nil {
		c.log.Warn("session not saved", errField(err))
		rs.kickSave()
	}
}

// persist saves the session if it changed since the last save. Saves never overlap, and the newest state goes last.
func (c *Client) persist(ctx context.Context) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	c.mu.Lock()
	v := c.version
	if v == c.saved {
		c.mu.Unlock()
		return nil
	}
	s := c.sess.Clone()
	c.mu.Unlock()
	if err := c.cfg.Store.Save(ctx, s); err != nil {
		return fmt.Errorf("tglite: save the session: %w", err)
	}
	c.mu.Lock()
	c.saved = v
	c.mu.Unlock()
	return nil
}

// saveLoop saves the session when a connection changed it.
func (c *Client) saveLoop(rs *runState) {
	defer rs.wg.Done()
	for {
		select {
		case <-rs.ctx.Done():
			return
		case <-rs.kick:
			if err := c.persist(rs.ctx); err != nil && rs.ctx.Err() == nil {
				c.log.Warn("session not saved", errField(err))
			}
		}
	}
}
