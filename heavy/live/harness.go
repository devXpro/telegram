package live

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/devXpro/telegram/pkg/tglite"
)

// Target is where the clients connect. The zero DCs are Telegram's own test DCs (tglite.SeedDCs(tglite.Test)); a
// loopback test server gives its addresses and key. Nothing else is accepted (checkClientConfig).
type Target struct {
	DCs        []tglite.DCOption
	PublicKeys []*rsa.PublicKey
	// Pace is the pause before each request the harness makes, so a run stays far from Telegram's limits.
	Pace time.Duration
	// SearchTries and SearchWait bound the wait for Telegram's search index: a search that finds nothing is asked
	// again up to SearchTries times, SearchWait apart.
	SearchTries int
	SearchWait  time.Duration
	// StepTimeout bounds one step.
	StepTimeout time.Duration
	// Backoff paces the clients' reconnects and repeats; zero: tglite's defaults.
	Backoff tglite.Backoff
}

// TelegramTestDCs is Telegram's test DCs, gently paced.
func TelegramTestDCs() Target {
	return Target{Pace: time.Second, SearchTries: 6, SearchWait: 5 * time.Second, StepTimeout: 5 * time.Minute}
}

// device is how the harness's sessions show in the test accounts' lists of sessions.
var device = tglite.Device{Model: "tglite L0 harness", System: "test", AppVersion: "l0", LangCode: "en"}

// Result is a step's outcome.
type Result string

// Step outcomes.
const (
	Pass   Result = "PASS"
	Warn   Result = "WARN" // passed, with something to look at
	Skip   Result = "SKIP"
	Fail   Result = "FAIL"
	NotRun Result = "NOT RUN" // after an earlier failure
)

// StepResult is one line of the report.
type StepResult struct {
	ID, Name string
	Result   Result
	Took     time.Duration
	Note     string
}

// step is one subtest of the run.
type step struct {
	id, name string
	// always marks the cleanup: it runs after a failure too.
	always bool
	run    func(ctx context.Context) (note string, err error)
}

// skipError skips a step; warnError passes it with a warning.
type (
	skipError struct{ why string }
	warnError struct{ why string }
)

func (e skipError) Error() string { return e.why }
func (e warnError) Error() string { return e.why }

func skipf(format string, args ...any) error { return skipError{fmt.Sprintf(format, args...)} }
func warnf(format string, args ...any) error { return warnError{fmt.Sprintf(format, args...)} }

// Harness runs every flow of pkg/tglite with two test accounts, A and B.
type Harness struct {
	cfg    Config
	target Target
	out    io.Writer
	log    *zap.Logger
	// marker is this run's tag: every message the run sends carries it, and searches look for it.
	marker string

	a, b *account

	mu      sync.Mutex
	results []StepResult

	state
}

// New checks cfg and target and returns a harness that reports to out and gives the clients log (nil: none).
func New(cfg Config, target Target, out io.Writer, log *zap.Logger) (*Harness, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if log == nil {
		log = zap.NewNop()
	}
	if target.StepTimeout <= 0 {
		target.StepTimeout = 5 * time.Minute
	}
	if target.SearchTries <= 0 {
		target.SearchTries = 1
	}
	tag := make([]byte, 4)
	if _, err := rand.Read(tag); err != nil {
		return nil, err
	}
	h := &Harness{cfg: cfg, target: target, out: out, log: log, marker: "tgliteL0r" + hex.EncodeToString(tag)}
	h.a = &account{name: "A", first: "Synthetic Alpha", phone: cfg.PhoneA,
		store: fileStore{path: filepath.Join(cfg.Dir, sessionA)}}
	h.b = &account{name: "B", first: "Synthetic Beta", phone: cfg.PhoneB,
		store: fileStore{path: filepath.Join(cfg.Dir, sessionB)}}
	h.init()
	// A probe that the guard holds for this target before any step.
	if _, err := h.clientConfig(h.a.store); err != nil {
		return nil, err
	}
	return h, nil
}

// Results returns the report so far.
func (h *Harness) Results() []StepResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]StepResult(nil), h.results...)
}

// Run runs the steps as subtests of t, stops at the first failure, and always runs the cleanup.
func (h *Harness) Run(t *testing.T) {
	t.Cleanup(h.Close)
	h.Play(func(id, name string, body func() StepResult) bool {
		return t.Run(id+" "+name, func(t *testing.T) {
			switch r := body(); r.Result {
			case Skip:
				t.Skip(r.Note)
			case Fail:
				t.Fatal(r.Note)
			}
		})
	})
}

