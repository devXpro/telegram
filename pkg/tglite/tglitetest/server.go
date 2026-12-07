package tglitetest

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/transport"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// The fake's DC addresses: documentation addresses (192.0.2.0/24, RFC 5737) that the fake's own dialer maps to
// in-memory pipes. Nothing ever dials them on a network.
const (
	addrPrefix = "192.0.2."
	addrPort   = 443
)

func dcAddress(dc int) string { return addrPrefix + strconv.Itoa(dc) }

// errNotFake refuses a dial to an address that is not one of the fake's DCs.
var errNotFake = errors.New("tglitetest: a client dialed an address that is not one of the fake's DCs")

// errUnreachable is the dial error while the fake is unreachable.
var errUnreachable = errors.New("tglitetest: Telegram is unreachable")

// Option adjusts Configure.
type Option func(*options)

type options struct{ exchange bool }

// Exchange keeps the real key exchange: a session without keys makes them with the fake (gotd's server side of it),
// rather than getting pre-shared ones.
func Exchange() Option { return func(o *options) { o.exchange = true } }

// Configure points cfg at the fake: its DCs, reached through in-memory pipes (cfg.Dial; no network), its RSA key
// (cfg.PublicKeys) and short backoffs. Unless Exchange is given, cfg.Store is wrapped so that a session without keys
// gets pre-shared auth keys on every DC, as if an earlier run had made them. Call it after cfg.Store is set.
func (t *Telegram) Configure(cfg *tglite.Config, opts ...Option) {
	var o options
	for _, f := range opts {
		f(&o)
	}
	cfg.Env = tglite.Production
	cfg.DCs = t.dcOptions()
	cfg.Dial = t.dial
	cfg.PublicKeys = []*rsa.PublicKey{&t.rsa.PublicKey}
	cfg.Backoff = tglite.Backoff{Min: time.Millisecond, Max: 5 * time.Millisecond}
	if cfg.Store != nil && !o.exchange {
		home := cfg.HomeDC
		if home == 0 {
			home = tglite.DefaultHomeDC
		}
		cfg.Store = seedStore{SessionStore: cfg.Store, t: t, home: home}
	}
}

func (t *Telegram) dcOptions() []tglite.DCOption {
	out := make([]tglite.DCOption, 0, len(DCs))
	for _, dc := range DCs {
		out = append(out, tglite.DCOption{ID: dc, IP: dcAddress(dc), Port: addrPort, Static: true})
	}
	return out
}

// SetUnreachable makes every dial fail (true) or work again (false).
func (t *Telegram) SetUnreachable(on bool) {
	t.mu.Lock()
	t.unreachable = on
	t.mu.Unlock()
}

// Dials counts the connections clients opened, or tried to.
func (t *Telegram) Dials() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dials
}

// Refused counts the dials to addresses that are not the fake's: a test checks that it stays 0.
func (t *Telegram) Refused() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.refused
}

// Open counts the connections that are open now.
func (t *Telegram) Open() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.conns)
}

// dial is the clients' DialFunc: an in-memory pipe to the DC that addr names.
func (t *Telegram) dial(_ context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	dc := 0
	if err == nil && port == strconv.Itoa(addrPort) {
		for _, d := range DCs {
			if host == dcAddress(d) {
				dc = d
			}
		}
	}
	t.mu.Lock()
	t.dials++
	switch {
	case dc == 0:
		t.refused++
		t.mu.Unlock()
		return nil, errNotFake
	case t.unreachable:
		t.mu.Unlock()
		return nil, &net.OpError{Op: "dial", Net: network, Err: errUnreachable}
	}
	t.mu.Unlock()
	server, client := net.Pipe()
	go t.serve(dc, server) //nolint:gosec // G118: the server side lives as long as the connection, not the dial
	return client, nil
}

// oneListener hands out one connection.
type oneListener struct {
	mu   sync.Mutex
	conn net.Conn
}

func (l *oneListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.conn
	l.conn = nil
	if c == nil {
		return nil, net.ErrClosed
	}
	return c, nil
}

func (l *oneListener) Close() error { return nil }
func (l *oneListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 0), Port: addrPort}
}

// seedStore gives a session without keys pre-shared ones.
type seedStore struct {
	tglite.SessionStore
	t    *Telegram
	home int
}

func (s seedStore) Load(ctx context.Context) (tglite.Session, error) {
	sess, err := s.SessionStore.Load(ctx)
	if !errors.Is(err, tglite.ErrNoSession) {
		return sess, err
	}
	return s.t.seed(s.home), nil
}

// seed makes a session at home with a fresh key on every DC, registered with the fake.
func (t *Telegram) seed(home int) tglite.Session {
	s := tglite.Session{HomeDC: home, DCs: map[int]tglite.DCAuth{}}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, dc := range DCs {
		var k crypto.Key
		_, _ = rand.Read(k[:])
		ak := k.WithID()
		salt := randInt64()
		t.keys[ak.IntID()] = &authKey{key: ak, salt: salt, dc: dc}
		s.DCs[dc] = tglite.DCAuth{Key: append([]byte(nil), ak.Value[:]...), KeyID: ak.IntID(), Salt: salt}
	}
	return s
}

