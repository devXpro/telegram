# `mtproto`: a copy of gotd's package without PFS

This directory is gotd's `mtproto` package, copied so that `pkg/tglite` does not import gotd's generated `tg`
package (922k lines, 5 GB to compile). In gotd v0.179.0 exactly one file of `mtproto` imports `tg`: `bind.go`, the
PFS temporary-key binding (`auth.bindTempAuthKey`, `help.getNearestDc`, `Bool`, one error constant). PFS is off by
default in gotd and was off in this module's v1.0.0, so the copy drops PFS instead of re-implementing those calls.

- Upstream: `github.com/gotd/td` **v0.179.0**, directory `mtproto/` (module hash in `go.sum`:
  `h1:Sjoe8ahUfO6lDdeqQcmct3OcZKx9MPs8NmEgO+CF0PI=`).
- License: MIT, gotd's text with its copyright line in `LICENSE-gotd`.
- Everything else of gotd (`bin`, `crypto`, `exchange`, `mt`, `mtproto/salts`, `proto`, `rpc`, `tdsync`, `tgerr`,
  `tmap`, `transport`, …) is imported from upstream as a normal dependency, not copied.
- Every changed spot carries a `// tglite:` comment: `grep -rn "tglite:" .` lists them all.
- Plan: an upstream PR "mtproto: drop the dependency on tg" (hand-written TL for the three binding calls), sent only
  with the owner's separate OK. Once it is merged, this copy is deleted and upstream `mtproto` is imported again.

## Reproduce the full diff

From the repository root (downloads v0.179.0 into the module cache if it is not there; the hash is checked against
`go.sum`):

```sh
UP="$(GOFLAGS=-mod=mod go list -m -f '{{.Dir}}' github.com/gotd/td@v0.179.0)/mtproto"
diff -ru -x salts -x LICENSE-gotd -x UPSTREAM.md "$UP" pkg/tglite/internal/mtproto
```

Expected: the 6 "Only in" files below, and hunks in 6 production files and 3 test files, all listed here. Nothing
else may differ.

## Files not copied

| File | Why |
|---|---|
| `bind.go` | PFS temporary-key binding; the only production file importing `tg`. |
| `handle_message_fuzz.go` | Build tag `fuzz`; imports `tg`. |
| `conn_pfs_test.go` | Tests of PFS: temp-key renewal, binding errors, the `ENCRYPTED_MESSAGE_INVALID` key policy, `bindRetryDelay`. All of it is gone with PFS. |
| `options_pfs_test.go` | Tests of the removed `EnablePFS`/`TempKeyTTL` defaults. |
| `handle_message_test.go` | `TestConnHandleMessage`, `TestConnHandleMessageCorpus`: decode update payloads with `tg` types. |
| `msg_seq_test.go` | `TestMsgSeq` (seqno of concurrent invokes): uses `tg.Config` as request and response. Covered in `pkg/tglite` by concurrent invokes over a real connection to the loopback test server. |
| `salts/` | Not a file of this package: `github.com/gotd/td/mtproto/salts` is imported from upstream. |

## Patched production code (6 files, 16 hunks)

| # | File | Change | Why |
|---|---|---|---|
| 1 | `options.go` | `Options.EnablePFS` and `Options.TempKeyTTL` removed. | They are the only way into PFS mode: without them `Conn.pfs` is never true. |
| 2 | `options.go` | Constants `defaultTempKeyTTL`, `minTempKeyTTL` removed. | Defaults of the removed `TempKeyTTL`. |
| 3 | `options.go` | `setDefaults`: the `TempKeyTTL` defaults and the `EnablePFS` "Key → PermKey" fallback removed. | Same. |
| 4 | `conn.go` | `New`: the `pfs: opt.EnablePFS` and `tempKeyTTL: opt.TempKeyTTL` assignments removed. | Fields stay at zero: `pfs` is always false. |
| 5 | `conn.go` | `Run`: the `bindTempAuthKey` call removed. | Defined in the dropped `bind.go`. |
| 6 | `conn.go` | `Run`: the `tempKeyRenewal` goroutine removed. | PFS key renewal. |
| 7 | `connect.go` | `connect`: `if c.pfs { return c.connectPFS(ctx) }` removed. | The temporary-key exchange path. |
| 8 | `connect.go` | `connectPFS` removed. | Same. |
| 9 | `connect.go` | `runExchange`: the `ExchangeModeTemporary` → `WithTempMode` branch removed. Its `mode` and `expiresIn` parameters stay, unused. | The only remaining caller, `createAuthKey`, passes `ExchangeModePermanent, 0`; keeping the signature keeps the diff small. |
| 10 | `connect.go` | `createPermAuthKey`, `createTempAuthKey` removed. | PFS key exchanges. |
| 11 | `pfs.go` | `tempKeyRenewalLoop` removed, with its now unused imports (`context`, `time`, `log`). | PFS key renewal. `ErrPFSReconnectRequired` and `ErrPFSDropKeysRequired` stay: inert code below still names them. |
| 12-15 | `ack.go` | `log.Any("msg_ids", buf)` → `log.Int("count", len(buf))` in four log lines (two "Session changed, dropping pending acks" at Debug, "Failed to ACK" at Error, "Ack" at Debug). Marked `// tglite: no log.Any`. | The repository's log guard (`internal/logx`, `TestNoDumpsOfValues`) bans `log.Any` in every Go file outside `vendor/`. The ids carry no secret, but the count says as much for a log. |
| 16 | `handle_ack.go` | `log.Any("msg_ids", ack.MsgIDs)` → `log.Int("count", len(ack.MsgIDs))` ("Received ack", Debug). Same marker. | Same. |

