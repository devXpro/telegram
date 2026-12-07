package tglite

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/rpc"
	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"
)

// dcs lists the DCs requests went to, in order.
func dcs(reqs []sentReq) []int {
	out := make([]int, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, r.dc)
	}
	return out
}

// byDC answers with the error of the request's DC, echo where there is none.
func byDC(errs map[int]error) func(context.Context, *fakeConn, bin.Encoder, bin.Decoder) error {
	return func(_ context.Context, fc *fakeConn, in bin.Encoder, out bin.Decoder) error {
		if err := errs[fc.dc]; err != nil {
			return err
		}
		return echo(in, out)
	}
}

func TestMigrateHome(t *testing.T) {
	ctx := testCtx(t)
	for _, typ := range []string{"PHONE_MIGRATE", "USER_MIGRATE", "NETWORK_MIGRATE"} {
		t.Run(typ, func(t *testing.T) {
			fn := newFakeNet()
			fn.answer = byDC(map[int]error{2: tgerr.New(303, typ+"_4")})
			store := &MemoryStore{}
			tc := newTestClient(t, fn, store, Config{})
			tc.start(t)

			n, err := tc.call(ctx, 1)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)
			require.Equal(t, []int{2, 4}, dcs(fn.requests()))
			// The new home DC is saved before the request is repeated there.
			s, err := store.Load(ctx)
			require.NoError(t, err)
			require.Equal(t, 4, s.HomeDC)
			require.Equal(t, 4, tc.Session().HomeDC)

			_, err = tc.call(ctx, 2)
			require.NoError(t, err)
			require.Equal(t, []int{2, 4, 4}, dcs(fn.requests()))
		})
	}
}

func TestMigrateHomeLoggedIn(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = byDC(map[int]error{2: tgerr.New(303, "USER_MIGRATE_4")})
	store := NewMemoryStore(Session{HomeDC: 2, UserID: 77, DCs: map[int]DCAuth{2: dcAuthOf(testKey(2), testSalt)}})
	tc := newTestClient(t, fn, store, Config{})
	tc.start(t)

	// The authorization lives on DC 2: moving needs an export and import first (phase B).
	_, err := tc.call(ctx, 1)
	require.True(t, tgerr.Is(err, "USER_MIGRATE"))
	require.Equal(t, []int{2}, dcs(fn.requests()))
	require.Equal(t, 2, tc.Session().HomeDC)
}

func TestMigrateHomeOnlyForHomeRequests(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = byDC(map[int]error{3: tgerr.New(303, "NETWORK_MIGRATE_5")})
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	_, err := tc.callReq(ctx, 1, 3, false)
	require.True(t, tgerr.Is(err, "NETWORK_MIGRATE"))
	require.Equal(t, []int{3}, dcs(fn.requests()))
	require.Equal(t, 2, tc.Session().HomeDC)
}

