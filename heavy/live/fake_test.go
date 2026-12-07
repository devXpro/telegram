package live

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/testutil"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgtest"
	"github.com/gotd/td/tgtest/services/config"
	"github.com/gotd/td/transport"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// fakeTG is a small Telegram for the harness on loopback: two of gotd's tgtest MTProto servers (DC 1 and DC 2) in
// front of one in-memory state that answers, in TDLib's schema (pkg/tl), the methods the harness and pkg/tglite call:
// login with sign-up, PHONE_MIGRATE and the cloud password (SRP, server side), contacts, private chats and a basic
// group with per-user message ids, sends with random ids, uploads (small and big parts), downloads, search, mark read
// and noforwards. Accounts live on the DC of their phone's digit; files on their owner's DC.
type fakeTG struct {
	t       *testing.T
	schema  *tl.Schema
	key     *rsa.PrivateKey
	opts    []tglite.DCOption
	cfg     tg.Config
	apiID   int
	apiHash string
	prime   *big.Int

	mu      sync.Mutex
	users   map[int64]*fUser
	byPhone map[string]*fUser
	keys    map[[8]byte]int64 // authorized auth keys
	pending map[[8]byte]int64 // keys past the code, before the password
	codes   map[string]string // phone_code_hash → phone
	uploads map[fFileKey]*fUpload
	photos  map[int64]*fPhoto
	docs    map[int64]*fDoc
	boxes   map[int64]*fBox
	chats   map[int64]*fChat
	srps    map[int64]*fSRP
	randoms map[int64]map[int64]bool
	noFwd   map[[2]int64]bool // private chats' protection: [who turned it on, the other user]
	next    int64
	pts     int

	calls   []fCall
	gets    []fGet
	unknown []string

	// refusePrivate: Telegram refuses content protection in private chats.
	refusePrivate bool
}

type fUser struct {
	id, hash     int64
	phone, first string
	pw           *fPassword
}

type fPassword struct {
	salt1, salt2 []byte
	v            *big.Int
}

type fSRP struct {
	user  int64
	b, gb *big.Int
}

type fFileKey struct{ user, id int64 }

type fUpload struct {
	parts map[int][]byte
	big   bool
	total int
}

type fPhoto struct {
	id, hash int64
	ref      []byte
	data     []byte
	dc       int
}

type fDoc struct {
	id, hash   int64
	ref        []byte
	data       []byte
	mime, name string
	dc         int
}

type fPeer struct {
	kind tglite.PeerKind
	id   int64
}

type fMsg struct {
	id       int
	owner    int64
	peer     fPeer
	from     int64
	out      bool
	date     int
	text     string
	media    *tl.Object
	action   *tl.Object
	replyTo  int
	twin     *fMsg
	randomID int64
}

type fBox struct {
	msgs    []*fMsg
	last    int
	readIn  map[fPeer]int
	readOut map[fPeer]int
}

type fChat struct {
	id         int64
	title      string
	creator    int64
	members    []int64
	noforwards bool
	date       int
}

// fCall is a request as the fake read it.
type fCall struct {
	dc     int
	user   int64
	method string
}

// fGet is one upload.getFile.
type fGet struct {
	dc     int
	file   int64
	offset int64
	limit  int
}

func newFakeTG(t *testing.T, apiID int, apiHash string, testMode bool) *fakeTG {
	t.Helper()
	prime, err := exchange.TestServerRNG{}.DhPrime()
	require.NoError(t, err)
	f := &fakeTG{
		t: t, schema: tdlib.Schema(), key: testutil.RSAPrivateKey(), apiID: apiID, apiHash: apiHash, prime: prime,
		users: map[int64]*fUser{}, byPhone: map[string]*fUser{}, keys: map[[8]byte]int64{},
		pending: map[[8]byte]int64{}, codes: map[string]string{}, uploads: map[fFileKey]*fUpload{},
		photos: map[int64]*fPhoto{}, docs: map[int64]*fDoc{}, boxes: map[int64]*fBox{}, chats: map[int64]*fChat{},
		srps: map[int64]*fSRP{}, randoms: map[int64]map[int64]bool{}, noFwd: map[[2]int64]bool{}, next: 1000,
	}
	listeners := map[int]net.Listener{}
	for _, dc := range []int{1, 2} {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		listeners[dc] = ln
		port := ln.Addr().(*net.TCPAddr).Port
		f.opts = append(f.opts, tglite.DCOption{ID: dc, IP: "127.0.0.1", Port: port})
		f.cfg.DCOptions = append(f.cfg.DCOptions, tg.DCOption{ID: dc, IPAddress: "127.0.0.1", Port: port, Static: true})
	}
	f.cfg.TestMode = testMode
	f.cfg.ThisDC = 2
	f.cfg.Expires = int(time.Now().Add(time.Hour).Unix())
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for dc, ln := range listeners {
		d := tgtest.NewDispatcher()
		config.NewService(&f.cfg, &tg.CDNConfig{}).Register(d)
		d.Fallback(f.handler(dc))
		srv := tgtest.NewServer(tgtest.NewPrivateKey(f.key), tgtest.UnpackInvoke(d), tgtest.ServerOptions{DC: testDCShift + dc})
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = srv.Serve(ctx, transport.ListenCodec(nil, ln))
		}()
	}
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	return f
}

// target is the harness's target for this fake.
func (f *fakeTG) target() Target {
	return Target{
		DCs: f.opts, PublicKeys: []*rsa.PublicKey{&f.key.PublicKey}, SearchTries: 1, StepTimeout: 2 * time.Minute,
		Backoff: tglite.Backoff{Min: 10 * time.Millisecond, Max: 100 * time.Millisecond},
	}
}