// Play runs the steps through each (a subtest runner in Run) and stops at the first failure; the cleanup always runs.
// each returns false for a failed step.
func (h *Harness) Play(each func(id, name string, body func() StepResult) bool) {
	where := "Telegram's TEST DCs"
	if len(h.target.DCs) > 0 {
		where = "a loopback server"
	}
	h.printf("L0: pkg/tglite against %s (env %s, test DC %d), run %s\n", where, tglite.Test, h.cfg.DC, h.marker)
	if h.cfg.RandomPhones {
		h.printf("note: random test phones; Telegram may no longer provision them (README, 'Test accounts')\n")
	}
	h.printf("%-5s %-62s %-7s %9s  %s\n", "STEP", "WHAT", "RESULT", "TIME", "NOTE")
	failed := false
	for _, s := range h.steps() {
		if failed && !s.always {
			h.record(StepResult{ID: s.id, Name: s.name, Result: NotRun})
			continue
		}
		if !each(s.id, s.name, func() StepResult { return h.runStep(s) }) && !s.always {
			failed = true
		}
	}
	h.printf("%s\n", h.summary())
}

// Close stops the clients; their sessions stay in the scratch directory.
func (h *Harness) Close() {
	h.a.halt()
	h.b.halt()
}

// runStep runs one step and reports it.
func (h *Harness) runStep(s step) StepResult {
	ctx, cancel := context.WithTimeout(context.Background(), h.target.StepTimeout)
	defer cancel()
	start := time.Now()
	note, err := s.run(ctx)
	r := StepResult{ID: s.id, Name: s.name, Result: Pass, Took: time.Since(start), Note: note}
	var (
		sk skipError
		wa warnError
	)
	switch {
	case err == nil:
	case errors.As(err, &sk):
		r.Result, r.Note = Skip, sk.why
	case errors.As(err, &wa):
		r.Result, r.Note = Warn, joinNote(note, wa.why)
	default:
		r.Result, r.Note = Fail, err.Error()
	}
	h.record(r)
	return r
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// record adds a line to the report and prints it.
func (h *Harness) record(r StepResult) {
	h.mu.Lock()
	h.results = append(h.results, r)
	h.mu.Unlock()
	took := ""
	if r.Result != NotRun {
		took = fmt.Sprintf("%.2fs", r.Took.Seconds())
	}
	h.printf("%-5s %-62s %-7s %9s  %s\n", r.ID, r.Name, r.Result, took, oneLine(r.Note))
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func (h *Harness) printf(format string, args ...any) {
	if h.out != nil {
		_, _ = fmt.Fprintf(h.out, format, args...)
	}
}

// summary counts the outcomes.
func (h *Harness) summary() string {
	n := map[Result]int{}
	for _, r := range h.Results() {
		n[r.Result]++
	}
	return fmt.Sprintf("L0 done: %d PASS, %d WARN, %d SKIP, %d FAIL, %d NOT RUN",
		n[Pass], n[Warn], n[Skip], n[Fail], n[NotRun])
}

// pace waits Target.Pace before a request.
func (h *Harness) pace(ctx context.Context) error {
	if h.target.Pace <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(h.target.Pace)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// clientConfig is the configuration of every client the harness makes: Env Test, always, and the guard on top.
func (h *Harness) clientConfig(store tglite.SessionStore) (tglite.Config, error) {
	c := tglite.Config{
		AppID:      h.cfg.APIID,
		AppHash:    h.cfg.APIHash,
		Device:     device,
		Env:        tglite.Test,
		Store:      store,
		Logger:     h.log,
		DCs:        h.target.DCs,
		PublicKeys: h.target.PublicKeys,
		Backoff:    h.target.Backoff,
	}
	return c, checkClientConfig(c)
}

// account is one test account and its running client.
type account struct {
	name, first, phone string
	store              fileStore

	client *tglite.Client
	msgr   *tglite.Messenger
	self   tglite.Self
	stop   func() error
}

// start makes the account's client and runs it until halt.
func (h *Harness) start(acc *account) error {
	if acc.client != nil {
		return nil
	}
	cfg, err := h.clientConfig(acc.store)
	if err != nil {
		return err
	}
	cl, err := tglite.New(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- cl.Run(ctx, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return nil
		})
	}()
	select {
	case <-started:
	case err := <-done:
		cancel()
		return fmt.Errorf("account %s: the client did not start: %w", acc.name, err)
	}
	var once sync.Once
	var runErr error
	acc.stop = func() error {
		once.Do(func() {
			cancel()
			runErr = <-done
		})
		return runErr
	}
	acc.client = cl
	acc.msgr = cl.Messenger(tglite.NewPeers(nil))
	return nil
}

// halt stops the account's client; the session stays in the store.
func (acc *account) halt() {
	if acc.stop != nil {
		_ = acc.stop()
	}
	acc.client, acc.msgr, acc.stop = nil, nil, nil
}
