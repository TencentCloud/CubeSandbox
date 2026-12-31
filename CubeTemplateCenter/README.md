# CubeTemplateCenter

The standalone process that builds templates: pulls the image, runs the build in an envd sandbox, produces the rootfs ext4, computes the fingerprint, and reports the result back to CubeMaster. CubeMaster handles the rest: job persistence, the public API, and cross-node distribution.

The route layer is shared from `CubeMaster/pkg/service/httpservice` (`RegisterTemplateRoutes`); the build and storage logic lives in TC's own `pkg/build`, `pkg/image`, and `pkg/s3store`.

## Split with CubeMaster

TC owns the build (pull, ext4, fingerprint, S3 upload) and the artifact data (local file + S3 object).
CubeMaster owns the template API, job state, cross-node distribution, and deletion orchestration.
Compat matrix and download routes: CubeMaster reverse-proxies to TC (302 to S3 for downloads).

For new builds using S3, TC removes the local ext4 only after the BUILT callback succeeds, preserving the cleanup boundary introduced in #2139. A failed upload fails the build and removes its local file; a failed callback retains the file. Cleanup unlinks only the artifact file and an empty parent directory, leaving scratch directories and concurrent build data untouched. Local-only builds, the fs backend, and reused artifacts retain their existing behavior.

If HEAD or presigning fails after a successful S3 upload, or presigning fails when reusing a verified S3 object, the callback carries a blobstore:s3: object locator so job replay and proxy downloads do not depend on the local file. If HEAD explicitly reports that the uploaded object is missing, the build fails and retains the local file instead of publishing a BUILT result or deleting the remaining copy. If a configured artifact store fails static initialization, builds fail before PULLING and report the backend and underlying cause. Absent or incomplete S3 settings retain the existing local-build behavior. S3 initialization failures reject new builds without preventing service startup; an fs initialization failure still terminates service startup. This is not a connectivity check: unreachable S3 endpoints or buckets are detected by later object-store operations.

## Run

No `-conf` flag; config is located via env var:

```bash
export CUBE_TEMPLATE_CENTER_CONFIG_PATH=/path/to/conf.yaml
export CUBE_MASTER_ADDR=http://127.0.0.1:8089
./templatecenter
```

Listens on `:8090` by default (CubeMaster uses `:8089`). Bind address and port come from `common.http_bind` and `common.http_port` in conf.yaml.

## Image Registry Allowlist (Optional)

Set `CUBEMASTER_ALLOWED_IMAGE_REGISTRIES` on `CubeMaster` to restrict which container registries `source_image_ref` may pull from (comma-separated `host[:port]` entries, for example `docker.io,ghcr.io,harbor.internal:5000,*.pkg.dev`):

- **Default (unset or empty)**: unrestricted — behavior is unchanged for existing deployments. Non-empty values that contain no valid entries (for example `,` or `https://`) fail closed.
- **Matching rules**: case-insensitive; optional `http://` / `https://` prefixes and trailing `/` or `.` are normalized; Docker Hub aliases (`docker.io`, `registry-1.docker.io`, `index.docker.io`) are treated as equivalent so bare refs like `nginx:latest` match `docker.io`; ports must match exactly; `*.example.com` matches subdomains on the same port only.
- **Scope & deployment guidance**: enforced at `CubeMaster` admission before creating a build job, covering all `CubeTemplateCenter` pull backends (`native`, `skopeo`, `docker`) and proxy setups from a single configuration point. In multi-tenant or untrusted-tenant deployments, configure this allowlist with trusted registries only and pair it with network-layer egress controls (for example Kubernetes `NetworkPolicy`, host firewall, or IMDSv2) to block cloud metadata (`169.254.169.254/32`) and internal control-plane endpoints. When left unset, no application-layer IP denylist or pull-error body redaction is performed.

## Deploy

**Kubernetes (recommended)**, plain Helm install (TC is a default control-plane component and deploys automatically with `controlPlane.enabled=true`; there is no separate switch):

```bash
helm upgrade --install cube deploy/kubernetes/chart -n cube-system
```

Conf, both addresses, PVC, and same-node affinity are wired automatically.

**Bare metal / one-click**: `cube-sandbox-cube-templatecenter.service` is part of the default control-plane stack (the control target `Wants=` it and install.sh enables it), so template builds work out of the box. The default address `http://127.0.0.1:8090` is already exported by `cubemaster-start.sh`; only override `CUBE_TEMPLATE_CENTER_ADDR` in `.one-click.env` for a split deployment.