// tlResult and tlVector encode answers with TDLib's schema, the layer the client speaks.
type tlResult struct {
	s *tl.Schema
	o *tl.Object
}

func (r tlResult) Encode(b *bin.Buffer) error { return r.s.Encode(b, r.o) }

type tlVector struct {
	s   *tl.Schema
	typ string
	v   []tl.Value
}

func (r tlVector) Encode(b *bin.Buffer) error { return r.s.EncodeValue(b, r.typ, r.v) }

func (f *fakeTG) handler(dc int) tgtest.HandlerFunc {
	return func(srv *tgtest.Server, req *tgtest.Request) error {
		call, err := f.schema.DecodeRequest(req.Buf, tl.DefaultLimits)
		if err != nil {
			return err
		}
		res, err := f.serve(dc, req.Session.AuthKey.ID, call)
		if err != nil {
			return err
		}
		switch v := res.(type) {
		case bool:
			return srv.SendBool(req, v)
		case *tl.Object:
			return srv.SendResult(req, tlResult{f.schema, v})
		case tlVector:
			return srv.SendResult(req, v)
		default:
			return fmt.Errorf("fake: answer %T", res)
		}
	}
}

func rpcErr(code int, typ string) error { return tgerr.New(code, typ) }

var (
	errUnregistered = rpcErr(401, "AUTH_KEY_UNREGISTERED")
	errPeerInvalid  = rpcErr(400, "PEER_ID_INVALID")
)

// serve answers one request.
func (f *fakeTG) serve(dc int, key [8]byte, call *tl.Object) (any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	uid := f.keys[key]
	f.calls = append(f.calls, fCall{dc: dc, user: uid, method: call.Name})
	switch call.Name {
	case "auth.sendCode":
		return f.sendCode(dc, call)
	case "auth.signIn":
		return f.signIn(key, call)
	case "auth.signUp":
		return f.signUp(key, call)
	case "account.getPassword":
		if uid == 0 {
			uid = f.pending[key]
		}
		return f.getPassword(uid)
	case "auth.checkPassword":
		return f.checkPassword(key, call)
	}
	if uid == 0 {
		return nil, errUnregistered
	}
	if u := f.users[uid]; phoneDC(u.phone) != dc {
		return nil, rpcErr(303, fmt.Sprintf("USER_MIGRATE_%d", phoneDC(u.phone)))
	}
	switch call.Name {
	case "account.updatePasswordSettings":
		return f.updatePassword(uid, call)
	case "auth.logOut":
		delete(f.keys, key)
		return tl.Obj("auth.loggedOut"), nil
	case "users.getFullUser":
		return f.getFullUser(uid, call)
	case "users.getUsers":
		return f.getUsers(uid, call), nil
	case "contacts.importContacts":
		return f.importContacts(uid, call), nil
	case "upload.saveFilePart", "upload.saveBigFilePart":
		return f.savePart(uid, call)
	case "upload.getFile":
		return f.getFile(dc, call)
	case "messages.sendMessage", "messages.sendMedia":
		return f.send(uid, call)
	case "messages.getDialogs":
		return f.dialogs(uid), nil
	case "messages.getHistory", "messages.search", "messages.searchGlobal":
		return f.list(uid, call)
	case "messages.getMessages":
		return f.byID(uid, call), nil
	case "messages.readHistory":
		return f.readHistory(uid, call)
	case "messages.createChat":
		return f.createChat(uid, call)
	case "messages.toggleNoForwards":
		return f.toggleNoForwards(uid, call)
	case "messages.deleteChat":
		return f.deleteChat(uid, call)
	}
	f.unknown = append(f.unknown, call.Name)
	return nil, rpcErr(400, "INPUT_METHOD_INVALID")
}

func (f *fakeTG) id() int64 {
	f.next++
	return f.next
}

func now() int { return int(time.Now().Unix()) }

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// ---- login ----

func (f *fakeTG) sendCode(dc int, call *tl.Object) (any, error) {
	phone, _ := call.Str("phone_number")
	id, _ := call.Int("api_id")
	hash, _ := call.Str("api_hash")
	if int(id) != f.apiID || hash != f.apiHash {
		return nil, rpcErr(400, "API_ID_INVALID")
	}
	if !testPhone.MatchString(phone) {
		return nil, rpcErr(400, "PHONE_NUMBER_INVALID")
	}
	if home := phoneDC(phone); home != dc {
		return nil, rpcErr(303, fmt.Sprintf("PHONE_MIGRATE_%d", home))
	}
	codeHash := hex.EncodeToString(random(8))
	f.codes[codeHash] = phone
	return tl.Obj("auth.sentCode",
		tl.F("type", tl.Obj("auth.sentCodeTypeApp", tl.F("length", 5))),
		tl.F("phone_code_hash", codeHash)), nil
}

func (f *fakeTG) checkCode(call *tl.Object) (string, error) {
	phone, _ := call.Str("phone_number")
	codeHash, _ := call.Str("phone_code_hash")
	if f.codes[codeHash] != phone {
		return "", rpcErr(400, "PHONE_CODE_EXPIRED")
	}
	return phone, nil
}

func (f *fakeTG) signIn(key [8]byte, call *tl.Object) (any, error) {
	phone, err := f.checkCode(call)
	if err != nil {
		return nil, err
	}
	if code, _ := call.Str("phone_code"); code != strings.Repeat(phone[5:6], 5) {
		return nil, rpcErr(400, "PHONE_CODE_INVALID")
	}
	u := f.byPhone[phone]
	if u == nil {
		return tl.Obj("auth.authorizationSignUpRequired"), nil
	}
	if u.pw != nil {
		f.pending[key] = u.id
		return nil, rpcErr(401, "SESSION_PASSWORD_NEEDED")
	}
	f.keys[key] = u.id
	return f.authorization(u), nil
}

