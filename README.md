# GlyphWorks gallery backend

Self-hosted API for the [GlyphWorks Android app](https://github.com/linuxct/glyphworks). One Go process and one SQLite database. Users submit toys and animations for private review; nothing is public until the moderator accepts that revision. The server stores toy JSON (up to 5,120 bytes); it never runs the code. No separate object store, PostgreSQL or Supabase.

## Run with Docker Compose

```sh
git clone https://github.com/linuxct/glyphworks-backend.git
cd glyphworks-backend
docker compose -f compose.ghcr.yaml up -d
curl -fsS http://127.0.0.1:8080/v1/toys     # [] on a fresh instance
```

This uses `ghcr.io/linuxct/glyphworks-backend`. For a build from a checkout instead, run `docker compose up -d --build`. Both need Docker with Compose and a persistent local volume. Do not remove the volume on upgrades. Only the local HTTP port needs to be reachable by your reverse proxy. Terminate HTTPS at the proxy before exposing the API: sessions and recovery codes are bearer secrets. Do not log request bodies or Authorization headers. Pin a published `sha-<commit>` tag or digest for repeatable deployments.

For **k3s and Argo CD**, see [the deployment guide](deploy/README.md), [Kustomize resources](deploy/k3s) and [sample Argo CD Application](deploy/argocd/application.yaml). Deploy one writer replica on disk that supports SQLite file locking. Do not scale multiple pods across nodes on a shared network filesystem. Back up the volume off-node; node-local storage is not high availability.

## Native build and configuration

Requires the Go version in `go.mod` and the modules pinned in `go.sum`. SQLite is compiled into the binary with `modernc.org/sqlite`: no SQLite daemon, C compiler or `sqlite3` CLI required. A writable data directory is required. Allow outbound HTTPS to `api.telegram.org` for moderator notifications and, if enabled, Cloudflare for Turnstile.

```sh
go test ./...
CGO_ENABLED=0 go build -trimpath -o gallery .
mkdir -p data
GALLERY_ADDR=127.0.0.1:8080 GALLERY_DB="$PWD/data/gallery.db" ./gallery serve
```

| Setting | Default | Purpose |
|---|---|---|
| `GALLERY_ADDR` | `:8080` | HTTP listen address. Restrict exposure at the proxy/service. |
| `GALLERY_DB` | `/data/gallery.db` | SQLite file; mount its **directory**, not just the file (WAL uses sidecars). |
| `TURNSTILE_SECRET` | absent | Optional Cloudflare siteverify secret. When set, signups require a valid challenge; configure the corresponding **public** site key in Android. Never put this secret in Android, Git or a ConfigMap. |
| `TELEGRAM_BOT_TOKEN` or `TELEGRAM_BOT_TOKEN_FILE` | absent | Secret BotFather token of a dedicated bot. `_FILE` reads a mounted secret instead. |
| `TELEGRAM_CHAT_ID` or `TELEGRAM_CHAT_ID_FILE` | absent | Secret **positive numeric user ID** of the moderator's private chat with the bot. Not a username, group or channel. |

Set both Telegram secrets to receive submissions and reports. Without them, the server still saves reports and holds new submissions for review. Setting only one is a startup error. [Compose and Kubernetes secret setup](deploy/README.md#private-telegram-moderation).

Point a GitHub-flavor Android build at `GLYPHWORKS_GALLERY_URL=https://gallery.example.org` (replace the hostname; do **not** append `/v1`). No endpoint is assumed. The Play flavor does not include the gallery. The optional `GLYPHWORKS_TURNSTILE_SITE_KEY` must match the server secret and the hostname registered with Cloudflare. Changing gallery hosts starts a separate identity; this service does not import users or shares from a different backend.

## API v1

Requests with a body use `Content-Type: application/json`. Private routes take `Authorization: Bearer <access_token>`. No browser cookies or anonymous API key. Errors use HTTP status codes and a `code` field. The `author` on a listing is the publisher's current username, **not** an unverified credit in the toy JSON.

| Method and route | Purpose |
|---|---|
| `GET /healthz`, `GET /readyz` | Liveness and database readiness; healthy responses are 204. |
| `POST /v1/sessions` | Start an anonymous session (`{}`, or `{"captcha_token":"…"}` when required). Returns access and refresh tokens. |
| `POST /v1/sessions/refresh`, `DELETE /v1/session` | Renew using `refresh_token`, or revoke the current login. |
| `POST /v1/owner/register`, `POST /v1/owner/claim`, `GET /v1/owner` | Register a client-generated recovery `code`, restore ownership, or read the signed-in account's owner ID. A transfer removes the previous login's authority in the same transaction. |
| `GET /v1/profile`, `PUT /v1/profile` | Read or change your publisher `username`. Names are case-insensitively unique. |
| `GET /v1/toys` | Public, **approved only**, newest first. Optional `q`, `kind`, `limit`, `offset`. |
| `GET /v1/toys/mine`, `GET /v1/toys/{id}` | A publisher's own listings include `moderation_status` (`pending`, `approved`, `hidden`). The public document endpoint returns 404 for pending/hidden IDs, even if the caller knows the UUID. |
| `POST /v1/toys` | Submit `{id, title, kind, toy, source_id}`. `id` is a new publication UUID; `source_id` is the stable local file ID (1–64 ASCII letters, digits, `_`, `-`). The receipt is **not publication**. An identical create replay does not send another review. |
| `PUT /v1/toys/{id}`, `DELETE /v1/toys/{id}` | Owner-only replace (`{title,kind,toy,source_id}`) or delete. A changed revision takes the listing offline and needs a fresh review. |
| `POST /v1/toys/{id}/reports` | Report an approved share (`{reason}`); once per signed-in account and toy. |

An owner can have only one submission per `(kind, source_id)`, including pending and hidden submissions. A duplicate create returns `409 already_shared`; explicitly update the existing listing instead. Deletion frees the source, not its quota debit. `source_id` is private to the publisher, and `/mine` accepts an exact `source_id` filter.

Older clients may omit `source_id`. For existing unlinked listings, a fresh upload with the same owner, kind, title **and complete document** is refused. Renamed or edited pre-upgrade sources cannot be automatically linked. Explicitly replacing an old listing binds its selected source. Listings include an opaque `instance_id`: send it in `X-GlyphWorks-Instance` on document reads, edits, deletes and reports so a stale action cannot address a recreated UUID.

Guardrails are enforced on the server: five new shares per owner per rolling 24 hours (deleting one does not refund it), size limits, and a seven-day cooldown between ownership transfers. Recovery codes have 120 bits of entropy in the app. A lost session **and** lost recovery code cannot be reset by email. Apply request limits at your HTTPS ingress if you run a public gallery. Without Turnstile there is no human-verification service; server limits reduce spam but do not establish that one account equals one person.

Each owner can submit five changed edits per rolling 24 hours, separately from the five new shares. Identical retries consume neither quota and cannot reverse a Hide decision.

Signup and recovery each admit up to 60 attempts per minute across the instance. Without Turnstile, the service also caps successful signups at 500 per UTC day; that counter survives restarts. These are shared limits, not per-IP guarantees.

## Moderation, backups and restore

Each valid new submission or changed revision queues its JSON attachment in the moderator's private Telegram chat. **Accept** makes that revision public; **Hide** keeps it private in SQLite. When you tap a button, the bot saves the decision first, then removes the buttons and marks the review message with the outcome. An old review cannot approve a replacement or restore a withdrawn submission.

When someone reports a toy, the bot sends the toy title, ID and report reason to the same private chat. A report does not hide the toy or identify the reporter in Telegram. Reports still in the database on upgrade are queued too; users do not need to submit them again. If Telegram is unavailable, delivery retries. A crash after Telegram accepts a message but before SQLite records delivery can produce a duplicate.

Send **`/list`** in that same chat. Each page shows up to six toy titles and their moderation status. Tap a title (then **Start** if Telegram prompts): the bot shows the moderation controls and sends that revision’s `toy.json` as a downloadable file. Open the title again for another copy. Use **Previous** and **Next** to browse, or **Approved** (`/list approved`) to filter.

On the detail screen, **Enable** publishes that revision; **Disable** hides it without deleting it. **Delete → Confirm delete** permanently removes the submission, its reports and any queued review copies from the gallery database. **Cancel** leaves it unchanged. These controls do not recall messages or downloads, erase backups, or refund submission quotas. If the owner edits a submission, reopen it from `/list`.

The queue survives outages and restarts. On upgrade, **previously public toys are taken offline and queued**: back up the database first and expect the gallery to repopulate as you review. Already downloaded copies cannot be recalled. Telegram receives a copy of the submission; deleting from the gallery does not delete copies in Telegram.

Withdrawing a share before delivery does not cancel the notification. The queue retains that revision's snapshot until Telegram acknowledges it, then discards the queued copy. Its buttons cannot restore a deleted or superseded share.

Run these as the service user against the same `GALLERY_DB` (e.g. with `docker compose exec`). There is deliberately **no HTTP admin API**.

Use `/gallery review <toy-uuid>` to take a listing offline and send a fresh decision request, including if you've lost its Telegram message. Use `remove` only for intentional permanent removal.

```sh
/gallery reports                         # newline-delimited JSON, including toy IDs and reasons
/gallery remove <toy-uuid>                # takes down the share and its reports
/gallery backup /data/gallery-backup.db   # consistent snapshot, refuses to overwrite an existing file
```

Copy backups to secure storage elsewhere; they contain private report data and credential hashes. To restore, stop the service and restore the snapshot as `gallery.db` in a **fresh** volume writable by UID/GID 10001, then restart. Never copy a live SQLite file alone or mix a restored database with old WAL/SHM files. Taking something down cannot recall copies already installed on phones.

License: [AGPL-3.0](LICENSE).
