package tglite

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/gotd/td/rpc"
	"github.com/gotd/td/tgerr"
)

// Errors of the client. Telegram's own refusals come back as *tgerr.Error (gotd's type: Code, Message, Type,
// Argument), wrapped by the types below when the client gives them a meaning.
var (
	// ErrNoSession is what a SessionStore's Load returns when it holds no session.
	ErrNoSession = errors.New("tglite: no session")
	// ErrSessionRevoked means Telegram no longer accepts the session's authorization: the auth key is unregistered,
	// the session was ended (from another device, or expired), or the account is deactivated or banned. Nothing but a
	// new login helps. The RPC error that showed it stays in the chain (tgerr.As).
	ErrSessionRevoked = errors.New("tglite: session revoked")
	// ErrAuthKeyDuplicated is a revoked session of a special kind: Telegram saw the same auth key used from two places
	// at once (AUTH_KEY_DUPLICATED) and invalidated it. It also matches ErrSessionRevoked.
	ErrAuthKeyDuplicated = errors.New("tglite: auth key used from two places at once")
	// ErrUnavailable means Telegram could not be reached, did not answer in time, or failed internally (5xx, -503)
	// after the retries the request allowed; the cause stays in the chain. A request that may run at most once (a
	// login step) comes back with it as soon as its fate is unknown.
	ErrUnavailable = errors.New("tglite: Telegram is unavailable")
	// ErrNotRunning is returned for a call made outside Client.Run, or one cut short because Run returned.
	ErrNotRunning = errors.New("tglite: the client is not running")
)

// FloodWaitError is a FLOOD_WAIT_X, FLOOD_PREMIUM_WAIT_X, FLOOD_TEST_PHONE_WAIT_X or SLOWMODE_WAIT_X that the
// client did not wait out: X was above Limits.MaxFloodWait, the request had already waited once, or it may run at
// most once.
type FloodWaitError struct {
	// Wait is how long Telegram asks to wait before the same request.
	Wait time.Duration
	// Err is the RPC error as Telegram sent it.
	Err *tgerr.Error
}

func (e *FloodWaitError) Error() string {
	return fmt.Sprintf("tglite: Telegram asks to wait %s (%s)", e.Wait, e.Err.Type)
}

// Unwrap returns the RPC error.
func (e *FloodWaitError) Unwrap() error { return e.Err }

// FileReferenceError is a FILE_REFERENCE_* refusal: the file reference of a photo or document expired or does not
// match. The caller fetches the message again for a fresh reference and repeats the request once.
type FileReferenceError struct {
	// Err is the RPC error as Telegram sent it.
	Err *tgerr.Error
}

func (e *FileReferenceError) Error() string {
	return "tglite: the file reference is no longer valid (" + e.Err.Message + ")"
}

// Unwrap returns the RPC error.
func (e *FileReferenceError) Unwrap() error { return e.Err }

// errTimeout marks a request attempt that got no answer within Config.RequestTimeout.
var errTimeout = errors.New("tglite: no answer in time")

// action is what the client does about the error of a request.
type action int

const (
	// actFail returns the error as it is.
	actFail action = iota
	// actRevoked returns ErrSessionRevoked.
	actRevoked
	// actMigrateHome switches the home DC to verdict.dc, persists it and repeats the request there.
	actMigrateHome
	// actMigrateFile repeats the request on verdict.dc (FILE_MIGRATE_X).
	actMigrateFile
	// actFloodWait waits verdict.wait and repeats the request once, or returns *FloodWaitError.
	actFloodWait
	// actFileReference returns *FileReferenceError.
	actFileReference
	// actRetryServer repeats the request after a backoff: Telegram failed internally (5xx, -503). The request may
	// or may not have run, so only a request that may be repeated is.
	actRetryServer
	// actRetrySent repeats the request after a backoff: it was sent, but the connection broke or no answer came in
	// time. Its fate is unknown, so only a request that may be repeated is.
	actRetrySent
	// actReinit repeats the request once behind initConnection: Telegram lost the connection's state
	// (CONNECTION_NOT_INITED, CONNECTION_LAYER_INVALID) and refused it, as gotd and Telegram Desktop handle it.
	actReinit
)

func (a action) String() string {
	switch a {
	case actFail:
		return "fail"
	case actRevoked:
		return "revoked"
	case actMigrateHome:
		return "migrate_home"
	case actMigrateFile:
		return "migrate_file"
	case actFloodWait:
		return "flood_wait"
	case actFileReference:
		return "file_reference"
	case actRetryServer:
		return "retry_server"
	case actRetrySent:
		return "retry_sent"
	case actReinit:
		return "reinit"
	default:
		return fmt.Sprintf("action(%d)", int(a))
	}
}