func (f *fakeTG) signUp(key [8]byte, call *tl.Object) (any, error) {
	phone, err := f.checkCode(call)
	if err != nil {
		return nil, err
	}
	if f.byPhone[phone] != nil {
		return nil, rpcErr(400, "PHONE_NUMBER_OCCUPIED")
	}
	first, _ := call.Str("first_name")
	id := f.id()
	u := &fUser{id: id, hash: id*7919 + 13, phone: phone, first: first}
	f.users[id], f.byPhone[phone] = u, u
	f.keys[key] = id
	return f.authorization(u), nil
}

func (f *fakeTG) authorization(u *fUser) *tl.Object {
	return tl.Obj("auth.authorization", tl.F("user", f.userObj(u, u.id)))
}

// ---- the cloud password: SRP, server side (core.telegram.org/api/srp) ----

func srpHash(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func pad256(x *big.Int) []byte { return x.FillBytes(make([]byte, 256)) }

func (f *fakeTG) algo(salt1, salt2 []byte) *tl.Object {
	return tl.Obj("passwordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow",
		tl.F("salt1", salt1), tl.F("salt2", salt2), tl.F("g", 3), tl.F("p", pad256(f.prime)))
}

func (f *fakeTG) srpK() *big.Int {
	return new(big.Int).SetBytes(srpHash(pad256(f.prime), pad256(big.NewInt(3))))
}

func (f *fakeTG) getPassword(uid int64) (any, error) {
	u := f.users[uid]
	if u == nil {
		return nil, errUnregistered
	}
	fields := []tl.Field{
		tl.F("new_algo", f.algo(random(8), random(16))),
		tl.F("new_secure_algo", tl.Obj("securePasswordKdfAlgoUnknown")),
		tl.F("secure_random", random(32)),
	}
	if u.pw != nil {
		b := new(big.Int).SetBytes(random(256))
		g := big.NewInt(3)
		gb := new(big.Int).Mod(new(big.Int).Add(new(big.Int).Mul(f.srpK(), u.pw.v), new(big.Int).Exp(g, b, f.prime)),
			f.prime)
		srpID := f.id()
		f.srps[srpID] = &fSRP{user: uid, b: b, gb: gb}
		fields = append(fields, tl.F("has_password", true), tl.F("current_algo", f.algo(u.pw.salt1, u.pw.salt2)),
			tl.F("srp_B", pad256(gb)), tl.F("srp_id", srpID))
	}
	return tl.Obj("account.password", fields...), nil
}

// checkSRP verifies a proof of u's password: S = (A * v^u)^b, K = H(S), M1.
func (f *fakeTG) checkSRP(u *fUser, in *tl.Object) bool {
	if u.pw == nil || in == nil || !in.Is("inputCheckPasswordSRP") {
		return false
	}
	id, _ := in.Long("srp_id")
	s := f.srps[id]
	delete(f.srps, id)
	aBytes, _ := in.Bytes("A")
	m1, _ := in.Bytes("M1")
	if s == nil || s.user != u.id || len(aBytes) != 256 {
		return false
	}
	ga := new(big.Int).SetBytes(aBytes)
	if new(big.Int).Mod(ga, f.prime).Sign() == 0 {
		return false
	}
	uu := new(big.Int).SetBytes(srpHash(pad256(ga), pad256(s.gb)))
	base := new(big.Int).Mod(new(big.Int).Mul(ga, new(big.Int).Exp(u.pw.v, uu, f.prime)), f.prime)
	ka := srpHash(pad256(new(big.Int).Exp(base, s.b, f.prime)))
	hp, hg := srpHash(pad256(f.prime)), srpHash(pad256(big.NewInt(3)))
	for i := range hp {
		hp[i] ^= hg[i]
	}
	want := srpHash(hp, srpHash(u.pw.salt1), srpHash(u.pw.salt2), pad256(ga), pad256(s.gb), ka)
	return bytes.Equal(m1, want)
}

func (f *fakeTG) checkPassword(key [8]byte, call *tl.Object) (any, error) {
	u := f.users[f.pending[key]]
	if u == nil {
		return nil, rpcErr(400, "PASSWORD_HASH_INVALID")
	}
	in, _ := call.Obj("password")
	if !f.checkSRP(u, in) {
		return nil, rpcErr(400, "PASSWORD_HASH_INVALID")
	}
	delete(f.pending, key)
	f.keys[key] = u.id
	return f.authorization(u), nil
}

func (f *fakeTG) updatePassword(uid int64, call *tl.Object) (any, error) {
	u := f.users[uid]
	old, _ := call.Obj("password")
	if u.pw == nil && (old == nil || !old.Is("inputCheckPasswordEmpty")) || u.pw != nil && !f.checkSRP(u, old) {
		return nil, rpcErr(400, "PASSWORD_HASH_INVALID")
	}
	settings, _ := call.Obj("new_settings")
	algo, _ := settings.Obj("new_algo")
	switch {
	case algo == nil:
		return nil, rpcErr(400, "NEW_SETTINGS_INVALID")
	case algo.Is("passwordKdfAlgoUnknown"):
		u.pw = nil
	default:
		salt1, _ := algo.Bytes("salt1")
		salt2, _ := algo.Bytes("salt2")
		v, _ := settings.Bytes("new_password_hash")
		if len(v) != 256 || len(salt1) != 8+32 {
			return nil, rpcErr(400, "NEW_SALT_INVALID")
		}
		u.pw = &fPassword{salt1: salt1, salt2: salt2, v: new(big.Int).SetBytes(v)}
	}
	return true, nil
}

// ---- users and contacts ----

func (f *fakeTG) userObj(u *fUser, viewer int64) *tl.Object {
	fields := []tl.Field{tl.F("id", u.id), tl.F("access_hash", u.hash), tl.F("first_name", u.first),
		tl.F("last_name", "L0")}
	if u.id == viewer {
		fields = append(fields, tl.F("self", true))
	}
	return tl.Obj("user", fields...)
}

func (f *fakeTG) getUsers(uid int64, call *tl.Object) any {
	ids, _ := call.List("id")
	var out []tl.Value
	for _, v := range ids {
		in, _ := v.(*tl.Object)
		switch {
		case in.Is("inputUserSelf"):
			out = append(out, f.userObj(f.users[uid], uid))
		case in.Is("inputUser"):
			id, _ := in.Long("user_id")
			if u := f.users[id]; u != nil {
				out = append(out, f.userObj(u, uid))
			}
		}
	}
	return tlVector{f.schema, "Vector<User>", out}
}

func (f *fakeTG) importContacts(uid int64, call *tl.Object) any {
	contacts, _ := call.List("contacts")
	var imported, users []tl.Value
	for _, v := range contacts {
		c, _ := v.(*tl.Object)
		phone, _ := c.Str("phone")
		clientID, _ := c.Long("client_id")
		if u := f.byPhone[phone]; u != nil {
			imported = append(imported, tl.Obj("importedContact", tl.F("user_id", u.id), tl.F("client_id", clientID)))
			users = append(users, f.userObj(u, uid))
		}
	}
	return tl.Obj("contacts.importedContacts", tl.F("imported", imported), tl.F("popular_invites", []tl.Value{}),
		tl.F("retry_contacts", []tl.Value{}), tl.F("users", users))
}

// ---- files ----

func (f *fakeTG) savePart(uid int64, call *tl.Object) (any, error) {
	id, _ := call.Long("file_id")
	part, _ := call.Int("file_part")
	data, _ := call.Bytes("bytes")
	if len(data) == 0 || len(data) > size512K || part < 0 {
		return nil, rpcErr(400, "FILE_PART_INVALID")
	}
	k := fFileKey{uid, id}
	up := f.uploads[k]
	if up == nil {
		up = &fUpload{parts: map[int][]byte{}}
		f.uploads[k] = up
	}
	up.parts[int(part)] = data
	if call.Name == "upload.saveBigFilePart" {
		total, _ := call.Int("file_total_parts")
		up.big, up.total = true, int(total)
	}
	return true, nil
}

// assemble takes an uploaded file (inputFile or inputFileBig) and checks its parts.
func (f *fakeTG) assemble(uid int64, file *tl.Object) ([]byte, error) {
	id, _ := file.Long("id")
	n, _ := file.Int("parts")
	k := fFileKey{uid, id}
	up := f.uploads[k]
	if up == nil || up.big != file.Is("inputFileBig") || (up.big && up.total != int(n)) || len(up.parts) != int(n) {
		return nil, rpcErr(400, "FILE_PARTS_INVALID")
	}
	var data []byte
	for i := range int(n) {
		p, ok := up.parts[i]
		if !ok || (i < int(n)-1 && len(p) != size512K) {
			return nil, rpcErr(400, fmt.Sprintf("FILE_PART_%d_MISSING", i))
		}
		data = append(data, p...)
	}
	delete(f.uploads, k)
	return data, nil
}

func (f *fakeTG) newPhoto(uid int64, data []byte) *fPhoto {
	id := f.id()
	p := &fPhoto{id: id, hash: id ^ 0x5bd1e995, ref: random(16), data: data, dc: phoneDC(f.users[uid].phone)}
	f.photos[id] = p
	return p
}

func (f *fakeTG) photoObj(p *fPhoto) *tl.Object {
	size := len(p.data)
	return tl.Obj("photo", tl.F("id", p.id), tl.F("access_hash", p.hash), tl.F("file_reference", p.ref),
		tl.F("date", now()), tl.F("dc_id", p.dc), tl.F("sizes", []tl.Value{
			tl.Obj("photoSize", tl.F("type", "x"), tl.F("w", 800), tl.F("h", 600), tl.F("size", size)),
			tl.Obj("photoSize", tl.F("type", "y"), tl.F("w", 1280), tl.F("h", 960), tl.F("size", size)),
		}))
}

func (f *fakeTG) docObj(d *fDoc) *tl.Object {
	return tl.Obj("document", tl.F("id", d.id), tl.F("access_hash", d.hash), tl.F("file_reference", d.ref),
		tl.F("date", now()), tl.F("mime_type", d.mime), tl.F("size", int64(len(d.data))), tl.F("dc_id", d.dc),
		tl.F("attributes", []tl.Value{tl.Obj("documentAttributeFilename", tl.F("file_name", d.name))}))
}

func (f *fakeTG) getFile(dc int, call *tl.Object) (any, error) {
	loc, _ := call.Obj("location")
	offset, _ := call.Long("offset")
	limit, _ := call.Int("limit")
	id, _ := loc.Long("id")
	hash, _ := loc.Long("access_hash")
	ref, _ := loc.Bytes("file_reference")
	f.gets = append(f.gets, fGet{dc: dc, file: id, offset: offset, limit: int(limit)})
	var (
		data []byte
		home int
	)
	switch {
	case loc.Is("inputPhotoFileLocation") && f.photos[id] != nil && f.photos[id].hash == hash:
		p := f.photos[id]
		if !bytes.Equal(p.ref, ref) {
			return nil, rpcErr(400, "FILE_REFERENCE_EXPIRED")
		}
		data, home = p.data, p.dc
	case loc.Is("inputDocumentFileLocation") && f.docs[id] != nil && f.docs[id].hash == hash:
		d := f.docs[id]
		if !bytes.Equal(d.ref, ref) {
			return nil, rpcErr(400, "FILE_REFERENCE_EXPIRED")
		}
		data, home = d.data, d.dc
	default:
		return nil, rpcErr(400, "FILE_ID_INVALID")
	}
	if home != dc {
		return nil, rpcErr(303, fmt.Sprintf("FILE_MIGRATE_%d", home))
	}
	if limit <= 0 || limit > 1<<20 || offset < 0 || offset%int64(limit) != 0 {
		return nil, rpcErr(400, "LIMIT_INVALID")
	}
	end := min(offset+int64(limit), int64(len(data)))
	chunk := []byte{}
	if offset < end {
		chunk = data[offset:end]
	}
	return tl.Obj("upload.file", tl.F("type", tl.Obj("storage.filePartial")), tl.F("mtime", 0),
		tl.F("bytes", chunk)), nil
}

// ---- peers and messages ----

func (f *fakeTG) box(uid int64) *fBox {
	b := f.boxes[uid]
	if b == nil {
		b = &fBox{readIn: map[fPeer]int{}, readOut: map[fPeer]int{}}
		f.boxes[uid] = b
	}
	return b
}

// peerOf resolves an InputPeer of uid.
func (f *fakeTG) peerOf(uid int64, in *tl.Object) (fPeer, error) {
	switch {
	case in == nil:
	case in.Is("inputPeerSelf"):
		return fPeer{tglite.PeerUser, uid}, nil
	case in.Is("inputPeerUser"):
		id, _ := in.Long("user_id")
		hash, _ := in.Long("access_hash")
		if u := f.users[id]; u != nil && u.hash == hash {
			return fPeer{tglite.PeerUser, id}, nil
		}
	case in.Is("inputPeerChat"):
		id, _ := in.Long("chat_id")
		if c := f.chats[id]; c != nil && slices.Contains(c.members, uid) {
			return fPeer{tglite.PeerChat, id}, nil
		}
	}
	return fPeer{}, errPeerInvalid
}

func peerObj(p fPeer) *tl.Object {
	if p.kind == tglite.PeerChat {
		return tl.Obj("peerChat", tl.F("chat_id", p.id))
	}
	return tl.Obj("peerUser", tl.F("user_id", p.id))
}

func (f *fakeTG) chatObj(c *fChat, viewer int64) *tl.Object {
	fields := []tl.Field{tl.F("id", c.id), tl.F("title", c.title), tl.F("photo", tl.Obj("chatPhotoEmpty")),
		tl.F("participants_count", len(c.members)), tl.F("date", c.date), tl.F("version", 1)}
	if c.creator == viewer {
		fields = append(fields, tl.F("creator", true))
	}
	if c.noforwards {
		fields = append(fields, tl.F("noforwards", true))
	}
	return tl.Obj("chat", fields...)
}

func (f *fakeTG) msgObj(m *fMsg) *tl.Object {
	fields := []tl.Field{tl.F("id", m.id), tl.F("peer_id", peerObj(m.peer)), tl.F("date", m.date)}
	if m.out {
		fields = append(fields, tl.F("out", true))
	}
	if m.peer.kind == tglite.PeerChat {
		fields = append(fields, tl.F("from_id", peerObj(fPeer{tglite.PeerUser, m.from})))
	}
	if m.action != nil {
		return tl.Obj("messageService", append(fields, tl.F("action", m.action))...)
	}
	fields = append(fields, tl.F("message", m.text))
	if m.replyTo != 0 {
		fields = append(fields, tl.F("reply_to", tl.Obj("messageReplyHeader", tl.F("reply_to_msg_id", m.replyTo))))
	}
	if m.media != nil {
		fields = append(fields, tl.F("media", m.media))
	}
	return tl.Obj("message", fields...)
}

// entities are the users and chats an answer to uid about msgs carries.
func (f *fakeTG) entities(uid int64, msgs []*fMsg) (users, chats []tl.Value) {
	seenU, seenC := map[int64]bool{}, map[int64]bool{}
	addU := func(id int64) {
		if u := f.users[id]; u != nil && !seenU[id] {
			seenU[id] = true
			users = append(users, f.userObj(u, uid))
		}
	}
	addU(uid)
	for _, m := range msgs {
		addU(m.from)
		if m.peer.kind == tglite.PeerUser {
			addU(m.peer.id)
		} else if c := f.chats[m.peer.id]; c != nil && !seenC[c.id] {
			seenC[c.id] = true
			chats = append(chats, f.chatObj(c, uid))
		}
	}
	return users, chats
}

func (f *fakeTG) messages(uid int64, msgs []*fMsg) *tl.Object {
	users, chats := f.entities(uid, msgs)
	list := make([]tl.Value, 0, len(msgs))
	for _, m := range msgs {
		list = append(list, f.msgObj(m))
	}
	return tl.Obj("messages.messages", tl.F("messages", list), tl.F("topics", []tl.Value{}), tl.F("chats", chats),
		tl.F("users", users))
}

// deliver puts a message from uid into every box of the chat; uid's copy comes back.
func (f *fakeTG) deliver(uid int64, to fPeer, text string, media, action *tl.Object, replyTo int, rid int64) *fMsg {
	date := now()
	add := func(owner int64, peer fPeer, out bool, reply int) *fMsg {
		b := f.box(owner)
		b.last++
		m := &fMsg{id: b.last, owner: owner, peer: peer, from: uid, out: out, date: date, text: text, media: media,
			action: action, replyTo: reply, randomID: rid}
		b.msgs = append(b.msgs, m)
		return m
	}
	mine := add(uid, to, true, replyTo)
	switch to.kind {
	case tglite.PeerUser:
		if to.id != uid {
			reply := 0
			for _, m := range f.box(uid).msgs {
				if m.id == replyTo && m.twin != nil {
					reply = m.twin.id
				}
			}
			mine.twin = add(to.id, fPeer{tglite.PeerUser, uid}, false, reply)
			mine.twin.twin = mine
		}
	case tglite.PeerChat:
		for _, member := range f.chats[to.id].members {
			if member != uid {
				add(member, to, false, 0)
			}
		}
	}
	f.pts++
	return mine
}

func (f *fakeTG) send(uid int64, call *tl.Object) (any, error) {
	in, _ := call.Obj("peer")
	to, err := f.peerOf(uid, in)
	if err != nil {
		return nil, err
	}
	rid, _ := call.Long("random_id")
	if f.randoms[uid] == nil {
		f.randoms[uid] = map[int64]bool{}
	}
	if rid == 0 || f.randoms[uid][rid] {
		return nil, rpcErr(400, "RANDOM_ID_DUPLICATE")
	}
	text, _ := call.Str("message")
	replyTo := 0
	if r, ok := call.Obj("reply_to"); ok {
		id, _ := r.Int("reply_to_msg_id")
		replyTo = int(id)
	}
	var media *tl.Object
	if call.Name == "messages.sendMedia" {
		in, _ := call.Obj("media")
		if media, err = f.media(uid, in); err != nil {
			return nil, err
		}
	} else if noPreview, _ := call.Bool("no_webpage"); !noPreview && strings.Contains(text, "https://") {
		_, link, _ := strings.Cut(text, "https://")
		media = webPageMedia("https://" + link)
	}
	f.randoms[uid][rid] = true
	m := f.deliver(uid, to, text, media, nil, replyTo, rid)
	if call.Name == "messages.sendMessage" {
		fields := []tl.Field{tl.F("out", true), tl.F("id", m.id), tl.F("pts", f.pts), tl.F("pts_count", 1),
			tl.F("date", m.date)}
		if media != nil {
			fields = append(fields, tl.F("media", media))
		}
		return tl.Obj("updateShortSentMessage", fields...), nil
	}
	users, chats := f.entities(uid, []*fMsg{m})
	return tl.Obj("updates", tl.F("updates", []tl.Value{
		tl.Obj("updateMessageID", tl.F("id", m.id), tl.F("random_id", rid)),
		tl.Obj("updateNewMessage", tl.F("message", f.msgObj(m)), tl.F("pts", f.pts), tl.F("pts_count", 1)),
	}), tl.F("users", users), tl.F("chats", chats), tl.F("date", m.date), tl.F("seq", 0)), nil
}

func webPageMedia(url string) *tl.Object {
	url = strings.Fields(url)[0]
	return tl.Obj("messageMediaWebPage", tl.F("webpage", tl.Obj("webPage", tl.F("id", int64(len(url))+1),
		tl.F("url", url), tl.F("display_url", strings.TrimPrefix(url, "https://")), tl.F("hash", 0),
		tl.F("type", "article"), tl.F("site_name", "Example"), tl.F("title", "Synthetic page"))))
}

// media turns an InputMedia into the message's media.
func (f *fakeTG) media(uid int64, in *tl.Object) (*tl.Object, error) {
	switch {
	case in.Is("inputMediaUploadedPhoto"):
		file, _ := in.Obj("file")
		data, err := f.assemble(uid, file)
		if err != nil {
			return nil, err
		}
		return tl.Obj("messageMediaPhoto", tl.F("photo", f.photoObj(f.newPhoto(uid, data)))), nil
	case in.Is("inputMediaPhotoExternal"):
		url, _ := in.Str("url")
		if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
			return nil, rpcErr(400, "MEDIA_INVALID")
		}
		if strings.Contains(url, "broken") {
			return nil, rpcErr(400, "WEBPAGE_CURL_FAILED")
		}
		data, err := syntheticPNG(320, 240)
		if err != nil {
			return nil, err
		}
		return tl.Obj("messageMediaPhoto", tl.F("photo", f.photoObj(f.newPhoto(uid, data)))), nil
	case in.Is("inputMediaUploadedDocument"):
		file, _ := in.Obj("file")
		data, err := f.assemble(uid, file)
		if err != nil {
			return nil, err
		}
		if force, _ := in.Bool("force_file"); !force {
			return nil, rpcErr(400, "MEDIA_INVALID")
		}
		mime, _ := in.Str("mime_type")
		name, _ := file.Str("name")
		id := f.id()
		d := &fDoc{id: id, hash: id ^ 0x2545f491, ref: random(16), data: data, mime: mime, name: name,
			dc: phoneDC(f.users[uid].phone)}
		f.docs[id] = d
		return tl.Obj("messageMediaDocument", tl.F("document", f.docObj(d))), nil
	case in.Is("inputMediaPhoto"):
		ip, _ := in.Obj("id")
		id, _ := ip.Long("id")
		hash, _ := ip.Long("access_hash")
		ref, _ := ip.Bytes("file_reference")
		p := f.photos[id]
		if p == nil || p.hash != hash {
			return nil, rpcErr(400, "MEDIA_INVALID")
		}
		if !bytes.Equal(p.ref, ref) {
			return nil, rpcErr(400, "FILE_REFERENCE_EXPIRED")
		}
		return tl.Obj("messageMediaPhoto", tl.F("photo", f.photoObj(p))), nil
	case in.Is("inputMediaWebPage"):
		url, _ := in.Str("url")
		return webPageMedia(url), nil
	}
	return nil, rpcErr(400, "MEDIA_INVALID")
}