func TestMigrateFile(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = byDC(map[int]error{2: tgerr.New(303, "FILE_MIGRATE_3")})
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	n, err := tc.call(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.Equal(t, []int{2, 3}, dcs(fn.requests()))
	require.Equal(t, 2, tc.Session().HomeDC, "a file's DC is not the home DC")
}

func TestMigrateHopsBounded(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	// Every DC sends the request on to the next one.
	fn.answer = func(_ context.Context, fc *fakeConn, _ bin.Encoder, _ bin.Decoder) error {
		return tgerr.New(303, fmt.Sprintf("PHONE_MIGRATE_%d", fc.dc+1))
	}
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	_, err := tc.call(ctx, 1)
	require.True(t, tgerr.Is(err, "PHONE_MIGRATE"))
	require.Equal(t, []int{2, 3, 4, 5}, dcs(fn.requests()))
}

func TestFloodWait(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits Limits
		once   bool
		errs   []error
		waits  []time.Duration
		wait   time.Duration // of the *FloodWaitError, 0 for success
	}{
		{name: "waited once", errs: []error{tgerr.New(420, "FLOOD_WAIT_5")}, waits: []time.Duration{5 * time.Second}},
		{name: "premium", errs: []error{tgerr.New(420, "FLOOD_PREMIUM_WAIT_7")}, waits: []time.Duration{7 * time.Second}},
		{name: "slow mode", errs: []error{tgerr.New(420, "SLOWMODE_WAIT_2")}, waits: []time.Duration{2 * time.Second}},
		{name: "at the cap", errs: []error{tgerr.New(420, "FLOOD_WAIT_30")}, waits: []time.Duration{30 * time.Second}},
		{name: "over the cap", errs: []error{tgerr.New(420, "FLOOD_WAIT_31")}, wait: 31 * time.Second},
		{
			name: "twice", errs: []error{tgerr.New(420, "FLOOD_WAIT_5"), tgerr.New(420, "FLOOD_WAIT_6")},
			waits: []time.Duration{5 * time.Second}, wait: 6 * time.Second,
		},
		{
			name: "own cap", limits: Limits{MaxFloodWait: 10 * time.Second},
			errs: []error{tgerr.New(420, "FLOOD_WAIT_11")}, wait: 11 * time.Second,
		},
		{
			name: "never wait", limits: Limits{MaxFloodWait: -1},
			errs: []error{tgerr.New(420, "FLOOD_WAIT_1")}, wait: time.Second,
		},
		{name: "at most once", once: true, errs: []error{tgerr.New(420, "FLOOD_WAIT_1")}, wait: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testCtx(t)
			fn := newFakeNet()
			fn.script(tc.errs...)
			c := newTestClient(t, fn, nil, Config{Limits: tc.limits})
			c.start(t)

			_, err := c.callReq(ctx, 1, 0, tc.once)
			if tc.wait == 0 {
				require.NoError(t, err)
			} else {
				var fw *FloodWaitError
				require.ErrorAs(t, err, &fw)
				require.Equal(t, tc.wait, fw.Wait)
				require.Same(t, tc.errs[len(tc.waits)], fw.Err)
			}
			require.Equal(t, tc.waits, nilIfEmpty(c.waits.all()))
			require.Equal(t, int64(len(tc.waits)), c.Stats().FloodWaits)
		})
	}
}

func nilIfEmpty(d []time.Duration) []time.Duration {
	if len(d) == 0 {
		return nil
	}
	return d
}

func TestFloodWaitCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(testCtx(t))
	fn := newFakeNet()
	fn.script(tgerr.New(420, "FLOOD_WAIT_20"))
	tc := newTestClient(t, fn, nil, Config{})
	tc.wait = func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctxErr(ctx)
	}
	tc.start(t)

	_, err := tc.call(ctx, 1)
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, fn.requests(), 1)
}

func TestSessionRevoked(t *testing.T) {
	for _, typ := range []string{
		"AUTH_KEY_UNREGISTERED", "AUTH_KEY_INVALID", "SESSION_REVOKED", "SESSION_EXPIRED",
		"USER_DEACTIVATED", "USER_DEACTIVATED_BAN",
	} {
		t.Run(typ, func(t *testing.T) {
			ctx := testCtx(t)
			fn := newFakeNet()
			fn.script(tgerr.New(401, typ))
			tc := newTestClient(t, fn, nil, Config{})
			tc.start(t)

			_, err := tc.call(ctx, 1)
			require.ErrorIs(t, err, ErrSessionRevoked)
			require.NotErrorIs(t, err, ErrAuthKeyDuplicated)
			require.True(t, tgerr.Is(err, typ))
			require.Len(t, fn.requests(), 1, "not repeated")
		})
	}
}

func TestAuthKeyDuplicated(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.script(tgerr.New(406, "AUTH_KEY_DUPLICATED"))
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	_, err := tc.call(ctx, 1)
	require.ErrorIs(t, err, ErrSessionRevoked)
	require.ErrorIs(t, err, ErrAuthKeyDuplicated)
	require.Len(t, fn.requests(), 1)
}

func TestFileReference(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.script(tgerr.New(400, "FILE_REFERENCE_EXPIRED"))
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	_, err := tc.call(ctx, 1)
	var fr *FileReferenceError
	require.ErrorAs(t, err, &fr)
	require.Equal(t, "FILE_REFERENCE_EXPIRED", fr.Err.Type)
	require.Len(t, fn.requests(), 1)
}

