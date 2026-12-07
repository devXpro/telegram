package live

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/devXpro/telegram/pkg/tglite"
)

// The environment the live run reads. Nothing else configures it.
const (
	// EnvLive must be "1" for anything to run.
	EnvLive = "TGLITE_LIVE"
	// EnvAPIID and EnvAPIHash are the application's api_id and api_hash (my.telegram.org). Required.
	EnvAPIID   = "TG_API_ID"
	EnvAPIHash = "TG_API_HASH"
	// EnvPhoneA and EnvPhoneB are the two test accounts, 99966XYYYY on the same test DC X. Both or neither: without
	// them the harness picks random numbers of the format, which Telegram may no longer provision (see README).
	EnvPhoneA = "TG_PHONE_A"
	EnvPhoneB = "TG_PHONE_B"
	// EnvDC is the test DC (1-3) of random phones. Default 2; with phones it must agree with them.
	EnvDC = "TG_TEST_DC"
	// EnvDir is the scratch directory for the sessions and the generated password. Default: $TMPDIR/tglite-l0.
	EnvDir = "TGLITE_LIVE_DIR"
	// EnvImageURL is a stable public image URL for the photo-by-URL step; without it the step is skipped.
	EnvImageURL = "TG_TEST_IMAGE_URL"
	// EnvLinkURL is the link of the link-preview steps. Default DefaultLinkURL.
	EnvLinkURL = "TG_TEST_LINK_URL"
	// EnvPassword is account A's cloud password when A already has one; without it the harness makes one.
	EnvPassword = "TG_TEST_PASSWORD"
	// EnvLog = "1" prints the library's Warn and Error logs (no secrets in them) to stderr.
	EnvLog = "TGLITE_LIVE_LOG"
	// EnvClean = "1" removes the scratch directory at the end.
	EnvClean = "TGLITE_LIVE_CLEAN"
)

// DefaultLinkURL is the link the link-preview steps send.
const DefaultLinkURL = "https://telegram.org/"

// testPhone is Telegram's format of test-account numbers: 99966, the DC digit (1-3), four digits.
var testPhone = regexp.MustCompile(`^99966[1-3]\d{4}$`)

// apiHash is the format of an api_hash: 32 hex digits.
var apiHash = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

// The guard's refusals. None of them quotes the value it refuses.
var (
	// ErrNotLive: TGLITE_LIVE is not "1". The live test skips on it; it is the only refusal that is not a failure.
	ErrNotLive = errors.New("live: TGLITE_LIVE is not 1: the live run is off")
	// ErrConfig is any other refusal of the environment.
	ErrConfig = errors.New("live: refused")
)

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrConfig}, args...)...)
}

// Config is the live run's configuration. Its String form shows no api hash and no password.
type Config struct {
	APIID   int
	APIHash string
	// DC is the test DC both accounts live on (1-3).
	DC int
	// PhoneA and PhoneB are the test accounts; RandomPhones says the harness picked them.
	PhoneA, PhoneB string
	RandomPhones   bool
	// Dir is the scratch directory.
	Dir string
	// ImageURL is the photo-by-URL step's image; "" skips that step.
	ImageURL string
	// LinkURL is the link-preview steps' link.
	LinkURL string
	// Password is A's known cloud password; "" makes one.
	Password string
	// Clean removes Dir at the end.
	Clean bool
}

// String shows the shape of the configuration, never the api hash, the password or the phone numbers.
func (c Config) String() string {
	return fmt.Sprintf("live.Config{APIID:%d DC:%d RandomPhones:%t Dir:%q ImageURL:%t Password:%t Clean:%t}",
		c.APIID, c.DC, c.RandomPhones, c.Dir, c.ImageURL != "", c.Password != "", c.Clean)
}

// GoString is String.
func (c Config) GoString() string { return c.String() }