func (f *fakeTG) dialogs(uid int64) any {
	b := f.box(uid)
	top := map[fPeer]*fMsg{}
	for _, m := range b.msgs {
		top[m.peer] = m
	}
	tops := make([]*fMsg, 0, len(top))
	for _, m := range top {
		tops = append(tops, m)
	}
	slices.SortFunc(tops, func(x, y *fMsg) int { return y.id - x.id })
	var dialogs, msgs []tl.Value
	for _, m := range tops {
		unread := 0
		for _, o := range b.msgs {
			if o.peer == m.peer && !o.out && o.id > b.readIn[m.peer] {
				unread++
			}
		}
		dialogs = append(dialogs, tl.Obj("dialog", tl.F("peer", peerObj(m.peer)), tl.F("top_message", m.id),
			tl.F("read_inbox_max_id", b.readIn[m.peer]), tl.F("read_outbox_max_id", b.readOut[m.peer]),
			tl.F("unread_count", unread), tl.F("unread_mentions_count", 0), tl.F("unread_reactions_count", 0),
			tl.F("unread_poll_votes_count", 0), tl.F("notify_settings", tl.Obj("peerNotifySettings"))))
		msgs = append(msgs, f.msgObj(m))
	}
	users, chats := f.entities(uid, tops)
	return tl.Obj("messages.dialogs", tl.F("dialogs", dialogs), tl.F("messages", msgs), tl.F("chats", chats),
		tl.F("users", users))
}

