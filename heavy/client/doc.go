// Package client holds end-to-end tests of package tglite against gotd's tgtest: two in-process MTProto servers (DC 1
// and DC 2) on loopback, which decode every request with gotd's generated tg package, too heavy for the main module
// (see heavy/README.md).
//
// They check what only a real server implementation shows: the key exchange, the wrappers Telegram reads around every
// request (invokeWithLayer with tdlib.Layer, initConnection with the device, invokeWithoutUpdates), DC migrations,
// flood waits, a revoked session, the authorization exported from the home DC and imported on the other, reconnects
// after the server drops a connection, and idle connections closed and opened again.
package client
