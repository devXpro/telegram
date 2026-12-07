package live

import (
	"bytes"
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gotd/td/testutil"
	"github.com/gotd/td/tg"
	"github.com/stretchr/testify/require"

	"github.com/devXpro/telegram/pkg/tglite"
	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// Synthetic values of the guard tests.
const (
	guardHash  = "0123456789abcdef0123456789abcdef"
	guardPhone = "9996621234"
)

// env is an environment for LoadConfig.
type env map[string]string

func (e env) get(k string) string { return e[k] }

// liveEnv is a complete live environment with the given changes ("" deletes a variable).
func liveEnv(t *testing.T, changes env) env {
	t.Helper()
	e := env{
		EnvLive:    "1",
		EnvAPIID:   "4321",
		EnvAPIHash: guardHash,
		EnvPhoneA:  guardPhone,
		EnvPhoneB:  "9996625678",
		EnvDir:     t.TempDir(),
	}
	for k, v := range changes {
		if v == "" {
			delete(e, k)
		} else {
			e[k] = v
		}
	}
	return e
}

func TestLoadConfigAccepts(t *testing.T) {
	cfg, err := LoadConfig(liveEnv(t, nil).get)
	require.NoError(t, err)
	require.Equal(t, 2, cfg.DC)
	require.False(t, cfg.RandomPhones)
	require.Equal(t, DefaultLinkURL, cfg.LinkURL)
	require.Empty(t, cfg.ImageURL)
	require.False(t, cfg.Clean)

	// Random phones: two different numbers of the format on the asked DC.
	for range 50 {
		cfg, err = LoadConfig(liveEnv(t, env{EnvPhoneA: "", EnvPhoneB: "", EnvDC: "3"}).get)
		require.NoError(t, err)
		require.True(t, cfg.RandomPhones)
		require.Regexp(t, `^999663\d{4}$`, cfg.PhoneA)
		require.Regexp(t, `^999663\d{4}$`, cfg.PhoneB)
		require.NotEqual(t, cfg.PhoneA, cfg.PhoneB)
	}

	// The default scratch directory, a URL, the clean flag.
	e := liveEnv(t, env{EnvImageURL: "https://example.com/l0.jpg", EnvClean: "1"})
	delete(e, EnvDir)
	cfg, err = LoadConfig(e.get)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(os.TempDir(), "tglite-l0"), cfg.Dir)
	require.True(t, cfg.Clean)
}

// TestLoadConfigRefuses proves the live run does not start without TGLITE_LIVE=1, the api id and hash, and
// test-account phones on one test DC, and that no refusal quotes what it refuses.
func TestLoadConfigRefuses(t *testing.T) {
	for _, v := range []string{"", "0", "true", "yes", " 1", "2"} {
		_, err := LoadConfig(liveEnv(t, env{EnvLive: v}).get)
		if v == "" {
			_, err = LoadConfig(env{EnvAPIID: "4321", EnvAPIHash: guardHash}.get)
		}
		require.ErrorIs(t, err, ErrNotLive, "TGLITE_LIVE=%q", v)
	}
	cases := []struct {
		name    string
		changes env
		secret  string
	}{
		{"no api id", env{EnvAPIID: ""}, ""},
		{"api id not a number", env{EnvAPIID: "12ab"}, "12ab"},
		{"api id zero", env{EnvAPIID: "0"}, ""},
		{"no api hash", env{EnvAPIHash: ""}, ""},
		{"api hash too short", env{EnvAPIHash: "0123456789abcdef"}, "0123456789abcdef"},
		{"api hash not hex", env{EnvAPIHash: "0123456789abcdef0123456789abcdeg"}, "0123456789abcdeg"},
		{"a production phone", env{EnvPhoneA: "48123456789"}, "48123456789"},
		{"a production phone with plus", env{EnvPhoneA: "+48123456789"}, "48123456789"},
		{"test prefix, DC 4", env{EnvPhoneA: "9996641234", EnvPhoneB: "9996645678"}, "9996641234"},
		{"test prefix, DC 0", env{EnvPhoneA: "9996601234", EnvPhoneB: "9996605678"}, "9996601234"},
		{"too long", env{EnvPhoneA: "99966212345"}, "99966212345"},
		{"too short", env{EnvPhoneA: "999662123"}, "999662123"},
		{"letters", env{EnvPhoneA: "999662123x"}, "999662123x"},
		{"other prefix", env{EnvPhoneA: "9996721234"}, "9996721234"},
		{"two DCs", env{EnvPhoneB: "9996615678"}, "9996615678"},
		{"the same account twice", env{EnvPhoneB: guardPhone}, guardPhone},
		{"only phone A", env{EnvPhoneB: ""}, guardPhone},
		{"only phone B", env{EnvPhoneA: ""}, "9996625678"},
		{"DC disagrees with the phones", env{EnvDC: "1"}, guardPhone},
		{"DC 4", env{EnvPhoneA: "", EnvPhoneB: "", EnvDC: "4"}, ""},
		{"DC not a number", env{EnvDC: "two"}, ""},
		{"relative scratch directory", env{EnvDir: "tglite-l0"}, ""},
		{"image URL not http", env{EnvImageURL: "file:///etc/passwd"}, "/etc/passwd"},
		{"image URL with user info", env{EnvImageURL: "https://user:pw@example.com/a.jpg"}, "user:pw"}, //nolint:gosec // a synthetic URL with user info is the case under test
		{"link URL not http", env{EnvLinkURL: "ftp://example.com/"}, "ftp://example.com"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := LoadConfig(liveEnv(t, c.changes).get)
			require.ErrorIs(t, err, ErrConfig)
			require.NotErrorIs(t, err, ErrNotLive)
			require.NotContains(t, err.Error(), guardHash)
			if c.secret != "" {
				require.NotContains(t, err.Error(), c.secret)
			}
		})
	}
}

