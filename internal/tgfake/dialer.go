package tgfake

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"strings"
	"sync"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/devXpro/telegram/internal/tgclient"
)

// AppID and AppHash are the made-up app of the fake's clients.
const (
	AppID   = 1
	AppHash = "fake-app-hash"
)

// ErrClosed is the error of a request on a stopped client.
var ErrClosed = errors.New("tgfake: the client is stopped")

// Dialer gives clients whose requests go straight to the fake, in process, without MTProto. It keeps the session
// in the storage it is given the way gotd does (session.Loader's JSON: the DC and the auth key), follows *_MIGRATE
// errors to another DC with a new auth key there, wipes the session on LogOut and stops a client whose
// authorization was lost, as gotd's OnAuthLost does in the module.
type Dialer struct {
	T *Telegram
	// DC is the DC a client without a session starts on (2 when 0).
	DC int

	mu    sync.Mutex
	fails []error
	dials int
	open  map[*conn]bool
}

var _ tgclient.Dialer = (*Dialer)(nil)

// NewDialer returns a Dialer of t.
func NewDialer(t *Telegram) *Dialer { return &Dialer{T: t, open: map[*conn]bool{}} }

// FailDial makes the next dials fail with errs, one each.
func (d *Dialer) FailDial(errs ...error) {
	d.mu.Lock()
	d.fails = append(d.fails, errs...)
	d.mu.Unlock()
}

// Dials counts the dials so far.
func (d *Dialer) Dials() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dials
}

// Open counts the running clients.
func (d *Dialer) Open() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.open)
}

func keyIDBytes(id int64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, uint64(id)) //nolint:gosec // G115: the bits of the id, as gotd keeps them
	return b
}

// Dial implements tgclient.Dialer.
func (d *Dialer) Dial(ctx context.Context, storage session.Storage) (tgclient.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.dials++
	if len(d.fails) > 0 {
		err := d.fails[0]
		d.fails = d.fails[1:]
		d.mu.Unlock()
		return nil, err
	}
	d.mu.Unlock()

	l := &session.Loader{Storage: storage}
	data, err := l.Load(ctx)
	switch {
	case errors.Is(err, session.ErrNotFound):
		dc := d.DC
		if dc == 0 {
			dc = 2
		}
		data = &session.Data{DC: dc, AuthKey: randBytes(256), AuthKeyID: keyIDBytes(d.T.NewKey())}
		if err := l.Save(ctx, data); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	case len(data.AuthKeyID) != 8:
		return nil, errors.New("tgfake: the stored session has no auth key")
	}
	c := &conn{d: d, t: d.T, loader: l, storage: storage, dc: data.DC,
		key: int64(binary.LittleEndian.Uint64(data.AuthKeyID)), done: make(chan struct{})} //nolint:gosec // G115: as above
	d.mu.Lock()
	d.open[c] = true
	d.mu.Unlock()
	return c, nil
}

// conn is a client of the Dialer.
type conn struct {
	d       *Dialer
	t       *Telegram
	loader  *session.Loader
	storage session.Storage

	mu  sync.Mutex
	dc  int
	key int64

	once sync.Once
	done chan struct{}
}

func (c *conn) API() *tg.Client { return tg.NewClient(c) }
func (c *conn) Auth() *auth.Client {
	return auth.NewClient(tg.NewClient(c), rand.Reader, AppID, AppHash)
}
func (c *conn) Done() <-chan struct{} { return c.done }
func (c *conn) Close()                { c.stop() }
func (c *conn) current() (key int64, dc int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.key, c.dc
}

func (c *conn) stop() {
	c.once.Do(func() {
		close(c.done)
		c.d.mu.Lock()
		delete(c.d.open, c)
		c.d.mu.Unlock()
	})
}

// migrate moves the client to dc with a new auth key there, as gotd does on *_MIGRATE.
func (c *conn) migrate(ctx context.Context, dc int) error {
	id := c.t.NewKey()
	c.mu.Lock()
	c.dc, c.key = dc, id
	c.mu.Unlock()
	return c.loader.Save(ctx, &session.Data{DC: dc, AuthKey: randBytes(256), AuthKeyID: keyIDBytes(id)})
}

// Invoke implements tg.Invoker.
func (c *conn) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	select {
	case <-c.done:
		return ErrClosed
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key, dc := c.current()
	was := c.t.authorized(key)
	res, err := c.t.handle(key, dc, input)
	if e, ok := tgerr.As(err); ok && strings.HasSuffix(e.Type, "_MIGRATE") {
		if err := c.migrate(ctx, e.Argument); err != nil {
			return err
		}
		key, dc = c.current()
		res, err = c.t.handle(key, dc, input)
	}
	if err != nil {
		if was && telegram.IsAuthLost(err) {
			c.stop() // OnAuthLost returns the error in the module: Run stops
		}
		return err
	}
	var b bin.Buffer
	if err := res.Encode(&b); err != nil {
		return err
	}
	return output.Decode(&b)
}

// LogOut implements tgclient.Conn the way gotd's Client.LogOut does: a 401 counts as logged out, and the stored
// session is wiped whatever Telegram answered.
func (c *conn) LogOut(ctx context.Context) error {
	_, err := tg.NewClient(c).AuthLogOut(ctx)
	if e, ok := tgerr.As(err); ok && e.Code == 401 {
		err = nil
	}
	if wErr := c.storage.StoreSession(ctx, nil); wErr != nil && err == nil {
		err = wErr
	}
	return err
}