// serverConn is the fake's side of one connection.
type serverConn struct {
	t    *Telegram
	dc   int
	conn transport.Conn

	mu      sync.Mutex
	key     *authKey
	session int64
	seq     int32
}

// replayConn hands out a message that was already read, then the rest of the connection.
type replayConn struct {
	transport.Conn
	first *bin.Buffer
}

func (r *replayConn) Recv(ctx context.Context, b *bin.Buffer) error {
	if r.first != nil {
		b.ResetTo(append([]byte(nil), r.first.Buf...))
		r.first = nil
		return nil
	}
	return r.Conn.Recv(ctx, b)
}

func (t *Telegram) serve(dc int, nc net.Conn) {
	l := transport.ListenCodec(transport.Intermediate.Codec, &oneListener{conn: nc})
	c, err := l.Accept()
	if err != nil {
		_ = nc.Close()
		return
	}
	sc := &serverConn{t: t, dc: dc, conn: c}
	t.mu.Lock()
	t.conns[sc] = true
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.conns, sc)
		t.mu.Unlock()
		_ = c.Close()
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for {
		var b bin.Buffer
		if err := c.Recv(ctx, &b); err != nil || b.Len() < 8 {
			return
		}
		id := int64(binary.LittleEndian.Uint64(b.Buf[:8])) //nolint:gosec // the key id's bits, as MTProto reads them
		if id == 0 {
			// A key exchange: gotd's server side reads the first message again.
			res, err := exchange.NewExchanger(&replayConn{Conn: c, first: &b}, dc).
				Server(exchange.PrivateKey{RSA: t.rsa}).Run(ctx)
			if err != nil {
				return
			}
			t.mu.Lock()
			t.keys[res.Key.IntID()] = &authKey{key: res.Key, salt: res.ServerSalt, dc: dc}
			t.exchanges++
			t.mu.Unlock()
			continue
		}
		t.mu.Lock()
		k, ok := t.keys[id]
		if ok && k.dc != dc {
			ok = false // a key is a DC's own
		}
		t.mu.Unlock()
		if !ok {
			// -404: the DC does not know the key.
			var e bin.Buffer
			e.PutInt32(-404)
			if err := c.Send(ctx, &e); err != nil {
				return
			}
			continue
		}
		msg, err := t.cipher.DecryptFromBuffer(k.key, &b)
		if err != nil {
			return
		}
		sc.mu.Lock()
		sc.key, sc.session = k, msg.SessionID
		sc.mu.Unlock()
		t.mu.Lock()
		newSession := !t.sessions[msg.SessionID]
		t.sessions[msg.SessionID] = true
		salt := k.salt
		t.mu.Unlock()
		if newSession {
			created := &mt.NewSessionCreated{FirstMsgID: msg.MessageID, UniqueID: randInt64(), ServerSalt: salt}
			if err := sc.send(ctx, proto.MessageFromServer, true, created); err != nil {
				return
			}
		}
		if err := sc.handle(ctx, msg.MessageID, msg.Data()); err != nil {
			return
		}
	}
}

func (sc *serverConn) handle(ctx context.Context, msgID int64, data []byte) error {
	b := &bin.Buffer{Buf: data}
	id, err := b.PeekID()
	if err != nil {
		return err
	}
	switch id {
	case proto.MessageContainerTypeID:
		var cont proto.MessageContainer
		if err := cont.Decode(b); err != nil {
			return err
		}
		for _, m := range cont.Messages {
			if err := sc.handle(ctx, m.ID, m.Body); err != nil {
				return err
			}
		}
		return nil
	case proto.GZIPTypeID:
		var g proto.GZIP
		if err := g.Decode(b); err != nil {
			return err
		}
		return sc.handle(ctx, msgID, g.Data)
	case mt.MsgsAckTypeID:
		return nil
	case mt.PingDelayDisconnectRequestTypeID:
		var p mt.PingDelayDisconnectRequest
		if err := p.Decode(b); err != nil {
			return err
		}
		return sc.send(ctx, proto.MessageFromServer, false, &mt.Pong{MsgID: msgID, PingID: p.PingID})
	case mt.PingRequestTypeID:
		var p mt.PingRequest
		if err := p.Decode(b); err != nil {
			return err
		}
		return sc.send(ctx, proto.MessageFromServer, false, &mt.Pong{MsgID: msgID, PingID: p.PingID})
	case mt.RPCDropAnswerRequestTypeID:
		return sc.result(ctx, msgID, &mt.RPCAnswerDroppedRunning{})
	}
	return sc.call(ctx, msgID, b)
}

// The generic calls a request comes wrapped in.
var (
	idInvokeWithLayer      = tdlib.Schema().Function("invokeWithLayer").ID
	idInitConnection       = tdlib.Schema().Function("initConnection").ID
	idInvokeWithoutUpdates = tdlib.Schema().Function("invokeWithoutUpdates").ID
)

