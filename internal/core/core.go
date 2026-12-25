// Package core is the module's logic: the login steps of the hub's setup form, a live Telegram client per person
// started on demand, the person's chats, messages, media, drafts and sends, and the erasure of a person or a family.
//
// Each person reaches only their own Telegram: everything is keyed by the verified identity of the request (account
// and person), never by a parameter. What is kept in memory only: the pending login (its client, the phone number
// and the sent code), the live clients, the chat list, the drafts with their attachments. What is stored: the
// person's data key wrapped by the KEK, their MTProto session, their account's id and name and their peer cache (the
// access hashes of the users and chats they met), all three sealed with the data key, and the state of the
// connection. The cloud password exists in clear only for the one request that checks it.
//
// A person has at most one Telegram client in the process at a time: a pending login's, the live one, or one that
// logs a stored session out. A new client of a person starts only after the previous one stopped, so two clients
// never share a session (Telegram ends a session it sees used from two places at once, AUTH_KEY_DUPLICATED).
package core

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // the image has no zoneinfo: times are shown in Europe/Warsaw

	"github.com/devXpro/family-hub/pkg/contract/sealed"
	"go.uber.org/zap"
	"golang.org/x/time/rate"

	"github.com/devXpro/telegram/internal/store"
	"github.com/devXpro/telegram/internal/tgclient"
	"github.com/devXpro/telegram/internal/vault"
	"github.com/devXpro/telegram/pkg/tglite"
)

// Defaults of a Service.
const (
	DefaultLoginTTL     = 10 * time.Minute // a pending login lives this long after its code was sent
	DefaultIdleStop     = 5 * time.Minute  // a client stops after this long without a call
	DefaultDraftTTL     = 30 * time.Minute // a draft lives this long
	DefaultKeyRotate    = time.Hour        // the sealing key is replaced this often
	DefaultKeyGrace     = 15 * time.Minute // the previous sealing key still opens values this long
	DefaultSendsPerHour = 10               // sends per person per hour, against loops

	DefaultReactionsPerHour = 30 // reactions set or taken away per person per hour, against loops

	// Login guards, in memory: an hour is the last 60 minutes. A code request Telegram never gets is not counted; one
	// it refuses (no code went out) counts only for the person; a flood wait counts everywhere.
	DefaultCodesPerHour    = 5  // login codes asked per person per hour
	DefaultCodesPerAccount = 10 // login codes asked by the people of one account (a family) per hour
	DefaultCodesPerNumber  = 3  // login codes asked for one number per hour, whoever asks (kept as a SHA-256)
	DefaultCodesPerModule  = 20 // login codes the whole module asks per hour: every family shares one api_id
	DefaultWrongCodes      = 5  // wrong codes one pending login takes: the fifth ends it (code_expired)
	// DefaultPasswordsPerHour is the cloud password tries per person per hour (too_many_passwords after them).
	DefaultPasswordsPerHour = 5

	// DefaultMaxClients bounds the people whose Telegram clients run at once (a pending login's counts: the module
	// asks at most DefaultCodesPerModule codes an hour); a new one stops the least recently used idle client of
	// someone else, or is refused when every client is busy.
	DefaultMaxClients = 32
	// DefaultReadEvery and DefaultReadBurst pace a person's reads (chat list pages, history, search, messages by
	// id): about one a second, a few at once.
	DefaultReadEvery = time.Second
	DefaultReadBurst = 5
	// DefaultSendGap is the least time between two sends of a person into one chat.
	DefaultSendGap = time.Second
	// DefaultMaxMediaCalls bounds the telegram_media calls the whole module runs at once: each holds an image of up
	// to 5 MiB, then its base64 in the answer.
	DefaultMaxMediaCalls = 4

	// ModuleID is the manifest's id, used for the sealed fields' label when HUB_MODULE_ID is not set.
	ModuleID = "telegram"

	sweepEvery    = 30 * time.Second
	callTimeout   = 30 * time.Second // one tool call's Telegram requests
	fileTimeout   = 2 * time.Minute  // a tool call that downloads or uploads a file
	startTimeout  = 30 * time.Second // a client start
	logoutTimeout = 15 * time.Second // a log out while a person is erased
	maxDrafts     = 20               // drafts kept per person; the oldest goes first
	maxFileDrafts = 3                // drafts with an inline file kept per person; the oldest goes first
)

// Caller is the person a request is for: only ever the verified identity of the request.
type Caller struct{ Acc, Sub string }

// Error is a refusal the assistant passes on to the person: a stable code and the words to say.
type Error struct {
	Code  string
	Words string
}

func (e *Error) Error() string { return e.Code + ": " + e.Words }

// ErrInvalid is a setup request the module refuses whole (HTTP 400): an unknown key, keys of two steps, a value
// that is not of its field's form.
var ErrInvalid = errors.New("invalid setup request")

