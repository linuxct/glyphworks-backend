# Deploy the gallery

The only required state is `/data/gallery.db` and its SQLite WAL files. Run **one** gallery instance, on a volume with local filesystem semantics and working SQLite locks. No PostgreSQL, object store, external identity provider or API key is required. The image contains a static Go binary and CA roots for outbound HTTPS. It runs as UID/GID `10001:10001`; only `/data` needs to be writable. It listens for HTTP on port 8080. Terminate TLS at your own proxy before exposing it to clients.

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

## K3s and Argo CD

Prerequisites: a Linux amd64/arm64 cluster, access to GHCR, a default StorageClass (K3s normally provides `local-path`), and permission to create a namespace, PVC, Deployment and Service. Storage must allow GID `10001` to write the volume root; the Deployment requests `fsGroup: 10001`. For provisioners that do not honor `fsGroup`, arrange ownership/permissions with the storage administrator. The default claim is 1 GiB. K3s local-path volumes are bound to a node, **not** replicated or automatically backed up. Do not scale the Deployment or attach another gallery server to the volume. `Recreate` stops the previous pod before starting its replacement, so updates incur brief downtime.

1. The base pins the first published multi-architecture commit tag in `deploy/k3s/kustomization.yaml`. For upgrades, change `images[].newTag` to the desired published `sha-…` tag or use `images[].digest` in your overlay. A tag moving in the registry does **not** roll out an existing pod.
2. With Argo CD installed, configure Git read access and permission for the `Application`'s source, destination and project. Edit [`argocd/application.yaml`](argocd/application.yaml) if you use another repo, overlay path, branch, project, cluster or Argo CD namespace. The sample targets `deploy/k3s` on `main` and the `glyphworks` namespace. Run `kubectl apply -f deploy/argocd/application.yaml`, then sync `glyphworks-gallery` in Argo CD (or `argocd app sync glyphworks-gallery`). Namespace creation is enabled; sync is manual. For upgrades commit the new immutable image reference and sync again. If GHCR is private, configure a registry pull secret for the Pod's service account; Git access and image pulls are separate credentials.
3. Without Argo CD, render locally with `kubectl kustomize deploy/k3s`. To deploy manually instead, create the `glyphworks` namespace once, then `kubectl apply -k deploy/k3s`. Do not manage the same resources from both tools.
4. Check `kubectl -n glyphworks rollout status deployment/gallery` and `kubectl -n glyphworks get pvc,svc,pods`. For a private check use `kubectl -n glyphworks port-forward svc/gallery 8080:8080`, then request `/healthz` (process) and `/readyz` (database). The ClusterIP is not a public endpoint.

**DNS and TLS:** Point a hostname you control at your ingress controller. Configure a trusted certificate and TLS secret in `glyphworks` (issued separately or via your existing cert-manager). Adapt [`examples/ingress.yaml`](examples/ingress.yaml) to that hostname, secret and controller; the example uses the K3s Traefik `websecure` entrypoint and is deliberately excluded from the base. Include the adapted Ingress in your own overlay. Require HTTPS on the external endpoint. Set the Android build's `GLYPHWORKS_GALLERY_URL` to that HTTPS origin, **without** `/v1`. No public hostname, issuer or certificate is supplied here.

**Optional Turnstile:** Provision a Cloudflare Turnstile widget for your client integration. Configure the Android build with the site's *public* key and configure the backend with the matching *secret*. Enabling it requires outbound HTTPS to Cloudflare and clients capable of completing the challenge. For Compose export `TURNSTILE_SECRET` securely before starting the service; do not commit `.env` files. For Kubernetes keep secret values out of Git (use your organization's secret store). In your overlay patch the `gallery` container with the following required reference, then roll out; restart the pod after secret rotation. Leaving the integration unconfigured requires no Secret.

```yaml
env:
  - name: TURNSTILE_SECRET
    valueFrom:
      secretKeyRef:
        name: gallery-turnstile
        key: TURNSTILE_SECRET
```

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
