package tglite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tl"
)

// exportedBytes is the synthetic token of an exported authorization.
var exportedBytes = []byte("synthetic-export-token")

// authDCs answers like Telegram DCs that know a logged-in user: the home DC exports the authorization for the DC its
// dc_id names, the other DCs import it and then answer help.getNearestDc with their own number. errs, by DC and
// method, replace the answer once each.
type authDCs struct {
	t    *testing.T
	errs map[int]map[string][]error
}

func (a *authDCs) answer(_ context.Context, fc *fakeConn, in bin.Encoder, out bin.Decoder) error {
	call := tlCall(in)
	if call == nil {
		return echo(in, out)
	}
	if errs := a.errs[fc.dc][call.Name]; len(errs) > 0 {
		a.errs[fc.dc][call.Name] = errs[1:]
		return errs[0]
	}
	switch call.Name {
	case "auth.exportAuthorization":
		dc, _ := call.Int("dc_id")
		return reply(out, tl.Obj("auth.exportedAuthorization", tl.F("id", int64(dc)*1000), tl.F("bytes", exportedBytes)))
	case "auth.importAuthorization":
		id, _ := call.Long("id")
		data, _ := call.Bytes("bytes")
		if id != int64(fc.dc)*1000 || !bytes.Equal(data, exportedBytes) {
			return tgerr.New(400, "AUTH_BYTES_INVALID")
		}
		return reply(out, testAuthorization(4242))
	case "help.getNearestDc":
		return reply(out, tl.Obj("nearestDc", tl.F("country", "XX"), tl.F("this_dc", fc.dc), tl.F("nearest_dc", fc.dc)))
	case "auth.signIn":
		return reply(out, testAuthorization(4242))
	case "auth.logOut":
		return reply(out, zeroObject("auth.loggedOut"))
	}
	a.t.Errorf("unexpected call %s", call.Name)
	return tgerr.New(400, "METHOD_NOT_EXPECTED")
}

// fail makes the next call of method on dc fail with err.
func (a *authDCs) fail(dc int, method string, err error) {
	if a.errs == nil {
		a.errs = map[int]map[string][]error{}
	}
	if a.errs[dc] == nil {
		a.errs[dc] = map[string][]error{}
	}
	a.errs[dc][method] = append(a.errs[dc][method], err)
}

// loggedIn is a stored session of a logged-in user at DC 2.
func loggedIn() *MemoryStore {
	return NewMemoryStore(Session{HomeDC: 2, UserID: 4242, DCs: map[int]DCAuth{2: dcAuthOf(testKey(2), testSalt)}})
}

func methods(reqs []sentReq) []string {
	out := make([]string, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, fmt.Sprintf("%s@%d", r.method, r.dc))
	}
	return out
}

func nearestDC(t *testing.T, v tl.Value) int32 {
	t.Helper()
	o, ok := v.(*tl.Object)
	require.True(t, ok)
	dc, ok := o.Int("this_dc")
	require.True(t, ok)
	return dc
}

func TestLoginObserved(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	dcs := &authDCs{t: t}
	fn.answer = dcs.answer
	store := &MemoryStore{}
	tc := newTestClient(t, fn, store, Config{})
	tc.start(t)

	_, err := tc.InvokeCall(ctx, Call{Once: true}, "auth.signIn", tl.F("phone_number", "0000"),
		tl.F("phone_code_hash", "hash"), tl.F("phone_code", "00000"))
	require.NoError(t, err)
	require.Equal(t, int64(4242), tc.Session().UserID)
	// Saved before InvokeCall returned, with the key of the connection that logged in.
	s, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(4242), s.UserID)
	require.Contains(t, s.DCs, 2)

	_, err = tc.Invoke(ctx, "auth.logOut")
	require.NoError(t, err)
	require.Zero(t, tc.Session().UserID)
	s, err = store.Load(ctx)
	require.NoError(t, err)
	require.Zero(t, s.UserID)
	require.NotContains(t, tc.logs.String(), "4242")
}