// LoadConfig reads the configuration from the environment (getenv, os.Getenv in the live test) and checks it.
func LoadConfig(getenv func(string) string) (Config, error) {
	if getenv(EnvLive) != "1" {
		return Config{}, ErrNotLive
	}
	var c Config
	id, err := strconv.Atoi(strings.TrimSpace(getenv(EnvAPIID)))
	if err != nil || id <= 0 {
		return Config{}, refuse("%s must be a positive number", EnvAPIID)
	}
	c.APIID = id
	c.APIHash = strings.TrimSpace(getenv(EnvAPIHash))
	if !apiHash.MatchString(c.APIHash) {
		return Config{}, refuse("%s must be 32 hex digits", EnvAPIHash)
	}
	if s := strings.TrimSpace(getenv(EnvDC)); s != "" {
		dc, err := strconv.Atoi(s)
		if err != nil || dc < 1 || dc > 3 {
			return Config{}, refuse("%s must be 1, 2 or 3", EnvDC)
		}
		c.DC = dc
	}
	c.PhoneA, c.PhoneB = strings.TrimSpace(getenv(EnvPhoneA)), strings.TrimSpace(getenv(EnvPhoneB))
	switch {
	case c.PhoneA == "" && c.PhoneB == "":
		if c.DC == 0 {
			c.DC = 2
		}
		if c.PhoneA, c.PhoneB, err = randomPhones(c.DC); err != nil {
			return Config{}, err
		}
		c.RandomPhones = true
	case c.PhoneA == "" || c.PhoneB == "":
		return Config{}, refuse("set both %s and %s, or neither", EnvPhoneA, EnvPhoneB)
	default:
		dc := phoneDC(c.PhoneA)
		if c.DC == 0 {
			c.DC = dc
		}
		if c.DC != dc {
			return Config{}, refuse("%s disagrees with the phones' DC", EnvDC)
		}
	}
	c.Dir = strings.TrimSpace(getenv(EnvDir))
	if c.Dir == "" {
		c.Dir = filepath.Join(os.TempDir(), "tglite-l0")
	}
	c.ImageURL = strings.TrimSpace(getenv(EnvImageURL))
	c.LinkURL = strings.TrimSpace(getenv(EnvLinkURL))
	if c.LinkURL == "" {
		c.LinkURL = DefaultLinkURL
	}
	c.Password = getenv(EnvPassword)
	c.Clean = getenv(EnvClean) == "1"
	return c, c.Validate()
}

// Validate checks what every run needs, live or on loopback: test-account phones on one test DC, two different
// accounts, an api id and hash, a scratch directory, usable URLs.
func (c Config) Validate() error {
	if c.APIID <= 0 || c.APIHash == "" {
		return refuse("an api id and an api hash are required")
	}
	if c.DC < 1 || c.DC > 3 {
		return refuse("the test DC must be 1, 2 or 3")
	}
	for _, p := range []string{c.PhoneA, c.PhoneB} {
		if !testPhone.MatchString(p) {
			return refuse("a phone is not a test-account number (99966 + DC digit 1-3 + 4 digits)")
		}
		if phoneDC(p) != c.DC {
			return refuse("both phones must be on the test DC")
		}
	}
	if c.PhoneA == c.PhoneB {
		return refuse("A and B must be two different test accounts")
	}
	if c.Dir == "" || !filepath.IsAbs(c.Dir) {
		return refuse("the scratch directory must be an absolute path")
	}
	if c.ImageURL != "" {
		if _, err := tglite.InputMediaPhotoExternal(c.ImageURL); err != nil {
			return refuse("%s is not an http(s) URL Telegram can fetch", EnvImageURL)
		}
	}
	if _, err := tglite.InputMediaWebPage(c.LinkURL); err != nil {
		return refuse("%s is not an http(s) URL", EnvLinkURL)
	}
	return nil
}

// phoneDC is the DC digit of a test-account number (checked by testPhone).
func phoneDC(phone string) int {
	if len(phone) < 6 {
		return 0
	}
	return int(phone[5] - '0')
}

// randomPhones picks two different test-account numbers on dc.
func randomPhones(dc int) (a, b string, _ error) {
	pick := func() (string, error) {
		n, err := rand.Int(rand.Reader, big.NewInt(10000))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("99966%d%04d", dc, n.Int64()), nil
	}
	for {
		var err error
		if a, err = pick(); err != nil {
			return "", "", err
		}
		if b, err = pick(); err != nil {
			return "", "", err
		}
		if a != b {
			return a, b, nil
		}
	}
}

// loginCode is a test account's login code: the DC digit, as many times as Telegram says the code is long (five
// when it does not say).
func loginCode(phone string, length int) string {
	if length <= 0 {
		length = 5
	}
	return strings.Repeat(phone[5:6], length)
}

// checkClientConfig is the last guard before any client exists: the test environment only, and either Telegram's
// built-in test seeds or a server on this machine.
func checkClientConfig(c tglite.Config) error {
	if c.Env != tglite.Test {
		return refuse("the client must use Telegram's test environment")
	}
	if c.Dial != nil {
		return refuse("the client must dial directly")
	}
	if len(c.PublicKeys) > 0 && len(c.DCs) == 0 {
		return refuse("custom server keys are for a loopback server only")
	}
	for _, o := range c.DCs {
		ip := net.ParseIP(o.IP)
		if ip == nil || !ip.IsLoopback() {
			return refuse("DC addresses other than the test seeds must be loopback")
		}
	}
	if c.HomeDC != 0 && (c.HomeDC < 1 || c.HomeDC > 3) {
		return refuse("the home DC must be a test DC")
	}
	return nil
}
