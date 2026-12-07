# heavy: tests against gotd's generated `tg` package

A nested Go module (`github.com/devXpro/telegram/heavy`) for tests that need gotd's generated `tg` package. Compiling
`tg` needs about 6 GB of RAM (the compile of `tg` alone peaked at 5.2 GB RSS with go1.26 on arm64; 23 s on 14 cores,
much longer on small machines), so the main module never imports it: being a separate module, this directory is
invisible to the main module's `./...`, its lint and `go mod vendor`. It is not vendored; it uses the Go module cache,
with `replace github.com/devXpro/telegram => ../` pointing at the code next to it.

## Running

From the repository root:

```sh
go -C heavy test ./...                       # the client tests, the difftests and the seed corpus of FuzzDiff
go -C heavy test -v -run 'Diff|Gotd' ./...   # the difftests, with the counts
go -C heavy test -run '^$' -fuzz '^FuzzDiff$' -fuzztime 5m ./tldiff/
```

The first run downloads gotd into the module cache and compiles `tg`: give it ~6 GB of free RAM. A fuzz run
compiles `tg` once more, with coverage instrumentation.

## `client`: package `pkg/tglite` against gotd's `tgtest`

Two in-process MTProto servers of gotd's `tgtest` (DC 1 and DC 2, loopback only) decode every request with gotd's
`tg` types; a recording handler in front of each reads the generic wrappers off the requests as Telegram does. The
tests run the real client (its copy of `mtproto`, the dialer, `pkg/tl`) against them:

- `TestKeyExchangeAndInit`: key exchange, the key in the store and reused by the next run, `help.getConfig` (gotd's
  layer-236 `Config` read with TDLib's layer-234 schema) refreshing the DC list, and the wrappers: every request in
  `invokeWithoutUpdates`, each connection's first also in `invokeWithLayer(tdlib.Layer, initConnection(…))` with
  the device.
- `TestMigrate`, `TestLoggedInMigration`: `PHONE_MIGRATE_1`, and `USER_MIGRATE_1` for a logged-in user (the
  authorization exported from DC 2 and imported on DC 1 first); the new home DC saved.
- `TestFloodWait`, `TestRevokedSession`: a flood wait waited out, one too long handed to the caller;
  `AUTH_KEY_UNREGISTERED` as `ErrSessionRevoked`.
- `TestExportImportAuthorization`: a sign-in sets the user; a request for DC 1 exports and imports the authorization
  once, the import being DC 1's first request.
- `TestReconnectAfterServerDrop`, `TestIdleCloseAndReopen`: the server drops a connection, the client opens a new one;
  an idle connection is closed and opened again on demand.

```sh
go -C heavy test -race ./client/
```

## `tldiff`: package `pkg/tl` against gotd

TDLib's schema (layer 234, embedded in `pkg/tl/tdlib`) and gotd's (layer 236) declare mostly the same constructors and
functions; the same id is the same declaration.

- `TestDiffConstructors`, `TestDiffFunctions`: 20 random values of every shared constructor and function, built only
  from shared constructors (`tltest` with an `Allow` filter), encoded by `pkg/tl`, decoded by gotd through its
  constructor registry (`tg.TypesConstructorMap`), which must take every byte, and encoded again by gotd: the bytes
  must be the same. gotd cannot pick the query of a generic call (`!X`) from its id, so the test prepares it.
- `TestGoldenAgainstGotd`: hand-made values (a message with a photo and entities, a user with `flags2` fields,
  `invokeWithLayer(initConnection(help.getConfig))`, `messages.sendMessage`) written by gotd's types and by ours.
- `TestDiffMutations`, `FuzzDiff`: damaged or random bytes after a shared constructor id, decoded by both. Where both
  decode them, the two re-encodings must be the same; where one does, the difference must be a known one (below).
- `TestDiffInventory`: what only one side declares.

Known differences, each pinned by a test:

- gotd encodes the elements of `accessPointRule.ips` (`vector<IpPort>`, a bare vector of a boxed type) bare but
  decodes them boxed, so it cannot read back its own encoding (`TestGotdBareVectorBug`). TL, TDLib and `pkg/tl` write
  them boxed, and gotd decodes `pkg/tl`'s bytes.
- gotd reads the count of a bare vector without checking its sign, so a negative count is an empty vector there;
  `pkg/tl` refuses it, as TDLib does (counts are unsigned).
- gotd keeps the flags bits a schema does not define and writes them back; `pkg/tl` ignores them.
- `users.userFull` is shared but cannot be compared: its `UserFull` is `userFull#b90c2afd` in layer 234 and
  `userFull#12c774ad` in 236.