// TestPhoneFormat pins the test-account format: 99966, a DC digit 1-3, four digits.
func TestPhoneFormat(t *testing.T) {
	for _, p := range []string{"9996610000", "9996629999", "9996631234"} {
		require.True(t, testPhone.MatchString(p), p)
	}
	for _, p := range []string{"", "999661000", "99966100000", "9996640000", "9996600000", "8996610000",
		"+9996610000", "999661000a", "9996610000\n", "48600123456"} {
		require.False(t, testPhone.MatchString(p), p)
	}
	require.Equal(t, "22222", loginCode("9996621234", 0))
	require.Equal(t, "22222", loginCode("9996621234", 5))
	require.Equal(t, "333333", loginCode("9996631234", 6))
}

// TestClientConfigGuard proves that no client of the harness can use production: Env Test only, Telegram's test seeds
// or loopback addresses only.
func TestClientConfigGuard(t *testing.T) {
	key := &testutil.RSAPrivateKey().PublicKey
	ok := tglite.Config{Env: tglite.Test}
	require.NoError(t, checkClientConfig(ok))
	require.NoError(t, checkClientConfig(tglite.Config{Env: tglite.Test, PublicKeys: []*rsa.PublicKey{key},
		DCs: []tglite.DCOption{{ID: 1, IP: "127.0.0.1", Port: 1}, {ID: 2, IP: "::1", Port: 2, IPv6: true}}}))

	refused := map[string]tglite.Config{
		"production":                {Env: tglite.Production},
		"production on loopback":    {Env: tglite.Production, DCs: []tglite.DCOption{{ID: 2, IP: "127.0.0.1", Port: 1}}},
		"production seeds as DCs":   {Env: tglite.Test, DCs: tglite.SeedDCs(tglite.Production)},
		"test seeds as DCs":         {Env: tglite.Test, DCs: tglite.SeedDCs(tglite.Test)},
		"a LAN address":             {Env: tglite.Test, DCs: []tglite.DCOption{{ID: 2, IP: "192.168.1.10", Port: 443}}},
		"a name, not an address":    {Env: tglite.Test, DCs: []tglite.DCOption{{ID: 2, IP: "localhost", Port: 443}}},
		"keys for Telegram's seeds": {Env: tglite.Test, PublicKeys: []*rsa.PublicKey{key}},
		"a custom dialer": {Env: tglite.Test, Dial: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("never")
		}},
		"home DC 4": {Env: tglite.Test, HomeDC: 4},
	}
	for name, c := range refused {
		require.ErrorIs(t, checkClientConfig(c), ErrConfig, name)
	}

	// Production's seeds and the test seeds share no address: tglite.Test cannot reach production by its seeds.
	prod := map[string]bool{}
	for _, o := range tglite.SeedDCs(tglite.Production) {
		prod[o.IP] = true
	}
	for _, o := range tglite.SeedDCs(tglite.Test) {
		require.False(t, prod[o.IP], "a test seed is a production address")
	}
}

