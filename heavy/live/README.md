# live: the L0 harness (`pkg/tglite` against Telegram's TEST DCs)

`TestLive` runs every flow of `pkg/tglite` with two test accounts, A and B, on one of Telegram's **test** DCs, as one
command. It is off unless `TGLITE_LIVE=1`; then it refuses to start unless the environment below holds. It never
touches production:

- every client is `tglite.Config{Env: tglite.Test}`, with tglite's built-in test-DC seeds; any other address must be
  loopback, and custom server keys are allowed only with loopback addresses (`checkClientConfig`);
- phone numbers must match `^99966[1-3]\d{4}$` (99966, the DC digit, four digits), both on the same DC;
- before any phone number is sent, `help.getConfig` must say `test_mode`; otherwise the run stops and the cleanup sends
  nothing either.

The report (stdout) never shows the api hash, login codes, the cloud password, phone numbers or session keys.

## Running it

From the repository root, with the values in the environment (type the secrets at a prompt, not on the command line):

```sh
read -rs TG_API_HASH && export TG_API_HASH        # 32 hex digits, from my.telegram.org
export TG_API_ID=...                               # the app's api_id
export TG_PHONE_A=99966XAAAA TG_PHONE_B=99966XBBBB # two test accounts on test DC X (see "Test accounts")
export TG_TEST_IMAGE_URL=https://...               # a stable public JPEG/PNG for the photo-by-URL step
TGLITE_LIVE=1 go -C heavy test -v -count=1 -timeout 30m -run '^TestLive$' ./live/
```

| Variable | Required | Meaning |
|---|---|---|
| `TGLITE_LIVE` | yes, `1` | the switch; anything else skips the live run |
| `TG_API_ID`, `TG_API_HASH` | yes | the application (my.telegram.org); the hash must be 32 hex digits |
| `TG_PHONE_A`, `TG_PHONE_B` | both or neither | the two test accounts; without them, random numbers of the format (see below) |
| `TG_TEST_DC` | no | the test DC (1-3) of random phones, default 2; with phones it must match them |
| `TGLITE_LIVE_DIR` | no | the scratch directory (absolute): the two sessions (`session-a.json`, `session-b.json`, 0600) and a generated password (`a.password`, 0600); default `$TMPDIR/tglite-l0` |
| `TG_TEST_IMAGE_URL` | no | the image Telegram fetches for step 3.7; without it 3.7 skips and the photo steps use the uploaded photo |
| `TG_TEST_LINK_URL` | no | the link of the link-preview steps, default `https://telegram.org/` |
| `TG_TEST_PASSWORD` | no | A's cloud password, when A already has one; otherwise the run makes one and keeps it in the scratch directory |
| `TGLITE_LIVE_CLEAN` | no, `1` | remove the scratch directory at the end (only if it holds nothing but the harness's files) |
| `TGLITE_LIVE_LOG` | no, `1` | the library's Warn and Error logs to stderr (they carry no secrets) |

Reruns: the sessions stay in the scratch directory, logged out at the end; the next run reuses their auth keys and
logs in again by code. Every message of a run carries the run's marker (`tgliteL0r` + 8 hex digits), so runs never
confuse each other's messages.

Pacing: one request per second at most from the harness (`Target.Pace`), searches retried up to 6 times 5 s apart
for Telegram's index, 5 min per step. A full run takes a few minutes, mostly the 12 MiB upload and download.

### Test accounts

Telegram's test accounts are `99966XYYYY` (X = the test DC, 1-3); the login code is the DC digit repeated (the
harness repeats it as many times as `auth.sentCode` says the code is long, five when it does not say). A new number is
signed up (`auth.signUp` through the generic `Invoke`, on the test DCs only: the library itself never signs up).

**Risk:** gotd v0.179.0 notes (`telegram/auth/flow.go`, `telegram/dcs/test.go`): "as of 2026, Telegram no longer
auto-provisions accounts for randomly generated 99966X test phone numbers — sign in fails with PHONE_CODE_INVALID. You
now need a real, pre-registered test account." So pass `TG_PHONE_A`/`TG_PHONE_B` of accounts that exist; random phones
are a fallback, and step 1.2 says so when the code is refused. A random number may also belong to someone else's test
account with a cloud password: the run then stops at 1.2 ("a cloud password the harness does not know").

## The steps

Each step is a subtest; the first FAIL stops the run (the rest show NOT RUN), the cleanup (7.x) always runs. WARN is a
pass with something to look at; SKIP says why.

