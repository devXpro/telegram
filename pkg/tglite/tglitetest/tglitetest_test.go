package tglitetest_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tglite/tglitetest"
	"github.com/devXpro/telegram/pkg/tl"
)

const phone = "+99966 2 0001" // Telegram's test numbers: +99966, the DC, 4 digits

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// run starts a real client of the fake and stops it at the end of the test.
func run(t *testing.T, fake *tglitetest.Telegram, store tglite.SessionStore, opts ...tglitetest.Option) *tglite.Client {
	t.Helper()
	cfg := tglite.Config{AppID: 4242, AppHash: "synthetic-app-hash", Store: store}
	fake.Configure(&cfg, opts...)
	c, err := tglite.New(cfg)
	require.NoError(t, err)
	ready, stop, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- c.Run(context.Background(), func(context.Context) error {
			close(ready)
			<-stop
			return nil
		})
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("the client stopped: %v", err)
	}
	t.Cleanup(func() {
		close(stop)
		require.NoError(t, <-done)
		require.NoError(t, fake.Err(), "the fake's own faults")
		require.Zero(t, fake.Refused(), "a dial off the fake's DCs")
	})
	return c
}

func login(t *testing.T, c *tglite.Client, fake *tglitetest.Telegram, password string) tglite.Self {
	t.Helper()
	ctx := testCtx(t)
	sent, err := c.SendCode(ctx, phone)
	require.NoError(t, err)
	me, err := c.SignIn(ctx, phone, sent, fake.Code(phone))
	if password == "" {
		require.NoError(t, err)
		return me
	}
	require.ErrorIs(t, err, tglite.ErrPasswordNeeded)
	me, err = c.CheckPassword(ctx, []byte(password))
	require.NoError(t, err)
	return me
}

func TestLoginReadDownloadAndSend(t *testing.T) {
	ctx := testCtx(t)
	fake := tglitetest.New()
	a := fake.AddAccount(phone, "Alice", "Example", "pw-synthetic")
	fake.SetDC(a, 4) // the code is asked on DC 2: PHONE_MIGRATE_4
	bob := fake.AddUser("Bob", "Sample", false)
	group := fake.AddGroup("Synthetic group")
	photo := fake.AddPhoto(tglitetest.PhotoSize{Type: "m", W: 320, H: 240, Data: []byte("\xff\xd8\xffsmall")},
		tglitetest.PhotoSize{Type: "x", W: 800, H: 600, Data: bytes.Repeat([]byte("x"), 600<<10)})
	fake.MoveFile(photo, 1) // a file on another DC: the authorization goes there first
	fake.Say(a, bob.Peer(), bob, "hello")
	id := fake.Say(a, bob.Peer(), bob, "a photo", tglitetest.WithFile(photo))
	fake.Say(a, group.Peer(), bob, "in the group")

	store := &tglite.MemoryStore{}
	c := run(t, fake, store)
	me := login(t, c, fake, "pw-synthetic")
	require.Equal(t, a.User.ID, me.ID)
	require.Equal(t, 1, fake.Authorizations(a))
	s, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, 4, s.HomeDC)
	require.Zero(t, fake.Exchanges(), "pre-shared keys")

	m := c.Messenger(tglite.NewPeers(nil))
	list, err := m.ListDialogs(ctx, 10)
	require.NoError(t, err)
	require.Len(t, list.Dialogs, 2)
	require.Equal(t, group.Peer(), list.Dialogs[0].Peer.Key(), "the newest first")
	page, err := m.History(ctx, list.Dialogs[1].Peer, tglite.HistoryQuery{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Messages, 2)
	require.Equal(t, id, page.Messages[0].ID)
	media := page.Messages[0].Media
	require.Equal(t, tglite.MediaPhoto, media.Kind)

	fake.ExpireFileReferences()
	loc, err := tglite.PhotoLocation(media.Raw, "x")
	require.NoError(t, err)
	var buf bytes.Buffer
	refresh := func(ctx context.Context) (tglite.FileLocation, error) {
		p, err := m.Messages(ctx, media.Peer, []int{media.MsgID})
		if err != nil {
			return tglite.FileLocation{}, err
		}
		return tglite.PhotoLocation(p.Messages[0].Media.Raw, "x")
	}
	info, err := c.Download(ctx, loc, &buf, 1<<20, refresh)
	require.NoError(t, err)
	require.Equal(t, int64(600<<10), info.Size)
	require.Equal(t, int64(1), c.Stats().AuthImports, "the authorization went to DC 1")
	require.Equal(t, 1, fake.Authorizations(a), "an import is not a login")

	data := []byte("synthetic,report\n1,2\n")
	file, up, err := c.Upload(ctx, bytes.NewReader(data), int64(len(data)), "report.csv")
	require.NoError(t, err)
	in, err := tglite.InputMediaUploadedDocument(file, "report.csv", "text/csv")
	require.NoError(t, err)
	sent, err := m.Send(ctx, bob.Peer(), tglite.Outgoing{Text: "the report", Media: in})
	require.NoError(t, err)
	require.NotZero(t, sent.ID)
	got := fake.Sent()
	require.Len(t, got, 1)
	require.Equal(t, "uploaded_document", got[0].Media)
	require.Equal(t, data, got[0].Data)
	require.Equal(t, "report.csv", got[0].Name)
	require.True(t, got[0].ForceFile)
	require.Equal(t, int64(len(data)), up.Size)

	again, err := m.Send(ctx, bob.Peer(), tglite.Outgoing{Text: "again", Media: in, RandomID: sent.RandomID})
	require.NoError(t, err)
	require.True(t, again.AlreadySent)

	require.NoError(t, c.LogOut(ctx))
	require.Zero(t, fake.Authorizations(a))
	for _, init := range fake.Inits() {
		require.Equal(t, 4242, init.APIID)
		require.Equal(t, tglite.DefaultDeviceModel, init.Model)
	}
}