// TestHarnessConfig proves that the harness's clients are always Env Test with the target's addresses, and that
// New refuses what the guard refuses.
func TestHarnessConfig(t *testing.T) {
	cfg, err := LoadConfig(liveEnv(t, nil).get)
	require.NoError(t, err)
	h, err := New(cfg, TelegramTestDCs(), nil, nil)
	require.NoError(t, err)
	c, err := h.clientConfig(h.a.store)
	require.NoError(t, err)
	require.Equal(t, tglite.Test, c.Env)
	require.Nil(t, c.DCs, "the live target is tglite's built-in test seeds")
	require.Nil(t, c.PublicKeys)
	require.Equal(t, device, c.Device)

	_, err = New(cfg, Target{DCs: []tglite.DCOption{{ID: 2, IP: "149.154.167.50", Port: 443}}}, nil, nil)
	require.ErrorIs(t, err, ErrConfig, "a production address")

	bad := cfg
	bad.PhoneA = "48123456789"
	_, err = New(bad, TelegramTestDCs(), nil, nil)
	require.ErrorIs(t, err, ErrConfig)

	// The configuration's printed forms show no secret.
	cfg.Password = "synthetic-password-marker"
	for _, s := range []string{fmt.Sprint(cfg), fmt.Sprintf("%+v", cfg), fmt.Sprintf("%#v", cfg)} {
		require.NotContains(t, s, guardHash)
		require.NotContains(t, s, cfg.Password)
		require.NotContains(t, s, cfg.PhoneA)
	}
}

// TestLiveSkipsWithoutTheSwitch runs TestLive's own gate: unless the environment says TGLITE_LIVE=1, the live run
// is off (the outer go test sees it as a skip). It reads the real environment only to know which case it is in.
func TestLiveSkipsWithoutTheSwitch(t *testing.T) {
	if os.Getenv(EnvLive) == "1" {
		t.Skip("TGLITE_LIVE=1: this run is the live one")
	}
	_, err := LoadConfig(os.Getenv)
	require.ErrorIs(t, err, ErrNotLive)
}

// TestGotdPasswordCallsMatchSchema pins what the setup steps rely on: gotd's tg (layer 236) and TDLib's schema
// (tdlib.Layer) give the password calls and their answers the same ids, so gotd decodes Telegram's layer-234 answers.
func TestGotdPasswordCallsMatchSchema(t *testing.T) {
	s := tdlib.Schema()
	for name, id := range map[string]uint32{
		"account.getPassword":            tg.AccountGetPasswordRequestTypeID,
		"account.updatePasswordSettings": tg.AccountUpdatePasswordSettingsRequestTypeID,
	} {
		f := s.Function(name)
		require.NotNil(t, f, name)
		require.Equal(t, id, f.ID, name)
	}
	for name, id := range map[string]uint32{
		"account.password":              tg.AccountPasswordTypeID,
		"account.passwordInputSettings": tg.AccountPasswordInputSettingsTypeID,
		"inputCheckPasswordSRP":         tg.InputCheckPasswordSRPTypeID,
		"inputCheckPasswordEmpty":       tg.InputCheckPasswordEmptyTypeID,
		"passwordKdfAlgoUnknown":        tg.PasswordKdfAlgoUnknownTypeID,
		"securePasswordKdfAlgoUnknown":  tg.SecurePasswordKdfAlgoUnknownTypeID,
		"securePasswordKdfAlgoSHA512":   tg.SecurePasswordKdfAlgoSHA512TypeID,
		"boolTrue":                      tg.BoolTrueTypeID,
		"passwordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow": tg.
			PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPowTypeID,
	} {
		c := s.Constructor(name)
		require.NotNil(t, c, name)
		require.Equal(t, id, c.ID, name)
	}
}

// TestCleanDir removes only a directory of the harness's own files.
func TestCleanDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "l0")
	require.NoError(t, writeSecret(filepath.Join(dir, sessionA), []byte("{}")))
	require.NoError(t, writeSecret(filepath.Join(dir, passwordFile), []byte("x")))
	st, err := os.Stat(filepath.Join(dir, passwordFile))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	require.NoError(t, cleanDir(dir))
	_, err = os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, cleanDir(dir), "a missing directory is clean")

	require.NoError(t, writeSecret(filepath.Join(dir, sessionB), []byte("{}")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other.txt"), []byte("x"), 0o600))
	require.ErrorIs(t, cleanDir(dir), ErrConfig)
	_, err = os.Stat(filepath.Join(dir, "other.txt"))
	require.NoError(t, err)
}

// TestLabels checks the message tags the read steps rely on.
func TestLabels(t *testing.T) {
	h := &Harness{marker: "tgliteL0r01020304"}
	require.Equal(t, lReply, h.labelOf(h.text(lReply, "")))
	require.Equal(t, lLinkOn, h.labelOf(h.text(lLinkOn, "https://example.com/")))
	require.Empty(t, h.labelOf("tgliteL0r99999999 #text synthetic"))
	require.Empty(t, h.labelOf("hello"))
	var buf bytes.Buffer
	h.out = &buf
	h.record(StepResult{ID: "9.9", Name: "x", Result: Pass, Note: "a\nb"})
	require.Contains(t, buf.String(), "a b")
	require.True(t, strings.HasPrefix(buf.String(), "9.9"))
}
