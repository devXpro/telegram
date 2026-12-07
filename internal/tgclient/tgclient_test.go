package tgclient_test

import (
	"context"
	"errors"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/transport"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/devXpro/telegram/internal/testlog"
	"github.com/devXpro/telegram/internal/tgclient"
	"github.com/devXpro/telegram/internal/tgfake"
)

const (
	appHash  = "test-app-hash-not-real"
	phone    = "+99966 2 0001"           // Telegram's test numbers: +99966, the DC, 4 digits
	password = "pw-marker-correct-horse" //nolint:gosec // G101: a test marker, not a credential
)

// served starts the fake behind gotd's in-process MTProto cluster for the test.
func served(t *testing.T) (*tgfake.Telegram, func(*telegram.Options)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	fake := tgfake.New()
	s, opts, err := fake.Serve(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.Zero(t, s.Refused(), "a client dialed off the loopback interface") })
	return fake, opts
}

func dialer(t *testing.T, opts func(*telegram.Options), log *zap.Logger, ready time.Duration) *tgclient.GotdDialer {
	t.Helper()
	d, err := tgclient.New(tgclient.Config{AppID: 4242, AppHash: appHash, Version: "test", Log: log, ReadyTimeout: ready,
		Options: opts})
	require.NoError(t, err)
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

func TestDeviceIsHonest(t *testing.T) {
	d := tgclient.Device("1.2.3")
	require.Equal(t, "Family Hub", d.DeviceModel)
	require.Equal(t, "Linux", d.SystemVersion)
	require.Equal(t, "1.2.3", d.AppVersion)
	require.Empty(t, d.LangPack, "never an official client's language pack")
}

// TestLoginAcrossDCsWithPassword runs the module's login calls with the real gotd client over MTProto: the code is
// asked on DC 2, Telegram answers PHONE_MIGRATE_1, gotd moves to DC 1 and the login completes there with the cloud
// password, checked by SRP. The stored session then serves a new client, and LogOut ends the authorization and
// wipes the session.
func TestLoginAcrossDCsWithPassword(t *testing.T) {
	fake, opts := served(t)
	a := fake.AddAccount(phone, "Test", "Person", password)
	fake.SetDC(a, 1)
	log, logs := testlog.New()
	d := dialer(t, opts, log, 20*time.Second)
	ctx := testCtx(t)

	storage := &session.StorageMemory{}
	c, err := d.Dial(ctx, storage)
	require.NoError(t, err)
	sent, err := c.Auth().SendCode(ctx, phone, auth.SendCodeOptions{})
	require.NoError(t, err)
	hash := sent.(*tg.AuthSentCode).PhoneCodeHash
	code := fake.Code(phone)

	_, err = c.Auth().SignIn(ctx, phone, "00000", hash)
	require.True(t, tg.IsPhoneCodeInvalid(err), "%v", err)
	_, err = c.Auth().SignIn(ctx, phone, code, hash)
	require.ErrorIs(t, err, auth.ErrPasswordAuthNeeded)
	_, err = c.Auth().PasswordWith(ctx, auth.PasswordHashFor([]byte("not the password")))
	require.ErrorIs(t, err, auth.ErrPasswordInvalid)
	authz, err := c.Auth().PasswordWith(ctx, auth.PasswordHashFor([]byte(password)))
	require.NoError(t, err)
	require.Equal(t, a.User.ID, authz.User.(*tg.User).ID)
	require.Equal(t, 1, fake.Authorizations(a))

	data, err := (&session.Loader{Storage: storage}).Load(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, data.DC, "the session follows the account to its DC")
	c.Close()
	select {
	case <-c.Done():
	default:
		t.Fatal("Close returned before the client stopped")
	}

	// A new client with the stored session is authorized.
	c, err = d.Dial(ctx, storage)
	require.NoError(t, err)
	_, err = c.API().MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: 10})
	require.NoError(t, err)

	require.NoError(t, c.LogOut(ctx))
	require.Zero(t, fake.Authorizations(a))
	_, err = storage.LoadSession(ctx)
	require.ErrorIs(t, err, session.ErrNotFound, "LogOut wipes the stored session")
	c.Close()

	out := logs.String()
	for _, secret := range []string{password, "not the password", appHash} {
		require.NotContains(t, out, secret)
	}
	for _, number := range []string{code, "9996620001", "99966 2 0001"} {
		require.False(t, testlog.HasNumber(out, number), "%s in the logs", number)
	}
	require.NotContains(t, out, `"level":"debug"`, "gotd logs at Info and up only")
}

