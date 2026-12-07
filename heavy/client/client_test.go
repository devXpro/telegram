package client

import (
	"bytes"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgtest"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// thisDC reads help.getNearestDc's answer.
func thisDC(t *testing.T, v tl.Value) int32 {
	t.Helper()
	o, ok := v.(*tl.Object)
	require.True(t, ok)
	require.True(t, o.Is("nearestDc"))
	dc, ok := o.Int("this_dc")
	require.True(t, ok)
	return dc
}

// requireWrapped checks the wrappers the servers read: every request asks for no updates right around its method;
// the first request of every connection also carries invokeWithLayer(initConnection(…)) with the layer and the device,
// and so does the next one as long as none got a result (an error is none). A connection is a server session here:
// tgtest does not tell the transport connections apart.
func requireWrapped(t *testing.T, calls []call) {
	t.Helper()
	seen := map[int64]bool{}
	for _, r := range calls {
		switch {
		case len(r.wrappers) == 3:
			require.Equal(t, []uint32{
				tg.InvokeWithLayerRequestTypeID, tg.InitConnectionRequestTypeID, tg.InvokeWithoutUpdatesRequestTypeID,
			}, r.wrappers, "request %#x", r.method)
			require.Equal(t, tdlib.Layer, r.layer)
			require.Equal(t, 4321, r.init.APIID)
			require.Equal(t, testDevice.Model, r.init.DeviceModel)
			require.Equal(t, testDevice.System, r.init.SystemVersion)
			require.Equal(t, testDevice.AppVersion, r.init.AppVersion)
			require.Equal(t, testDevice.LangCode, r.init.SystemLangCode)
			require.Equal(t, testDevice.LangCode, r.init.LangCode)
			require.Empty(t, r.init.LangPack)
		default:
			require.True(t, seen[r.session], "the first request of a session carries initConnection: %#x", r.method)
			require.Equal(t, []uint32{tg.InvokeWithoutUpdatesRequestTypeID}, r.wrappers, "request %#x", r.method)
		}
		seen[r.session] = true
	}
}

func TestKeyExchangeAndInit(t *testing.T) {
	ctx := testCtx(t)
	c := newCluster(t)
	c.dispatch[2].HandleFunc(tg.HelpGetNearestDCRequestTypeID, nearest(2))
	store := &tglite.MemoryStore{}
	cl := c.client(store, tglite.Config{})
	stop := run(t, cl)

	v, err := cl.Invoke(ctx, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, int32(2), thisDC(t, v))
	// The cluster's config (gotd's tg.Config, layer 236) reads with TDLib's schema (layer 234).
	require.Eventually(t, func() bool { return cl.Stats().ConfigRefreshes == 1 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, stop())

	s, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, s.HomeDC)
	require.Contains(t, s.DCs, 2)
	key := s.DCs[2].KeyID
	require.Equal(t, 1, c.count(2, tg.HelpGetConfigRequestTypeID))
	requireWrapped(t, c.received())

	// The next run takes the stored key: the server knows it, nothing is exchanged again.
	cl = c.client(store, tglite.Config{})
	stop = run(t, cl)
	_, err = cl.Invoke(ctx, "help.getNearestDc")
	require.NoError(t, err)
	require.NoError(t, stop())
	s, err = store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, key, s.DCs[2].KeyID)
	requireWrapped(t, c.received())
	require.Zero(t, cl.Stats().UpdatesDropped)
}

func TestMigrate(t *testing.T) {
	ctx := testCtx(t)
	c := newCluster(t)
	c.dispatch[2].HandleFunc(tg.HelpGetNearestDCRequestTypeID, func(*tgtest.Server, *tgtest.Request) error {
		return tgerr.New(303, "PHONE_MIGRATE_1")
	})
	c.dispatch[1].HandleFunc(tg.HelpGetNearestDCRequestTypeID, nearest(1))
	store := &tglite.MemoryStore{}
	cl := c.client(store, tglite.Config{})
	run(t, cl)

	v, err := cl.Invoke(ctx, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, int32(1), thisDC(t, v))
	s, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, s.HomeDC, "saved before the request was repeated")
	requireWrapped(t, c.received())
}