// list answers getHistory, search and searchGlobal: newest first, below offset_id, up to limit.
func (f *fakeTG) list(uid int64, call *tl.Object) (any, error) {
	var (
		peer fPeer
		all  = call.Name == "messages.searchGlobal"
	)
	if !all {
		in, _ := call.Obj("peer")
		p, err := f.peerOf(uid, in)
		if err != nil {
			return nil, err
		}
		peer = p
	}
	q, _ := call.Str("q")
	offset, _ := call.Int("offset_id")
	limit, _ := call.Int("limit")
	b := f.box(uid)
	var out []*fMsg
	for i := len(b.msgs) - 1; i >= 0 && len(out) < int(limit); i-- {
		m := b.msgs[i]
		if (!all && m.peer != peer) || (offset > 0 && m.id >= int(offset)) {
			continue
		}
		if call.Name != "messages.getHistory" && (q == "" || !strings.Contains(strings.ToLower(m.text), strings.ToLower(q))) {
			continue
		}
		out = append(out, m)
	}
	return f.messages(uid, out), nil
}

func (f *fakeTG) byID(uid int64, call *tl.Object) any {
	ids, _ := call.List("id")
	b := f.box(uid)
	var out []*fMsg
	var list []tl.Value
	for _, v := range ids {
		in, _ := v.(*tl.Object)
		id, _ := in.Int("id")
		var found *fMsg
		for _, m := range b.msgs {
			if m.id == int(id) {
				found = m
			}
		}
		if found == nil {
			list = append(list, tl.Obj("messageEmpty", tl.F("id", id)))
			continue
		}
		out = append(out, found)
		list = append(list, f.msgObj(found))
	}
	users, chats := f.entities(uid, out)
	return tl.Obj("messages.messages", tl.F("messages", list), tl.F("topics", []tl.Value{}), tl.F("chats", chats),
		tl.F("users", users))
}

