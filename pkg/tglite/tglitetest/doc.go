// Package tglitetest is an in-memory Telegram for tests of code built on package tglite: accounts with login codes and
// cloud passwords (checked by SRP, as Telegram does), users, groups and channels, chat lists, messages with photos and
// documents whose bytes can be downloaded, uploads, sends, read marks, and the errors a test asks for.
//
// The fake sits behind the real stack: a tglite.Client configured with Telegram.Configure dials in-memory pipes
// instead of the network, runs MTProto over them (gotd's server side of the key exchange and of the encryption), and
// every request is decoded with TDLib's schema (package tdlib) as Telegram decodes it. Nothing leaves the process: an
// address that is not one of the fake's DCs is refused, and Refused counts such dials.
//
// A session without a key gets pre-shared auth keys on every DC of the fake, as if an earlier run had made them, so a
// test does not pay for key exchanges; Exchange keeps the real exchange for the tests about it.
//
// The fake keeps no secret of its own worth protecting: its login codes, passwords and keys exist only for tests.
package tglitetest
