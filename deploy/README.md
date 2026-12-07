# Deploy the gallery

Run **one** gallery instance, on a volume with local filesystem semantics and working SQLite locks. The review queue shares the gallery database (`/data/gallery.db` and its WAL files). There is no separate broker, object store or identity provider. The image contains a static Go binary and CA roots; it runs as UID/GID `10001:10001`, with only `/data` writable. Terminate TLS at your proxy before exposing HTTP port 8080.

## Docker Compose

From the repository root, with Docker Engine and the Compose plugin, choose **one**:

```sh
# Build this checkout with BuildKit (Go builder and modules downloaded at build time).
docker compose up --build --wait

# Or run the published Linux amd64/arm64 image, without a compiler or source build.
docker compose -f compose.ghcr.yaml pull
docker compose -f compose.ghcr.yaml up --wait
```

Both use the same named `gallery-data` volume when run under the same Compose project. `down` keeps it; **`down -v` deletes it**. The host port is loopback-only: `curl -f http://127.0.0.1:8080/readyz`. Set `GALLERY_PORT` to change it. Configure a host HTTPS reverse proxy to forward to this address. For the published file, set `GALLERY_IMAGE=ghcr.io/linuxct/glyphworks-backend:sha-<full-commit-SHA>` (or an image digest) for a reproducible rollout.

## Private Telegram moderation