func TestImportAuthorization(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = (&authDCs{t: t}).answer
	store := loggedIn()
	tc := newTestClient(t, fn, store, Config{})
	stop := tc.start(t)

	v, err := tc.InvokeCall(ctx, Call{DC: 4}, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, int32(4), nearestDC(t, v))
	require.Equal(t, []string{"auth.exportAuthorization@2", "auth.importAuthorization@4", "help.getNearestDc@4"},
		methods(fn.requests()))
	require.True(t, tc.Session().DCs[4].Imported)
	require.Equal(t, int64(1), tc.Stats().AuthImports)

	// Once per DC and key: the next request goes straight there.
	_, err = tc.InvokeCall(ctx, Call{DC: 4}, "help.getNearestDc")
	require.NoError(t, err)
	require.Len(t, fn.requests(), 4)

	require.NoError(t, stop())
	s, err := store.Load(ctx)
	require.NoError(t, err)
	require.True(t, s.DCs[4].Imported, "the mark is saved")
	require.Equal(t, 2, s.HomeDC)
	require.NotContains(t, tc.logs.String(), string(exportedBytes))
}

func TestImportOncePerDC(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = (&authDCs{t: t}).answer
	tc := newTestClient(t, fn, loggedIn(), Config{})
	tc.start(t)

	errs := make(chan error, 5)
	for range 5 {
		go func() {
			_, err := tc.InvokeCall(ctx, Call{DC: 4}, "help.getNearestDc")
			errs <- err
		}()
	}
	for range 5 {
		require.NoError(t, <-errs)
	}
	require.Equal(t, int64(1), tc.Stats().AuthImports)
	var exports int
	for _, r := range fn.requests() {
		if r.method == "auth.exportAuthorization" {
			exports++
		}
	}
	require.Equal(t, 1, exports)
}

func TestNoImportWithoutLogin(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = (&authDCs{t: t}).answer
	tc := newTestClient(t, fn, nil, Config{})
	tc.start(t)

	_, err := tc.InvokeCall(ctx, Call{DC: 4}, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, []string{"help.getNearestDc@4"}, methods(fn.requests()))
}

func TestImportFailures(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	dcs := &authDCs{t: t}
	dcs.fail(2, "auth.exportAuthorization", tgerr.New(400, "DC_ID_INVALID"))
	dcs.fail(4, "auth.importAuthorization", tgerr.New(400, "AUTH_BYTES_INVALID"))
	fn.answer = dcs.answer
	tc := newTestClient(t, fn, loggedIn(), Config{})
	tc.start(t)

	_, err := tc.InvokeCall(ctx, Call{DC: 4}, "help.getNearestDc")
	require.True(t, tgerr.Is(err, "DC_ID_INVALID"))
	require.ErrorContains(t, err, "export the authorization to DC 4")
	require.Equal(t, []string{"auth.exportAuthorization@2"}, methods(fn.requests()))

	_, err = tc.InvokeCall(ctx, Call{DC: 4}, "help.getNearestDc")
	require.True(t, tgerr.Is(err, "AUTH_BYTES_INVALID"))
	require.ErrorContains(t, err, "import the authorization on DC 4")
	require.False(t, tc.Session().DCs[4].Imported)

	// The next request starts over with a new export.
	_, err = tc.InvokeCall(ctx, Call{DC: 4}, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, []string{
		"auth.exportAuthorization@2",
		"auth.exportAuthorization@2", "auth.importAuthorization@4",
		"auth.exportAuthorization@2", "auth.importAuthorization@4", "help.getNearestDc@4",
	}, methods(fn.requests()))
}

