// Package live is the L0 harness: every flow of package tglite against Telegram's TEST DCs with two test accounts,
// as one test (TestLive) that runs only when TGLITE_LIVE=1 and the application's api id and hash are set (see
// README.md). Without them it skips, and the rest of the package proves the harness offline: the guard tests, and
// the whole run against a fake Telegram on loopback over gotd's tgtest (TestLoopback).
//
// The guards: the client configuration is always tglite.Test with Telegram's test seeds or loopback addresses only
// (checkClientConfig); phone numbers must be test-account numbers, 99966 + the DC digit 1-3 + four digits; the run
// stops before any phone number is sent unless help.getConfig says test_mode. It never prints the api hash, the
// login codes, the cloud password, the phone numbers or session keys.
//
// The package is part of the heavy module, which never ships: it may use gotd's tg and telegram/auth packages for
// the setup steps (the cloud password), never for the flows under test.
package live
