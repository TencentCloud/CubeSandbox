# CubeTemplateCenter Design

CubeTemplateCenter (TC) is the standalone template build service split out of
CubeMaster. This document describes the architecture as implemented; code
comments reference sections here as `design §x.y`.

## 1. Overview

Historically CubeMaster built template ext4 images in-process: it pulled the
source OCI image, unpacked layers, ran `mkfs.ext4`, uploaded the artifact, and
distributed it to nodes — all inside the same process that serves the sandbox
control plane. TC takes over the data-plane half of that work.

The split exists for three reasons:

- **Privilege isolation.** The loop-mount and rootfs-directory builds need root
  (`umoci unpack` preserving uid/gid, loop devices); only the layer-stream
  build (§5.4) runs unprivileged. Keeping that out of the process that
  answers public API calls shrinks the blast radius.
- **Resource isolation.** A build spikes CPU/IO; the control plane's latency
  SLO should not depend on how many builds are running.
- **Independent lifecycle.** TC runs with node-local state (singleton by
  default; multi-replica in S3-backed mode, §9.1); CubeMaster
  is stateless and horizontally scalable (see §9).

## 2. Process topology

### 2.1 Processes

- **CubeMaster** — control plane: persists job rows, forwards builds to TC,
  receives status callbacks, distributes artifacts to nodes, serves all
  template writes and cached reads.
- **CubeTemplateCenter** — data plane: pulls images, builds ext4, uploads to
  S3, reports status back. Singleton by default; multiple replicas are
  supported in S3-backed mode (§9.1).

### 2.2 Communication

- CubeMaster → TC: internal HTTP `POST /tc/api/v1/build` (submit),
  `POST /tc/api/v1/artifact/delete` (physical delete).
- TC → CubeMaster: `POST /internal/template/jobs/:job_id/status` (status
  callback, authenticated — §6.1).
- Both share CubeDB and the artifact directory (§9.7).

### 2.3 Ownership split

CubeMaster owns every business-state write (job rows, definitions, replicas,
aliases) and every cubelet RPC. TC owns the artifact's physical data (local
ext4 file, S3 object) and nothing else. TC never initializes the worker
(cubelet) grpc conn pool, so any handler that can issue a cubelet RPC —
create-from-snapshot, delete, redo resume — is served by CubeMaster and is not
even routed on TC (see §4).

## 3. API and job model

### 3.1 Alias semantics

A template alias is an optional stable name (`[a-z0-9-]`, max 64 chars) that
sandbox create requests may reference instead of the generated `tpl-*` id.
`PUT /cube/template/:template_id/alias` with an absent / null / `""` alias
clears it.

### 3.2 Build job states

`t_cube_template_image_job.status`: PENDING → RUNNING → BUILT | FAILED.
Phase (`phase`) tracks the pipeline step (`PULLING` / `UNPACKING` /
`BUILDING_EXT4` / `DISTRIBUTING` / `CREATING_TEMPLATE` / `READY`). BUILT is
terminal for the build itself; the resume pipeline (§3.5) then registers the
artifact and distributes it.

### 3.2a Definition states

`t_cube_template_definition.status` tracks the user-visible template
lifecycle, independently of the build job row above.

New definition rows are always created as `kind=template`, starting at
**PENDING** (`ensureTemplateDefinitionWithOptions`). Snapshot and pause
snapshot lifecycles are tracked in `t_cube_snapshot` and
`t_cube_pause_snapshot`. Legacy `kind='snapshot'` and `kind='pause_snapshot'`
rows can still remain in this table: migration
`20260824120000_backfill_snapshot_tables.sql` copies them into the new tables
but does not delete them.

A legacy row left at CREATING counts as an in-progress build for
`hasActiveDefinitionBuild`. How to remove it depends on the backfill:

- If the row was copied into `t_cube_snapshot`, `DeleteTemplateWithOptions`
  routes the ID to `DeleteSnapshot`, which ignores `Force` and rejects
  CREATING. Wait for the snapshot timeout reconciler to mark the snapshot
  FAILED, then delete it normally.
- If the backfill did not copy the row, the template delete path applies: a
  normal delete is rejected and only a force delete removes it.

```
PENDING  ─┬─→ READY             every replica READY
          ├─→ PARTIALLY_READY   at least one replica READY, at least one not
          └─→ FAILED            the aggregate says no replica READY, or
                                replica persistence failed on create
                                (persistErr, see caveat below), or a force
                                delete interrupted the build

any state ──→ (row removed)     delete hard-deletes the definition and its
                                replica rows; there is no DELETED state for
                                definitions
```

READY / PARTIALLY_READY / FAILED are re-entered by `redo`, which publishes
a fresh aggregate status from the same summary rules on success.

On a replica persistence failure (persistErr) during **create**, the
definition is published FAILED with a sanitized message, but only while that
job is still the template's active, non-terminal CREATE
(`publishCreateFailedIfJobActive` checks the job row in the same transaction).
If the template was force-deleted and re-created under the same ID in the
meantime, the new generation's definition is left alone. If the job built a
fresh artifact, that artifact and its replica rows are then cleaned up
(`cleanupArtifactFully` deletes only rows with `cleanup_required=false`; rows
with `cleanup_required=true` are kept for the replica-cleanup reconciler). Redo
and other operations are not changed by this: on persistErr they still fail
only the job (follow-up).

Known residual (follow-up): TC's stale-job sweep (`failStaleJobs`) marks a
job that is RUNNING and not PULLING FAILED after an hour without progress,
including in DISTRIBUTING and CREATING_TEMPLATE (PENDING and PULLING have
shorter tiers; BUILT is not swept). If distribution or replica
creation runs past that and then hits persistErr, the job is already terminal,
`publishCreateFailedIfJobActive` does not write, and the definition stays
PENDING with the job FAILED, as before this change.

Caveat: persistErr can be partial, because rows are upserted per node. If the
create adopted an existing artifact (`builtFreshArtifact == false`), or the
cleanup fails, READY rows of the nodes that did persist can remain next to the
FAILED definition. A FAILED definition therefore does not guarantee that no
usable replica exists. To keep deletes safe, `shouldCheckInUse` still runs
the in-use check for a FAILED definition while any READY replica row remains;
a FAILED definition with no READY row skips it, as before. The guard is
deliberately conservative: it also counts READY rows with
`cleanup_required=true`, which the scheduler does not use, so such a delete
may run an in-use check it does not strictly need. This guard covers
the delete path only. The re-submit branch over a FAILED definition in
`submitTemplateFromImage` / `SubmitTemplateCommit` cleans up replicas without
an in-use check, but it is not reachable through the normal API: request
validation always generates a new template ID (`request_validation.go`).

Invariants:

- PENDING (and CREATING, on legacy rows) is treated as an in-progress build by
  `hasActiveDefinitionBuild`; a normal (non-force) delete is rejected with
  `ErrTemplateAttemptInProgress`. A force delete first marks the definition FAILED
  (`UpdateDefinitionStatus`) and then removes the row.
- Writing only the job row's `template_status` does not update the
  definition. The create persistErr path publishes FAILED through
  `publishCreateFailedIfJobActive`. Other failures still write only the job
  row, and are not covered yet. Redo persistErr and redo
  `refreshTemplateReplicaSummary` / `GetTemplateInfo` errors leave the
  definition at whatever status it had, so the outcome depends on it:
  - definition PENDING + job FAILED, if the definition was still PENDING
    (the same shape as a create whose finalize publish fails);
  - definition READY + job FAILED, if the template was READY. This is worse
    than a stuck PENDING: the template still looks usable and can still
    schedule sandboxes;
  - definition untouched: `prepareRedoTemplateReplicas` fails before the
    definition is written at all.