1. Create a dedicated bot with [BotFather](https://t.me/BotFather). Open its private chat from **your own account** and press **Start**; a bot cannot start the conversation. Use your positive numeric Telegram **user ID**, not a username or group ID. If you need to look it up, inspect `message.from.id` of your `/start` via the official Bot API `getUpdates` **before** starting the gallery. Never give the token to an ID lookup website.
2. Keep the bot token and chat ID in separate secret files (or your cluster secret manager). Each file contains just its value. Never put either value in an image, Git, an Android build, a shell command argument or public CI output.
3. Allow outbound HTTPS to `api.telegram.org:443`. The gallery sends the complete submitted JSON to that private chat and receives decisions by long polling. No public webhook or inbound Telegram port is needed. Use a bot with no active webhook and no other `getUpdates` consumer.
4. Send `/list` in that private chat. The totals cover the whole database, not just the current page; `/list approved` opens the public submissions directly. No new secret, port, or BotFather command registration is required. [List controls and deletion behavior](../README.md#moderation-backups-and-restore).

**Compose:** Place the two files at `secrets/telegram_bot_token` and `secrets/telegram_chat_id` next to the Compose files. `secrets/` is gitignored. On Linux keep the host directory private (`0700`); give the container's mapped UID or GID 10001 read access to the files, e.g. group 10001 and mode `0640` on a rootful installation. The overlay mounts only these files and passes their paths, not their contents:

```sh
docker compose -f compose.ghcr.yaml -f compose.telegram.yaml up -d --wait
# Or build this checkout:
docker compose -f compose.yaml -f compose.telegram.yaml up -d --build --wait
```

**k3s / Argo CD:** In the Deployment's namespace (`glyphworks` by default), provision a Secret named `gallery-telegram` with keys `TELEGRAM_BOT_TOKEN` and `TELEGRAM_CHAT_ID`. Use the cluster's external secret manager or create it directly from the protected files after the namespace exists:

```sh
kubectl -n glyphworks create secret generic gallery-telegram \
  --from-file=TELEGRAM_BOT_TOKEN=secrets/telegram_bot_token \
  --from-file=TELEGRAM_CHAT_ID=secrets/telegram_chat_id
```

The checked-in Deployment references these keys; Argo CD does not need the values. Recreate the Compose container or restart the Deployment after provisioning or rotating secrets. Without credentials, reviews queue privately; an incomplete configuration stops startup.

**First upgrade:** Before syncing, back up your database. Existing public listings move to pending and each is queued for review. In Telegram, inspect the attached JSON without executing it. **Accept** makes only that revision public; **Hide** retains it privately. Edits require fresh approval. During a Telegram outage, pending submissions remain private and delivery retries; duplicate messages after an uncertain send are possible, but old buttons cannot override a decision. If a message is lost or you change the moderator, `/gallery review <toy-uuid>` sends a fresh review and immediately takes that listing offline.

If the bot still has the old buttons or never answers `/list`, check the image actually running: `kubectl -n glyphworks get deployment gallery -o jsonpath='{.spec.template.spec.containers[0].image}'`. Publishing a new image does not update a pinned Deployment. On the new version, tapping an old notification checks the stored revision; it cannot reapprove a withdrawn or replaced toy.

## K3s and Argo CD

Prerequisites: a Linux amd64/arm64 cluster, access to GHCR, a default StorageClass (K3s normally provides `local-path`), and permission to create a namespace, PVC, Deployment and Service. Storage must allow GID `10001` to write the volume root; the Deployment requests `fsGroup: 10001`. For provisioners that do not honor `fsGroup`, arrange ownership/permissions with the storage administrator. The default claim is 1 GiB. K3s local-path volumes are bound to a node, **not** replicated or automatically backed up. Do not scale the Deployment or attach another gallery server to the volume. `Recreate` stops the previous pod before starting its replacement, so updates incur brief downtime.

1. The base pins a published multi-architecture commit tag in `deploy/k3s/kustomization.yaml`. For upgrades, change `images[].newTag` to the desired published `sha-…` tag or use `images[].digest` in your overlay. A tag moving in the registry does **not** roll out an existing pod.
2. With Argo CD installed, configure Git read access and permission for the `Application`'s source, destination and project. Edit [`argocd/application.yaml`](argocd/application.yaml) if you use another repo, overlay path, branch, project, cluster or Argo CD namespace. The sample targets `deploy/k3s` on `main` and the `glyphworks` namespace. Run `kubectl apply -f deploy/argocd/application.yaml`, then sync `glyphworks-gallery` in Argo CD (or `argocd app sync glyphworks-gallery`). Namespace creation is enabled; sync is manual. For upgrades commit the new immutable image reference and sync again. If GHCR is private, configure a registry pull secret for the Pod's service account; Git access and image pulls are separate credentials.
3. Without Argo CD, render locally with `kubectl kustomize deploy/k3s`. To deploy manually instead, create the `glyphworks` namespace once, then `kubectl apply -k deploy/k3s`. Do not manage the same resources from both tools.
4. Check `kubectl -n glyphworks rollout status deployment/gallery` and `kubectl -n glyphworks get pvc,svc,pods`. For a private check use `kubectl -n glyphworks port-forward svc/gallery 8080:8080`, then request `/healthz` (process) and `/readyz` (database). The ClusterIP is not a public endpoint.

**DNS and TLS:** Point a hostname you control at your ingress controller. Configure a trusted certificate and TLS secret in `glyphworks` (issued separately or via your existing cert-manager). Adapt [`examples/ingress.yaml`](examples/ingress.yaml) to that hostname, secret and controller; the example uses the K3s Traefik `websecure` entrypoint and is deliberately excluded from the base. Include the adapted Ingress in your own overlay. Require HTTPS on the external endpoint. Set the Android build's `GLYPHWORKS_GALLERY_URL` to that HTTPS origin, **without** `/v1`. No public hostname, issuer or certificate is supplied here.

**Optional Turnstile:** Configure the GitHub Android build with `GLYPHWORKS_TURNSTILE_SITE_KEY` (the public site key) before enabling CAPTCHA on the backend. The backend needs outbound HTTPS to Cloudflare. For Compose, set `TURNSTILE_SECRET` securely in the service environment. For k3s, the base Deployment already reads `TURNSTILE_SECRET` from the `gallery-turnstile` Secret in the `glyphworks` namespace; no overlay patch is needed. Use your cluster secret manager or create it from a protected file containing only the secret key, with no trailing newline:

```sh
kubectl -n glyphworks create secret generic gallery-turnstile \
  --from-file=TURNSTILE_SECRET=secrets/turnstile_secret
```

Sync the Deployment in Argo CD. If you add or rotate the Secret after the pod has started, restart `deployment/gallery` to reload it. If the Secret or key is absent, signup works without CAPTCHA; Telegram moderation is independent.

## Backup and restore

Keep encrypted off-volume backups: the database contains private identity and session data. Use the built-in `backup` command for a **consistent online snapshot**. Do not copy just the main database from a running server: committed transactions may still be in `gallery.db-wal`. Use a fresh output filename with enough free space. For example, with the published Compose deployment:

```sh
umask 077
file="gallery-$(date -u +%Y%m%dT%H%M%SZ).db"
docker compose -f compose.ghcr.yaml exec -T gallery /gallery backup "/data/$file"
docker compose -f compose.ghcr.yaml cp "gallery:/data/$file" "./$file"
```

For K3s run `kubectl -n glyphworks exec deploy/gallery -- /gallery backup /data/<unique-name>.db`, then export that snapshot using your PVC backup tooling. The image is shell-free (`kubectl cp` requires `tar`, which is not present). Alternatively, stop the Deployment, wait for the pod to terminate, and take an offline volume snapshot using your storage provider. A second file on the same PVC is **not** a disaster-recovery backup. Remove staged backups after exporting and verifying them; use volume maintenance tooling, not the gallery container.

Restore with the server stopped. Mount a **fresh** volume, restore a verified online backup as `/data/gallery.db` with UID/GID `10001:10001` (or restore the complete offline snapshot). Never mix an old `-wal`/`-shm` with a restored main database. Point the Deployment/Compose service at the restored volume and start one instance; check readiness and the expected gallery content before switching traffic. Keep the original volume until restore is verified. Protect PVCs and namespaces from deletion; the sample requests Argo CD retain the PVC during prune/app deletion, not when someone deletes the namespace.

## What CI checks and publishes

[`CI`](../.github/workflows/ci.yml) runs Go vet, race-enabled tests and manifest rendering on pushes and pull requests. [`K3s smoke`](../.github/workflows/k3s.yml) creates an ephemeral k3d/K3s cluster on a hosted runner, imports the image built from that checkout, deploys the normal manifests with only the image and pull policy overridden, and exercises the Service, probes, and session refresh across a pod replacement. It needs no registry write access, external cluster or credentials. The separate [image workflow](../.github/workflows/image.yml) needs GitHub Actions runners for both architectures and package-write permission for `GITHUB_TOKEN`. It boots and checks each native image with a read-only root filesystem before publishing `ghcr.io/linuxct/glyphworks-backend:sha-<40-character-commit-SHA>`; only the current head of `main` is promoted to `latest`. Configure the GHCR package's visibility or grant your nodes pull access before deployment.