// Config is what a Service needs.
type Config struct {
	Store store.Store
	KEK   []byte
	// Dialer starts Telegram clients. Nil when the hub gave the module no Telegram app (TG_API_ID, TG_API_HASH): the
	// module then runs and answers the hub, and every login or tool call says Telegram is not set up.
	Dialer tgclient.Dialer
	Log    *zap.Logger
	// Module is the module's id at the hub ($HUB_MODULE_ID; ModuleID when empty): part of every sealed field's label.
	Module string
	// Issuer is the hub's URL ($HUB_ISSUER), for the "connect again" link in answers.
	Issuer string
	Now    func() time.Time
	// NewSealKey makes a sealing key (sealed.NewKeyPair when nil).
	NewSealKey func() (*sealed.KeyPair, error)

	// Zero values take the defaults.
	LoginTTL, IdleStop, DraftTTL, KeyRotate, KeyGrace           time.Duration
	SendsPerHour, CodesPerHour, CodesPerAccount, CodesPerNumber int
	ReactionsPerHour                                            int
	CodesPerModule, WrongCodes, PasswordsPerHour                int
	MaxClients, ReadBurst, MaxMediaCalls                        int
	ReadEvery, SendGap                                          time.Duration
}

// Service is the module's logic.
type Service struct {
	cfg    Config
	st     store.Store
	log    *zap.Logger
	now    func() time.Time
	keys   *keyRing
	warsaw *time.Location

	mu     sync.Mutex
	people map[Caller]*person

	// media holds a slot per telegram_media call that runs (MaxMediaCalls).
	media chan struct{}

	// guard counts the login codes the module asked for in the last hour: all of them, per account, and per number
	// by the SHA-256 of the number in international form (the number itself is not kept).
	guard     sync.Mutex
	codes     []time.Time
	byAccount map[string][]time.Time
	byNumber  map[[sha256.Size]byte][]time.Time
}

// person is what the module holds in memory for one person. Lock order: Service.mu, then person.mu.
type person struct {
	setup sync.Mutex // one setup change at a time: a login step, a disconnect, an erasure
	start sync.Mutex // one client start at a time (registry.go)

	mu        sync.Mutex
	login     *pending
	live      *live
	drafts    map[string]*draft
	sends     []time.Time // sends of the last hour
	reactions []time.Time // reactions of the last hour
	codes     []time.Time // login codes asked in the last hour
	passwords []time.Time // cloud password tries of the last hour
	// fail is why the last Telegram call failed, "" after one that worked: for the status.
	fail string
	// conn is the person's last client: it runs, or it stops, until its Done is closed; dialing is set while a client
	// starts. See registry.go.
	conn    tgclient.Conn
	dialing bool
	// sentAt is when the person last sent into each chat (DefaultSendGap).
	sentAt map[tglite.Peer]time.Time

	// reads paces the person's reads; files lets one download or upload run at a time.
	reads *rate.Limiter
	files chan struct{}
}

// New returns a Service.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil || len(cfg.KEK) != vault.KeySize {
		return nil, errors.New("core: a store and a 32-byte KEK are required")
	}
	if cfg.Log == nil {
		cfg.Log = zap.NewNop()
	}
	if cfg.Module == "" {
		cfg.Module = ModuleID
	}
	cfg.Issuer = strings.TrimRight(cfg.Issuer, "/")
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.NewSealKey == nil {
		cfg.NewSealKey = sealed.NewKeyPair
	}
	durations := []struct {
		v   *time.Duration
		def time.Duration
	}{
		{&cfg.LoginTTL, DefaultLoginTTL}, {&cfg.IdleStop, DefaultIdleStop}, {&cfg.DraftTTL, DefaultDraftTTL},
		{&cfg.KeyRotate, DefaultKeyRotate}, {&cfg.KeyGrace, DefaultKeyGrace}, {&cfg.ReadEvery, DefaultReadEvery},
		{&cfg.SendGap, DefaultSendGap},
	}
	for _, d := range durations {
		if *d.v <= 0 {
			*d.v = d.def
		}
	}
	counts := []struct {
		v   *int
		def int
	}{
		{&cfg.SendsPerHour, DefaultSendsPerHour}, {&cfg.CodesPerHour, DefaultCodesPerHour},
		{&cfg.CodesPerAccount, DefaultCodesPerAccount}, {&cfg.CodesPerNumber, DefaultCodesPerNumber},
		{&cfg.CodesPerModule, DefaultCodesPerModule}, {&cfg.WrongCodes, DefaultWrongCodes},
		{&cfg.PasswordsPerHour, DefaultPasswordsPerHour}, {&cfg.MaxClients, DefaultMaxClients},
		{&cfg.ReadBurst, DefaultReadBurst}, {&cfg.MaxMediaCalls, DefaultMaxMediaCalls},
		{&cfg.ReactionsPerHour, DefaultReactionsPerHour},
	}
	for _, n := range counts {
		if *n.v <= 0 {
			*n.v = n.def
		}
	}
	warsaw, err := time.LoadLocation("Europe/Warsaw")
	if err != nil {
		return nil, err
	}
	s := &Service{cfg: cfg, st: cfg.Store, log: cfg.Log, now: cfg.Now, warsaw: warsaw, people: map[Caller]*person{},
		byAccount: map[string][]time.Time{}, byNumber: map[[sha256.Size]byte][]time.Time{},
		media: make(chan struct{}, cfg.MaxMediaCalls)}
	s.keys = &keyRing{gen: cfg.NewSealKey, now: cfg.Now, rotate: cfg.KeyRotate, grace: cfg.KeyGrace}
	return s, nil
}

