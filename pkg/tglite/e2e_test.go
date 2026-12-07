package tglite

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mt"
	"github.com/gotd/td/proto"
	"github.com/gotd/td/testutil"
	"github.com/gotd/td/transport"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// The end-to-end tests run the real client (the copied mtproto, the dialer, the intermediate transport) against
// mtServer, a loopback MTProto server.

// testUpdateID is what mtServer pushes as an update: a type the client does not know.
const testUpdateID = 0x7e5700ff

type testUpdate struct{}

func (testUpdate) Encode(b *bin.Buffer) error {
	b.PutID(testUpdateID)
	return nil
}

// msgSeq is the msg_id and seqno of a request as the server got it.
type msgSeq struct {
	msgID int64
	seqNo int
}

// serverKey is an auth key the server made, with the salt it gave.
type serverKey struct {
	key  crypto.AuthKey
	salt int64
}

// mtServer is a loopback MTProto server: gotd's server side of the key exchange (with the test RSA key), encrypted
// messages, new_session_created, pings, and answers to the test request. It knows nothing else of Telegram.
type mtServer struct {
	t      *testing.T
	dc     int // the DC id the key exchange expects
	rsa    *rsa.PrivateKey
	tl     transport.Listener
	port   int
	cipher crypto.Cipher
	msgID  *proto.MessageIDGen

	// answer returns the error for test request n, nil to echo it. Set before use.
	answer func(n int64) *mt.RPCError
	// push makes the server push an update after every answer.
	push bool

	mu        sync.Mutex
	keys      map[[8]byte]serverKey
	sessions  map[int64]bool
	exchanges int
	requests  []int64
	seqs      []msgSeq // of the test requests
	conns     map[transport.Conn]bool
	connCount int
	calls     []serverCall
	// peers are the addresses help.getConfig lists; nil: this server's.
	peers []DCOption
	// hook, when set, may take over a request (method: "test" or the TL method): true means it did.
	hook func(ctx context.Context, sc *srvConn, msgID int64, method string) bool
	// refuseExchange makes the server close a connection that starts a key exchange.
	refuseExchange bool
}

// setHook sets the server's hook.
func (s *mtServer) setHook(h func(ctx context.Context, sc *srvConn, msgID int64, method string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hook = h
}

// serverCall is a request as the server got it: the wrappers around its method, outermost first.
type serverCall struct {
	conn      int // the server's connection number
	layer     int // 0 without invokeWithLayer
	init      *initInfo
	noUpdates bool
	wrappers  []uint32
	method    string // "test" or the TL method
}

// initInfo is what initConnection said.
type initInfo struct {
	apiID                                                     int
	model, system, appVersion, systemLang, langPack, langCode string
}

// unwrapCall reads the generic wrappers off b, leaving b at the method.
func unwrapCall(b *bin.Buffer) (serverCall, error) {
	var c serverCall
	for {
		id, err := b.PeekID()
		if err != nil {
			return c, err
		}
		switch id {
		case idInvokeWithLayer:
			if err := b.ConsumeID(id); err != nil {
				return c, err
			}
			if c.layer, err = b.Int(); err != nil {
				return c, err
			}
		case idInitConnection:
			if err := b.ConsumeID(id); err != nil {
				return c, err
			}
			flags, err := b.Int()
			if err != nil {
				return c, err
			}
			if flags != 0 {
				return c, fmt.Errorf("initConnection flags %d", flags)
			}
			in := &initInfo{}
			if in.apiID, err = b.Int(); err != nil {
				return c, err
			}
			for _, s := range []*string{&in.model, &in.system, &in.appVersion, &in.systemLang, &in.langPack, &in.langCode} {
				if *s, err = b.String(); err != nil {
					return c, err
				}
			}
			c.init = in
		case idInvokeWithoutUpdates:
			if err := b.ConsumeID(id); err != nil {
				return c, err
			}
			c.noUpdates = true
		default:
			return c, nil
		}
		c.wrappers = append(c.wrappers, id)
	}
}

// received returns the requests the server got, in order.
func (s *mtServer) received() []serverCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]serverCall(nil), s.calls...)
}