// TestAuthLostStopsTheClient: a session ended from another device stops the client.
func TestAuthLostStopsTheClient(t *testing.T) {
	fake, opts := served(t)
	a := fake.AddAccount(phone, "Test", "Person", "")
	d := dialer(t, opts, zap.NewNop(), 20*time.Second)
	ctx := testCtx(t)

	c, err := d.Dial(ctx, &session.StorageMemory{})
	require.NoError(t, err)
	defer c.Close()
	sent, err := c.Auth().SendCode(ctx, phone, auth.SendCodeOptions{})
	require.NoError(t, err)
	_, err = c.Auth().SignIn(ctx, phone, fake.Code(phone), sent.(*tg.AuthSentCode).PhoneCodeHash)
	require.NoError(t, err)

	fake.Revoke(a)
	_, err = c.API().MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: 10})
	require.True(t, telegram.IsAuthLost(err), "%v", err)
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the client kept running after its authorization was lost")
	}
}

// closedPort is a loopback port nobody listens on.
func closedPort(t *testing.T) int {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return port
}

func unreachable(t *testing.T) func(*telegram.Options) {
	port := closedPort(t)
	return func(o *telegram.Options) {
		o.DC = 2
		o.DCList = dcs.List{Options: []tg.DCOption{{ID: 2, IPAddress: "127.0.0.1", Port: port}}}
		o.Resolver = dcs.Plain(dcs.PlainOptions{Protocol: transport.Intermediate, Dial: func(ctx context.Context,
			network, addr string,
		) (net.Conn, error) {
			if addr != "127.0.0.1:"+strconv.Itoa(port) {
				return nil, errors.New("only the closed loopback port")
			}
			var dd net.Dialer
			return dd.DialContext(ctx, network, addr)
		}})
	}
}

func TestDialGivesUpInTime(t *testing.T) {
	d := dialer(t, unreachable(t), zap.NewNop(), 300*time.Millisecond)
	start := time.Now()
	_, err := d.Dial(testCtx(t), &session.StorageMemory{})
	require.ErrorIs(t, err, tgclient.ErrNotReady)
	require.Less(t, time.Since(start), 5*time.Second)
}

func TestDialFollowsItsContext(t *testing.T) {
	d := dialer(t, unreachable(t), zap.NewNop(), time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := d.Dial(ctx, &session.StorageMemory{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// TestFloodWait: a short FLOOD_WAIT on an API request is waited out and the request repeated once; on a login request
// it goes back to the caller as is, so a login code is never asked twice behind the person's back.
func TestFloodWait(t *testing.T) {
	fake, opts := served(t)
	fake.AddAccount(phone, "Test", "Person", "")
	d := dialer(t, opts, zap.NewNop(), 20*time.Second)
	ctx := testCtx(t)

	c, err := d.Dial(ctx, &session.StorageMemory{})
	require.NoError(t, err)
	defer c.Close()

	fake.Fail("auth.sendCode", tgerr.New(420, "FLOOD_WAIT_3"))
	_, err = c.Auth().SendCode(ctx, phone, auth.SendCodeOptions{})
	wait, ok := tgerr.AsFloodWait(err)
	require.True(t, ok, "%v", err)
	require.Equal(t, 3*time.Second, wait)
	require.Equal(t, 1, fake.Called("auth.sendCode"), "the login request is not repeated")

	sent, err := c.Auth().SendCode(ctx, phone, auth.SendCodeOptions{})
	require.NoError(t, err)
	_, err = c.Auth().SignIn(ctx, phone, fake.Code(phone), sent.(*tg.AuthSentCode).PhoneCodeHash)
	require.NoError(t, err)

	fake.Fail("messages.getDialogs", tgerr.New(420, "FLOOD_WAIT_1"))
	start := time.Now()
	_, err = c.API().MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: 10})
	require.NoError(t, err)
	require.Equal(t, 2, fake.Called("messages.getDialogs"), "waited out and repeated once")
	require.GreaterOrEqual(t, time.Since(start), time.Second)

	fake.Fail("messages.getDialogs", tgerr.New(420, "FLOOD_WAIT_60"))
	_, err = c.API().MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{OffsetPeer: &tg.InputPeerEmpty{}, Limit: 10})
	wait, ok = tgerr.AsFloodWait(err)
	require.True(t, ok, "a long wait goes back to the caller: %v", err)
	require.Equal(t, time.Minute, wait)
	require.Equal(t, 3, fake.Called("messages.getDialogs"))
}