func (f *fakeTG) readHistory(uid int64, call *tl.Object) (any, error) {
	in, _ := call.Obj("peer")
	peer, err := f.peerOf(uid, in)
	if err != nil {
		return nil, err
	}
	maxID, _ := call.Int("max_id")
	b := f.box(uid)
	b.readIn[peer] = max(b.readIn[peer], int(maxID))
	for _, m := range b.msgs {
		if m.peer == peer && !m.out && m.id <= int(maxID) && m.twin != nil {
			ob := f.box(m.twin.owner)
			back := fPeer{tglite.PeerUser, uid}
			ob.readOut[back] = max(ob.readOut[back], m.twin.id)
		}
	}
	f.pts++
	return tl.Obj("messages.affectedMessages", tl.F("pts", f.pts), tl.F("pts_count", 1)), nil
}

func (f *fakeTG) createChat(uid int64, call *tl.Object) (any, error) {
	users, _ := call.List("users")
	title, _ := call.Str("title")
	members := []int64{uid}
	var ids []int64
	for _, v := range users {
		in, _ := v.(*tl.Object)
		id, _ := in.Long("user_id")
		hash, _ := in.Long("access_hash")
		if u := f.users[id]; u == nil || u.hash != hash {
			return nil, rpcErr(400, "USER_ID_INVALID")
		}
		members = append(members, id)
		ids = append(ids, id)
	}
	c := &fChat{id: f.id(), title: title, creator: uid, members: members, date: now()}
	f.chats[c.id] = c
	m := f.deliver(uid, fPeer{tglite.PeerChat, c.id}, "", nil,
		tl.Obj("messageActionChatCreate", tl.F("title", title), tl.F("users", ids)), 0, 0)
	usersObj, chats := f.entities(uid, []*fMsg{m})
	return tl.Obj("messages.invitedUsers", tl.F("updates", tl.Obj("updates",
		tl.F("updates", []tl.Value{tl.Obj("updateNewMessage", tl.F("message", f.msgObj(m)), tl.F("pts", f.pts),
			tl.F("pts_count", 1))}),
		tl.F("users", usersObj), tl.F("chats", chats), tl.F("date", m.date), tl.F("seq", 0))),
		tl.F("missing_invitees", []tl.Value{})), nil
}

