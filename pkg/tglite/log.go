package tglite

import (
	"context"
	"regexp"

	"github.com/gotd/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// redacted replaces a value that must not reach a log.
const redacted = "[redacted]"

// gotdLog is the logger of gotd's packages under the client (mtproto, rpc, exchange, tdsync), on top of zap:
//
//   - their Debug lines never reach the output, whatever zap's level: they carry msg ids, session ids, the
//     key exchange's pq and the like;
//   - Info goes to zap's Debug (connection chatter: "Key already exists", "Auth key generated");
//   - Warn and Error stay Warn and Error;
//   - only the attribute keys in gotdKeys keep their values, every other key is redacted. At gotd v0.179.0 the one
//     secret above Debug is mtproto's "Salt updated" (Info, keys "old" and "new": server salts); a key a gotd bump
//     adds is redacted until it is reviewed;
//   - strings (error texts included) lose their long numbers (redactText).
type gotdLog struct{ l *zap.Logger }

func newGotdLog(l *zap.Logger) log.Logger { return gotdLog{l: l} }

// gotdKeys are the attribute keys of gotd v0.179.0's mtproto, rpc, exchange and tdsync log lines that carry no secret.
// Reviewed: none of them is a key, key id, salt, nonce, phone number, code or message content.
var gotdKeys = map[string]bool{
	"msg_id": true, "msg_ids": true, "bad_msg_id": true, "first_msg_id": true, "ack_id": true, "ping_id": true,
	"seq_no": true, "content_messages": true, "count": true, "pending": true, "retries": true, "max_retries": true,
	"code": true, "err_code": true, "err_msg": true, "error": true, "reason": true, "sent": true, "g": true,
	"task": true, "type_id": true, "type_name": true, "size_bytes": true, "unanswered_bytes": true,
	"elapsed": true, "waited": true, "duration": true, "took": true, "timeout": true, "retry_interval": true,
	"offset": true, "server_time_offset": true, "time_difference": true, "first_msg_time": true,
	"server_time": true, "local": true, "context_deadline": true, "expires_at": true, "renew_at": true,
}

// zapLevelOf maps gotd's level; false drops the line.
func zapLevelOf(l log.Level) (zapcore.Level, bool) {
	switch {
	case l < log.LevelInfo:
		return 0, false
	case l < log.LevelWarn:
		return zapcore.DebugLevel, true
	case l < log.LevelError:
		return zapcore.WarnLevel, true
	default:
		return zapcore.ErrorLevel, true
	}
}

func (g gotdLog) Enabled(_ context.Context, level log.Level) bool {
	zl, ok := zapLevelOf(level)
	return ok && g.l.Core().Enabled(zl)
}

func (g gotdLog) Log(_ context.Context, level log.Level, msg string, attrs ...log.Attr) {
	zl, ok := zapLevelOf(level)
	if !ok {
		return
	}
	if ce := g.l.Check(zl, msg); ce != nil {
		ce.Write(gotdFields(attrs)...)
	}
}

func (g gotdLog) With(attrs ...log.Attr) log.Logger {
	return gotdLog{l: g.l.With(gotdFields(attrs)...)}
}

func (g gotdLog) Named(name string) log.Logger { return gotdLog{l: g.l.Named(name)} }

func gotdFields(attrs []log.Attr) []zap.Field {
	out := make([]zap.Field, 0, len(attrs))
	for _, a := range attrs {
		out = appendGotdField(out, a)
	}
	return out
}

func appendGotdField(out []zap.Field, a log.Attr) []zap.Field {
	v := a.Value
	if v.Kind() == log.KindGroup {
		if a.Key == "" {
			// An inline group (gotd's type_id/type_name): its members stand on their own.
			for _, m := range v.Group() {
				out = appendGotdField(out, m)
			}
			return out
		}
		return append(out, zap.Object(a.Key, gotdGroup(v.Group())))
	}
	if !gotdKeys[a.Key] {
		return append(out, zap.String(a.Key, redacted))
	}
	switch v.Kind() {
	case log.KindInt64:
		return append(out, zap.Int64(a.Key, v.Int64()))
	case log.KindUint64:
		return append(out, zap.Uint64(a.Key, v.Uint64()))
	case log.KindFloat64:
		return append(out, zap.Float64(a.Key, v.Float64()))
	case log.KindBool:
		return append(out, zap.Bool(a.Key, v.Bool()))
	case log.KindDuration:
		return append(out, zap.Duration(a.Key, v.Duration()))
	case log.KindTime:
		return append(out, zap.Time(a.Key, v.Time()))
	default: // strings, errors, anything else: as text, without long numbers
		return append(out, zap.String(a.Key, redactText(v.String())))
	}
}

// gotdGroup is a named group of gotd attributes, under the same rules as the others.
type gotdGroup []log.Attr

func (g gotdGroup) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	for _, f := range gotdFields(g) {
		f.AddTo(enc)
	}
	return nil
}

// longNumber is a run of 16+ hex digits or 8+ decimal digits that does not follow a hex digit or a dot: the shape
// of an auth key id, salt, session id, nonce or phone number printed into a text. The fraction of a duration
// ("1.25s", up to 9 digits) and an 8-digit type id ("0x62d6b459") are left alone.
var longNumber = regexp.MustCompile(`(^|[^.0-9A-Fa-f])([0-9A-Fa-f]{16,}|[0-9]{8,})`)

// redactText blanks the long numbers of s.
func redactText(s string) string {
	return longNumber.ReplaceAllString(s, "${1}"+redacted)
}

// errField logs err as text without long numbers: errors from the protocol layers can quote ids and salts.
func errField(err error) zap.Field {
	if err == nil {
		return zap.Skip()
	}
	return zap.String("error", redactText(err.Error()))
}
