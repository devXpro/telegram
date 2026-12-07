package live

import (
	"errors"
	"os"
	"testing"

	"go.uber.org/zap"
)

// TestLive is L0: the whole run against Telegram's TEST DCs. It skips unless TGLITE_LIVE=1; with it, a refused
// environment fails before anything connects. The step list goes to stdout (go test -v shows it).
func TestLive(t *testing.T) {
	cfg, err := LoadConfig(os.Getenv)
	if errors.Is(err, ErrNotLive) {
		t.Skip("TGLITE_LIVE is not 1: the live run is off (README.md says how to run it)")
	}
	if err != nil {
		t.Fatal(err)
	}
	log := zap.NewNop()
	if os.Getenv(EnvLog) == "1" {
		// The library's Warn and Error logs, which carry no secrets (pkg/tglite's own guarantee).
		l, err := zap.NewDevelopment(zap.IncreaseLevel(zap.WarnLevel))
		if err != nil {
			t.Fatal(err)
		}
		log = l
	}
	h, err := New(cfg, TelegramTestDCs(), os.Stdout, log)
	if err != nil {
		t.Fatal(err)
	}
	h.Run(t)
}