// verdict is the client's reading of an error.
type verdict struct {
	act  action
	dc   int           // actMigrateHome, actMigrateFile
	wait time.Duration // actFloodWait
	rpc  *tgerr.Error  // the RPC error, if the error is one
}

// Error types Telegram sends, as gotd's tgerr parses them: the digits of a message such as FLOOD_WAIT_30 go to
// Argument, the rest is the Type.
var (
	homeMigrate = []string{"PHONE_MIGRATE", "USER_MIGRATE", "NETWORK_MIGRATE"}
	floodWaits  = []string{"FLOOD_WAIT", "FLOOD_PREMIUM_WAIT", "FLOOD_TEST_PHONE_WAIT", "SLOWMODE_WAIT"}
	notInited   = []string{"CONNECTION_NOT_INITED", "CONNECTION_LAYER_INVALID"}
	// revokedTypes are the errors after which the session's authorization is gone: the same list as gotd's
	// telegram.IsAuthLost. SESSION_PASSWORD_NEEDED (401 too) is a login step, not a lost session, and is not here.
	revokedTypes = []string{
		"AUTH_KEY_UNREGISTERED", "AUTH_KEY_INVALID", "SESSION_REVOKED", "SESSION_EXPIRED",
		"USER_DEACTIVATED", "USER_DEACTIVATED_BAN", "AUTH_KEY_DUPLICATED",
	}
)

// classify reads an error of a request. It is pure: the caller decides with the request's own budget (retries,
// hops, at most once) what to do about it.
func classify(err error) verdict {
	if rpcErr, ok := tgerr.As(err); ok {
		return classifyRPC(rpcErr)
	}
	switch {
	case errors.Is(err, errTimeout), errors.Is(err, rpc.ErrResultLost), errors.Is(err, rpc.ErrEngineClosed),
		isTransport(err):
		// No answer in time, or the connection failed or closed around the request: Telegram may have run it (a
		// failed write may be mtproto's resend of a request that went out before).
		return verdict{act: actRetrySent}
	default:
		return verdict{act: actFail}
	}
}

func classifyRPC(e *tgerr.Error) verdict {
	v := verdict{act: actFail, rpc: e}
	switch {
	case e.IsOneOf(homeMigrate...) && e.Argument > 0:
		v.act, v.dc = actMigrateHome, e.Argument
	case e.IsType("FILE_MIGRATE") && e.Argument > 0:
		v.act, v.dc = actMigrateFile, e.Argument
	case e.IsOneOf(notInited...):
		v.act = actReinit
	case e.IsOneOf(floodWaits...):
		v.act, v.wait = actFloodWait, time.Duration(e.Argument)*time.Second
	case e.IsOneOf(revokedTypes...):
		v.act = actRevoked
	case strings.HasPrefix(e.Type, "FILE_REFERENCE_"):
		v.act = actFileReference
	case e.Code >= 500 || e.Code == -503:
		// 500 INTERNAL and friends; -503 is Telegram's "Timeout" while it fetched the answer.
		v.act = actRetryServer
	}
	return v
}

// revoked wraps the RPC error that showed a revoked session.
func revoked(e *tgerr.Error) error {
	if e.IsType("AUTH_KEY_DUPLICATED") {
		return fmt.Errorf("%w (%w): %w", ErrSessionRevoked, ErrAuthKeyDuplicated, e)
	}
	return fmt.Errorf("%w: %w", ErrSessionRevoked, e)
}

// unavailable wraps the cause of an unavailable Telegram.
func unavailable(err error) error {
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// isTransport reports whether err is the connection failing under a request: a network error of a write or read,
// or the peer closing it. A context's end is not one (context.DeadlineExceeded is a net.Error too).
func isTransport(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var op *net.OpError
	return errors.As(err, &op) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF)
}

// isNotInited reports whether Telegram refused a request because it lost the connection's state.
func isNotInited(err error) bool {
	e, ok := tgerr.As(err)
	return ok && e.IsOneOf(notInited...)
}

// isAnswer reports whether err still proves that the connection works: Telegram answered (an RPC error is an
// answer).
func isAnswer(err error) bool {
	if err == nil {
		return true
	}
	_, ok := tgerr.As(err)
	return ok
}

// ctxErr returns the error of a done context, nil while it runs.
func ctxErr(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	return context.Cause(ctx)
}
