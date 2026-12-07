package tglite

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/gotd/td/rpc"
	"github.com/gotd/td/tgerr"
	"github.com/stretchr/testify/require"
)

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		err  error
		act  action
		dc   int
		wait time.Duration
	}{
		{tgerr.New(303, "PHONE_MIGRATE_4"), actMigrateHome, 4, 0},
		{tgerr.New(303, "USER_MIGRATE_5"), actMigrateHome, 5, 0},
		{tgerr.New(303, "NETWORK_MIGRATE_1"), actMigrateHome, 1, 0},
		{tgerr.New(303, "FILE_MIGRATE_3"), actMigrateFile, 3, 0},
		// A migration without a DC is not followed.
		{tgerr.New(303, "PHONE_MIGRATE"), actFail, 0, 0},
		{tgerr.New(303, "STATS_MIGRATE_2"), actFail, 0, 0},
		{tgerr.New(420, "FLOOD_WAIT_30"), actFloodWait, 0, 30 * time.Second},
		{tgerr.New(420, "FLOOD_PREMIUM_WAIT_7"), actFloodWait, 0, 7 * time.Second},
		{tgerr.New(420, "FLOOD_TEST_PHONE_WAIT_12"), actFloodWait, 0, 12 * time.Second},
		{tgerr.New(420, "SLOWMODE_WAIT_300"), actFloodWait, 0, 300 * time.Second},
		{tgerr.New(401, "AUTH_KEY_UNREGISTERED"), actRevoked, 0, 0},
		{tgerr.New(401, "AUTH_KEY_INVALID"), actRevoked, 0, 0},
		{tgerr.New(401, "SESSION_REVOKED"), actRevoked, 0, 0},
		{tgerr.New(401, "SESSION_EXPIRED"), actRevoked, 0, 0},
		{tgerr.New(401, "USER_DEACTIVATED"), actRevoked, 0, 0},
		{tgerr.New(401, "USER_DEACTIVATED_BAN"), actRevoked, 0, 0},
		{tgerr.New(406, "AUTH_KEY_DUPLICATED"), actRevoked, 0, 0},
		// A login step, not a lost session.
		{tgerr.New(401, "SESSION_PASSWORD_NEEDED"), actFail, 0, 0},
		{tgerr.New(400, "FILE_REFERENCE_EXPIRED"), actFileReference, 0, 0},
		{tgerr.New(400, "FILE_REFERENCE_INVALID"), actFileReference, 0, 0},
		{tgerr.New(500, "INTERNAL_SERVER_ERROR"), actRetryServer, 0, 0},
		{tgerr.New(500, "RPC_CALL_FAIL"), actRetryServer, 0, 0},
		{tgerr.New(503, "SERVICE_UNAVAILABLE"), actRetryServer, 0, 0},
		{tgerr.New(-503, "Timeout"), actRetryServer, 0, 0},
		{tgerr.New(400, "PEER_ID_INVALID"), actFail, 0, 0},
		{tgerr.New(403, "CHAT_WRITE_FORBIDDEN"), actFail, 0, 0},
		{fmt.Errorf("wrapped: %w", tgerr.New(420, "FLOOD_WAIT_3")), actFloodWait, 0, 3 * time.Second},
		{tgerr.New(400, "CONNECTION_NOT_INITED"), actReinit, 0, 0},
		{tgerr.New(400, "CONNECTION_LAYER_INVALID"), actReinit, 0, 0},
		{tgerr.New(400, "CONNECTION_API_ID_INVALID"), actFail, 0, 0},
		{errTimeout, actRetrySent, 0, 0},
		{fmt.Errorf("retryUntilAck: send: %w", &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}),
			actRetrySent, 0, 0},
		{fmt.Errorf("read: %w", io.EOF), actRetrySent, 0, 0},
		{fmt.Errorf("read: %w", io.ErrUnexpectedEOF), actRetrySent, 0, 0},
		{fmt.Errorf("send: %w", net.ErrClosed), actRetrySent, 0, 0},
		// A context's end is the caller's, not the connection's.
		{context.DeadlineExceeded, actFail, 0, 0},
		{&net.OpError{Op: "read", Net: "tcp", Err: context.DeadlineExceeded}, actFail, 0, 0},
		{fmt.Errorf("send: %w", rpc.ErrEngineClosed), actRetrySent, 0, 0},
		{fmt.Errorf("engine forcibly closed: %w: %w", rpc.ErrResultLost, context.Canceled), actRetrySent, 0, 0},
		{context.Canceled, actFail, 0, 0},
		{errors.New("decode: unexpected type"), actFail, 0, 0},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			v := classify(tc.err)
			require.Equal(t, tc.act, v.act, "action %s", v.act)
			require.Equal(t, tc.dc, v.dc)
			require.Equal(t, tc.wait, v.wait)
			if rpcErr, ok := tgerr.As(tc.err); ok {
				require.Same(t, rpcErr, v.rpc)
			} else {
				require.Nil(t, v.rpc)
			}
		})
	}
}

func TestRevoked(t *testing.T) {
	unregistered := tgerr.New(401, "AUTH_KEY_UNREGISTERED")
	err := revoked(unregistered)
	require.ErrorIs(t, err, ErrSessionRevoked)
	require.NotErrorIs(t, err, ErrAuthKeyDuplicated)
	got, ok := tgerr.As(err)
	require.True(t, ok)
	require.Same(t, unregistered, got)

	dup := revoked(tgerr.New(406, "AUTH_KEY_DUPLICATED"))
	require.ErrorIs(t, dup, ErrSessionRevoked)
	require.ErrorIs(t, dup, ErrAuthKeyDuplicated)
	require.True(t, tgerr.Is(dup, "AUTH_KEY_DUPLICATED"))
}

func TestErrorTypes(t *testing.T) {
	flood := &FloodWaitError{Wait: 42 * time.Second, Err: tgerr.New(420, "FLOOD_WAIT_42")}
	require.Equal(t, "tglite: Telegram asks to wait 42s (FLOOD_WAIT)", flood.Error())
	var asFlood *FloodWaitError
	require.ErrorAs(t, fmt.Errorf("call: %w", flood), &asFlood)
	require.True(t, tgerr.Is(flood, "FLOOD_WAIT"))

	ref := &FileReferenceError{Err: tgerr.New(400, "FILE_REFERENCE_EXPIRED")}
	require.Equal(t, "tglite: the file reference is no longer valid (FILE_REFERENCE_EXPIRED)", ref.Error())
	require.True(t, tgerr.Is(ref, "FILE_REFERENCE_EXPIRED"))

	un := unavailable(rpc.ErrEngineClosed)
	require.ErrorIs(t, un, ErrUnavailable)
	require.ErrorIs(t, un, rpc.ErrEngineClosed)
}

func TestIsAnswer(t *testing.T) {
	require.True(t, isAnswer(nil))
	require.True(t, isAnswer(tgerr.New(400, "PEER_ID_INVALID")))
	require.True(t, isAnswer(fmt.Errorf("x: %w", tgerr.New(420, "FLOOD_WAIT_1"))))
	require.False(t, isAnswer(rpc.ErrEngineClosed))
	require.False(t, isAnswer(errTimeout))
}

func TestCtxErr(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	require.NoError(t, ctxErr(ctx))
	cancel(ErrNotRunning)
	require.ErrorIs(t, ctxErr(ctx), ErrNotRunning)
}
