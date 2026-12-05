# Sandbox Lifecycle

A sandbox is the core runtime unit of Cube-Sandbox. This page covers a sandbox's full lifecycle — from creation to teardown — and how to let the platform manage it automatically to save resources.

> The SDK shape mirrors [e2b](https://e2b.dev/docs/sandbox) so existing e2b code can port with minimal changes.

## State Model

A sandbox is always in exactly one of these states:

| State        | Meaning                                                                                        |
|--------------|------------------------------------------------------------------------------------------------|
| `running`    | Active. Real CPU/memory in use. Accepts requests and executes code.                            |
| `pausing`    | Platform is taking the VM snapshot (transient).                                                |
| `paused`     | Snapshot persisted to disk. **Zero** CPU/memory cost. Full state preserved.                    |
| `resuming`   | Platform is restoring the snapshot (transient).                                                |
| `terminated` | Killed (`kill()`) or reaped after `on_timeout="kill"`. Cannot be brought back.                 |
| `unknown`    | CubeAPI could not map the sandbox to one of the rows above: it is still being created, its container has exited, or its state could not be read from its node. |

`unknown` is not a synonym for "gone": CubeAPI reports it for a sandbox that is still being created, one whose container has exited, and one whose state could not be read from its node. The `terminated` row describes what `kill()` and `on_timeout="kill"` do; a container that exits on its own is reported as `unknown`, not as a separate terminal state. Because those cases share one value, `state` alone cannot tell a sandbox that is still coming up from one that is already dead — `POST /sandboxes/<id>/connect` is the signal: it fails with HTTP 409 (`... is not connectable in state 'stopped'`) once the container is gone, and still connects in the other two cases.

Two settings drive transitions:

- **`timeout`** (optional): seconds of **idle** time before a timeout fires (e2b uses milliseconds via `timeoutMs`; Cube uses seconds). When omitted, the server decides — the SDK no longer injects a hard-coded default.
- **`on_timeout`**: what happens at timeout — `"kill"` (default; destroy) or `"pause"` (snapshot for later resume).

`timeout` values (e2b-aligned):

| Value | Behavior |
|-------|----------|
| omitted | Server default idle TTL; if the server has no positive default, the sandbox **never** times out |
| `NEVER_TIMEOUT` (`-1`) | **Never** time out — no idle reclamation |
| `0` | **Immediate** timeout — reclaimed on the first idle sweep |
| positive integer `N` | Timeout after **N** seconds of idle time |

Go: `cubesandbox.NeverTimeout`; Python: `from cubesandbox import NEVER_TIMEOUT`.

```
                       ┌──────────────────────────────────────┐
                       │                                      │
   create()       ┌────▼────┐   timeout & on_timeout=pause   ┌─────────┐
  ───────────────►│ running │ ──────────────────────────────►│ paused  │
                  │         │◄──────── connect() or          │         │
                  └──┬────┬─┘    auto_resume-triggered req   └──┬────┬─┘
                     │    │                                     │    │
                     │    │ timeout & on_timeout=kill           │    │ timeout & on_timeout=kill
                     │    └────────────────┐                    │    └──────────────┐
                     │                     ▼                    │                   ▼
                     │               ┌────────────┐◄────────────┘
                     │               │ terminated │
                     │               └──────▲─────┘
                     │                      │
                     │ kill()               │ kill()
                     └──────────────────────┘
```

### Error and exit reasons (`errorReason`)

When a sandbox enters `unknown` or fails to pause, `GET /sandboxes/<id>` may include `errorReason` to explain why (a CubeSandbox extension with no equivalent in the e2b API; it reflects only the primary container and is omitted while running normally or when no reason is recorded):

| Value | Meaning |
|-------|---------|
| `Completed` | Main process exited cleanly (exit code 0) |
| `Error` | Main process exited abnormally (non-zero exit code or terminated by a signal) |
| `OOMKilled` | Terminated due to out-of-memory (OOM) |
| `SandboxCrashed` | Sandbox runtime terminated unexpectedly |
| `PauseFailed` | Pause failed (the sandbox may still be running) |

`errorReason` is diagnostic only and does not change `state`; old exit reasons are cleared once the sandbox is running again and are not retained after deletion. For sandboxes with automatic restart enabled, see [Restart status](#restart-status) for restart progress and the latest restart trigger.

## Create

```python
from cubesandbox import Sandbox

# Create a sandbox that auto-destroys after 60 seconds of idle.
# (Default on_timeout is "kill".)
sandbox = Sandbox.create(
    template="<your-template-id>",
    timeout=60,               # seconds
)

print(sandbox.sandbox_id)
```

Key parameters of `Sandbox.create()`:

| Parameter               | Description                                                                                  |
|-------------------------|----------------------------------------------------------------------------------------------|
| `template`              | Template ID used to boot the sandbox; defaults to env var `CUBE_TEMPLATE_ID`.                |
| `timeout`               | Optional idle timeout in seconds; see the table above |
| `lifecycle`             | Lifecycle policy — see [Platform-managed auto-pause / auto-resume](#platform-managed-auto-pause-auto-resume) below. |
| `metadata`              | Arbitrary key/value pairs stored on the sandbox; readable from the list / detail endpoints. |
| `env_vars`              | Environment variables injected into the sandbox process.                                     |
| `allow_internet_access` | Whether outbound internet is allowed; `network` provides finer-grained egress control.       |
| `cpu_count`             | Optional requested CPU in **millicores** (NOT vCPU count — e.g. `4000` = 4 vCPUs; whole vCPUs within template `[cpu, maxCpu]`, `x86_64` only). See [Dynamic CPU and Memory Resize](./templates.md#dynamic-cpu-and-memory-resize). |
| `memory_mb`             | Optional requested memory in MiB (within template `[memory, maxMemory]` in 128 MiB steps, `x86_64` only). See [Dynamic CPU and Memory Resize](./templates.md#dynamic-cpu-and-memory-resize). |

> Cube doesn't impose hard wall-clock ceilings (24h Pro / 1h Base) the way hosted e2b does. When you omit `timeout`, the effective idle TTL is set by your cluster operator — see [Operational Notes](#operational-notes) below.

## Inspect a Running Sandbox

```python
info = sandbox.get_info()
print(info)
# {
#   "sandboxID": "iiny0783cype8gmoawzmx-ce30bc46",
#   "templateID": "rki5dems9wqfm4r03t7g",
#   "state": "running",
#   "startedAt": "2026-06-17T12:34:56Z",
#   "endAt":       "2026-06-17T12:39:56Z",
#   "endAtStatus": "deadline",
#   "metadata":    {...}
# }
```

`endAt` is when the sandbox is due to time out. It is calculated from the last time the timeout was set (create, `set_timeout`, `resume`) plus the timeout. A sandbox that keeps receiving traffic stays alive, so the real pause can happen later than `endAt`: treat it as the earliest the sandbox could pause, not an exact time. Pausing does not cancel a finite timeout, so the detail and list APIs keep returning the same `endAt` while a sandbox is paused. The E2B SDK requires the field on every response, so it is always present; read the sibling `endAtStatus` to know what it means:

| `endAtStatus` | `endAt` | Meaning |
|---|---|---|
| `deadline` | the projected instant | A finite timeout is set. The time is a best guess; traffic can push the actual pause later. |
| `never` | `9999-12-31T23:59:59Z` | The sandbox has no timeout. The sentinel is not a real instant. |
| `unknown` | `9999-12-31T23:59:59Z` | The deadline lookup failed. Treat the deadline as unknown and do not reclaim the sandbox from this value. |

The same responses echo the sandbox's persisted configuration:

- `lifecycle`: `onTimeout` (`"pause"` / `"kill"`) and `autoResume`.
- `allowInternetAccess`: the internet-access flag.
- `network`: `allowOut`, `denyOut`, `allowPublicTraffic`, `maskRequestHost`.

A field is absent either because the persisted spec could not be read (unknown) or because it was never set and the server default applies. Egress rules never appear in these responses because they can carry inject secrets; when rules are a sandbox's only egress policy, `network` carries just `"rulesPresent": true`, which tells you a policy exists without exposing it.

## List Running Sandboxes

```python
for sb in Sandbox.list():
    print(sb["sandboxID"], sb["state"])
```

## Explicit Shutdown

```python
sandbox.kill()
```

`kill()` is **irreversible**: unlike pause, a killed sandbox cannot be brought back, even when `lifecycle.on_timeout="pause"` was set — `kill()` always wins and discards the snapshot.

### Deleting a Paused Sandbox

Both `kill()` and `DELETE /sandboxes/{sandboxID}` can delete sandboxes in the `running` or `paused` state.

When deleting a `paused` sandbox, CubeSandbox does **not** resume or wake the MicroVM. It removes the paused tombstone, deletes the pause snapshot (catalog / CoW), and clears control-plane pause metadata. Plugin-volume refcounts were already adjusted at Pause time, so delete does not re-attach volumes only to tear them down again.

The API remains synchronous: it returns `204 No Content` only after cleanup finishes. This path is not a resume:

- It does not emit a `sandbox.resumed` lifecycle event.
- It does not reset the idle timeout.
- It does not require node capacity admission (there is no restore-before-delete).

When deleting a `paused` sandbox, the following responses are possible:

- **`204 No Content`**: The sandbox, pause snapshot, and related resources have been cleaned up.
- **`503 Service Unavailable` + `Retry-After: 2`**: The sandbox is entering the paused state, or another lifecycle operation (pause / resume / delete) holds the sandbox lock. Wait at least two seconds before retrying.

`Retry-After` is in seconds and tells the client when to retry. It does not mean that CubeSandbox continues deletion or starts a background retry.

Existing `404 Not Found`, `408 Request Timeout`, and `running` sandbox delete behavior remain unchanged.

## Explicit Pause / Resume

```python
sandbox.pause()                       # snapshot manually, free CPU/memory
# ... time passes ...
sandbox = Sandbox.connect(sandbox.sandbox_id, timeout=300)  # restore and reset the idle timeout
sandbox.run_code("print('back!')")    # carry on as if never paused
```

Open `cubecli exec` / interactive sessions block Pause. Cubelet returns `TaskPauseFailed` (130588) with a "pause forbidding / terminate exec tasks first" message while the sandbox stays `running` (not `unknown(failed)`). Auto-pause retries after the session ends.

Cubelet asks the shim whether a Pause is allowed only when the shim declares it routes `CheckPauseAllowed` (`update.check_pause_allowed` in the shim's capability declaration) — see [Snapshot capability declaration](#snapshot-capability-declaration). A shim that does not declare it is not asked, and Pause goes straight to `PauseToSnapshot`, which performs the same check before freezing. Cubelet, CubeMaster, and CubeShim must still ship the busy-reject handling together: CubeMaster classifies the refusal, and a one-sided upgrade can leave the wrong status or snapshot lineage until all three land. A new CubeShim prefixes the refusal with `shim_error_pause_busy`, and CubeMaster recognises both that code and the historical wording, so the classification survives a rolling upgrade in either direction.

`pause()` does **not** cancel idle reclamation. With the default `on_timeout="kill"`, a later-paused sandbox is still destroyed once idle exceeds `timeout`. To keep a paused sandbox, pass `timeout=NEVER_TIMEOUT`, omit `timeout` (with no positive server default), or set a high `timeout` — see [Behaviour](#behaviour) below.

`connect(timeout=...)` can update the idle timeout whether the sandbox is already running or must first resume from a pause. For a running sandbox, a positive timeout only extends the deadline when the requested window is longer; use `set_timeout(...)` when you intentionally need to shorten it:

| `connect(timeout=...)` | Effect |
|---|---|
| omitted / `None` | keep the current timeout |
| `NEVER_TIMEOUT` (`-1`) | never time out after connecting |
| `N > 0` | ensure at least N seconds remain; a running or paused sandbox keeps a longer existing deadline, otherwise the timeout starts a new N-second window after connecting |
| `0` or `N < -1` | reject the request with HTTP 400 |

When connecting or resuming a paused sandbox while another lifecycle operation on it is still settling, CubeAPI returns HTTP 503 with `Retry-After: 2` if the sandbox is not running yet; wait at least that long and retry. If a concurrent request has already resumed it, connect succeeds and returns the connection info, while `POST /sandboxes/<id>/resume` returns 409 (already running). A connect 409 can also mean the sandbox's container has already exited: that state is permanent, so retrying will not help — see [State Model](#state-model).

A resume retry during cleanup of a failed resume on the same Cubelet returns HTTP 503 with `Retry-After: 2` through CubeAPI and the CubeOps SDK endpoints. An independent rollback coordinator retries cleanup in the background and preserves the original pause snapshot. DELETE joins an active cleanup or immediately retries a waiting cleanup, including one whose background retries have been slowed down. After cleanup succeeds, DELETE continues its normal deletion path. If cleanup does not complete within the request budget, DELETE returns the retryable HTTP 503 response while shared cleanup continues.

After 60 actual cleanup failures, Cubelet emits an error log requesting operator investigation and reduces background retries to once every 10 minutes. Lifecycle-lock contention and destroy-workflow concurrency limits do not consume this failure budget. Operators can monitor `cubelet_resume_rollback_pending`, inspect rollback errors for the sandbox ID, and retry DELETE after fixing runtime or storage problems. Neither DELETE nor exhaustion of the retry budget bypasses runtime-exit verification.

Treat `Retry-After` as the minimum delay before another request; cleanup can take longer. Retry the intended operation with the same sandbox ID, and bound the total retry time in your client. If HTTP 503 persists, inspect the Cubelet rollback error logs for that ID.

Cubelet journals resume intents under `<cubebox-root>/resume-rollbacks/` before entering the create workflow and atomically persists runtime process identities and unresolved PID candidates before removing their bundle. Startup restores these tasks and their safety gates before serving resume requests, then resumes background cleanup. A journal write failure prevents entry to the create workflow or the corresponding teardown; invalid records are renamed to `.json.corrupt` and their sandbox identities remain blocked for operator recovery, while healthy records continue to recover. The `cubelet_resume_rollback_quarantined` metric reports these identities. An unidentifiable quarantine filename blocks new resumes conservatively; a journal directory that cannot be read still fails initialization. Keep this directory with the Cubelet's persistent state, and investigate journal errors rather than removing records while a runtime may still own resources.

Cubelet hides a sandbox from List and ID-based queries only during failed-attempt cleanup. A normal in-progress resume remains visible to node-list consumers; the pause binding and node observation determine the view returned by CubeMaster. If the binding lookup fails and the node provides no sandbox row, the detail query returns a service error rather than reporting that the sandbox does not exist.

Before entering the create workflow, Cubelet persists an allocation-started marker. Recovery retires a new-format intent that never started allocation without executing Destroy. Legacy intents without this marker are treated as uncertain and retain the conservative cleanup behavior. Journal writes use ID-sharded locks so unrelated sandboxes do not all wait on a single disk-write mutex. `InitHost` preserves the journal directory, and later saves recreate a missing directory.

Pending responses distinguish an active resume from a cleanup failure and include the last cleanup error and slow-retry schedule when available. `Retry-After: 2` remains a minimum client retry delay, not a promise that cleanup finishes in two seconds. For a missing or PAUSED row, cleanup first waits briefly for remembered runtimes, then uses Linux pidfds to reap only matching PID/start-time identities. Unsupported pidfds or unresolved identities keep the gate closed.

A successful resume is acknowledged only after its completed state is durably recorded. Failure to persist that state leaves the resume uncommitted and eligible for rollback. Once completion is durable, failure to remove the journal record is logged without failing the resume or tearing down the sandbox; startup recognizes completed records and only retries their removal.

For same-node resumes, the journal also preserves the original PAUSED metadata before creation can replace it. Failed-attempt cleanup restores that record so subsequent retries still pass paused-resource admission. A precondition rejection retires the intent without scheduling destructive rollback. When a failed create has confirmed plugin-volume attachments, it first attempts synchronous rollback so a confirmed release can be reported in the Create response and settled by CubeMaster; uncertain or unfinished release is not reported as complete.

Operator recovery for persistent rollback failures:

1. Record the sandbox ID, request ID, journal filename, last error, and matching pause snapshot ID. Preserve a copy of the journal and runtime logs before intervention. Use `cubelet_resume_rollback_pending` and `cubelet_resume_rollback_quarantined` to distinguish a retry from damaged evidence.
2. Repair journal permissions, available space, and storage errors, then retry DELETE for that exact sandbox. DELETE joins the durable cleanup and bypasses its slow-retry delay; it never bypasses runtime-exit verification.
3. If a runtime remains alive, use the host's process table and `/proc/<pid>/stat` start-time value to verify its identity against the journal. The built-in pidfd reaper is the normal recovery path. If that is unavailable, a host administrator must pin and terminate the verified process with a pidfd-capable host tool, record the action, and verify that the recorded incarnation has exited before retrying cleanup. Never signal an unverified bare PID or release disk/network resources while liveness is unknown.
4. For a `.json.corrupt` record, stop Cubelet during offline repair so the sandbox ID cannot be reused. Restore the validated original record from a trusted copy, or archive the corrupt marker only after audited proof that no runtime or partial allocation remains for that ID. Keep the original pause package. Restart Cubelet and retry the operation. If plugin-volume admission remains unresolved after an unacknowledged failure, reconcile it from confirmed node attach/detach receipts in CubeMaster; neither a journal edit nor an assumed detach is a valid release receipt.


The journal coordinates requests reaching the same Cubelet, including after a Cubelet restart. It does not provide cluster-wide coordination when an S3-backed resume retry is placed on another node; cross-node rollback coordination remains outside this mechanism's scope.

The deprecated `resume(timeout=...)` keeps its legacy `0` behavior:

| `resume(timeout=...)` | Effect |
|---|---|
| omitted / `None` | keep the current timeout |
| `0` | keep the current timeout (use `set_timeout(0)` for immediate expiry) |
| `NEVER_TIMEOUT` (`-1`) | never time out after resume |
| `N > 0` | start a new N-second window from resume |
| `N < -1` | reject the request with HTTP 400 |

See [`examples/code-sandbox-quickstart/pause.py`](https://github.com/tencentcloud/CubeSandbox/blob/master/examples/code-sandbox-quickstart/pause.py) for a full demo. Cross-node Resume (`jfs` or `s3`, with `remote_status=ready`) is documented in [Cross-Node Migration](./cross-node-snapshot/requirements.md).


### CubeProxy cache after Resume

Resume recreates the guest NIC / host ports and rewrites the Redis sandbox proxy map. CubeMaster then purges CubeProxy's `local_cache` via `POST /admin/backend_cache/delete` so traffic no longer routes to the pre-pause IP; if the purge fails, the resume returns an error.

CubeProxy caches a route for `timeout_min`–`timeout_max` seconds after it reads it from Redis (55–65 by default; one-click `global.conf`, Helm `cubeProxy.timeout.min/max`). A cache hit does not extend that lifetime, so a route change reaches every replica within `timeout_max` even when a purge fails. While Redis is unreachable, CubeProxy keeps serving expired (but not purged) entries so running sandboxes stay reachable. That fallback has no age limit: a replica that missed a purge before the outage keeps serving the old route, possibly to the new owner of its address, for as long as Redis stays unreachable. Lower values shorten that window at the cost of more Redis reads: each replica reads a route once per lifetime for every active sandbox.

**CubeMaster and CubeProxy must share the same admin token**: on a Helm install the chart wires both sides automatically; hand-written deployments must align them. If the two tokens differ, the purge returns **403** and the resume fails; CubeProxy keeps routing to the pre-pause address until its cache entry expires.

Once Cubelet has paused the sandbox, its route keeps no address until Resume, even if Master then fails to record the pause. If the pause call to Cubelet times out, the route is left in place because the sandbox may still be running; should Cubelet have paused it and hand its address to a new sandbox, that sandbox's claim evicts the route, so the window lasts about one sandbox creation. While a route has no address, CubeProxy answers 502 "The sandbox was not found" (or 503 from the pause gate when auto-resume is off), and `GET /sandboxes/{id}/exposed-ports/{port}` answers 404. The same applies to a running sandbox whose host port or sandbox IP Cubelet hands to a new sandbox (for example after a node restart); `cube_route_owner_evictions_total` counts those, labeled by address kind and by the node index that matched (`id` for HostID, `ip` for HostIP).

Pause, Destroy, and a new sandbox taking over a released host port or sandbox IP also purge the affected sandbox's cache, because its old addresses may now belong to another sandbox. These purges are best effort and do not fail the operation. A replica that missed one, or that was reading the route from Redis when the purge arrived and cached the old copy after it, can route that sandbox's traffic to the new owner of its address until the entry expires, at most `timeout_max` seconds while Redis is reachable (see above for an outage). The same bound applies even when a purge succeeds but the new route drops a container port: invalidation deletes only the fixed keys, so `{sid}:{port}` of a dropped port survives on its own TTL and a cross-node request for that port still dials the previous host port. A full strip is safe — `SandboxIP` is gone and the read gate will not dial; a shrink is not. Alert on `cube_route_owner_purge_failures_total`, and keep `timeout_max` short if that window matters.

**Upgrading.** Upgrade CubeProxy before or together with CubeMaster: an older CubeProxy renews a cached route on every hit, so a missed purge would last until it restarts. Routes written by an older CubeMaster carry no owner index, so a new sandbox that receives one of their addresses does not evict them; a route still stored under the legacy `bypass_host_proxy:{id}` key is not stripped on pause either. After the upgrade, pause and resume (or recreate) every sandbox that was running before it; sandboxes created or resumed afterwards are covered.

Rotating `lifecycleManager.adminToken` rolls the master, proxy and lifecycle-manager Pods in sequence during the same `helm upgrade`; a Resume issued before the rollout finishes can fail while the old token is still being validated. Wait for the rollout to complete and retry the Resume.

## Snapshot capability declaration

A snapshot's capture path depends on what the **components backing that sandbox** can do, so each component declares it instead of Cubelet inferring it. Every component publishes a `capabilities.json` next to its `version` marker (`CubeShim/docs/shimapi/README.md`):

* `cube-shim` declares which capture actions it routes.
* `cube-agent` declares whether the guest can freeze a filesystem.

Cubelet reads these from the versioned component directories it already keeps for every installed version, so nothing is written or probed per sandbox, and a sandbox is always judged by the exact builds it was created with.

Releases that predate the mechanism are covered by a frozen table inside Cubelet, so their sandboxes keep exactly the behaviour they had. A sandbox Cubelet learns nothing about keeps the historical best-effort path — **unknown is never treated as "cannot"**.

What this means for you:

* **Full snapshots of a sandbox with no pinned shim version now take the consistent (coordinated) path** when the shim running it supports it. Previously such a sandbox was silently downgraded to the legacy best-effort path, whose rootfs capture can tear on `jfs`. The snapshot is still a full snapshot; only how it is captured changed, and the result is strictly more consistent.
* **A filesystem-only snapshot that cannot work is refused up front**: when the shim, or the guest agent behind it, positively reports that it cannot capture without memory, Cubelet returns `409 snapshot_filesystem_only_unsupported_node` before pausing the VM. Previously the same request paused the guest and then failed.
* **Pause preflight is skipped for shims that do not route it.** This only removes a wasted round trip; Pause still refuses while exec sessions are open.
* Nothing changes for a sandbox whose components cannot be identified at all: it behaves exactly as it did before the upgrade.

## Platform-managed Auto-pause / Auto-resume

Most agent workloads aren't continuously busy: the user types code → the model thinks → the sandbox executes → it sits idle until the next turn. Auto-pausing during the idle stretch and **transparently resuming** on the next request can dramatically cut resource cost.

Cube exposes the exact same [`lifecycle`](https://e2b.dev/docs/sandbox/auto-resume) shape e2b uses:

```python
sandbox = Sandbox.create(
    template="<your-template-id>",
    timeout=300,                      # 5 min of idle triggers on_timeout
    lifecycle={
        "on_timeout": "pause",        # at timeout → pause (instead of kill)
        "auto_resume": True,          # next request after pause → resume
    },
)
```

### Behaviour

- **`on_timeout="pause"`**: after `timeout` seconds idle, the platform schedules a pause. State flips to `paused`, the VM memory is frozen to the snapshot store.
- **`auto_resume=True`**: when any request next arrives for a `paused` sandbox (HTTP, `run_code`, file I/O, …), the platform wakes it up before the request lands. Callers never see the pause; typical resume latency is sub-second to a few seconds.
- If `auto_resume=False` (or unset), the sandbox stays paused until you explicitly `Sandbox.connect(sandbox_id=...)`. Useful for "wait for the user" workflows.

### Timeout reset on auto-resume

Each successful auto-resume **resets the idle clock** while keeping the same timeout length. The "resume → short use → idle out → pause again" loop can repeat indefinitely.

### What counts as activity

Any of these resets the idle clock:

- SDK calls: `sandbox.run_code(...)`, `sandbox.commands.run(...)`, `sandbox.files.read(...)` / `write(...)`.
- Direct HTTP traffic to a service inside the sandbox (e.g. via the URL returned by `getHost()`).

A request counts as activity when it **starts** and again when its response **ends**; time spent in between does not. A single request that runs longer than `timeout` (for example `commands.run("sleep 900")` with `timeout=300`) can therefore be paused mid-flight. For such calls, send a cheap request to the sandbox periodically (more often than `timeout`) while the long one runs, or raise the timeout first with `set_timeout(...)`.

Sandboxes that don't opt in (no `lifecycle` argument) default to `on_timeout="kill"`: once they sit idle for the effective `timeout` the platform destroys them. This matches e2b's `lifecycle.on_timeout="kill"` semantic. Manual `pause()` does **not** cancel that kill: a later-paused sandbox is still destroyed when idle exceeds `timeout`. To keep a paused sandbox, pass `timeout=NEVER_TIMEOUT`, omit `timeout` (with no positive server default), set a high `timeout`, or send periodic activity to reset the idle clock.

### End-to-end examples

The platform ships two **mirror-image** end-to-end demos, one per `on_timeout` value:

- [`examples/code-sandbox-quickstart/auto-resume.py`](https://github.com/tencentcloud/CubeSandbox/blob/master/examples/code-sandbox-quickstart/auto-resume.py) — `on_timeout="pause"` + `auto_resume=True`. Creates a sandbox, idles past the timeout to trigger **auto-pause**, then issues a fresh request to trigger **auto-resume**, and verifies that both kernel memory and the filesystem are byte-identical across the cycle.
- [`examples/code-sandbox-quickstart/auto-kill.py`](https://github.com/tencentcloud/CubeSandbox/blob/master/examples/code-sandbox-quickstart/auto-kill.py) — `on_timeout="kill"` (the default). Creates a sandbox, idles past the timeout to trigger **auto-kill**, verifies that the next request fails fast with 502 "The sandbox was not found", that the sandbox no longer appears in `Sandbox.list()`, and spawns a control sandbox to rule out cluster-wide failures.

```bash
export CUBE_TEMPLATE_ID=<your-template>

# Auto-pause + auto-resume
python examples/code-sandbox-quickstart/auto-resume.py

# Auto-kill (irreversible)
python examples/code-sandbox-quickstart/auto-kill.py
```

## Operational Notes

### Cluster default idle timeout (`default_timeout_insec`)

When the client omits `timeout`, CubeMaster applies `cubelet_conf.default_timeout_insec` in `CubeMaster/conf.yaml` (one-click installs: `/usr/local/services/cubetoolbox/CubeMaster/conf.yaml`).

| Config value | Effect when the client omits `timeout` |
|--------------|----------------------------------------|
| unset or `<= 0` | **No cluster-wide idle TTL** — sandboxes never time out from idle |
| positive `N` | Default idle TTL of **N** seconds |

The repository ships with **no cluster-wide idle timeout** (`default_timeout_insec: -1`). Set a positive value (for example `300`) if you want the cluster to reclaim sandboxes that never pass an explicit `timeout`. Restart `cube-sandbox-cubemaster.service` after edits.

`create_timeout_insec` in the same section is unrelated: it only bounds the create/scheduling RPC deadline, not sandbox idle TTL. See [Service management — CubeMaster settings](service-management.md#cubemaster-settings).

- **Pause fidelity**: CPU registers, process memory, TCP state (with no external peer), and filesystem mutations all survive the snapshot. Outbound sockets the sandbox itself opened are dropped on pause and must be reopened by the application after resume.
- **Cluster coordination**: auto-pause is driven by `cube-lifecycle-manager`. The Helm chart and Terraform one-click both default to two warm replicas. Both replicas consume lifecycle events, discover CubeProxy replicas, and serve resume callbacks, while a Redis lease elects one replica for idle sweep/kill and stale-registry pruning. After a leader failover a sandbox may pause or resume once more; the next request auto-resumes it as usual (see the [Kubernetes FAQ](kubernetes/faq.md)). Per-sandbox Redis state transitions and CubeMaster lifecycle locks serialize effective pause/resume work across replicas.
- **Failure mode**: when an auto-resume RPC fails, CubeProxy returns `503 + Retry-After` to the client immediately rather than hanging on a long timeout. When the sandbox has already been killed (`killing` / `killed`) the proxy returns `502` with the message `The sandbox was not found` instead, the same answer E2B gives for a killed sandbox, telling SDK clients to stop retrying.
- **Diagnostics**: `docker logs cube-lifecycle-manager` (control node) is the runtime log for the auto-pause coordinator. Look for `create event applied`, `auto-paused sandbox`, `auto-resumed sandbox`, `timeout-killed sandbox`. Each CubeProxy replica additionally exposes `GET http://<node-ip>:8082/admin/healthz` reporting `heartbeat_last_pushed_ms` (the last time it announced itself to the manager). The admin port defaults to `8082`; override it with `CUBE_PROXY_ADMIN_PORT` when that port is already in use on the host (CubeProxy uses host networking).

### Route cache across CubeMaster replicas (`sandbox_cache_ttl`)

Each CubeMaster replica caches where a sandbox runs. Moving a sandbox to another node (cross-node resume or node evacuation) or destroying it is announced to the other replicas and takes effect on their next request; `common.sandbox_cache_ttl` bounds how long a missed announcement can last.

| Situation | Behavior |
|-----------|----------|
| Sandbox destroyed on another replica | `exec`, `info`, `update`, `timeout` and `refresh` report the sandbox as not found after the announcement arrives, or after `sandbox_cache_ttl` at the latest |
| Sandbox moved to another node (cross-node resume or node evacuation) | Requests follow the new node after the announcement arrives, or after `sandbox_cache_ttl` at the latest; if the cached node is removed or unhealthy, the first request re-reads the route instead of waiting for expiry, and that refreshed result is reused for up to 5 seconds |
| Resume route rewrite fails after 3 attempts | The resume API returns an error while the sandbox runs on the new node; `sandbox:proxy` keeps the pre-resume route until a later rewrite, so a retry placed on another node can create a second instance. Peers' caches are still expired, but that does not repair the route |
| Redis does not answer within 500ms | Route reads pause for 5 seconds; sandboxes with a cached node keep using it, others are reported as not found |

`sandbox_cache_ttl` defaults to `1m`; values below `1s` are raised to `1s`, and a negative value disables expiry so only the announcement and the 2-hour cache reset converge. `cube_route_resolve_total{mode,outcome}` reports route resolution; `cube_route_events_total{direction="publish",result="queue_full"|"error"}` counts announcements that could not be delivered. Alert on the latter: peers then converge only through `sandbox_cache_ttl`.

### Paused Resource Release & Scheduling Quota

When a sandbox is paused, its CPU and memory are physically reclaimed — but by default, the node resource accounting still counts `paused`/`pausing` sandboxes as "occupied" against the scheduler quota. This means: even after many idle sandboxes are paused, the host still shows no available capacity to create new ones.

To address this, Cube provides a **node-level tuning knob** `host.quota.paused_resource_release_ratio` (configured in `Cubelet/config/config.toml`), range `[0, 1]`, default `0`:

| Value | Behavior | Best For |
|---|---|---|
| `0.0` | Paused sandboxes retain full quota (identical to legacy behavior). Resume is always guaranteed — never rejected due to resource shortage. | Availability-critical environments where resume must never fail |
| `1.0` | Paused sandbox CPU/memory quota is **fully released** to the scheduler. Resume becomes best-effort — may be rejected when the node is full. | Maximizing deployment density; occasional resume failures are acceptable |
| `0 < r < 1` | Releases fraction `r`, reserves `(1-r)` as headroom. **Reserved quota still counts toward scheduler CPU/memory usage**, so pause-heavy nodes are **naturally deprioritized** — the scheduler won't keep piling new sandboxes onto nodes that already hold many paused ones. | Balancing availability against utilization |

**Configuration example**:

```toml
# Cubelet/config/config.toml
[host.quota]
paused_resource_release_ratio = 0.5   # release half, reserve half
```

**Resume admission check**:

When `ratio > 0`, every resume triggers a **local real-time admission check** — if the node lacks enough free capacity to accommodate the released fraction, the resume is rejected:

```
resume rejected by paused_resource_release_ratio policy: need 1024MB > quota 512MB
```

The rejection travels through the following chain to reach the client: `Cubelet (130409 Conflict)` → `CubeAPI (HTTP 409)` → `WebUI (capacity diagnostic)`. HTTP 409 is a retriable status — when other sandboxes are destroyed or paused later, freeing capacity, the resume can be retried.

**Important notes**:

- Disk and MvmNum are **not affected** by the ratio — pause snapshots still consume storage and the sandbox object still exists.
- `ratio=0` is the zero-value-safe default: if this setting is never configured, behavior is identical to previous versions. Upgrades won't cause surprises.
- This is a **node-level setting** — different nodes can use different ratios to accommodate heterogeneous hardware or tiered pools.
- When a large batch of sandboxes on a single node wakes up simultaneously and exceeds node capacity, the control plane returns 409 with precise quota numbers. For sandboxes on a shared backend, the scheduler can fall back to another compatible node — see [Cross-Node Migration](./cross-node-snapshot/requirements.md).

## Restart after exit

A create request can set `restartPolicy`. The meaning matches Kubernetes `restartPolicy`: a restart is triggered by the exit of the sandbox's main process (the init process of the main container) or by a failed liveness probe, and the unit of restart is the whole sandbox (one microVM), not a process inside it.

| Value | Behavior |
|-------|----------|
| `Never` (default) | Do not restart after exit |
| `OnFailure` | Restart after a non-zero exit, OOM, sandbox crash, or a failed liveness probe |
| `Always` | Restart after every exit, including a clean one, and after a failed liveness probe |

### Backoff and restart limit

A restart keeps the disk, the network, the volume and host mounts, and the sandbox ID, then cold-starts. Memory is not kept.

Repeated failures wait 10 seconds, then double, capped at 300 seconds; after 10 minutes of stability the restart count resets. "Stability" is measured from the moment the current run started being up -- a sandbox is created, restarted successfully, or resumed from a pause. A **failed** restart attempt does not restart that clock, so a crash loop cannot renew its own budget. The reset is applied by the node as soon as the window elapses; it does not wait for the next exit. The restart limit is `restartBackoff.maxRestarts` (default `0` means unlimited); a global cap can be set with `cubelet_conf.max_restarts_cap` (once set, even `0` is tightened to that cap). After the limit the sandbox stops restarting and is not brought up again, but it still counts toward the node's `MvmNum` quota until idle timeout or an explicit destroy. Restarting cubelet does not revive a sandbox that already reached the limit: the stable-period reset only ever returns the retry budget, it never takes the decision to start a sandbox that the policy already gave up on.

### Liveness probe

Put a liveness probe on the create request. When the request has none and the image has envd (port `49983` exposed), the node probes `GET /health`. Images without envd are not probed, so they are not restarted by mistake. `Never` combined with a probe is rejected with HTTP 400: a probe that can never restart would only kill the sandbox.

The following create-request excerpt checks `GET /health` on port `8080`. After
three consecutive failures, CubeSandbox cold-restarts the whole sandbox under
the `OnFailure` policy:

```json
{
  "restartPolicy": "OnFailure",
  "restartBackoff": {
    "initialIntervalSecond": 10,
    "multiplier": 2,
    "maxIntervalSecond": 300,
    "maxRestarts": 5
  },
  "livenessProbe": {
    "httpGet": {
      "path": "/health",
      "port": 8080
    },
    "initialDelaySecond": 30,
    "periodSecond": 10,
    "probeTimeoutSecond": 1,
    "failureThreshold": 3
  }
}
```

For a TCP check, replace `httpGet` with `tcpSocket`; exactly one check type may
be set:

```json
{
  "restartPolicy": "Always",
  "livenessProbe": {
    "tcpSocket": {
      "port": 8080
    },
    "periodSecond": 10,
    "failureThreshold": 3
  }
}
```

Probe durations are in seconds. Omitted or non-positive timing values use these
defaults: 30 seconds initial delay, 10 seconds between checks, 1 second timeout,
and 3 consecutive failures.

### Restart status

`GET /sandboxes/<id>` and the list endpoint return `restartStatus`, a separate object from `state`: `state` answers "where is the sandbox in its lifecycle", while `restartStatus` answers "where is the restart state machine, and why did it stop". Once the container exits on its own, `state` only reports `unknown`; this object is what distinguishes a clean exit, a crash, and a give-up.

It does not change `state`, and it only appears when the policy is `OnFailure` / `Always` or the sandbox has exited; a default `Never` sandbox that has never exited has no such object.

`restartState` takes these values (capitalized; this is not the same enum as the lowercase `state`). In the table, "main process" means the init process of the main container:

| Value | Meaning |
|-------|---------|
| `Running` | The restart state machine is idle: creation succeeded or the last restart succeeded. **It does not mean the sandbox is running**; check `state` for that |
| `Restarting` | Rebuilding: destroy the old VM, then cold-start a new one |
| `BackOff` | Exited and waiting for the backoff to elapse; `nextRestartAt` is the next attempt |
| `GaveUp` | Reached `maxRestarts`, or a rebuild/destroy hit an unrecoverable failure (including a retained rootfs that `e2fsck` cannot bring back to clean); no more retries |
| `Succeeded` | The main process exited cleanly (code 0) and the policy declines to restart (`Never`, or `OnFailure` with code 0) |
| `Failed` | The main process exited abnormally and the policy declines to restart (any failure under `Never`) |

`Restarting` and `BackOff` are transient states in the restart flow; `GaveUp`, `Succeeded`, and `Failed` are terminal: the sandbox will not be brought up automatically again. `Always` never stops at `Succeeded` / `Failed`: it keeps restarting; if `maxRestarts` is finite, it enters `GaveUp` once the limit is reached.

Auto-pause is skipped during these two transient states; idle timeout still applies, and a restart operation does not reset the idle timer (idle time is based on [client activity](#what-counts-as-activity)). The object also carries `restartCount`, `lastExitCode`, `lastExitReason`, `lastRestartAt`, and similar fields for diagnosing exits.

A pause is not a restart: `pause()` followed by resume keeps `restartCount` and the exit diagnostics, and the backoff schedule continues from that count. Only the stable-period reset clears it, so a sandbox that already reached `maxRestarts` stops restarting after the next exit even if it was paused and resumed in between.

**`errorReason` vs `restartStatus.lastExitReason`**:

- `errorReason` (detail endpoint only) reflects the primary container's **current** stored error or exit reason; it may be empty when no exit event was recorded (such as a host power loss).
- `restartStatus.lastExitReason` reflects the **most recent reason recorded by the restart manager** (including liveness probe failures `LivenessProbeFailed` and host crashes `SandboxCrashed`). Use `restartStatus` as the source of truth when troubleshooting restarts.

### Recovery after a host crash or a Cubelet restart

A host power loss, kernel panic, or any other whole-machine restart leaves no exit event behind: container runtime state lives on tmpfs and disappears with the machine, so the sandbox never gets to record how it ended. On startup Cubelet re-reads each sandbox's real state and decides as follows:

| What recovery finds | Verdict | Outcome |
|---|---|---|
| No container or no task, and no exit was ever recorded | **`SandboxCrashed`** (`lastExitCode` is `0`) | `OnFailure` and `Always` cold-restart under the normal backoff; `Never` does not restart |
| The task is stopped with a real exit code | Judged by that code: `0` is `Completed`, non-zero is `Error` | `OnFailure` restarts only on non-zero; the code and reason are written to `restartStatus` |
| The sandbox was already backing off after a failed liveness probe, OOM, etc. | The recorded reason is kept | Retries continue from the same backoff and `maxRestarts` count |

A host crash is treated as a crash, so **a power cycle no longer leaves an `OnFailure` sandbox in `Succeeded`**; `restartStatus.lastExitReason` records `"SandboxCrashed"`.

When only Cubelet restarts (not the host), the VM is normally still running: recovery just reattaches the liveness probes and changes no state. If the VM happens to exit cleanly (code 0) while Cubelet is down, `OnFailure` still judges it by that real code, settles on `Succeeded`, and does not restart it; a non-zero exit restarts it with the real code. The `lastExitCode` / `lastExitReason` left by an earlier run are diagnostics only and never decide the outcome of the current run.

None of the following is ever brought back automatically: `Never`, a paused sandbox, any sandbox already in a terminal state (`GaveUp`, `Succeeded`, `Failed`), and a sandbox that is being deleted.

When many sandboxes come back at once, the node rebuilds them in fixed-size batches (16 by default, well below the node's own create/destroy limits) and leaves the rest queued in `BackOff`. Queueing does not spend `maxRestarts`: an attempt rejected by the node's concurrency limit does not count as a failed restart.

## Next Steps

- [Templates Overview](./templates.md) — sandboxes boot from templates; the template's build also shapes cold-start cost.
- [Quick Start](./quickstart.md) — the shortest path through "create sandbox → run code → tear down".
- Upstream references: [e2b · Sandbox lifecycle](https://e2b.dev/docs/sandbox), [e2b · Auto-resume](https://e2b.dev/docs/sandbox/auto-resume).
