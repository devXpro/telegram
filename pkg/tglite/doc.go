// Package tglite is a light Telegram client for one person at a time.
//
// It keeps one MTProto connection per DC (gotd's mtproto package, copied without PFS into internal/mtproto), opens
// them on demand and closes them when idle, keeps the session (an auth key per DC) in the caller's SessionStore, and
// applies Telegram's error policies: DC migrations, flood waits, revoked sessions and bounded retries. Requests are
// TL calls of TDLib's schema (package tl, layer tdlib.Layer) or the caller's own gotd bin.Encoder and bin.Decoder; the
// package never imports gotd's tg or telegram packages.
//
// Every connection starts with invokeWithLayer and initConnection (Config.Device), and every request asks for no
// updates (invokeWithoutUpdates): the client reads on demand. The first connection to the home DC in a run refreshes
// the DC list (help.getConfig). A logged-in session's requests to other DCs carry its authorization there first
// (auth.exportAuthorization, auth.importAuthorization), once per DC and key.
//
// # One Client per person
//
// A process must hold at most one Client, and run at most one Run, per person's session. Telegram invalidates an
// auth key it sees used from two places at once (AUTH_KEY_DUPLICATED, reported as ErrAuthKeyDuplicated): two Clients
// over the same stored session in one process would log the person out. The module keeps a registry of one Client
// per person; deploys stop the old process before the new one starts.
package tglite