func TestFloodWait(t *testing.T) {
	ctx := testCtx(t)
	c := newCluster(t)
	var calls atomic.Int32
	c.dispatch[2].HandleFunc(tg.HelpGetNearestDCRequestTypeID, func(srv *tgtest.Server, req *tgtest.Request) error {
		switch calls.Add(1) {
		case 1:
			return tgerr.New(420, "FLOOD_WAIT_1")
		case 3:
			return tgerr.New(420, "FLOOD_WAIT_100")
		}
		return nearest(2)(srv, req)
	})
	cl := c.client(&tglite.MemoryStore{}, tglite.Config{})
	run(t, cl)

	start := time.Now()
	v, err := cl.Invoke(ctx, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, int32(2), thisDC(t, v))
	require.GreaterOrEqual(t, time.Since(start), time.Second, "waited it out")
	require.Equal(t, int64(1), cl.Stats().FloodWaits)

	// Longer than Limits.MaxFloodWait: the caller gets it.
	_, err = cl.Invoke(ctx, "help.getNearestDc")
	var fw *tglite.FloodWaitError
	require.ErrorAs(t, err, &fw)
	require.Equal(t, 100*time.Second, fw.Wait)
}

func TestRevokedSession(t *testing.T) {
	ctx := testCtx(t)
	c := newCluster(t)
	c.dispatch[2].HandleFunc(tg.HelpGetNearestDCRequestTypeID, func(*tgtest.Server, *tgtest.Request) error {
		return tgerr.New(401, "AUTH_KEY_UNREGISTERED")
	})
	cl := c.client(&tglite.MemoryStore{}, tglite.Config{})
	run(t, cl)

	_, err := cl.Invoke(ctx, "help.getNearestDc")
	require.ErrorIs(t, err, tglite.ErrSessionRevoked)
	require.True(t, tgerr.Is(err, "AUTH_KEY_UNREGISTERED"))
	require.Equal(t, 1, c.count(2, tg.HelpGetNearestDCRequestTypeID), "not repeated")
}

// authCluster serves a user 4242: DC 2 signs in and exports the authorization for DC 1, DC 1 imports it.
func authCluster(t *testing.T) *cluster {
	t.Helper()
	c := newCluster(t)
	token := []byte("synthetic-export-token")
	authorization := &tg.AuthAuthorization{User: &tg.UserEmpty{ID: 4242}}
	c.dispatch[2].HandleFunc(tg.AuthSignInRequestTypeID, func(srv *tgtest.Server, req *tgtest.Request) error {
		var r tg.AuthSignInRequest
		if err := r.Decode(req.Buf); err != nil {
			return err
		}
		return srv.SendResult(req, authorization)
	})
	c.dispatch[2].HandleFunc(tg.AuthExportAuthorizationRequestTypeID, func(srv *tgtest.Server, req *tgtest.Request) error {
		var r tg.AuthExportAuthorizationRequest
		if err := r.Decode(req.Buf); err != nil {
			return err
		}
		if r.DCID != 1 {
			return tgerr.New(400, "DC_ID_INVALID")
		}
		return srv.SendResult(req, &tg.AuthExportedAuthorization{ID: 77, Bytes: token})
	})
	c.dispatch[1].HandleFunc(tg.AuthImportAuthorizationRequestTypeID, func(srv *tgtest.Server, req *tgtest.Request) error {
		var r tg.AuthImportAuthorizationRequest
		if err := r.Decode(req.Buf); err != nil {
			return err
		}
		if r.ID != 77 || !bytes.Equal(r.Bytes, token) {
			return tgerr.New(400, "AUTH_BYTES_INVALID")
		}
		return srv.SendResult(req, authorization)
	})
	c.dispatch[1].HandleFunc(tg.HelpGetNearestDCRequestTypeID, nearest(1))
	return c
}

func signIn(t *testing.T, cl *tglite.Client) {
	t.Helper()
	_, err := cl.InvokeCall(testCtx(t), tglite.Call{Once: true}, "auth.signIn", tl.F("phone_number", "0000000000"),
		tl.F("phone_code_hash", "synthetic"), tl.F("phone_code", "00000"))
	require.NoError(t, err)
	require.Equal(t, int64(4242), cl.Session().UserID)
}

