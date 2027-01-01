# Dental server

Accounts, installations, local-database keys, synced patient records (never financial
data) and app updates for the dental desktop app.

- **Go** 1.27
- **PostgreSQL** 18
- **ConnectRPC** (connect-go): RPCs defined in Protobuf, served over plain `net/http`.
  Speaks gRPC (used by the desktop app), gRPC-Web and Connect (JSON, handy for `curl`).
- **pgx** for PostgreSQL, **goose** for migrations, **buf** for code generation.

## Run

First time only (never overwrite an existing `.env`: its keys can't be recovered):

```powershell
.\scripts\dev.ps1   # creates .env with fresh random keys; then set DATABASE_URL and run it again
```

Or by hand: copy `.env.example` to `.env`, generate `KEY_ENCRYPTION_KEY`, `SIGNING_KEY` and
`ADMIN_TOKEN_KEY` with the command noted there, set `DATABASE_URL`, then `go run .`.

Migrations in `internal/database/migrations/` are applied automatically on startup, as long as
`DATABASE_URL` is the login that owns the tables (see [Database login of the server](#database-login-of-the-server)).
If PostgreSQL is unreachable the server still starts, retries in the background and
answers RPCs with `Unavailable` until the database is ready. Open http://localhost:8080/
for a status page that shows what is wrong.

Or use the scripts (PowerShell):

```powershell
.\scripts\dev.ps1                 # development: rebuilds and restarts on every change (.go/.sql/.html/.proto/.env)
.\scripts\dev.ps1 -NoWatch        # development, run once without restarts
.\scripts\build.ps1               # production build into bin/ (vet + test first)
.\scripts\build.ps1 -OS linux     # cross-compile for a Linux server
```

If Windows blocks the scripts, run once: `Set-ExecutionPolicy -Scope CurrentUser RemoteSigned`.

The admin panel (`AdminService`: plans and selling subscriptions) needs an administrator.
Create the first one on the server; it reads the password from standard input:

```powershell
go run . create-admin -username admin -full-name "Site Admin"
```

Further administrators can then be created from the panel (`AdminService.CreateAdmin`).
Admin sessions are a JWT in an HttpOnly cookie plus a CSRF token sent in the `X-CSRF-Token` header
(see `AdminService` in `proto/dental/v1/admin.proto`). The session behind the JWT is checked on
every call, so `AdminService.Logout` (or disabling the administrator) ends it at once.

In VS Code the same commands are tasks (`.vscode/tasks.json`): `Ctrl+Shift+P` → **Tasks: Run Task**
(`dev`, `generate`, `build`, `build: linux`, `test`, `vet`, `tidy`), or `Ctrl+Shift+B` for `build`.
With the recommended **Task Runner** extension they are also listed in the Explorer sidebar; click one to run it.

Quick check with curl (Connect protocol, JSON):

```sh
curl -X POST -H "Content-Type: application/json" -d '{}' localhost:8080/dental.v1.HealthService/Check
```

## Changing the API

1. Edit or add `.proto` files in `proto/dental/v1/`. Put input rules (lengths, formats...)
   on the fields with [protovalidate](https://protovalidate.com) options (`buf.validate.field`):
   every request is checked against them by `service.ValidateInterceptor` before it reaches a handler.
2. Run `go generate ./...` (lints the protos, regenerates `gen/`).
3. Implement the new methods in `internal/service/` and register the handler in `main.go`.

buf and the protoc plugins are pinned in `go.mod` as tools, so nothing needs to be installed globally.

## Layout

```
proto/dental/v1/        API definitions (shared with the desktop app)
gen/                    generated code — do not edit
internal/ai/disclosure/ what a clinic's owner reads before switching AI on, one file per version
internal/ai/provider/   AI companies: the interface, AvalAI's client (allow-list of calls), a fake for tests
internal/config/        settings from environment / .env
internal/database/      PostgreSQL connection, migrations, rights of the server's database login
internal/languages/     downloadable interface languages for the app (see its README)
internal/logging/       the log: every line is searched for secrets before it is written
internal/releases/      updates of the desktop and phone apps from UPDATES_DIR, one release for each system, forced updates
internal/service/       RPC implementations
internal/statuspage/    HTML status page at / (server + database health)
internal/webpush/       Web Push messages to browsers: encryption, signature, allowed push services
main.go                 server setup, interceptors, graceful shutdown
createadmin.go          `create-admin` command: the first administrator of the admin panel
migrate.go              `migrate` command: migrations and rights, with the login that owns the tables
rewrapkeys.go           `rewrap-keys` command: moves stored keys to a new KEY_ENCRYPTION_KEY
topicfilter.go          `try-topic-filter` command: tries the assistant's topic filter on sentences from a file
```

## Production

Set `TLS_CERT_FILE` and `TLS_KEY_FILE`: the desktop app only talks to the server over TLS
(1.2 or later), and browsers are told to keep to HTTPS (HSTS). Without them the server refuses
to start, unless `PLAIN_HTTP=true`: plain HTTP/2 (h2c), only for local development or behind a
reverse proxy on the same host that serves HTTPS. Behind a proxy, set `CLIENT_IP_HEADER` to the
header it sets to the client's address (e.g. `X-Real-IP`), so password guessing is limited per
client (see `AuthService` in `proto/dental/v1/auth.proto`).

Keep the secrets out of the environment: set `DATABASE_URL_FILE`, `KEY_ENCRYPTION_KEY_FILE`,
`SIGNING_KEY_FILE`, `ADMIN_TOKEN_KEY_FILE`, `VAPID_PRIVATE_KEY_FILE` and `AVALAI_API_KEY_FILE` to files only the server's user can read (e.g.
Docker or systemd secrets) instead of the variables themselves.

### Database login of the server

The server can run with a login of its own, `dental_app`, that owns nothing: it cannot change the
schema, nor change or delete logs and billing records. An administrator of PostgreSQL creates it once
with `internal/database/roles.sql` (how is written in that file). From then on:

1. `DATABASE_URL` is `dental_app`. This server never migrates: with migrations pending it answers
   `Unavailable` and says so on the status page until they are applied.
2. Each release runs `dental-server migrate` before the new server starts, with `MIGRATION_DATABASE_URL_FILE`
   set to the login that owns the tables. It applies the migrations and the rights in
   `internal/database/grants.sql`, and needs no other setting. Give that login only to this step: the server
   refuses to start with it.

In development `ALLOW_MIGRATIONS_AT_START=true` together with `MIGRATION_DATABASE_URL` lets the server do both at
every start. While `DATABASE_URL` is the owner, nothing of this is needed.

### Notifications to patients

With `VAPID_PRIVATE_KEY_FILE` and `VAPID_SUBJECT` set (see `.env.example`), patients can allow notifications in the
patient portal. The server then tells their browsers about appointments that are booked, moved or canceled, and
reminds them at 18:00 Iran time on the day before (`internal/service/patient_push.go`). It must be able to reach the
push services of the browsers: `fcm.googleapis.com`, `*.push.services.mozilla.com`, `*.push.apple.com` and
`*.notify.windows.com`.

### AI assistant

`AVALAI_API_KEY_FILE` holds the key of AvalAI. Without it the server runs as usual, without AI. With it, AI is still
off until an administrator switches it on (`AdminService.SetAiEnabled`), and that switch also stops every other use of
the key. The key is sent only to `https://api.avalai.ir`, only for the calls listed in
`internal/ai/provider/avalai/client.go`, and never appears in a log, an error or an answer.

Every clinic can use AI while its owner has a prepaid balance; an administrator can stop single owners in the panel.
An owner has one balance that all their clinics share, and one more for each clinic topped up on its own. A call is paid
from the clinic's own balance if that covers its worst case, or else from the shared one; if neither does, it is refused
with `ai_balance_empty`. Owners top up with a transfer that an administrator approves (`BillingService.CreateAiTopUp`),
and administrators can top up any balance themselves (`AdminService.CreateAiAdjustment`). The balances are in
`ai_balances`, their entries in `ai_ledger`. The daily cap in the panel is an emergency brake for all clinics together,
off until someone sets it. Topping up a clinic does not top up the account at AvalAI.

Only a clinic's owner can switch AI on for it, after reading the current disclosure text
(`internal/ai/disclosure/v<version>.json`). The server keeps the exact text with who accepted it and when. A text counts
only once its `approval` names the decision that approved it; until then nobody can switch AI on. An approved file never
changes: new words are a new file, and every owner must accept it before AI works again.

The topic filter (`internal/service/assistant_topic.go`) lets a small decision model stop a message that is clearly
outside the app before the main model is asked. It is off until an administrator switches the decision engine on with
a model (`AdminService.UpdateAiDecisionEngine`). Try the model first: `dental-server try-topic-filter -file <file>`
asks it about the sentences of a file and prints the probability, the time and the cost of each. AI must be switched on
for that and the model enabled, but not the filter. The calls are real and paid.

### Replacing KEY_ENCRYPTION_KEY

`KEY_ENCRYPTION_KEY` encrypts the local-database keys stored in PostgreSQL. To replace it (for
example if it may have leaked), without locking any installation out:

1. Generate a new key. Set it as `KEY_ENCRYPTION_KEY`, move the old one to
   `PREVIOUS_KEY_ENCRYPTION_KEYS`, and restart. Everything keeps working; new keys use the new one.
2. Run `dental-server rewrap-keys`: every stored key is wrapped again with the new key, in one
   transaction (if one cannot be opened, nothing changes). Running it twice is harmless.
3. Remove the old key from `PREVIOUS_KEY_ENCRYPTION_KEYS`, restart, and destroy it.

Database backups made before step 2 still need the old key.

## Publishing a desktop app update

1. In the desktop repository run `pnpm build`. It asks for the version and whether the
   update is forced, and writes the signed release to its `build/update/` folder.
2. Upload it in the admin panel, which checks the signature and asks again whether it is forced. Or copy the files
   of that folder into `UPDATES_DIR` (default `updates/` next to the binary), replacing the previous release.
   Either is picked up without a restart.
3. Installed apps find it within the hour (or at start) and offer it. If it is forced,
   older apps stop until they install it. To force it later, raise `minimumVersion` in
   `release.json` by hand.

The app asks `GET /updates/{target}/{arch}/{version}`, e.g. `/updates/windows/x86_64/0.1.1`. `release.json` is the release
for Windows (`windows-x86_64`); every other system has its own, see below.

The speech model (Persian speech to text) has its own version and is not part of an app update: upload
a new one in the admin panel, on the settings page. The server must be allowed to write to `UPDATES_DIR`.

## Systems there is an app for

Administrators add, change and remove them in the admin panel; the list is in `UPDATES_DIR/platforms.json` (format:
`internal/releases/platforms.go`), and is Windows and Android until it is changed. Each system has a key, e.g.
`linux-x86_64`, and a release of its own in `app-<key>.json`, so an update that is forced for one does not touch the others.
An entry alone updates nothing: there has to be an app that asks with that key. A desktop app for another system than
Windows also has to send the key in the header `Dental-App-Platform` with its calls; without it, it counts as Windows.

## Publishing a phone app update

The phone app has its own versions, in `UPDATES_DIR/phone.json` (format: `internal/releases/phone.go`). It asks
`GET /updates/phone/{platform}/{version}`, e.g. `/updates/phone/android/1.0.0`, and gets 204 when there is nothing newer, or
the new version, its download address and SHA-256, and whether it is `required`.

1. Build the APK with a higher `versionCode` and `versionName`, signed with the same key as before: Android refuses any other.
2. Upload it in the admin panel, and say there whether it is forced. Or copy it into `UPDATES_DIR`, then write `phone.json`
   with its name and hash (`(Get-FileHash app.apk).Hash.ToLower()`), and `minimumVersion` to force it. Either is picked
   up without a restart.
