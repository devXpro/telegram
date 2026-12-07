package tgclient_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/devXpro/telegram/internal/testlog"
	"github.com/devXpro/telegram/internal/tgclient"
	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tglite/tglitetest"
	"github.com/devXpro/telegram/pkg/tl"
)

const (
	appHash  = "test-app-hash-not-real"
	phone    = "+99966 2 0001"           // Telegram's test numbers: +99966, the DC, 4 digits
	password = "pw-marker-correct-horse" //nolint:gosec // G101: a test marker, not a credential
)

// dialer is the module's dialer, its clients pointed at fake.
func dialer(t *testing.T, fake *tglitetest.Telegram, log *zap.Logger) *tgclient.TgliteDialer {
	t.Helper()
	d, err := tgclient.New(tgclient.Config{AppID: 4242, AppHash: appHash, Version: "1.2.3", Log: log,
		Options: func(cfg *tglite.Config) { fake.Configure(cfg) }})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, fake.Err(), "the fake's own faults")
		require.Zero(t, fake.Refused(), "a client dialed off the fake's DCs")
	})
	return d
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func TestNewNeedsTheApp(t *testing.T) {
	_, err := tgclient.New(tgclient.Config{AppHash: appHash})
	require.Error(t, err)
	_, err = tgclient.New(tgclient.Config{AppID: 1})
	require.Error(t, err)
}

// TestDeviceIsHonest: Telegram's Devices list shows "Family Hub", Linux, the module's version, and no official app's
// language pack.
func TestDeviceIsHonest(t *testing.T) {
	d := tgclient.Device("1.2.3")
	require.Equal(t, tglite.Device{Model: "Family Hub", System: "Linux", AppVersion: "1.2.3", LangCode: "en"}, d)

	fake := tglitetest.New()
	fake.AddAccount(phone, "Test", "Person", "")
	c, err := dialer(t, fake, zap.NewNop()).Dial(testCtx(t), &tglite.MemoryStore{})
	require.NoError(t, err)
	defer c.Close()
	_, err = c.SendCode(testCtx(t), phone)
	require.NoError(t, err)
	inits := fake.Inits()
	require.NotEmpty(t, inits)
	for _, in := range inits {
		require.Equal(t, tglitetest.Init{Layer: in.Layer, APIID: 4242, Model: "Family Hub", System: "Linux",
			AppVersion: "1.2.3", LangCode: "en"}, in)
	}
}

// TestLoginAcrossDCsWithPassword runs the module's login calls with the real client over MTProto: the code is asked
// on DC 2, Telegram answers PHONE_MIGRATE_1, the client moves to DC 1 and the login completes there with the cloud
// password, checked by SRP. The stored session then serves a new client, and LogOut ends the authorization.
func TestLoginAcrossDCsWithPassword(t *testing.T) {
	fake := tglitetest.New()
	a := fake.AddAccount(phone, "Test", "Person", password)
	fake.SetDC(a, 1)
	log, logs := testlog.New()
	d := dialer(t, fake, log)
	ctx := testCtx(t)

	store := &tglite.MemoryStore{}
	c, err := d.Dial(ctx, store)
	require.NoError(t, err)
	sent, err := c.SendCode(ctx, phone)
	require.NoError(t, err)
	code := fake.Code(phone)

	_, err = c.SignIn(ctx, phone, sent, "00000")
	require.ErrorIs(t, err, tglite.ErrCodeInvalid)
	_, err = c.SignIn(ctx, phone, sent, code)
	require.ErrorIs(t, err, tglite.ErrPasswordNeeded)
	_, err = c.CheckPassword(ctx, []byte("not the password"))
	require.ErrorIs(t, err, tglite.ErrPasswordInvalid)
	pw := []byte(password)
	me, err := c.CheckPassword(ctx, pw)
	require.NoError(t, err)
	require.Equal(t, make([]byte, len(password)), pw, "the password is wiped")
	require.Equal(t, a.User.ID, me.ID)
	require.Equal(t, 1, fake.Authorizations(a))
	c.Close()
	select {
	case <-c.Done():
	default:
		t.Fatal("Close returned before the client stopped")
	}
	s, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, s.HomeDC, "the session follows the account to its DC")
	require.Equal(t, a.User.ID, s.UserID)

	// A new client with the stored session is authorized.
	c, err = d.Dial(ctx, store)
	require.NoError(t, err)
	_, err = c.InvokeCall(ctx, tglite.Call{}, "messages.getDialogs", tl.F("offset_date", 0), tl.F("offset_id", 0),
		tl.F("offset_peer", tl.Obj("inputPeerEmpty")), tl.F("limit", 10), tl.F("hash", int64(0)))
	require.NoError(t, err)
	require.NoError(t, c.LogOut(ctx))
	require.Zero(t, fake.Authorizations(a))
	c.Close()

	out := logs.String()
	for _, secret := range []string{password, "not the password", appHash} {
		require.NotContains(t, out, secret)
	}
	for _, number := range []string{code, "9996620001", "99966 2 0001"} {
		require.False(t, testlog.HasNumber(out, number), "%s in the logs", number)
	}
}