// config is what help.getConfig answers: the peers, or this server alone.
func (s *mtServer) config() *tl.Object {
	s.mu.Lock()
	peers := s.peers
	s.mu.Unlock()
	if peers == nil {
		peers = []DCOption{s.option()}
	}
	opts := make([]*tl.Object, 0, len(peers))
	for _, p := range peers {
		opts = append(opts, tl.Obj("dcOption", tl.F("id", p.ID), tl.F("ip_address", p.IP), tl.F("port", p.Port),
			tl.F("static", true)))
	}
	return zeroObject("config", tl.F("dc_options", opts), tl.F("this_dc", s.dc%testDCShift),
		tl.F("test_mode", s.dc > testDCShift), tl.F("expires", int(time.Now().Add(time.Hour).Unix())))
}

// tlAnswer is a TL object as an answer.
type tlAnswer struct{ o *tl.Object }

func (a tlAnswer) Encode(b *bin.Buffer) error { return tdlib.Schema().Encode(b, a.o) }

func newMTServer(t *testing.T, dc int) *mtServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &mtServer{
		t:        t,
		dc:       dc,
		rsa:      testutil.RSAPrivateKey(),
		tl:       transport.ListenCodec(transport.Intermediate.Codec, ln),
		port:     ln.Addr().(*net.TCPAddr).Port,
		cipher:   crypto.NewServerCipher(rand.Reader),
		msgID:    proto.NewMessageIDGen(time.Now),
		answer:   func(int64) *mt.RPCError { return nil },
		keys:     map[[8]byte]serverKey{},
		sessions: map[int64]bool{},
		conns:    map[transport.Conn]bool{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := s.tl.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.serve(ctx, c)
			}()
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = s.tl.Close()
		s.drop()
		wg.Wait()
	})
	return s
}

// option is the server's address for the client's DC table.
func (s *mtServer) option() DCOption {
	return DCOption{ID: s.dc % testDCShift, IP: "127.0.0.1", Port: s.port}
}

// drop closes every open connection.
func (s *mtServer) drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		_ = c.Close()
	}
}

// shareKey gives the server a synthetic key, as if an earlier run had made it, and returns it for the client's
// session: the tests that are not about the key exchange skip its cost.
func (s *mtServer) shareKey(seed byte) DCAuth {
	k := serverKey{key: testKey(seed), salt: 0x5a175a17}
	s.mu.Lock()
	s.keys[k.key.ID] = k
	s.mu.Unlock()
	return dcAuthOf(k.key, k.salt)
}

// sharedStore is a store holding keys shared with the servers, home at the first one.
func sharedStore(servers ...*mtServer) *MemoryStore {
	s := Session{HomeDC: servers[0].dc % testDCShift, DCs: map[int]DCAuth{}}
	for i, srv := range servers {
		s.DCs[srv.dc%testDCShift] = srv.shareKey(byte(100 + i))
	}
	return NewMemoryStore(s)
}

// forget loses every auth key, as a DC does when it no longer knows a key.
func (s *mtServer) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = map[[8]byte]serverKey{}
}

func (s *mtServer) seqNos() []msgSeq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]msgSeq(nil), s.seqs...)
}

func (s *mtServer) stats() (exchanges int, requests []int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exchanges, append([]int64(nil), s.requests...)
}

func (s *mtServer) keyOf(id int64) (serverKey, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.keys {
		if k.key.IntID() == id {
			return k, true
		}
	}
	return serverKey{}, false
}

// replayConn hands out a message that was already read before the rest of the connection.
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

// srvConn is the server's side of one connection.
type srvConn struct {
	s    *mtServer
	n    int
	conn transport.Conn
	key  serverKey

	mu      sync.Mutex
	session int64
	seq     int32
}