func (f *fakeTG) toggleNoForwards(uid int64, call *tl.Object) (any, error) {
	in, _ := call.Obj("peer")
	peer, err := f.peerOf(uid, in)
	if err != nil {
		return nil, errPeerInvalid
	}
	if peer.kind == tglite.PeerUser {
		return f.togglePrivate(uid, peer.id, call)
	}
	c := f.chats[peer.id]
	if c.creator != uid {
		return nil, rpcErr(400, "CHAT_ADMIN_REQUIRED")
	}
	c.noforwards, _ = call.Bool("enabled")
	return tl.Obj("updates", tl.F("updates", []tl.Value{}), tl.F("users", []tl.Value{}),
		tl.F("chats", []tl.Value{f.chatObj(c, uid)}), tl.F("date", now()), tl.F("seq", 0)), nil
}

// togglePrivate switches uid's side of the protection of the private chat with other. Turning it on without a
// request_msg_id asks the other side too (messageActionNoForwardsRequest); with one it accepts that request.
func (f *fakeTG) togglePrivate(uid, other int64, call *tl.Object) (any, error) {
	if uid == other || f.refusePrivate {
		return nil, errPeerInvalid
	}
	on, _ := call.Bool("enabled")
	req, accept := call.Int("request_msg_id")
	if accept && !slices.ContainsFunc(f.box(uid).msgs, func(m *fMsg) bool {
		return m.id == int(req) && m.from == other && m.action.Is("messageActionNoForwardsRequest")
	}) {
		return nil, rpcErr(400, "MESSAGE_ID_INVALID")
	}
	f.noFwd[[2]int64{uid, other}] = on
	action := tl.Obj("messageActionNoForwardsToggle", tl.F("prev_value", !on), tl.F("new_value", on))
	if on && !accept {
		action = tl.Obj("messageActionNoForwardsRequest", tl.F("prev_value", false), tl.F("new_value", true))
	}
	m := f.deliver(uid, fPeer{tglite.PeerUser, other}, "", nil, action, 0, 0)
	users, chats := f.entities(uid, []*fMsg{m})
	return tl.Obj("updates", tl.F("updates", []tl.Value{tl.Obj("updateNewMessage", tl.F("message", f.msgObj(m)),
		tl.F("pts", f.pts), tl.F("pts_count", 1))}), tl.F("users", users), tl.F("chats", chats), tl.F("date", m.date),
		tl.F("seq", 0)), nil
}