func TestRetries(t *testing.T) {
	internal := tgerr.New(500, "INTERNAL_SERVER_ERROR")
	timeout := tgerr.New(-503, "Timeout")
	lost := fmt.Errorf("engine forcibly closed: %w: %w", rpc.ErrResultLost, context.Canceled)
	closedEngine := fmt.Errorf("send: %w", rpc.ErrEngineClosed)
	for _, tc := range []struct {
		name     string
		once     bool
		errs     []error
		requests int
		fail     error // nil: success
	}{
		{name: "5xx then ok", errs: []error{internal, internal}, requests: 3},
		{name: "5xx exhausted", errs: []error{internal, internal, internal}, requests: 3, fail: internal},
		{name: "-503 then ok", errs: []error{timeout}, requests: 2},
		{name: "-503 exhausted", errs: []error{timeout, timeout, timeout}, requests: 3, fail: timeout},
		{name: "broken connection", errs: []error{closedEngine}, requests: 2},
		{name: "result lost", errs: []error{lost}, requests: 2},
		{name: "once: 5xx", once: true, errs: []error{internal}, requests: 1, fail: internal},
		{name: "once: broken connection", once: true, errs: []error{closedEngine}, requests: 1, fail: rpc.ErrEngineClosed},
		{name: "once: result lost", once: true, errs: []error{lost}, requests: 1, fail: rpc.ErrResultLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testCtx(t)
			fn := newFakeNet()
			fn.script(tc.errs...)
			c := newTestClient(t, fn, nil, Config{})
			c.start(t)

			n, err := c.callReq(ctx, 1, 0, tc.once)
			require.Len(t, fn.requests(), tc.requests)
			if tc.fail == nil {
				require.NoError(t, err)
				require.Equal(t, int64(1), n)
			} else {
				require.ErrorIs(t, err, ErrUnavailable)
				require.ErrorIs(t, err, tc.fail)
			}
			// A backoff before every repeat.
			got := c.waits.all()
			require.Len(t, got, tc.requests-1)
			for i, d := range got {
				full := min(DefaultMinBackoff<<i, DefaultMaxBackoff)
				require.GreaterOrEqual(t, d, full/2)
				require.LessOrEqual(t, d, full)
			}
			require.Equal(t, int64(tc.requests-1), c.Stats().Retries)
		})
	}
}

func TestOtherErrorsAsIs(t *testing.T) {
	ctx := testCtx(t)
	invalid := tgerr.New(400, "PEER_ID_INVALID")
	decode := errors.New("decode: unexpected id")
	fn := newFakeNet()
	fn.script(invalid, decode)
	tc := newTestClient(t, fn, nil, Config{MaxRetries: 5})
	tc.start(t)

	_, err := tc.call(ctx, 1)
	require.Same(t, invalid, err)
	_, err = tc.call(ctx, 2)
	require.Same(t, decode, err)
	require.Len(t, fn.requests(), 2)
	require.Empty(t, tc.waits.all())
}

func TestNoRetries(t *testing.T) {
	ctx := testCtx(t)
	internal := tgerr.New(500, "INTERNAL_SERVER_ERROR")
	fn := newFakeNet()
	fn.script(internal)
	tc := newTestClient(t, fn, nil, Config{MaxRetries: -1})
	tc.start(t)

	_, err := tc.call(ctx, 1)
	require.ErrorIs(t, err, ErrUnavailable)
	require.Len(t, fn.requests(), 1)
}

func TestNoSecretsInLogs(t *testing.T) {
	ctx := testCtx(t)
	stored := Session{HomeDC: 2, DCs: map[int]DCAuth{2: dcAuthOf(testKey(77), 0x0123456789abcdef)}}
	fn := newFakeNet()
	fn.answer = byDC(map[int]error{2: tgerr.New(303, "PHONE_MIGRATE_5")})
	store := NewMemoryStore(stored)
	tc := newTestClient(t, fn, store, Config{})
	stop := tc.start(t)

	_, err := tc.call(ctx, 1)
	require.NoError(t, err)
	fn.conn(0).drop <- errors.New("read: connection reset")
	require.NoError(t, stop())

	final, err := store.Load(ctx)
	require.NoError(t, err)
	require.Len(t, final.DCs, 2)
	logs := tc.logs.String()
	require.Contains(t, logs, "home DC moved")
	for _, s := range []Session{stored, final} {
		for _, secret := range secretForms(s) {
			require.NotContains(t, logs, secret)
		}
	}
}