| Step | What |
|---|---|
| 1.1 | A: connect; `help.getConfig` must say `test_mode` (nothing is sent before this) |
| 1.2 | A: log in: the stored session, else SendCode → SignIn (→ sign up when new; → CheckPassword with a known password) |
| 1.3, 1.4 | the same for B |
| 2.1 | A: set a cloud password (gotd's `telegram/auth` over the tglite client's `InvokeRaw`; setup only) |
| 2.2 | A: `LogOut`, and drop the session |
| 2.3 | A on a new auth key: SendCode → SignIn = `ErrPasswordNeeded` → CheckPassword (SRP); the same user |
| 3.1 | A finds B by phone (`contacts.importContacts`): B's access hash |
| 3.2-3.6 | A→B: text; a reply; a link with the preview on; a link card (`inputMediaWebPage`, optional); a link with the preview off |
| 3.7 | A→B: a photo by URL (`inputMediaPhotoExternal`); a URL Telegram refuses is a WARN, the run goes on |
| 3.8 | A→B: an uploaded photo (a generated 1600x1200 PNG, `inputMediaUploadedPhoto`) |
| 3.9-3.11 | A→B: uploaded files: small text; exactly 512 KiB (one part); 12 MiB (24 parts, `saveBigFilePart`, `inputFileBig`) |
| 3.12 | A→B: the same random id twice: the second `Send` is `AlreadySent`, B sees one message |
| 4.1 | B: `ListDialogs`: A's chat with its access hash |
| 4.2 | B: `History`: each message of the run exactly once, the reply's header, the media kinds, no preview on the preview-off link |
| 4.3, 4.4 | B: `Search` in A's chat, and in all chats (nothing found after the tries = WARN: index lag) |
| 4.5 | B: `Messages` by id: the same messages |
| 4.6 | B: `Download` of each photo in sizes x and y (`PhotoLocation`): an image by its bytes |
| 4.7, 4.8 | B: `Download` of the small, 512 KiB and 12 MiB files (`DocumentLocation`): size and SHA-256 equal to the upload's |
| 4.9 | B→A: re-send of the received photo without upload (`InputMediaPhoto` + `Outgoing.Source`); A sees the photo |
| 4.10 | B: `MarkRead`; A's chat list shows its messages read |
| 5.1 | health: both clients' `Stats` (updates dropped, connects, retries, flood waits, config refreshes, auth imports) and home DC; more than 20 dropped updates = WARN |
| 5.2 | health: the DC each download asked (`FileLocation.DC`) against the home DC |
| 5.3 | health: `help.getConfig`'s DC list, per DC: IPv4/IPv6, media-only, CDN, obfuscated-only addresses (no address printed) |
| 6.1 | B: a basic group with A, `messages.toggleNoForwards` on (refused by Telegram = SKIP of 6.x) |
| 6.2 | B: re-sends the photo into the group |
| 6.3 | A: reads the group; the photo is `Protected`; `InputMediaPhoto` and `Send` (with a forged unprotected input) both refuse with `ErrProtectedContent`, before any request |
| 6.4 | A: `messages.toggleNoForwards` on in the private chat with B (refused by Telegram = SKIP of 6.4–6.6 and 7.2) |
| 6.5 | B: accepts A's request (`messageActionNoForwardsRequest`, toggle with `request_msg_id`); no request in the chat = SKIP with the service messages seen |
| 6.6 | B (a fresh `Messenger`): `users.getFullUser` says the chat is protected (`ChatProtected`), `MediaProtected` refuses A's photo (the module's check before a download), and `Send` of it with a forged unprotected input refuses with `ErrProtectedContent` before any request; the note says whether the photo message itself carries `noforwards` (SR-tglite H1's open question) |
| 7.1 | cleanup: B deletes the group |
| 7.2 | cleanup: A (and B, if it accepted) turn the private chat's protection off; still protected after it = WARN |
| 7.3 | cleanup: A's cloud password removed, if the run set it (`passwordKdfAlgoUnknown`, gotd's SRP proof) |
| 7.4 | cleanup: A and B log out |
| 7.5 | cleanup: the scratch directory removed with `TGLITE_LIVE_CLEAN=1` |

## The proof offline

`go -C heavy test ./live/...` needs no network and no secrets:

- `TestLive` skips (`TGLITE_LIVE` is not 1);
- the guard tests (`guard_test.go`): `LoadConfig` refuses a missing switch, api id or hash, any non-test phone, two
  DCs, one account twice, a relative directory, bad URLs, and no refusal quotes the value; `checkClientConfig` refuses
  `Production`, non-loopback addresses (production's and the test seeds given as addresses too), keys without
  loopback, a custom dialer; the production and test seeds share no address; gotd's password calls have the same ids
  as TDLib's schema;
- `TestLoopback` runs the whole harness twice against a fake Telegram (`fake_test.go`): two gotd `tgtest` MTProto
  servers on loopback (DC 1 and DC 2, numbered 10001/10002 in the key exchange as test DCs are) in front of an
  in-memory state that answers in TDLib's schema every method above: login with `PHONE_MIGRATE`, sign-up, the cloud
  password with server-side SRP, contacts, private chats and a basic group with per-user message ids, random ids, small
  and big uploads, downloads with offsets checked, search, mark read, noforwards of a group and of a private chat
  (request and acceptance, `users.getFullUser`). Every step passes; the rerun logs in again on the kept sessions and
  removes the directory; the fake saw no unknown method, one read of the 512 KiB file
  (offset 0, nothing past its end), no request for the forged protected re-send; and neither the report nor the
  Debug-level logs hold the api hash, the password, the code, the phones or the auth keys;
- `TestLoopbackRefusesProduction`: a server that does not say `test_mode` stops the run at 1.1 with nothing sent;
- `TestLoopbackBrokenImageURL`: a refused image URL warns and the run goes on with the uploaded photo;
- `TestLoopbackPrivateProtectionRefused`: a server that refuses protection in a private chat skips 6.4–6.6 and 7.2.

What the loopback proof cannot cover (only L0 can): that Telegram's test DCs take the built-in test seeds and gotd's
vendored RSA keys; how test accounts are provisioned now and their login code; Telegram's own SRP parameters;
fetching the image URL and making link previews; the search index; real file DCs and media-only addresses (S5's open
question); `RANDOM_ID_DUPLICATE` as Telegram sends it; whether test DCs allow `noforwards` on a basic group and in a
private chat (and whether that chat's messages then carry `noforwards` themselves); whether updates still arrive
despite `invokeWithoutUpdates`; flood limits.