- A concurrent force delete is not turned into a second failure (a normal
  delete is rejected while the job is active). Once it has hard-deleted the
  definition row, both writers (`publishTemplateStatusWithAlias` and
  `publishCreateFailedIfJobActive`) get `ErrTemplateNotFound`. A force delete
  first marks PENDING/RUNNING jobs FAILED and only then removes the
  definition; in that window `publishCreateFailedIfJobActive` sees a terminal
  job and returns `published=false` with no error, leaving the definition
  alone. Both writers also reject a DELETING definition, but that check is
  defensive: no current writer sets a definition to DELETING.
  Known residual (follow-up): this holds for PENDING/RUNNING jobs only.
  `failActiveTemplateWork` does not mark BUILT jobs FAILED, while
  `templateJobTerminal` treats BUILT as active. If `cleanupTemplateMetadata`
  fails after the definition is deleted, `deleteTemplateWithTargets` returns
  before `cleanupTemplateJobs`, so a BUILT job row can survive and the
  image-job reconciler can replay it against a new generation re-created
  under the same template ID. Closing this needs a latest-job check in the
  writer or failing BUILT jobs on force delete.
- Alias claim on publish is gated on `status != FAILED`: READY and
  PARTIALLY_READY claim the requested alias, FAILED skips the claim. Skipping
  the claim does not release an alias the template already holds. A manual
  alias set (`SetTemplateAlias`) is stricter and requires READY.
- Sandbox creation does not check the definition status. It requires a
  schedulable replica on a healthy node (`EnsureTemplateLocalityReady`): a
  replica that is READY and not `cleanup_required` (`isReplicaSchedulableNow`).
  The definition status is therefore a user-visible summary and not a
  scheduling gate.
- Both error texts are public: the definition's `last_error` column is
  returned as `lastError` by the CubeOps route `GET /templates/:id` (CubeOps
  camel-cases top-level keys) and as `last_error` by CubeMaster's native
  `GET /cube/template`; the job row's `error_message` column is returned as
  `message` by `GET /templates/:id/builds/:bid/status`.
  Only the create persistErr path is sanitized: it writes user-readable text
  to the job row, and to the definition when the publish
  succeeds (if the publish fails, only the job row is updated, with
  "; template status could not be updated" appended unless the definition is
  gone), and its raw error goes to CubeMaster logs only. Other failure
  branches of `finishTemplateImageJobAfterArtifact` (distribution failure,
  job reload, redo prepare, definition registration, redo persistErr, and a
  `finalizeTemplateReplicas` / status-publish failure when there is no
  persistErr) still write the raw error to the job row (follow-up).

### 3.3 Error mapping

CubeMaster also exposes `POST /cube/template/migrate` (CLI spelling: `tpl merge`) to migrate a legacy READY template artifact from CubeMaster local disk into TC-managed storage. In operational documentation, the wording should stay consistent: **`tpl merge` solves historical artifact storage convergence, while `tpl redo` solves node-side redistribution / rebuild when needed.** The typical case is that historical artifacts still live on local disk and the cluster later enables `s3Backed=true`, so those artifacts must be migrated from local disk into S3-backed storage. If the same maintenance window also needs to repopulate target nodes, run `tpl redo` after `tpl merge` completes.

The HTTP layer maps domain errors to API codes: `ErrTemplateIDRequired`,
`ErrDuplicateTemplate`, `ErrNoTemplateNodes` → params error;
`ErrTemplateStoreNotInitialized` → DB error; not-found → 130404. The staged
split moves further error translation into the store layer over time.

### 3.4 Redo

`POST /cube/template/redo` resumes a FAILED job. An artifact left READY by a
job that failed during distribution is reused instead of rebuilt (reusing
PENDING/BUILDING artifacts would read a half-written ext4). If the original artifact is no longer reusable, redo falls back to a full rebuild from `source_image_ref`.