// TestNotReached: a request that could not open a connection carries ErrNotReached; one Telegram refused does not.
func TestNotReached(t *testing.T) {
	fake := tglitetest.New()
	fake.AddAccount(phone, "Test", "Person", "")
	c, err := dialer(t, fake, zap.NewNop()).Dial(testCtx(t), &tglite.MemoryStore{})
	require.NoError(t, err)
	defer c.Close()

	fake.SetUnreachable(true)
	_, err = c.SendCode(testCtx(t), phone)
	require.ErrorIs(t, err, tglite.ErrUnavailable)
	require.ErrorIs(t, err, tgclient.ErrNotReached)
	require.Zero(t, fake.Called("auth.sendCode"))

	fake.SetUnreachable(false)
	_, err = c.SendCode(testCtx(t), "+99966 2 9999")
	require.ErrorIs(t, err, tglite.ErrPhoneInvalid)
	require.False(t, errors.Is(err, tgclient.ErrNotReached))
}

// TestFloodWait: a FLOOD_WAIT up to MaxFloodWait on an API request is waited out and the request repeated once; a
// longer one goes back to the caller; on a login request any goes back as is, so a login code is never asked twice
// behind the person's back.
func TestFloodWait(t *testing.T) {
	fake := tglitetest.New()
	fake.AddAccount(phone, "Test", "Person", "")
	c, err := dialer(t, fake, zap.NewNop()).Dial(testCtx(t), &tglite.MemoryStore{})
	require.NoError(t, err)
	defer c.Close()
	ctx := testCtx(t)

	fake.Fail("auth.sendCode", tgerr.New(420, "FLOOD_WAIT_3"))
	_, err = c.SendCode(ctx, phone)
	var flood *tglite.FloodWaitError
	require.ErrorAs(t, err, &flood)
	require.Equal(t, 3*time.Second, flood.Wait)
	require.Equal(t, 1, fake.Called("auth.sendCode"), "the login request is not repeated")

	sent, err := c.SendCode(ctx, phone)
	require.NoError(t, err)
	_, err = c.SignIn(ctx, phone, sent, fake.Code(phone))
	require.NoError(t, err)

	dialogs := func() error {
		_, err := c.InvokeCall(ctx, tglite.Call{}, "messages.getDialogs", tl.F("offset_date", 0),
			tl.F("offset_id", 0), tl.F("offset_peer", tl.Obj("inputPeerEmpty")), tl.F("limit", 10),
			tl.F("hash", int64(0)))
		return err
	}
	fake.Fail("messages.getDialogs", tgerr.New(420, "FLOOD_WAIT_1"))
	start := time.Now()
	require.NoError(t, dialogs())
	require.Equal(t, 2, fake.Called("messages.getDialogs"), "waited out and repeated once")
	require.GreaterOrEqual(t, time.Since(start), time.Second)

	fake.Fail("messages.getDialogs", tgerr.New(420, "FLOOD_WAIT_16"))
	require.ErrorAs(t, dialogs(), &flood, "a wait beyond MaxFloodWait goes back to the caller")
	require.Equal(t, 16*time.Second, flood.Wait)
	require.Equal(t, 3, fake.Called("messages.getDialogs"))
}

// TestDialFollowsItsContext: a start that its context ends stops the client it began, or hands it over running.
func TestDialFollowsItsContext(t *testing.T) {
	fake := tglitetest.New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c, err := dialer(t, fake, zap.NewNop()).Dial(ctx, &tglite.MemoryStore{})
	if err != nil {
		require.ErrorIs(t, err, context.Canceled)
		return
	}
	c.Close()
	<-c.Done()
}

// TestDecodeLimit (SR-tglite I3): the module's clients decode Telegram's answers into at most MaxNodes values, a
// quarter of tl.DefaultLimits', and keep the other defaults.
func TestDecodeLimit(t *testing.T) {
	var got tglite.Limits
	fake := tglitetest.New()
	d, err := tgclient.New(tgclient.Config{AppID: 4242, AppHash: appHash, Version: "1.2.3",
		Options: func(cfg *tglite.Config) { got = cfg.Limits; fake.Configure(cfg) }}) // in memory: no network
	require.NoError(t, err)
	c, err := d.Dial(testCtx(t), &tglite.MemoryStore{})
	require.NoError(t, err)
	c.Close()
	require.Equal(t, tglite.Limits{MaxFloodWait: tgclient.MaxFloodWait, Decode: tl.Limits{MaxNodes: 256 << 10}}, got)
	require.Less(t, tgclient.MaxNodes, tl.DefaultLimits.MaxNodes)
}
