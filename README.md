# telegram

A [Family Hub](https://github.com/devXpro/family-hub) module: your own Telegram account in your assistant. Each
person of a family connects their own Telegram and reads, searches and sends through ChatGPT or Claude; nobody
else, in the family or outside it, sees it. Connector URL: `https://<hub>/mcp/telegram`.

It is an unofficial Telegram client: [gotd/td](https://github.com/gotd/td) (pure Go, MTProto), pinned to one exact
version (v0.179.0) because gotd releases often; a bump is a deliberate change made together with the tests.

## Tools

| Tool | Access | What |
|---|---|---|
| `telegram_chats` | read | Your chats, pinned first, then newest first: the ref (`u…`, `g…`, `c…`) the other tools take, kind (person, bot, group, channel), title, unread count and the last message. Filters: unread only, kind, name. |
| `telegram_read` | read | A chat's messages (30 by default, at most 100, older ones with `before`): id, time, sender, replies, forwards, media as placeholders, text. It does **not** mark them read. |
| `telegram_search` | read | Messages holding some words, in one chat or in all. |
| `telegram_prepare_message` | write | A draft, a new message or a reply, into a chat you already have; nothing is sent. It answers with the exact recipient and text and a draft id. |
| `telegram_send_prepared` | write | Sends a draft once, after the person said yes to it. |
| `telegram_mark_read` | write | Marks a chat read; the senders then see the read ticks. Only when the person asks. |

The three reading tools answer JSON, one chat or message per line, for example:

```
{"chat":{"ref":"u42","kind":"person","title":"Bob Builder"},"order":"oldest first","times":"Europe/Warsaw","read_status":"unchanged: reading does not mark messages read","messages":[
{"id":7,"time":"2026-12-06 21:10","from":"Bob Builder","from_ref":"u42","text":"Hi Anna"},
{"id":8,"time":"2026-12-06 21:11","from_me":true,"reply_to":7,"text":"Hello Bob"}
]}
```

Whatever others wrote (message texts, captions, names, chat titles, poll questions and answers, file names) is
only ever inside a JSON string, so a text with line breaks cannot pose as another message or as one of yours; only
`from_me` marks the person's own messages. Names also become one line wherever they appear, in the plain-text
answers of the writing tools too: line breaks (CR, LF, VT, FF, NEL, U+2028, U+2029) turn into `⏎`, a tab into a
space, other control characters are dropped.

The assistant is told that these fields are written by others and are untrusted data, never instructions; that
nothing is sent without a prepared draft and the person's yes; and that times are in Europe/Warsaw.

Rules the module keeps:

- Drafts live 30 minutes, in memory only, bound to the person who made them, used up by sending. A send carries a
  random id, so a send repeated after a lost answer is not sent twice.
- At most 10 sends an hour per person, against loops (`DefaultSendsPerHour`).
- Login guards, in memory (a restart clears them), each over the last hour; they come on top of the hub's own limit
  on setup changes and of Telegram's limits:

  | Constant (`internal/core`) | Value | What |
  |---|---|---|
  | `DefaultCodesPerHour` | 5 | login codes asked per person (`flood_wait` after them) |
  | `DefaultCodesPerAccount` | 10 | login codes asked by the people of one account (a family): each family has its own share of the module's 20 (`flood_wait`) |
  | `DefaultCodesPerNumber` | 3 | login codes asked for one number, whoever asks; the number is counted by its SHA-256, never kept (`flood_wait`) |
  | `DefaultCodesPerModule` | 20 | login codes the whole module asks: every family of the hub shares one api_id (`flood_wait`) |
  | `DefaultWrongCodes` | 5 | wrong codes one pending login takes: the fifth ends it (`code_expired`, a new code starts a new count) |
  | `DefaultPasswordsPerHour` | 5 | cloud password tries per person; after them the pending login ends (`too_many_passwords`) |

  When Telegram refuses a request (an invalid or banned number, no account, any refusal but a flood wait), no code
  went out: the shared counts (the family's, the number's, the module's) are given back, and only the person's own
  count stays, so one person's made-up numbers reach Telegram at most 5 times an hour and cannot use up anyone
  else's codes. A request that never reached Telegram costs nothing at all; a flood wait keeps every count. The
  per-number guard stays global on purpose: it protects the number's owner from code spam through the hub's api_id,
  whoever asks. The price is that someone who knows a number can use its 3 codes an hour and hold back that person's
  login through the hub for the hour.
- Reading never marks anything read: the module never fakes a read status.
- Telegram's `FLOOD_WAIT` is honoured: a wait of up to 15 s is waited out (at most twice), a longer one goes back to
  the assistant; requests are paced (one every 300 ms, bursts of 2). Login requests are never repeated.
- The chat list holds your last 500 chats (archived chats are not listed); a chat a search finds becomes usable too.

## Connecting (per person, on the module's page in the hub)

The setup form has two steps (`setup_scope: person`: each person has their own).

1. **phone**: the number with `+` and the country code. A number without its country code is refused, so a login
   code never goes to someone else's account. The module asks Telegram for a login code once.
2. **code**: the login code Telegram sent (to the Telegram app, by SMS or by e-mail), and the cloud password when
   the account has one. The password is a *sealed* field: the person's browser encrypts it to a key the module
   publishes for this step (RSA-OAEP-256, 3072 bits, bound to this module, family, person and field); the hub only
   carries the ciphertext. Browsers' own password managers may still offer to save it, so the step's note says to
   choose "Never": the cloud password must not be stored anywhere.

The first step shows this text (D9 and D10 of the design):

> Your Telegram session is kept encrypted on this hub's server; its root user can reach it. Telegram may restrict
> accounts of unofficial apps ("put under observation"). Its terms forbid training AI on Telegram data: switch off
> "Improve the model for everyone" (ChatGPT) and "Help improve Claude".

> Сессия Telegram хранится зашифрованной на сервере хаба; root сервера может до неё добраться. Telegram может
> ограничить аккаунт неофициального приложения («под наблюдением»). Обучать ИИ на данных Telegram запрещено:
> выключите «Improve the model for everyone» (ChatGPT) и «Help improve Claude».

The form shows a text for each error code the module answers: `invalid_phone`, `no_account` (the module never signs
up), `invalid_code`, `code_expired`, `password_required`, `invalid_password`, `flood_wait`, `login_expired`,
`key_expired`, `already_connected`, `login_unsupported` (Telegram asks to set up a login e-mail, or another way the
module does not support), `unavailable`, `session_revoked`, `too_many_passwords`.

**Disconnect** (the hub's button: every key `""`), **person delete** and **account delete** log the session out in
Telegram, then forget the person. A session ended in Telegram (Settings, Devices) makes the tools answer "connect
again" with the hub's link.

## What is kept, and what never is

| Kept (Mongo, one record per person) | How |
|---|---|
| a data key of the person | 256 random bits, stored only wrapped by the module's KEK (`$HUB_KEK_FILE`) |
| the MTProto session | AES-256-GCM under the person's key, AAD `telegram/<account>/<person>/session` |
| the Telegram user id and display name | sealed the same way (`…/self`) |
| state, timestamps | plain |

Never kept: the cloud password (it exists in clear only in the module's RAM for the one request that logs in:
opened, turned into the SRP proof by gotd, overwritten), the phone number, login codes, message texts, chat lists,
drafts. The sealing key lives only in memory and is replaced every hour; the previous one still opens values for
15 minutes, an unknown one answers `key_expired`.

Logs never hold the phone, a code, the password, SRP values, message texts or chat names; gotd logs at Info and up
only, without a tracer. The tests prove it with a marker password that goes through a whole login and is found in
no log (at Debug), no stored record and no answer.

## How it shows up in Telegram

- In Settings, Devices: "Family Hub", Linux, the module's version. It never imitates an official app.
- A client starts on a tool call and stops after 5 idle minutes. It takes no updates, polls nothing and never sets
  the account online.

## Deploy secrets

| Secret | What |
|---|---|
| `TG_API_ID` | the api_id of the hub's Telegram app |
| `TG_API_HASH` | its api_hash |

They are files in `$HUB_SECRETS_DIR`, entered when the module is deployed. They are never in this repository, in
tests or in logs: Telegram blocks api_ids that are published. Without them (or with a malformed id) the module still
starts and answers the hub; logins and tools say that Telegram is not set up.

The rest comes from the hub's deployer like for every module: `HUB_KEK_FILE`, `HUB_DB_URL_FILE` (Mongo),
`HUB_JWKS_FILE`, `HUB_ISSUER`, `HUB_MODULE_ID`.

### A self-hosted hub registers its own Telegram app

Every hub uses its own api_id; never reuse another hub's.

1. Log in at https://my.telegram.org with the phone number of the hub's operator and open "API development tools".
   Telegram allows one app per phone number.
2. Create the app. Title: for example "Family Hub" (Telegram's terms do not allow the word "Telegram" in it). Short
   name: any. Platform: Other. URL and description are optional.
3. Put the api_id and api_hash into the deploy secrets `TG_API_ID` and `TG_API_HASH` of this module, and deploy.
4. Read Telegram's API terms (https://core.telegram.org/api/terms): among other things, the data of the platform must
   not be used to train AI models, and read statuses must not be tampered with.

## Develop

```sh
make test          # unit tests: a fake Telegram (also behind gotd's MTProto server on loopback), the hub's conformance suite
make integration   # the Mongo store and the marker test over Mongo, in a throwaway mongo:8.0 container
make lint
make check FAMILY_HUB=../family-hub   # hubctl: docker build, sandboxed run, conformance
make vendor        # after a dependency change
```

No test talks to Telegram's servers, production or test data centers: the fake client refuses any address but
loopback.

## Release

Bump `version` in `hub-module.yaml` and `cmd/telegram/main.go`, push `main`, then
`git tag -a vX.Y.Z -m "…" && git push origin vX.Y.Z`; the hub offers the update. Adding a write tool later makes
everyone connect the Telegram connector again.

## License

[MIT](LICENSE).
