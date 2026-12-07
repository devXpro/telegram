package tglite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gotd/log"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func observed(level zapcore.Level) (*zap.Logger, *observer.ObservedLogs) {
	core, logs := observer.New(level)
	return zap.New(core), logs
}

func TestGotdLogLevels(t *testing.T) {
	ctx := context.Background()
	zl, logs := observed(zap.DebugLevel)
	l := newGotdLog(zl)

	require.False(t, l.Enabled(ctx, log.LevelDebug), "gotd's debug lines never pass")
	require.True(t, l.Enabled(ctx, log.LevelInfo))
	l.Log(ctx, log.LevelDebug, "Handle message", log.Int64("msg_id", 1))
	l.Log(ctx, log.LevelInfo, "Key already exists")
	l.Log(ctx, log.LevelWarn, "Ignoring rejected message")
	l.Log(ctx, log.LevelError, "Failed to process message")
	l.Log(ctx, log.LevelError+4, "worse")

	entries := logs.AllUntimed()
	require.Len(t, entries, 4)
	require.Equal(t, "Key already exists", entries[0].Message)
	require.Equal(t, zapcore.DebugLevel, entries[0].Level)
	require.Equal(t, zapcore.WarnLevel, entries[1].Level)
	require.Equal(t, zapcore.ErrorLevel, entries[2].Level)
	require.Equal(t, zapcore.ErrorLevel, entries[3].Level)

	// At zap's Info level the mapped Info lines are off too.
	zl, logs = observed(zap.InfoLevel)
	l = newGotdLog(zl)
	require.False(t, l.Enabled(ctx, log.LevelInfo))
	require.True(t, l.Enabled(ctx, log.LevelWarn))
	l.Log(ctx, log.LevelInfo, "Salt updated", log.Int64("old", 1), log.Int64("new", 2))
	require.Zero(t, logs.Len())
}

func TestGotdLogRedacts(t *testing.T) {
	ctx := context.Background()
	zl, logs := observed(zap.DebugLevel)
	l := log.With(log.Named(newGotdLog(zl), "mtproto"), log.Int("count", 3), log.Int64("unique_id", 1234567890123))

	// mtproto's "Salt updated" carries both server salts.
	l.Log(ctx, log.LevelInfo, "Salt updated", log.Int64("old", 0x1122334455667788), log.Int64("new", -5))
	l.Log(ctx, log.LevelWarn, "Ignoring rejected message",
		log.Error(errors.New("message rejected: invalid session (got 1234567890123456789, expected 42)")),
		log.Group("", log.Uint64("type_id", 0x62d6b459), log.String("type_name", "msgs_ack")),
		log.Duration("elapsed", 1250*time.Millisecond),
		log.Bool("sent", true),
		log.String("nonce", "aabbccddeeff00112233445566778899"),
		log.Int64("pq", 17),
		log.Group("conn", log.Int64("old", 5), log.Int("count", 2)),
	)

	entries := logs.AllUntimed()
	require.Len(t, entries, 2)
	require.Equal(t, "mtproto", entries[0].LoggerName)
	ctx0 := entries[0].ContextMap()
	require.Equal(t, int64(3), ctx0["count"])
	require.Equal(t, redacted, ctx0["unique_id"])
	require.Equal(t, redacted, ctx0["old"])
	require.Equal(t, redacted, ctx0["new"])

	ctx1 := entries[1].ContextMap()
	require.Equal(t, "message rejected: invalid session (got [redacted], expected 42)", ctx1["error"])
	require.Equal(t, uint64(0x62d6b459), ctx1["type_id"])
	require.Equal(t, "msgs_ack", ctx1["type_name"])
	require.Equal(t, 1250*time.Millisecond, ctx1["elapsed"])
	require.Equal(t, true, ctx1["sent"])
	require.Equal(t, redacted, ctx1["nonce"])
	require.Equal(t, redacted, ctx1["pq"])
	require.Equal(t, redacted, ctx1["conn.old"])
	require.Equal(t, int64(2), ctx1["conn.count"])
}

func TestRedactText(t *testing.T) {
	for in, want := range map[string]string{
		"":                                       "",
		"read: EOF":                              "read: EOF",
		"invalid session (got 9876543210)":       "invalid session (got [redacted])",
		"retry required: 00112233445566778899aa": "retry required: [redacted]",
		"dh_hen_fail: AABBCCDDEEFF0011":          "dh_hen_fail: [redacted]",
		"12345678":                               "[redacted]",
		"-1234567890123456789 and 7":             "-[redacted] and 7",
		"waited 1.250000000s":                    "waited 1.250000000s",
		"took 1.123456789s":                      "took 1.123456789s",
		"type 0x62d6b459":                        "type 0x62d6b459",
		"short ids 1234567 and deadbeef":         "short ids 1234567 and deadbeef",
		"+00012345678":                           "+[redacted]",
		"rpc error code 420: FLOOD_WAIT (30)":    "rpc error code 420: FLOOD_WAIT (30)",
	} {
		require.Equal(t, want, redactText(in), in)
	}
}

func TestErrField(t *testing.T) {
	require.Equal(t, zap.Skip(), errField(nil))
	f := errField(errors.New("bad message id 7340032000123456789"))
	require.Equal(t, "error", f.Key)
	require.Equal(t, "bad message id [redacted]", f.String)
}