### 3.5 Resume pipeline

On a BUILT callback CubeMaster runs three resume steps: (1) register the
remote-built artifact, (2) distribute to target nodes, (3) finalize the job
row. Distribution resolving zero target nodes fails the job with
`ErrNoTemplateNodes` and intentionally does NOT write definition/replica rows.

### 3.6 Job idempotency

Invariant **I1**: at most one active (PENDING/RUNNING) job exists per template
spec. The first-create job JSON and a REDO job's RequestJSON are written in
the same DB transaction as the state flip, so a crash cannot leave a row that
disagrees with its payload. COMMIT / SNAPSHOT_* / LEGACY jobs are excluded
from the from-image idempotency window.

## 4. Routing split

Public `/cube/template*` routes on CubeMaster:

| Route | Served by | Why |
| --- | --- | --- |
| POST `/cube/template`, `/from-image`, `/redo`; DELETE; GET; PUT alias | CubeMaster (local) | cubelet RPCs, process-local caches, or forward-build env |
| GET `/cube/template/build/:id/status`, GET `/from-image` | CubeMaster (local) | plain DB reads on master-owned rows; proxying made create-200/poll-502 when TC was down |
| GET/POST `/cube/template/compat` | proxied to TC | uncached DB read/write |
| GET/HEAD `/cube/template/artifact/download` | proxied to TC | file serving / S3 redirect |
| GET `/cube/template/artifact/...` (rootfs, CA) | CubeMaster (local) | cubelet pulls from the shared disk via master |

When the artifact store backend is `s3` and the artifact lives in it,
distribution also hands Cubelet a presigned object-store URL in
`cube.master.rootfs.artifact.direct_url`, next to the unchanged CubeMaster URL
and token. Cubelet tries the direct URL first, without the Cube token, and falls
back once to the CubeMaster URL on any failure, resuming a partial file there;
the sha256 check gates both. Set
`CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED=true` on CubeMaster to keep every
download on the CubeMaster route.

The direct URL is signed with CubeMaster's `CUBE_S3_*` endpoint, so Cubelet
must be able to reach that endpoint. If it cannot, the download falls back to
CubeMaster after the 5-second connect timeout or the 10-second
response-header timeout instead of failing. A body that stops arriving for 30
seconds falls back the same way. Operator-facing notes are in the one-click
README and the multi-node and hybrid deployment guides.

`RegisterTemplateRoutes` (the TC process) registers only the uncached pure-DB
and file-serving subset. The two lists are pinned by contract tests
(`TestCubeRoutesTemplateWritesStayOnCubeMaster`,
`TestCubeRoutesTemplateProxyRemainder`,
`TestTemplateCenterRoutesExcludeWritesAndCachedReads`).

## 5. Configuration

### 5.1 Naming

Everything TC reads is spelled `CUBE_TEMPLATE_CENTER_*`. CubeMaster reads
`CUBE_TEMPLATE_CENTER_ADDR` (where to submit builds) and
`CUBE_TEMPLATE_CALLBACK_TOKEN` (§6.1).

### 5.2 Address wiring

- Helm: `cube.templateCenterEndpoint` renders the in-cluster ClusterIP address
  into master's `CUBE_TEMPLATE_CENTER_ADDR` env and `template_center_addr` in
  conf.yaml. TC gets `CUBE_MASTER_ADDR` the same way.
- one-click: `cubemaster-start.sh` defaults `CUBE_TEMPLATE_CENTER_ADDR` to
  `http://127.0.0.1:8090`; TC's conf.yaml gets `__CUBETEMPLATECENTER_*__`
  placeholders resolved at install.

### 5.3 Backward compatibility window