// Init is what an initConnection said.
type Init struct {
	Layer, APIID                                  int
	Model, System, AppVersion, LangPack, LangCode string
}

// Inits returns what the initConnection of every connection said, in order.
func (t *Telegram) Inits() []Init {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]Init(nil), t.inits...)
}

// unwrap reads the generic wrappers off b, leaving b at the method; init is nil without initConnection.
func unwrap(b *bin.Buffer) (*Init, error) {
	var init *Init
	layer := 0
	for {
		id, err := b.PeekID()
		if err != nil {
			return nil, err
		}
		switch id {
		case idInvokeWithLayer:
			if err := b.ConsumeID(id); err != nil {
				return nil, err
			}
			if layer, err = b.Int(); err != nil {
				return nil, err
			}
		case idInitConnection:
			if err := b.ConsumeID(id); err != nil {
				return nil, err
			}
			flags, err := b.Int()
			if err != nil {
				return nil, err
			}
			if flags != 0 {
				return nil, fmt.Errorf("initConnection with flags %d", flags)
			}
			in := &Init{Layer: layer}
			if in.APIID, err = b.Int(); err != nil {
				return nil, err
			}
			var systemLang string
			for _, s := range []*string{&in.Model, &in.System, &in.AppVersion, &systemLang, &in.LangPack, &in.LangCode} {
				if *s, err = b.String(); err != nil {
					return nil, err
				}
			}
			init = in
		case idInvokeWithoutUpdates:
			if err := b.ConsumeID(id); err != nil {
				return nil, err
			}
		default:
			return init, nil
		}
	}
}

// rpcAnswer is an rpc_error, or a value of the method's result type.
type rpcAnswer struct {
	typ string
	v   tl.Value
}

func (a rpcAnswer) Encode(b *bin.Buffer) error { return tdlib.Schema().EncodeValue(b, a.typ, a.v) }

// call answers a request.
func (sc *serverConn) call(ctx context.Context, msgID int64, b *bin.Buffer) error {
	t := sc.t
	init, err := unwrap(b)
	if err != nil {
		return err
	}
	req, err := tdlib.Schema().DecodeRequest(b, tl.DefaultLimits)
	if err != nil {
		t.internal(fmt.Errorf("decode a request: %w", err))
		return sc.result(ctx, msgID, &mt.RPCError{ErrorCode: 400, ErrorMessage: "INPUT_REQUEST_INVALID"})
	}
	if init != nil {
		t.mu.Lock()
		t.inits = append(t.inits, *init)
		t.mu.Unlock()
	}
	sc.mu.Lock()
	key := sc.key
	sc.mu.Unlock()
	t.mu.Lock()
	t.calls = append(t.calls, req.Name)
	t.mu.Unlock()
	if d := t.delayOf(req.Name); d > 0 {
		time.Sleep(d)
	}
	if f := t.hookOf(req.Name); f != nil {
		f()
	}
	v, err := t.handle(key, sc.dc, req)
	if err != nil {
		var rpc *tgerr.Error
		if !errors.As(err, &rpc) {
			t.internal(fmt.Errorf("%s: %w", req.Name, err))
			rpc = tgerr.New(500, "FAKE_INTERNAL")
		}
		return sc.result(ctx, msgID, &mt.RPCError{ErrorCode: rpc.Code, ErrorMessage: rpc.Message})
	}
	return sc.result(ctx, msgID, rpcAnswer{typ: tdlib.Schema().Function(req.Name).Result.String(), v: v})
}

// result answers request msgID.
func (sc *serverConn) result(ctx context.Context, msgID int64, res bin.Encoder) error {
	var body bin.Buffer
	if err := res.Encode(&body); err != nil {
		sc.t.internal(fmt.Errorf("encode an answer: %w", err))
		body.Reset()
		if err := (&mt.RPCError{ErrorCode: 500, ErrorMessage: "FAKE_INTERNAL"}).Encode(&body); err != nil {
			return err
		}
	}
	return sc.send(ctx, proto.MessageServerResponse, true, &proto.Result{RequestMessageID: msgID, Result: body.Buf})
}

func (sc *serverConn) send(ctx context.Context, typ proto.MessageType, content bool, m bin.Encoder) error {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	seq := sc.seq * 2
	if content {
		seq++
		sc.seq++
	}
	data := crypto.EncryptedMessageData{
		Salt:      sc.key.salt,
		SessionID: sc.session,
		MessageID: sc.t.msgID.New(typ),
		SeqNo:     seq,
		Message:   m,
	}
	var out bin.Buffer
	if err := sc.t.cipher.Encrypt(sc.key.key, data, &out); err != nil {
		return err
	}
	return sc.conn.Send(ctx, &out)
}

// internal records a fault of the fake itself (a request it cannot decode, an answer it cannot encode).
func (t *Telegram) internal(err error) {
	t.mu.Lock()
	t.faults = append(t.faults, err)
	t.mu.Unlock()
}

// Err reports the faults of the fake itself, nil when there were none: a test checks it at the end.
func (t *Telegram) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return errors.Join(t.faults...)
}
