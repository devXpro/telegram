// Package logx makes the module's logger: JSON lines on stdout, through a core that blanks every field whose key
// names personal data, whoever logs it. The module never logs a phone number, a login code, a password, an SRP
// value, a message text or a chat name in the first place, and the Telegram client (pkg/tglite) logs through its own
// redacting adapter; the core is the second line.
package logx

import (
	"io"
	"strings"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Redacted replaces the value of a field whose key names personal data.
const Redacted = "[redacted]"

// sensitive are the field keys whose values never reach a log line.
var sensitive = map[string]bool{
	"username": true, "user_first_name": true, "first_name": true, "last_name": true, "name": true, "title": true,
	"phone": true, "phone_number": true, "code": true, "phone_code": true, "password": true, "hash": true,
	"api_hash": true, "message": true, "text": true, "appeal_url": true, "key_id": true, "auth_key": true,
	"url": true, "file_name": true, "caption": true,
}

// New returns a logger that writes JSON lines to w at level and up.
func New(w io.Writer, level zapcore.Level) *zap.Logger {
	enc := zap.NewProductionEncoderConfig()
	enc.TimeKey = "time"
	enc.EncodeTime = zapcore.ISO8601TimeEncoder
	core := zapcore.NewCore(zapcore.NewJSONEncoder(enc), zapcore.AddSync(w), level)
	return zap.New(redactor{core})
}

// redactor is a zapcore.Core that blanks sensitive fields before the wrapped core sees them.
type redactor struct{ zapcore.Core }

func (r redactor) With(fields []zapcore.Field) zapcore.Core {
	return redactor{r.Core.With(redact(fields))}
}

func (r redactor) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if r.Enabled(e.Level) {
		return ce.AddCore(e, r)
	}
	return ce
}

func (r redactor) Write(e zapcore.Entry, fields []zapcore.Field) error {
	return r.Core.Write(e, redact(fields))
}

func redact(fields []zapcore.Field) []zapcore.Field {
	out := fields
	copied := false
	for i, f := range fields {
		if !sensitive[strings.ToLower(f.Key)] {
			continue
		}
		if !copied {
			out = append([]zapcore.Field(nil), fields...)
			copied = true
		}
		out[i] = zap.String(f.Key, Redacted)
	}
	return out
}