// getFullUser answers users.getFullUser with the private chat's protection, as uid sees it.
func (f *fakeTG) getFullUser(uid int64, call *tl.Object) (any, error) {
	in, _ := call.Obj("id")
	id := uid
	switch {
	case in.Is("inputUser"):
		id, _ = in.Long("user_id")
		hash, _ := in.Long("access_hash")
		if u := f.users[id]; u == nil || u.hash != hash {
			return nil, rpcErr(400, "USER_ID_INVALID")
		}
	case !in.Is("inputUserSelf"):
		return nil, rpcErr(400, "USER_ID_INVALID")
	}
	full := []tl.Field{tl.F("id", id), tl.F("settings", tl.Obj("peerSettings")),
		tl.F("notify_settings", tl.Obj("peerNotifySettings")), tl.F("common_chats_count", 0)}
	if id != uid && f.noFwd[[2]int64{uid, id}] {
		full = append(full, tl.F("noforwards_my_enabled", true))
	}
	if id != uid && f.noFwd[[2]int64{id, uid}] {
		full = append(full, tl.F("noforwards_peer_enabled", true))
	}
	return tl.Obj("users.userFull", tl.F("full_user", tl.Obj("userFull", full...)), tl.F("chats", []tl.Value{}),
		tl.F("users", []tl.Value{f.userObj(f.users[id], uid)})), nil
}

func (f *fakeTG) deleteChat(uid int64, call *tl.Object) (any, error) {
	id, _ := call.Long("chat_id")
	c := f.chats[id]
	if c == nil {
		return nil, rpcErr(400, "CHAT_ID_INVALID")
	}
	if c.creator != uid {
		return nil, rpcErr(400, "CHAT_ADMIN_REQUIRED")
	}
	delete(f.chats, id)
	for _, member := range c.members {
		b := f.box(member)
		b.msgs = slices.DeleteFunc(b.msgs, func(m *fMsg) bool { return m.peer == fPeer{tglite.PeerChat, id} })
	}
	return true, nil
}

// ---- what the tests read ----

// count is how many times a method was called (by user, when user ≠ 0).
func (f *fakeTG) count(method string, user int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.method == method && (user == 0 || c.user == user) {
			n++
		}
	}
	return n
}

func (f *fakeTG) userByPhone(phone string) *fUser {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byPhone[phone]
}

// testDCShift is how a test DC numbers itself in the key exchange (dc_id + 10000), as Telegram's test DCs and
// pkg/tglite under tglite.Test do.
const testDCShift = 10000