func (s *mtServer) serve(ctx context.Context, c transport.Conn) {
	s.mu.Lock()
	s.conns[c] = true
	n := s.connCount
	s.connCount++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		_ = c.Close()
	}()
	sc := &srvConn{s: s, n: n, conn: c}
	for {
		var b bin.Buffer
		if err := c.Recv(ctx, &b); err != nil || b.Len() < 8 {
			return
		}
		var id [8]byte
		copy(id[:], b.Buf[:8])
		if id == ([8]byte{}) {
			s.mu.Lock()
			refuse := s.refuseExchange
			s.mu.Unlock()
			if refuse {
				return
			}
			// A key exchange: gotd's server side reads the first message again.
			res, err := exchange.NewExchanger(&replayConn{Conn: c, first: &b}, s.dc).
				Server(exchange.PrivateKey{RSA: s.rsa}).Run(ctx)
			if err != nil {
				s.t.Logf("server: key exchange: %v", err)
				return
			}
			k := serverKey{key: res.Key, salt: res.ServerSalt}
			s.mu.Lock()
			s.keys[res.Key.ID] = k
			s.exchanges++
			s.mu.Unlock()
			continue
		}
		s.mu.Lock()
		k, ok := s.keys[id]
		s.mu.Unlock()
		if !ok {
			// -404: the DC does not know the key.
			var e bin.Buffer
			e.PutInt32(-404)
			if err := c.Send(ctx, &e); err != nil {
				return
			}
			continue
		}
		sc.key = k
		msg, err := s.cipher.DecryptFromBuffer(k.key, &b)
		if err != nil {
			s.t.Logf("server: decrypt: %v", err)
			return
		}
		sc.mu.Lock()
		sc.session = msg.SessionID
		sc.mu.Unlock()
		s.mu.Lock()
		newSession := !s.sessions[msg.SessionID]
		s.sessions[msg.SessionID] = true
		s.mu.Unlock()
		if newSession {
			created := &mt.NewSessionCreated{FirstMsgID: msg.MessageID, UniqueID: 1, ServerSalt: k.salt}
			if err := sc.send(ctx, proto.MessageFromServer, true, created); err != nil {
				return
			}
		}
		if err := sc.handle(ctx, msg.MessageID, int(msg.SeqNo), msg.Data()); err != nil {
			return
		}
	}
}

func (sc *srvConn) handle(ctx context.Context, msgID int64, seqNo int, data []byte) error {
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
			if err := sc.handle(ctx, m.ID, m.SeqNo, m.Body); err != nil {
				return err
			}
		}
		return nil
	case proto.GZIPTypeID:
		var g proto.GZIP
		if err := g.Decode(b); err != nil {
			return err
		}
		return sc.handle(ctx, msgID, seqNo, g.Data)
	case mt.MsgsAckTypeID:
		return nil
	case mt.PingDelayDisconnectRequestTypeID:
		var p mt.PingDelayDisconnectRequest
		if err := p.Decode(b); err != nil {
			return err
		}
		return sc.send(ctx, proto.MessageFromServer, false, &mt.Pong{MsgID: msgID, PingID: p.PingID})
	case mt.RPCDropAnswerRequestTypeID:
		return sc.result(ctx, msgID, &mt.RPCAnswerDroppedRunning{})
	default:
		return sc.call(ctx, msgID, seqNo, b)
	}
}

// call answers a request: the test request, or help.getConfig.
func (sc *srvConn) call(ctx context.Context, msgID int64, seqNo int, b *bin.Buffer) error {
	s := sc.s
	c, err := unwrapCall(b)
	if err != nil {
		s.t.Errorf("server: bad wrappers: %v", err)
		return err
	}
	c.conn = sc.n
	id, err := b.PeekID()
	if err != nil {
		return err
	}
	if id != testReqID {
		o, err := tdlib.Schema().DecodeRequest(b, tl.DefaultLimits)
		if err != nil {
			s.t.Errorf("server: unexpected message %#x: %v", id, err)
			return nil
		}
		c.method = o.Name
		s.mu.Lock()
		s.calls = append(s.calls, c)
		hook := s.hook
		s.mu.Unlock()
		if hook != nil && hook(ctx, sc, msgID, o.Name) {
			return nil
		}
		if !o.Is("help.getConfig") {
			return sc.result(ctx, msgID, &mt.RPCError{ErrorCode: 400, ErrorMessage: "METHOD_NOT_EXPECTED"})
		}
		return sc.result(ctx, msgID, tlAnswer{s.config()})
	}
	var r testReq
	if err := r.Decode(b); err != nil {
		return err
	}
	c.method = "test"
	s.mu.Lock()
	s.calls = append(s.calls, c)
	s.requests = append(s.requests, r.N)
	s.seqs = append(s.seqs, msgSeq{msgID: msgID, seqNo: seqNo})
	hook := s.hook
	s.mu.Unlock()
	if hook != nil && hook(ctx, sc, msgID, "test") {
		return nil
	}
	var res bin.Encoder = &testResp{N: r.N}
	if e := s.answer(r.N); e != nil {
		res = e
	}
	if err := sc.result(ctx, msgID, res); err != nil {
		return err
	}
	if s.push {
		return sc.send(ctx, proto.MessageFromServer, true, testUpdate{})
	}
	return nil
}

