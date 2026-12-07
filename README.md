# GlyphWorks gallery backend

Self-hosted API for the [GlyphWorks Android app](https://github.com/linuxct/glyphworks). One Go process and one SQLite database. The database holds the toy JSON (up to 5,120 bytes), its listing, identities, publication quota and abuse reports. There is no separate object store, PostgreSQL, Supabase, public client key or cloud account to configure. The server stores toy content; it never runs it.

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

Requires the Go version in `go.mod` and the modules pinned in `go.sum`. SQLite is compiled into the binary with `modernc.org/sqlite`: no SQLite daemon, C compiler or `sqlite3` CLI required. A writable data directory is required. The server listens on HTTP and needs no outbound network unless Turnstile is enabled.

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
| `GET /v1/toys` | Public, newest first. Optional `q`, `kind`, `limit`, `offset`. Returns a JSON array of listing metadata. |
| `GET /v1/toys/mine`, `GET /v1/toys/{id}` | Your listings (signed in), or the public raw toy document. |
| `POST /v1/toys` | Publish `{id, title, kind, toy}`. `id` is a client-generated UUID; `toy` is a JSON object, not an encoded string. A repeated identical create by the same owner is safe to retry. |
| `PUT /v1/toys/{id}`, `DELETE /v1/toys/{id}` | Owner-only replace (`{title,kind,toy}`) or delete. Listing and bytes change together. |
| `POST /v1/toys/{id}/reports` | Report a share (`{reason}`); once per signed-in account and toy. |

Guardrails are enforced on the server: five new shares per owner per rolling 24 hours (deleting one does not refund it), size limits, and a seven-day cooldown between ownership transfers. Recovery codes have 120 bits of entropy in the app. A lost session **and** lost recovery code cannot be reset by email. Apply request limits at your HTTPS ingress if you run a public gallery. Without Turnstile there is no human-verification service; server limits reduce spam but do not establish that one account equals one person.


Signup and recovery each admit up to 60 attempts per minute across the instance. Without Turnstile, the service also caps successful signups at 500 per UTC day; that counter survives restarts. These are shared limits, not per-IP guarantees.

## Moderation, backups and restore

Run these as the service user against the same `GALLERY_DB` (e.g. with `docker compose exec`). There is deliberately **no remote admin API**.

```sh
/gallery reports                         # newline-delimited JSON, including toy IDs and reasons
/gallery remove <toy-uuid>                # takes down the share and its reports
/gallery backup /data/gallery-backup.db   # consistent snapshot, refuses to overwrite an existing file
```

Copy backups to secure storage elsewhere; they contain private report data and credential hashes. To restore, stop the service and restore the snapshot as `gallery.db` in a **fresh** volume writable by UID/GID 10001, then restart. Never copy a live SQLite file alone or mix a restored database with old WAL/SHM files. Taking something down cannot recall copies already installed on phones.

License: [AGPL-3.0](LICENSE).