// Configured reports whether the module has a Telegram app (TG_API_ID, TG_API_HASH).
func (s *Service) Configured() bool { return s.cfg.Dialer != nil }

// person returns the in-memory record of c, made on first use.
func (s *Service) person(c Caller) *person {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.people[c]
	if !ok {
		p = &person{drafts: map[string]*draft{}, sentAt: map[tglite.Peer]time.Time{},
			reads: rate.NewLimiter(rate.Every(s.cfg.ReadEvery), s.cfg.ReadBurst), files: make(chan struct{}, 1)}
		s.people[c] = p
	}
	return p
}

// peek returns the in-memory record of c, nil when there is none.
func (s *Service) peek(c Caller) *person {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.people[c]
}

// Healthy checks the store.
func (s *Service) Healthy(ctx context.Context) error { return s.st.Ping(ctx) }

// Usage is the bytes the store keeps for each account and the bytes of no account (store.Store.Usage).
func (s *Service) Usage(ctx context.Context) (map[string]int64, int64, error) { return s.st.Usage(ctx) }

// connectURL is where a person connects their Telegram.
func (s *Service) connectURL() string {
	if s.cfg.Issuer == "" {
		return "the Family Hub's Services page"
	}
	return s.cfg.Issuer + "/connect"
}

// Run sweeps until ctx ends, then stops every client.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.Close()
			return
		case <-t.C:
			s.Sweep()
		}
	}
}

// Sweep ends what outlived its time: pending logins, idle clients, old drafts and guard entries, and replaces the
// sealing key when it is due.
func (s *Service) Sweep() {
	now := s.now()
	if _, err := s.keys.current(); err != nil {
		s.log.Error("the sealing key cannot be made", zap.Error(err))
	}
	var stop []func()
	s.mu.Lock()
	for _, p := range s.people {
		p.mu.Lock()
		if p.login != nil && !now.Before(p.login.expires) {
			stop = append(stop, p.login.conn.Close)
			p.login = nil
		}
		if l := p.live; l != nil && (l.dead() || l.inUse == 0 && now.Sub(l.last) >= s.cfg.IdleStop) {
			stop = append(stop, l.conn.Close)
			p.live = nil
		}
		for id, d := range p.drafts {
			if now.Sub(d.made) >= s.cfg.DraftTTL {
				delete(p.drafts, id)
			}
		}
		p.sends = recent(p.sends, now)
		p.reactions = recent(p.reactions, now)
		p.codes = recent(p.codes, now)
		p.passwords = recent(p.passwords, now)
		for peer, at := range p.sentAt { // on the real clock, as sendTurn
			if time.Since(at) >= time.Minute {
				delete(p.sentAt, peer)
			}
		}
		p.mu.Unlock()
	}
	s.mu.Unlock()
	s.guard.Lock()
	s.codes = recent(s.codes, now)
	for acc, ts := range s.byAccount {
		keep(s.byAccount, acc, recent(ts, now))
	}
	for num, ts := range s.byNumber {
		keep(s.byNumber, num, recent(ts, now))
	}
	s.guard.Unlock()
	closeAll(stop)
}

// Close stops every client and drops every pending login.
func (s *Service) Close() {
	var stop []func()
	s.mu.Lock()
	for _, p := range s.people {
		p.mu.Lock()
		if p.login != nil {
			stop = append(stop, p.login.conn.Close)
			p.login = nil
		}
		if p.live != nil {
			stop = append(stop, p.live.conn.Close)
			p.live = nil
		}
		p.mu.Unlock()
	}
	s.mu.Unlock()
	closeAll(stop)
}

// closeAll runs the closers in parallel and waits for them.
func closeAll(stop []func()) {
	var wg sync.WaitGroup
	for _, f := range stop {
		wg.Go(f)
	}
	wg.Wait()
}

// recent keeps the times of the last hour.
func recent(ts []time.Time, now time.Time) []time.Time {
	return slices.DeleteFunc(ts, func(t time.Time) bool { return now.Sub(t) >= time.Hour })
}

// forget drops one time t from ts: a count given back.
func forget(ts []time.Time, t time.Time) []time.Time {
	if i := slices.IndexFunc(ts, t.Equal); i >= 0 {
		return slices.Delete(ts, i, i+1)
	}
	return ts
}

// keep stores the times of key in m, and drops the key when there are none.
func keep[K comparable](m map[K][]time.Time, key K, ts []time.Time) {
	if len(ts) == 0 {
		delete(m, key)
		return
	}
	m[key] = ts
}