func TestReimportAfterRefusal(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	dcs := &authDCs{t: t}
	// DC 4 lost the imported authorization.
	dcs.fail(4, "help.getNearestDc", tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
	fn.answer = dcs.answer
	stored := Session{HomeDC: 2, UserID: 4242, DCs: map[int]DCAuth{
		2: dcAuthOf(testKey(2), testSalt),
		4: importedAuth(testKey(4)),
	}}
	tc := newTestClient(t, fn, NewMemoryStore(stored), Config{})
	tc.start(t)

	v, err := tc.InvokeCall(ctx, Call{DC: 4}, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, int32(4), nearestDC(t, v))
	require.Equal(t, []string{
		"help.getNearestDc@4", "auth.exportAuthorization@2", "auth.importAuthorization@4", "help.getNearestDc@4",
	}, methods(fn.requests()))
	require.True(t, tc.Session().DCs[4].Imported)

	// Refused again after a new import: the login itself is gone.
	dcs.fail(4, "help.getNearestDc", tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
	dcs.fail(4, "help.getNearestDc", tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
	_, err = tc.InvokeCall(ctx, Call{DC: 4}, "help.getNearestDc")
	require.ErrorIs(t, err, ErrSessionRevoked)
}

func TestMigrateLoggedIn(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	dcs := &authDCs{t: t}
	dcs.fail(2, "help.getNearestDc", tgerr.New(303, "USER_MIGRATE_4"))
	fn.answer = dcs.answer
	store := loggedIn()
	tc := newTestClient(t, fn, store, Config{})
	tc.start(t)

	// The authorization moves to DC 4 first, then the home DC follows it.
	v, err := tc.Invoke(ctx, "help.getNearestDc")
	require.NoError(t, err)
	require.Equal(t, int32(4), nearestDC(t, v))
	require.Equal(t, []string{
		"help.getNearestDc@2", "auth.exportAuthorization@2", "auth.importAuthorization@4", "help.getNearestDc@4",
	}, methods(fn.requests()))
	s, err := store.Load(ctx)
	require.NoError(t, err)
	require.Equal(t, 4, s.HomeDC)
	require.Equal(t, int64(4242), s.UserID)
}

func TestMigrateLoggedInExportFails(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	dcs := &authDCs{t: t}
	dcs.fail(2, "help.getNearestDc", tgerr.New(303, "USER_MIGRATE_4"))
	dcs.fail(2, "auth.exportAuthorization", tgerr.New(303, "USER_MIGRATE_4"))
	fn.answer = dcs.answer
	tc := newTestClient(t, fn, loggedIn(), Config{})
	tc.start(t)

	_, err := tc.Invoke(ctx, "help.getNearestDc")
	require.True(t, tgerr.Is(err, "USER_MIGRATE"))
	require.ErrorContains(t, err, "export the authorization")
	require.Equal(t, 2, tc.Session().HomeDC, "the home DC stays where the authorization is")
}

func TestNewUserDropsImports(t *testing.T) {
	ctx := testCtx(t)
	fn := newFakeNet()
	fn.answer = (&authDCs{t: t}).answer
	stored := Session{HomeDC: 2, UserID: 7, DCs: map[int]DCAuth{
		2: dcAuthOf(testKey(2), testSalt),
		4: importedAuth(testKey(4)),
	}}
	tc := newTestClient(t, fn, NewMemoryStore(stored), Config{})
	tc.start(t)

	_, err := tc.InvokeCall(ctx, Call{Once: true}, "auth.signIn", tl.F("phone_number", "0000"),
		tl.F("phone_code_hash", "hash"), tl.F("phone_code", "00000"))
	require.NoError(t, err)
	s := tc.Session()
	require.Equal(t, int64(4242), s.UserID)
	require.False(t, s.DCs[4].Imported)
}

func TestImportStopsWithContext(t *testing.T) {
	fn := newFakeNet()
	fn.answer = (&authDCs{t: t}).answer
	tc := newTestClient(t, fn, loggedIn(), Config{})
	tc.start(t)
	rs := tc.run.Load()

	// Another request holds DC 4's import.
	token := rs.importToken(4)
	<-token
	ctx, cancel := context.WithCancelCause(context.Background())
	boom := errors.New("boom")
	cancel(boom)
	_, err := tc.InvokeCall(ctx, Call{DC: 4}, "help.getNearestDc")
	require.ErrorIs(t, err, boom)
	token <- struct{}{}
}

// importedAuth is the DCAuth of k with the import mark.
func importedAuth(k crypto.AuthKey) DCAuth {
	a := dcAuthOf(k, testSalt)
	a.Imported = true
	return a
}