## Patched tests (3 files)

| File | Change | Why |
|---|---|---|
| `conn_test.go` | `newCorpusTracer` removed, and the imports only it used. | An optional helper (upstream marks it `nolint: unused`) that imports `tg`. `newTestClient`, used by many tests, stays as is. |
| `handle_session_created_test.go` | `newTestHandler()` → `nopHandler{}`. | `newTestHandler` lived in the dropped `handle_message_test.go` and decodes with `tg` types; this test only needs a handler that accepts `OnSession`. |
| `session_state_test.go` | The last sub-case ("PFS connections never continue sessions") removed. | It sets `Options.EnablePFS`. |

All other upstream tests are kept unchanged and pass (`go test -race`), including `perm_empty_test.go` and
`TestWireTracerTempKey`, which set the unexported `pfs` field directly to exercise the inert branches below.

## Inert PFS code kept verbatim

`Conn.pfs` is unexported and, after hunk 4, nothing outside this package's own tests sets it. These spots are dead
code and stay unchanged to keep the diff small:

- `conn.go`: the fields `permKey`, `pfsBindingLost`, `permKeyCheck`, `tempKeyExpiry`, `pfs`, `tempKeyTTL`; the
  `if conn.pfs` block in `New`; the `bindingLost` case of the select in `Run` (a nil channel, never ready).
- `connect.go`: the `c.pfs` checks around the dial and connect timeouts (with `pfs` false the whole connect phase is
  bounded by `DialTimeout`, as upstream's non-PFS mode).
- `options.go`: `Options.PermKey` (zero unless a caller sets it; `pkg/tglite` never does).
- `session.go`: `Session.PermKey`, the `c.pfs` checks in `reuseSession` and `releaseSessionState`.
- `session_state.go`: `lastBindAt`, `setLastBind`, `lastBind` (unused).
- `read.go`: the PFS branch of `handleAuthKeyNotFound`. `handle_result.go`: the `AUTH_KEY_PERM_EMPTY` branch.
- `wire_tracer.go`: `TempKey` reporting. `pfs.go`: the two error variables.

## Lint

The repository's `golangci-lint` config excludes this directory from the linters (the formatters still run): the
copy is third-party code reviewed by the diff above. At v0.179.0 the repo config finds 25 issues here: 18 are
upstream style (unused parameters in tests and default callbacks, `math/rand` and int conversions in tests,
ineffectual assignments in `ping_test.go`), 7 are the unused remnants of the PFS removal (hunk 9's parameters,
`permKeyCheck`, `tempKeyTTL`, `lastBindAt`, `setLastBind`, `lastBind`). Fixing them would grow the diff against
upstream.

## Logs

The package logs through `github.com/gotd/log`. `pkg/tglite` maps it onto zap (see `pkg/tglite/log.go`): Debug lines
are dropped, Info goes to zap Debug, Warn and Error stay. Only allowlisted attribute keys pass; any other key, and long
numbers inside strings and error texts, are redacted. At v0.179.0 the one secret logged above Debug is `salt.go`'s
"Salt updated" (`old`, `new`: server salts, at Info): its keys are not on the allowlist. Debug lines carry msg ids,
session ids and `pq` from the key exchange; none reaches the output.

## On every gotd bump

1. Diff upstream old against new: `diff -ru <old>/mtproto <new>/mtproto`. Port every change into this copy and keep
   the `// tglite:` patches. If upstream dropped the `tg` import from `mtproto`, delete this copy instead.
2. Check that `bind.go` and `handle_message_fuzz.go` are still the only files importing `tg`:
   `grep -l '"github.com/gotd/td/tg"' <new>/mtproto/*.go`.
3. Update the version and hash at the top of this file, then re-run the diff command above: it must show only what
   this file lists.
4. Re-run the inventory of log attribute keys in `mtproto`, `rpc`, `exchange` and `tdsync`, and update the allowlist in
   `pkg/tglite/log.go` (unknown keys are redacted meanwhile, so a bump cannot leak, only hide new fields).
5. `go test -race ./pkg/tglite/...` and `go list -deps ./pkg/tglite/... | grep gotd/td/tg` (must print nothing).