Pre-rename spellings (`CUBE_TC_*`, `CUBE_MASTER_*`, `CUBEMASTER_*`) still work
as fallbacks and log a deprecation notice (retrievable via
`tcconfig.Warnings()`). The window exists because deployment scripts that were
not updated in lockstep would otherwise silently write artifacts to the wrong
directory, surfacing much later as download 404s. New deployments should use
only the `CUBE_TEMPLATE_CENTER_*` names.

### 5.4 Layer-stream ext4 build

For native-export builds, TC defaults to building the ext4 image in userspace by
streaming the flattened OCI layers directly into `mke2fs -t ext4 -d -`
(requiring `e2fsprogs >= 1.47.1` built with `libarchive`; no rootfs directory,
loop device, or privileges). The TC runtime image (`ubuntu:26.04`) ships this
toolchain; set `CUBE_TEMPLATE_CENTER_LAYER_STREAM_EXT4_ENABLED=false` to
disable the fast path. When `mke2fs` lacks tar support, image size cannot be
estimated from the manifest, or an image uses features `mke2fs -d -` cannot
reproduce losslessly (see `layerstream.go` for exact rules), TC falls back
automatically to the rootfs-directory build (or loop-mount first when
`CUBEMASTER_LOOP_MOUNT_EXT4_ENABLED=true`). Those fallbacks need root, so in
an unprivileged (`CapEff=0`) pod such a build fails.

## 6. Security

### 6.1 Callback authentication

The status callback payload is trusted wholesale by the resume pipeline — a
forged BUILT report's artifact id/sha becomes the rootfs nodes boot from. The
endpoint therefore requires a shared secret: TC sends
`X-Cube-Template-Callback-Token`, CubeMaster compares it against
`CUBE_TEMPLATE_CALLBACK_TOKEN` in constant time and rejects mismatches with
401. Both ends fail closed when the variable is unset (503) — Helm
(auto-generated `cube-template-callback-token` Secret key), one-click
(generated into `.one-click.env`), and terraform (`random_password`) all wire
it by default, so unset means misconfiguration; the only exception is the
explicit single-binary-dev opt-in `CUBE_TEMPLATE_CALLBACK_INSECURE_NO_TOKEN=true`.
Both the Master callback route and TC's internal routes are registered
outside `GinRequestMiddleware`, so `checkAuth` can never answer them with an
HTTP-200 business error that a `StatusCode == 200` client would read as
success.

### 6.2 TC build endpoint

TC's internal `/tc/api/v1/*` endpoints require the same shared token (see
§6.1) and must additionally stay on a cluster-internal / VPC-internal address
(the chart renders the optional CLB as internal-only; one-click binds TC to
loopback by default).

## 7. Reconciliation

### 7.1 Progress snapshots

Live pull progress and `BUILDING_EXT4` build-step progress share the Redis live
snapshot (overlayed onto job queries while `RUNNING`, TTL-refreshed during long
builds, and cleared before `BUILT` so post-build phases do not show stale step
data). Durable phase and terminal snapshots are persisted through the status
callback.

### 7.2 Stale build detection

The TC-side reconciler (pkg/reconcile) periodically scans for jobs whose
progress reports stopped arriving and marks them FAILED.

### 7.3 Abandoned builds

A TC restart abandons in-memory build state. The reconciler sweeps jobs stuck
in RUNNING beyond the staleness threshold (default cadence 10 minutes,
configurable via `CUBE_TEMPLATE_CENTER_RECONCILE_*`) and fails them; the
client must retry (redo reuses a READY artifact when one exists, §3.4). This
is mandatory, not optional: without it a crashed build would wedge the
template forever behind invariant I1 (§3.6).

## 8. Health and readiness

- CubeMaster: `GET /notify/health` — no DB or nodemeta dependency.
- TC: `GET /health` — ready when the store is attached AND `nodemeta` has
  initialized. `nodemeta.Ready()` reports "Init completed", NOT "the release
  manifest exists": the manifest (`release-manifest.json`) is only shipped by
  the one-click bundle, and CubeMaster runs fine without it in Kubernetes, so
  its absence must not fail readiness. Declared component versions are a
  compat-scan input only.

