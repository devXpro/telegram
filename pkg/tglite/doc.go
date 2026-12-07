// Package tglite is a light Telegram client for one person at a time.
//
// It keeps one MTProto connection per DC (gotd's mtproto package, copied without PFS into internal/mtproto), opens
// them on demand and closes them when idle, keeps the session (an auth key per DC) in the caller's SessionStore, and
// applies Telegram's error policies: DC migrations, flood waits, revoked sessions and bounded retries. Requests and
// answers are gotd's bin.Encoder and bin.Decoder; the package never imports gotd's tg or telegram packages.
package tglite