// result answers request msgID.
func (sc *srvConn) result(ctx context.Context, msgID int64, res bin.Encoder) error {
	var body bin.Buffer
	if err := res.Encode(&body); err != nil {
		return err
	}
	return sc.send(ctx, proto.MessageServerResponse, true, &proto.Result{RequestMessageID: msgID, Result: body.Buf})
}

func (sc *srvConn) send(ctx context.Context, typ proto.MessageType, content bool, m bin.Encoder) error {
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
		MessageID: sc.s.msgID.New(typ),
		SeqNo:     seq,
		Message:   m,
	}
	var out bin.Buffer
	if err := sc.s.cipher.Encrypt(sc.key.key, data, &out); err != nil {
		return err
	}
	return sc.conn.Send(ctx, &out)
}

// e2eLogs collects the logs of the end-to-end clients of a test at Debug level.
type e2eLogs struct{ syncBuffer }

func (l *e2eLogs) logger() *zap.Logger {
	return zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewDevelopmentEncoderConfig()), &l.syncBuffer,
		zap.DebugLevel))
}

// e2eClient is a real client of the servers, with short backoffs; its logs go to logs. Each server's config lists
// them all.
func e2eClient(t *testing.T, logs *e2eLogs, store SessionStore, env Env, servers ...*mtServer) *Client {
	t.Helper()
	var opts []DCOption
	for _, s := range servers {
		opts = append(opts, s.option())
	}
	for _, s := range servers {
		s.mu.Lock()
		s.peers = opts
		s.mu.Unlock()
	}
	c, err := New(Config{
		AppID: 1, AppHash: "0123456789abcdef", Env: env, Store: store,
		DCs:        opts,
		PublicKeys: []*rsa.PublicKey{&servers[0].rsa.PublicKey},
		Logger:     logs.logger(),
		Backoff:    Backoff{Min: 10 * time.Millisecond, Max: 50 * time.Millisecond},
	})
	require.NoError(t, err)
	return c
}

// startClient runs c until the test stops it.
func startClient(t *testing.T, c *Client) (stop func() error) {
	t.Helper()
	tc := &testClient{Client: c}
	return tc.start(t)
}

func e2eCall(ctx context.Context, c *Client, n int64) (int64, error) {
	var resp testResp
	err := c.InvokeRaw(ctx, Call{}, &testReq{N: n}, &resp)
	return resp.N, err
}

// requireNoSecrets checks that no key, key id or salt of s is in the logs.
func requireNoSecrets(t *testing.T, logs *e2eLogs, s Session) {
	t.Helper()
	text := logs.String()
	require.NotEmpty(t, text)
	for _, secret := range secretForms(s) {
		require.NotContains(t, text, secret)
	}
}

func TestE2EKeyExchangeAndReuse(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	store := &MemoryStore{}

	c := e2eClient(t, logs, store, Production, srv)
	stop := startClient(t, c)
	n, err := e2eCall(ctx, c, 41)
	require.NoError(t, err)
	require.Equal(t, int64(41), n)
	// The key the exchange made is saved with the server's salt, while Run runs.
	eventually(t, func() bool { return store.Saves() >= 1 }, "key saved")
	s, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, s.HomeDC)
	a := s.DCs[2]
	k, ok := srv.keyOf(a.KeyID)
	require.True(t, ok, "the stored key is the server's")
	require.Equal(t, k.key.Value[:], a.Key)
	require.Equal(t, k.salt, a.Salt)
	require.NoError(t, stop())

	// Another run with the stored key: no new exchange, nothing new to save.
	saves := store.Saves()
	c = e2eClient(t, logs, store, Production, srv)
	stop = startClient(t, c)
	n, err = e2eCall(ctx, c, 42)
	require.NoError(t, err)
	require.Equal(t, int64(42), n)
	require.NoError(t, stop())
	exchanges, reqs := srv.stats()
	require.Equal(t, 1, exchanges)
	require.Equal(t, []int64{41, 42}, reqs)
	require.Equal(t, saves, store.Saves())
	requireNoSecrets(t, logs, s)
}