## 9. Storage and concurrency

### 9.1 Replica count

With `artifactStore.s3Backed=true` the durable copy lives in S3/MinIO and
local disk is per-Pod build scratch, so multiple TC (and CubeMaster)
replicas are supported: duplicate builds of the same spec are coordinated
through DB session locks (§9.2, keyed by the template-spec fingerprint) and
the losing replica reuses the winner's READY row instead of rebuilding.

Without S3 the artifact store is node-local. Multi-replica is then ALLOWED
but degraded, and the chart prints an install-notes warning: a download may
land on a master that never built the artifact (foreign-artifact retry) and
TC replicas duplicate builds of the same spec. The one combination validate
still rejects is a mounted ReadWriteOnce artifact PVC with master.replicas>1
— it cannot attach on several nodes, so the extra replica stays Pending
forever (a scheduling failure, not a degradation). A ReadWriteMany claim
(CFS/NFS — TC mounts the master's claim by default) is genuinely shared and
is neither rejected nor warned.

### 9.2 DB locks

Cross-process mutual exclusion (e.g. artifact claim during build) uses MySQL
named locks via `GET_LOCK`, replacing the per-process
`sync.Map[artifactID]*sync.Mutex` which cannot span CubeMaster and TC. Lock
names are normalized to stay under MySQL's 64-character limit.

### 9.3 Orphan GC

A background sweep on CubeMaster removes artifacts whose reference count
dropped to zero (template deleted, build failed) past their GC deadline,
running the same three-phase cleanup as online deletion (§9.5).

### 9.4 Job ownership

The jobs table has no owner column: after a TC restart any TC instance
reconciles every stale job (the sweep itself is singleton per tick via the
session lock, §9.2, regardless of replica count). Progress reports refresh
the staleness clock.

### 9.5 Artifact deletion

Three-phase last-owner cleanup (`cleanupArtifactFully`): Phase 1 (short TX,
row FOR UPDATE) counts remaining references and marks the row
CLEANUP_PENDING; Phase 2 (no lock, idempotent) destroys ext4 on placement
nodes; Phase 3 (short TX) re-checks references and status, drops placement
rows, then notifies TC to remove the physical data. Only TC deletes the S3
object / local file / artifact row — CubeMaster doing it used to leak S3
objects with no CLEANUP_PENDING row left for the backstop.

### 9.6 Node placements

`ArtifactNodePlacement` rows record which nodes hold a copy; they drive both the
per-node physical deletion performed while removing an artifact (the second
stage of the three-phase cleanup in §9.5) and download locality.

Deleting an artifact means telling every node that holds a copy to remove its
local ext4. A node that is already gone can never acknowledge that request, so
the whole deletion would sit in CLEANUP_PENDING and keep both the artifact row
and the artifact fingerprint it pins alive.

A node absent from the node view, or still registered with a heartbeat expired
for 15 minutes (the async operation timeout), therefore stops taking part in the
current cleanup pass: no destroy request is sent to it, and its placement row is
kept with `deferred_at` set. Rows for every other node are removed as usual, and
TC is then asked to delete the artifact so the fingerprint is released. Each
artifact GC pass retries deferred rows once their node is reachable again, using
the node's current address, and deletes a row only after a confirmed destroy. A
node that never recovers keeps its row. Legacy `ip:` ids do not participate.

**Scope and limits**:
- This mechanism covers deferred cleanup of `ArtifactNodePlacement` rows.
  When template/snapshot deletion meets a node unreachable past the grace
  period, it sends no Cubelet cleanup request, marks that node's replica row
  `cleanup_required=true` and keeps it, then continues with artifact and
  metadata cleanup, so the delete call can succeed first. The template's local
  data on that node is not yet confirmed deleted: once the node returns, the
  orphan cleanup resends the request at the node's current address and deletes
  the row only after confirmation. A node that never returns keeps the row,
  visible to operators. After the node returns, the orphan cleanup (every 5
  minutes) and the deferred artifact GC (every 10 minutes) converge within
  about 10 minutes. The user guide and the API 204 description state this
  contract.
- A `cleanup_required=true` replica row whose template and snapshot records are
  both gone only tracks node-side data and no longer counts as an artifact
  reference, so it cannot block artifact finalisation or flip it back to
  `READY`. Replicas whose template record still exists count as before.
- The replica row kept for an unreachable node is marked
  `cleanup_required=true`, meaning its node-side data still needs cleanup. The
  same flag also marks failed replicas for redo. Deletion clears it on every
  node that confirmed cleanup, so after a delete only deferred nodes keep a
  flagged row. Paths that clean every node before removing metadata (create
  rollback and rebuilding a FAILED template) clear the flag once all nodes
  confirm. A replica row awaiting cleanup is never scheduled. Do not reuse a
  deleted template id before those nodes return: the orphan cleanup replays the
  request by template id.
- An unreachable node without a replica row (e.g. a locator that only comes from
  a snapshot or job record) has nowhere to record the pending cleanup, so the
  Cubelet request is still sent and a failure fails the delete, which can be
  retried. Redo never skips unreachable nodes. The orphan cleanup skips the
  request only for nodes unreachable past grace, keeping their
  `t_cube_template_replica` cleanup records for retry after the nodes return;
  inside grace it still sends the request.
- For a node still in the view, only `HeartbeatReceivedAt` decides: the
  server-side time CubeOps last persisted its heartbeat, kept as Unix seconds in
  `t_cube_node_status.heartbeat_received_unix` and free of time zones. An
  unknown receive time fails closed. `Healthy` and `UnhealthyReason` follow the
  Cubelet wall clock and play no part: a node whose clock runs ahead keeps
  reporting Healthy long after it stops.
- CubeMaster never subtracts a CubeOps timestamp from its own clock. Each
  replica records the local time the value last changed and ages the node from
  there. It compares whole seconds, because rebuilding a snapshot from the DB
  drops sub-second precision. Clock skew between CubeOps replicas and
  CubeMaster therefore causes no false verdict. After a restart, CubeMaster
  ages each node from when it first sees it, delaying the verdict by at most
  one grace period.
- A node view without a successful sync for 3 minutes (longer than the
  worst-case sync) yields no verdict, and the first successful sync after such
  a gap restarts aging for every node. Neither a CubeOps outage nor its
  recovery therefore causes a false verdict. When over half of the nodes show
  no new receive time for a minute, CubeMaster logs a WARN, at most once a
  minute.
- The heartbeat branch requires `cube_ops_addr`: neither the DB fallback loader
  nor an older CubeOps supplies receive times, so only view absence applies.
- Legacy `ip:` ids come from the 20260623145000 backfill of replica rows
  without `node_id`. They are never treated as unreachable: an artifact with
  only `ip:` placements on a retired node stays CLEANUP_PENDING. These are a
  closed historical set; verify with
  `SELECT COUNT(*) FROM t_cube_artifact_node_placement WHERE node_id LIKE 'ip:%'`
  and clean up manually if needed.
- User-visible delay: 15m grace + up to one 10m GC cadence, i.e. at most ~25
  minutes after the node becomes unreachable before the artifact finalises.

Deferred rows are never reaped automatically: the row is the only record that
the node may still hold the files, so dropping it by age would silently leak
them if the node returns. Once a node is confirmed gone for good, an operator
can release its rows with `DELETE FROM t_cube_artifact_node_placement WHERE
deferred_at > 0 AND node_id = '<node-id>'`. **Back up first, use a controlled
CLI, and watch relevant metrics.**

Both timers, view absence and heartbeat expiry, live only in process memory
and run on the local clock. A Master restart restarts them, and HA replicas may
reach the verdict at different times. Deferral is idempotent (`deferred_at = 0`
guard), so differing verdicts cannot corrupt data, and a restart delays the
verdict by at most one grace period. Logs record the start and elapsed time.

**Upgrade order**: the `deferred_at` column is added by migration
`20261112071208_artifact_placement_deferred_at.sql`. Apply the migration before
rolling out new CubeMaster / CubeTemplateCenter binaries; otherwise the GC scan
and the TC backstop will fail with an unknown-column error. With
`CUBE_AUTO_MIGRATION=false`, run the migration SQL manually before starting the
new binaries. The heartbeat receive time is added by
`20261119125300_node_heartbeat_received_unix.sql`; apply it and finish upgrading
all CubeOps replicas before relying on this branch. Existing rows stay 0 rather
than receiving a time-zone-ambiguous backfill. Live nodes recover on their next
heartbeat; nodes already permanently unreachable before the migration remain
fail-closed while present in the view. During a rolling upgrade the receive time
can be stale or missing: an old replica neither reports it nor advances it on
conflict, so a later DB rebuild can surface a stale value. This may postpone
deferral or cause a false unreachable; do not rely on the verdict until the
rollout completes. To roll back, revert CubeMaster, CubeTemplateCenter and
every CubeOps replica before running the Down migrations: with the new binaries
still running, dropping `deferred_at` breaks the GC scan and the TC backstop,
and dropping `heartbeat_received_unix` fails every heartbeat write, so nodes
turn unhealthy and unschedulable.

### 9.7 Shared artifact store

TC writes the ext4 and CubeMaster serves it to cubelet over
`/cube/template/artifact/download` — both processes must see the same
directory. one-click: same host filesystem. Helm: the same PVC (ReadWriteOnce
is per-node, so the chart pins TC to master's node via required podAffinity;
`colocateWithMaster=false` requires a genuinely shared ReadWriteMany volume).
terraform: shared CFS when enabled, otherwise pod-local emptyDir with
single-replica co-location. Because the directory is shared, a path recorded
at build time remains valid for the reconciler even if TC has restarted since.

When the object store is the durable copy, the ext4 TC writes is not one: it is
only a build intermediate. TC therefore deletes it at build cleanup, so a build
host stops accumulating one artifact per build:

- Upload succeeded (`s3` backend): the copy is removed right after the BUILT
  report. CubeMaster streams such an artifact from the store, so nothing ever
  reads the local file again.
- Upload failed: the build reports FAILED and the copy is removed too. Reporting
  BUILT instead (the old behaviour) left the row with no storage backend, so the
  artifact was served from TC's disk — which holds only while CubeMaster shares
  that replica's artifact directory, not with a remote Master or a second
  replica.

Two cases keep the file. With `CUBE_ARTIFACT_STORE_BACKEND=fs` the store root
may be this very directory, so the file *is* the durable copy. And when the
upload succeeded but no download URL could be recorded, CubeMaster answers 502
for that row (it never falls back to TC's disk), so the bytes are kept as the
only recoverable copy instead of being deleted into nothing.

## 10. Known limitations and follow-ups

Released with full awareness; each item lists the planned follow-up.

- **37-day presigned URLs are not refreshed.** Artifacts uploaded to S3 get a
  long-lived presigned URL recorded at build time; there is no refresh job, so
  a template older than the presign TTL needs a redo to mint a new URL.
- **envd-era redo goes straight to FAILED.** Redoing a template built by the
  legacy in-process builder has no reusable artifact record and fails fast
  rather than rebuilding; recreate such templates from the source image.
- **TC still depends on CubeMaster packages.** TC reuses CubeMaster's config
  loader, log, recov, nodemeta and templatecenter store packages instead of a
  shared library, which is why TC's go.mod carries a `replace` on CubeMaster.
  Extracting the shared pieces into `pkgs/` is follow-up work.