func TestExportImportAuthorization(t *testing.T) {
	ctx := testCtx(t)
	c := authCluster(t)
	store := &tglite.MemoryStore{}
	cl := c.client(store, tglite.Config{})
	stop := run(t, cl)
	signIn(t, cl)

	v, err := cl.InvokeCall(ctx, tglite.Call{DC: 1}, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, int32(1), thisDC(t, v))
	require.Equal(t, 1, c.count(2, tg.AuthExportAuthorizationRequestTypeID))
	require.Equal(t, 1, c.count(1, tg.AuthImportAuthorizationRequestTypeID))
	require.True(t, cl.Session().DCs[1].Imported)

	// Once per DC and key.
	_, err = cl.InvokeCall(ctx, tglite.Call{DC: 1}, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, 1, c.count(2, tg.AuthExportAuthorizationRequestTypeID))
	require.Equal(t, int64(1), cl.Stats().AuthImports)

	// On DC 1 the import came first, behind initConnection, as Telethon's exported senders do.
	var onDC1 []call
	for _, r := range c.received() {
		if r.dc == 1 {
			onDC1 = append(onDC1, r)
		}
	}
	require.Equal(t, uint32(tg.AuthImportAuthorizationRequestTypeID), onDC1[0].method)
	requireWrapped(t, c.received())

	require.NoError(t, stop())
	s, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(4242), s.UserID)
	require.Equal(t, 2, s.HomeDC)
	require.True(t, s.DCs[1].Imported)
}

func TestLoggedInMigration(t *testing.T) {
	ctx := testCtx(t)
	c := authCluster(t)
	c.dispatch[2].HandleFunc(tg.HelpGetNearestDCRequestTypeID, func(*tgtest.Server, *tgtest.Request) error {
		return tgerr.New(303, "USER_MIGRATE_1")
	})
	store := &tglite.MemoryStore{}
	cl := c.client(store, tglite.Config{})
	run(t, cl)
	signIn(t, cl)

	// The authorization moves to DC 1, then the home DC follows it.
	v, err := cl.Invoke(ctx, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, int32(1), thisDC(t, v))
	s, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, s.HomeDC)
	require.Equal(t, int64(4242), s.UserID)
	require.Equal(t, 1, c.count(1, tg.AuthImportAuthorizationRequestTypeID))
}

func TestReconnectAfterServerDrop(t *testing.T) {
	ctx := testCtx(t)
	c := newCluster(t)
	var answered atomic.Int32
	c.dispatch[2].HandleFunc(tg.HelpGetNearestDCRequestTypeID, func(srv *tgtest.Server, req *tgtest.Request) error {
		if err := nearest(2)(srv, req); err != nil {
			return err
		}
		if answered.Add(1) == 1 {
			// After its first answer the server drops the connection.
			srv.ForceDisconnect(req.Session)
		}
		return nil
	})
	cl := c.client(&tglite.MemoryStore{}, tglite.Config{})
	run(t, cl)

	for range 3 {
		v, err := cl.Invoke(ctx, "help.getNearestDc")
		require.NoError(t, err)
		require.Equal(t, int32(2), thisDC(t, v))
	}
	require.Equal(t, int32(2), c.accepts[2].Load(), "a new connection after the drop")
	require.Equal(t, int64(2), cl.Stats().Connects)
}

func TestIdleCloseAndReopen(t *testing.T) {
	ctx := testCtx(t)
	c := newCluster(t)
	c.dispatch[2].HandleFunc(tg.HelpGetNearestDCRequestTypeID, nearest(2))
	cl := c.client(&tglite.MemoryStore{}, tglite.Config{IdleTimeout: time.Second})
	run(t, cl)

	_, err := cl.Invoke(ctx, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, int32(1), c.accepts[2].Load())
	// Idle for IdleTimeout: closed on the next tick of the janitor (every second here).
	time.Sleep(2500 * time.Millisecond)
	_, err = cl.Invoke(ctx, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, int32(2), c.accepts[2].Load(), "opened again on demand")
	require.Equal(t, int64(2), cl.Stats().Connects)
}