func TestE2ETestDCs(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	// The key exchange with a test DC names it with the shift: 2 + 10000.
	srv := newMTServer(t, 2+testDCShift)
	c := e2eClient(t, logs, &MemoryStore{}, Test, srv)
	startClient(t, c)
	n, err := e2eCall(ctx, c, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	// The test DCs' config says test mode, which a test client takes.
	eventually(t, func() bool { return c.Stats().ConfigRefreshes == 1 }, "list refreshed")
}

func TestE2EWrappers(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	device := Device{Model: "Synthetic Model", System: "Synthetic OS", AppVersion: "9.8.7", LangCode: "pl"}
	c, err := New(Config{
		AppID: 4321, AppHash: "0123456789abcdef", Store: sharedStore(srv), Device: device,
		DCs: []DCOption{srv.option()}, PublicKeys: []*rsa.PublicKey{&srv.rsa.PublicKey}, Logger: logs.logger(),
	})
	require.NoError(t, err)
	startClient(t, c)

	for i := range 3 {
		_, err := e2eCall(ctx, c, int64(i))
		require.NoError(t, err)
	}
	eventually(t, func() bool { return c.Stats().ConfigRefreshes == 1 }, "list refreshed")
	srv.drop()
	for i := 3; i < 5; i++ {
		_, err := e2eCall(ctx, c, int64(i))
		require.NoError(t, err)
	}

	// Per connection: the first request starts with invokeWithLayer(initConnection(…)); every request asks for no
	// updates right around its method.
	seen := map[int]bool{}
	var methods []string
	for _, call := range srv.received() {
		methods = append(methods, call.method)
		require.True(t, call.noUpdates, "%+v", call)
		if !seen[call.conn] {
			seen[call.conn] = true
			require.Equal(t, []uint32{idInvokeWithLayer, idInitConnection, idInvokeWithoutUpdates}, call.wrappers)
			require.Equal(t, tdlib.Layer, call.layer)
			require.Equal(t, &initInfo{
				apiID: 4321, model: device.Model, system: device.System, appVersion: device.AppVersion,
				systemLang: "pl", langPack: "", langCode: "pl",
			}, call.init)
			continue
		}
		require.Equal(t, []uint32{idInvokeWithoutUpdates}, call.wrappers, "%+v", call)
		require.Nil(t, call.init)
	}
	require.Len(t, seen, 2, "two connections")
	require.ElementsMatch(t, []string{"help.getConfig", "test", "test", "test", "test", "test"}, methods)
	require.Zero(t, c.Stats().UpdatesDropped)
}

func TestE2EUpdatesDropped(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	srv.push = true
	c := e2eClient(t, logs, sharedStore(srv), Production, srv)
	startClient(t, c)
	for i := range 3 {
		_, err := e2eCall(ctx, c, int64(i))
		require.NoError(t, err)
	}
	eventually(t, func() bool { return c.Stats().UpdatesDropped == 3 }, "updates counted")
}

func TestE2EConcurrentInvokes(t *testing.T) {
	const n = 20
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	c := e2eClient(t, logs, sharedStore(srv), Production, srv)
	startClient(t, c)
	// One request opens the server session first. (This server takes the first message it reads for the session's
	// first_msg_id; concurrent first requests reach it out of msg_id order and mtproto resends the lower ones.)
	_, err := e2eCall(ctx, c, n)
	require.NoError(t, err)

	errs := make(chan error, n)
	for i := range n {
		go func() {
			got, err := e2eCall(ctx, c, int64(i))
			if err == nil && got != int64(i) {
				err = fmt.Errorf("request %d got %d", i, got)
			}
			errs <- err
		}()
	}
	for range n {
		require.NoError(t, <-errs)
	}
	require.Equal(t, int64(1), c.Stats().Connects)

	// What upstream's TestMsgSeq checked: requests sent at once still get msg_ids and seqnos in the same order, as
	// MTProto requires, and every seqno marks a content message.
	seqs := srv.seqNos()
	require.Len(t, seqs, n+1)
	slices.SortFunc(seqs, func(a, b msgSeq) int { return cmp.Compare(a.msgID, b.msgID) })
	for i, s := range seqs {
		require.Equal(t, 1, s.seqNo%2, "content message")
		if i > 0 {
			require.Greater(t, s.seqNo, seqs[i-1].seqNo)
		}
	}
}

func TestE2EReconnect(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	c := e2eClient(t, logs, sharedStore(srv), Production, srv)
	startClient(t, c)

	_, err := e2eCall(ctx, c, 1)
	require.NoError(t, err)
	srv.drop()
	n, err := e2eCall(ctx, c, 2)
	require.NoError(t, err)
	require.Equal(t, int64(2), n)
	exchanges, reqs := srv.stats()
	require.Zero(t, exchanges, "the key outlives the connection")
	require.Equal(t, []int64{1, 2}, reqs)
	require.Equal(t, int64(2), c.Stats().Connects)
}

func TestE2ERPCError(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	srv.answer = func(n int64) *mt.RPCError {
		if n == 1 {
			return &mt.RPCError{ErrorCode: 401, ErrorMessage: "AUTH_KEY_UNREGISTERED"}
		}
		return nil
	}
	c := e2eClient(t, logs, sharedStore(srv), Production, srv)
	startClient(t, c)
	_, err := e2eCall(ctx, c, 1)
	require.ErrorIs(t, err, ErrSessionRevoked)
	_, err = e2eCall(ctx, c, 2)
	require.NoError(t, err)
}

func TestE2EMigrate(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	home := newMTServer(t, 2)
	home.answer = func(int64) *mt.RPCError { return &mt.RPCError{ErrorCode: 303, ErrorMessage: "PHONE_MIGRATE_4"} }
	other := newMTServer(t, 4)
	// The home DC's key exists; DC 4 makes its own.
	store := sharedStore(home)
	c := e2eClient(t, logs, store, Production, home, other)
	stop := startClient(t, c)

	n, err := e2eCall(ctx, c, 7)
	require.NoError(t, err)
	require.Equal(t, int64(7), n)
	s, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, 4, s.HomeDC, "saved before the request was repeated")
	require.NoError(t, stop())

	s, err = store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, 4, s.HomeDC)
	require.Equal(t, []int{2, 4}, s.dcList(), "a key per DC")
	_, homeReqs := home.stats()
	_, otherReqs := other.stats()
	require.Equal(t, []int64{7}, homeReqs)
	require.Equal(t, []int64{7}, otherReqs)
	requireNoSecrets(t, logs, s)
}

