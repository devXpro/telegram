// Package testlog captures the module's log output in tests, at Debug, through the module's own logger (logx).
package testlog

import (
	"bytes"
	"regexp"
	"sync"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/devXpro/telegram/internal/logx"
)

// Buffer is a goroutine-safe log sink.
type Buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

// String is everything logged so far.
func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// New returns the module's logger at Debug and the buffer it writes to.
func New() (*zap.Logger, *Buffer) {
	b := &Buffer{}
	return logx.New(b, zapcore.DebugLevel), b
}

// HasNumber reports whether s holds n as a whole number, with no digit right before or after it. A short numeric
// secret (a login code, a phone number) is checked with it: as a plain substring it is "found" by chance inside the
// durations, ids and salts of the logs, while a real leak ("code":"35187", code=35187) still shows. Check every form
// of a phone number: 20001 is not found inside +9996620001. Long random markers stay plain substring checks.
func HasNumber(s, n string) bool {
	return regexp.MustCompile(`(^|[^0-9])` + regexp.QuoteMeta(n) + `([^0-9]|$)`).MatchString(s)
}