func TestRealKeyExchange(t *testing.T) {
	ctx := testCtx(t)
	fake := tglitetest.New()
	fake.AddAccount(phone, "Alice", "Example", "")
	c := run(t, fake, &tglite.MemoryStore{}, tglitetest.Exchange())
	login(t, c, fake, "")
	require.Equal(t, 1, fake.Exchanges())
	_, err := c.Self(ctx)
	require.NoError(t, err)
}

func TestFailuresAndUnreachable(t *testing.T) {
	ctx := testCtx(t)
	fake := tglitetest.New()
	fake.AddAccount(phone, "Alice", "Example", "")
	c := run(t, fake, &tglite.MemoryStore{})
	fake.Fail("auth.sendCode", tgerr.New(400, "PHONE_NUMBER_FLOOD"))
	_, err := c.SendCode(ctx, phone)
	require.True(t, tgerr.Is(err, "PHONE_NUMBER_FLOOD"), "%v", err)

	fake.SetUnreachable(true)
	c2 := run(t, fake, &tglite.MemoryStore{})
	_, err = c2.SendCode(ctx, phone)
	require.ErrorIs(t, err, tglite.ErrUnavailable)
	fake.SetUnreachable(false)
	_, err = c2.SendCode(ctx, phone)
	require.NoError(t, err)
	require.Equal(t, 2, fake.Called("auth.sendCode"))
}

func TestObjectFillsRequiredFields(t *testing.T) {
	o := tglitetest.Object("channel", tl.F("id", int64(7)), tl.F("title", "synthetic"))
	photo, ok := o.Obj("photo")
	require.True(t, ok)
	require.Equal(t, "chatPhotoEmpty", photo.Name)
	require.Panics(t, func() { tglitetest.Object("noSuchConstructor") })
	require.False(t, errors.Is(nil, tglite.ErrNoSession))
}