## Usage scenarios (topology matrix)

| Scenario | TC replicas | Artifact store | OK? |
|---|---|---|---|
| Bare metal / one-click co-located | 1 | shared host disk directory with CubeMaster (`/data/CubeMaster/storage`) | ✅ |
| K8s default (single TC replica) | 1 | master's artifact PVC, mounted at the same in-container path (`/data/CubeMaster/storage`) | ✅ |
| One-click multi-node (1 control + N compute) | 1 on the control node | host disk on the control node | ✅ — set `ONE_CLICK_DEPLOY_ROLE=compute` on every worker node |
| K8s single replica | 1 | node-local disk (PVC recommended; emptyDir loses artifacts on restart) | ✅ — **keep at 1 replica**; forcing multi-replica here is broken (each replica only has its own builds, any load balancer routes downloads to non-builders → 404) |
| K8s multi-replica TC | ≥2 | **requires** `s3Backed=true` **or** ReadWriteMany | ✅ |
| K8s multi-replica master only | 1 | node-local disk | ✅ — downloads proxy to the single TC |

**Not supported** — every TC replica must see the same bytes, and a load
balancer that points external traffic at "any" replica only works when the
artifact store is shared. The chart refuses these on `helm install`:

- **K8s + Internal CLB + multi-replica TC + node-local disk.** The CLB
  load-balances external requests across TC replicas, but each replica's
  builds only live on its own disk → 404 on any non-builder replica.
  Fix: `s3Backed=true`, ReadWriteMany, or `templateCenter.replicas=1`.
- **K8s + multi-replica master + default ReadWriteOnce artifact PVC.** The
  second master replica stays `Pending` forever. Fix:
  `master.persistence.enabled=false` or ReadWriteMany.
- **One-click multi-control-plane** (full install on two hosts, each with
  its own storage). The installer only models control + compute, never
  two controls. Migrate to Helm + `s3Backed=true` first.

## Migrating legacy local artifacts (`tpl merge`)

`tpl merge` migrates a legacy READY template artifact from CubeMaster local disk into TC-managed storage. Keep the wording consistent in runbooks: **`tpl merge` solves historical artifact storage convergence, while `tpl redo` solves node-side redistribution / rebuild when needed.**

The typical case is that historical artifacts were created before the cluster enabled `s3Backed=true`, so they still live on local disk and now need to be moved into S3-backed storage. If the same maintenance also needs to repopulate target nodes, run `tpl redo` after `tpl merge` completes.

## API

Internal endpoints (called by CubeMaster):

| Method | Path | Purpose |
|---|---|---|
| POST | `/tc/api/v1/build` | submit a build job |
| POST | `/tc/api/v1/artifact/upload` | ingest a local ext4 uploaded by CubeMaster (`tpl merge`) into TC's artifact store / S3-backed storage |
| POST | `/tc/api/v1/artifact/delete` | delete artifact data (local file / S3 object) |

Public routes reverse-proxied from CubeMaster (actually served by TC):

| Method | Path | Purpose |
|---|---|---|
| GET / HEAD | `/cube/template/artifact/download` | artifact download (streams from local disk; 302 to the presigned URL for S3 artifacts) |
| GET / POST | `/cube/template/compat` | template compat matrix read/write |

Build-status polls (`/cube/template/build/:build_id/status`, `/cube/template/from-image?job_id=`) stay local on CubeMaster (they read the job rows Master writes); TC registers them too for direct-to-TC access.

Probes and metrics: `GET /health`, `GET /metrics` (Prometheus).

When a build finishes, TC reports back: `POST $CUBE_MASTER_ADDR/internal/template/jobs/:job_id/status`.

## Layout

```
pkg/tcconfig/     env-var reading
pkg/build/        build execution + status reporting + artifact deletion
pkg/image/        image pull and ext4 production
pkg/s3store/      S3/MinIO artifact store
pkg/lock/         cross-replica DB session locks (build dedup / reconciler mutual exclusion)
pkg/cube_egress_ca/  bakes the CubeEgress root CA into template rootfs
pkg/reconcile/    job reconciliation
pkg/api/          internal endpoints (/tc/api/v1/*)
pkg/httpservice/  gin server (health/metrics + proxied route registration)
```

---

[中文文档](README_zh.md)