func TestE2EForgottenKey(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	store := sharedStore(srv) // a key the server knows: the one exchange of the test is the regeneration
	c := e2eClient(t, logs, store, Production, srv)
	stop := startClient(t, c)
	_, err := e2eCall(ctx, c, 1)
	require.NoError(t, err)
	require.NoError(t, stop())
	before, err := store.Load(ctx)
	require.NoError(t, err)

	// The DC lost the key: the client makes a new one on the same connection and saves it.
	srv.forget()
	c = e2eClient(t, logs, store, Production, srv)
	stop = startClient(t, c)
	n, err := e2eCall(ctx, c, 2)
	require.NoError(t, err)
	require.Equal(t, int64(2), n)
	require.NoError(t, stop())
	after, err := store.Load(ctx)
	require.NoError(t, err)
	require.NotEqual(t, before.DCs[2].KeyID, after.DCs[2].KeyID)
	_, ok := srv.keyOf(after.DCs[2].KeyID)
	require.True(t, ok)
	exchanges, _ := srv.stats()
	require.Equal(t, 1, exchanges, "only the new key took an exchange")
	requireNoSecrets(t, logs, before)
	requireNoSecrets(t, logs, after)
}

func TestE2EServerDown(t *testing.T) {
	ctx := testCtx(t)
	logs := &e2eLogs{}
	srv := newMTServer(t, 2)
	opt := srv.option()
	require.NoError(t, srv.tl.Close())
	c, err := New(Config{
		AppID: 1, AppHash: "0123456789abcdef", Store: &MemoryStore{},
		DCs:     []DCOption{opt},
		Backoff: Backoff{Min: 10 * time.Millisecond, Max: 20 * time.Millisecond},
		Logger:  logs.logger(),
	})
	require.NoError(t, err)
	startClient(t, c)
	_, err = e2eCall(ctx, c, 1)
	require.ErrorIs(t, err, ErrUnavailable)
	var opErr *net.OpError
	require.True(t, errors.As(err, &opErr), "the dial error stays in the chain: %v", err)
	require.Equal(t, int64(3), c.Stats().ConnectFailures)
}
