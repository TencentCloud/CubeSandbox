# Sandbox Lifecycle

A sandbox is the core runtime unit in CubeSandbox. This page explains the lifecycle states of a sandbox, how transitions work, which user actions or platform policies trigger each transition, and how to use auto-pause/auto-resume and automatic restarts.

> The SDK surface mirrors [E2B](https://e2b.dev/docs/sandbox) so existing E2B users can migrate smoothly.

---

## 1. Sandbox States

### 1. The 4 API states (`state`)

`GET /sandboxes/<id>` and the list endpoints report one of four `state` values:

| State | Meaning | Resource usage | Ready to run code? |
| --- | --- | --- | --- |
| `running` | Active and accepting requests / executing code | Uses CPU, memory, and disk | Yes |
| `pausing` | Taking a VM snapshot and freezing state (transient) | Transitional | No |
| `paused` | Full VM memory and disk state saved as a snapshot | **Zero physical CPU/memory**; snapshot storage only | No (resume first) |
| `unknown` | Cannot be classified into the rows above: still booting, main container exited, or node state temporarily unreadable | Depends on actual condition | Needs inspection |

> **`pausing` in list queries**: Because E2B has no `pausing` state, `Sandbox.list()` folds `pausing` into `paused` by default. It appears as `pausing` only when you explicitly filter with `state=pausing`.

### 2. Two additional lifecycle phases

Beyond the four `state` enum values above, a sandbox also goes through two key phases:

- **Resuming**: Transient phase while restoring a paused snapshot back to `running` (not a `state` enum value). Concurrent connect, inspect, or delete requests during this phase receive `HTTP 503` with `Retry-After: 2`.
- **Terminated**: Final state after explicit deletion or `on_timeout="kill"` reclamation. The sandbox and its snapshot are permanently removed and cannot be restored; subsequent lookups return `404 Not Found`.

### 3. Telling what `unknown` actually means

`unknown` does not automatically mean "dead" — booting sandboxes, exited containers, and unreachable nodes all share this value. Distinguish them in two ways:

1. **Check `errorReason` on `GET /sandboxes/<id>`** (a CubeSandbox extension omitted while running normally):

   | `errorReason` | Meaning |
   | --- | --- |
   | `Completed` | Main process exited cleanly (exit code `0`) |
   | `Error` | Main process exited abnormally (non-zero exit code or signal) |
   | `OOMKilled` | Terminated due to out-of-memory (OOM) |
   | `SandboxCrashed` | Sandbox runtime terminated unexpectedly |
   | `PauseFailed` | Pause failed (the sandbox may still be running) |

   Also inspect `restartStatus` to check the restart state machine (see [Section 4](#_4-restart-after-exit)).
2. **Call `POST /sandboxes/<id>/connect`**: If the main container has exited, connect fails immediately with **`HTTP 409`** (`... is not connectable in state 'stopped'`), meaning it cannot be recovered. Sandboxes that are still booting or temporarily unreadable can still connect normally.

---

## 2. State Transitions and Triggers

### State transition diagram

```mermaid
stateDiagram-v2
    [*] --> running : Sandbox.create()

    running --> pausing : sandbox.pause()<br/>or idle timeout (on_timeout="pause")
    pausing --> paused : Snapshot saved

    paused --> running : Sandbox.connect()<br/>or incoming request (auto_resume=True)

    running --> unknown : Main process exit / OOM / probe failure
    unknown --> running : Auto-restart succeeded<br/>(restartPolicy=OnFailure/Always)

    running --> [*] : sandbox.kill() / DELETE<br/>or idle timeout (on_timeout="kill")
    paused --> [*] : sandbox.kill() / DELETE<br/>(direct snapshot cleanup, no VM wake)
    unknown --> [*] : sandbox.kill() / DELETE
```

### What actions trigger state transitions

| Trigger source | Action | State transition | Notes |
| --- | --- | --- | --- |
| **User action** | `Sandbox.create()` | `none → running` | Boots a new sandbox from a template |
| **User action** | `sandbox.pause()` | `running → pausing → paused` | Manually snapshots the VM and frees compute; rejected while `exec` sessions are open (stays `running`) |
| **User action** | `Sandbox.connect()` / `resume()` | `paused → (resuming) → running` | Restores from snapshot; calling `connect()` on a `running` sandbox only extends timeout without restarting |
| **User action** | `sandbox.set_timeout()` / `refresh()` | Stays `running` | Updates idle deadline; `0` makes the sandbox immediately eligible for timeout (not synchronous destroy) |
| **User action** | `sandbox.kill()` / `DELETE` | `running / paused / unknown → terminated` | Irreversible; deleting a `paused` sandbox cleans up snapshots directly **without** waking the VM |
| **Platform auto** | Idle timeout + `on_timeout="kill"` (default) | `running → terminated` | Applies **only while `running`**; paused sandboxes are never auto-deleted by timeout |
| **Platform auto** | Idle timeout + `on_timeout="pause"` | `running → pausing → paused` | Automatically snapshots and suspends an idle sandbox |
| **Platform auto** | Incoming request + `auto_resume=True` | `paused → (resuming) → running` | Transparently wakes the sandbox on authorized traffic and resets the idle timer |
| **Internal fault** | Process exit / OOM / liveness probe failure | `running → unknown` | Cold-restarts back to `running` with backoff under the default `OnFailure` (clean `exit 0` or explicit `Never` stays stopped) |

---

## 3. Common Operations and Timeouts

### 1. Create and inspect

```python
from cubesandbox import Sandbox

# Create a sandbox that auto-destroys after 60s of idle (default on_timeout="kill")
sandbox = Sandbox.create(
    template="<your-template-id>",
    timeout=60,  # seconds
)

info = sandbox.get_info()
print(info["sandboxID"], info["state"])

# List sandboxes (returns running and paused/pausing by default)
for sb in Sandbox.list():
    print(sb["sandboxID"], sb["state"])
```

Key parameters of `Sandbox.create()`:

| Parameter | Description |
| --- | --- |
| `template` | Template ID; falls back to `CUBE_TEMPLATE_ID` env var |
| `timeout` | Idle timeout in seconds (see [Timeouts, auto-pause, and auto-resume](#_4-timeouts-auto-pause-and-auto-resume)) |
| `lifecycle` | Timeout action and auto-resume policy (see [Timeouts, auto-pause, and auto-resume](#_4-timeouts-auto-pause-and-auto-resume)) |
| `metadata` | Arbitrary key/value pairs returned by list and detail endpoints |
| `env_vars` | Environment variables injected into the sandbox process |
| `allow_internet_access` / `network` | Internet access switch and fine-grained egress policy |
| `cpu_count` / `memory_mb` / `rootfs_size` | Override CPU (millicores), memory (MiB), and writable rootfs size; see [Dynamic CPU, Memory & Rootfs Resize](./dynamic-cpu-memory-resize.md) |

> Detail responses also echo `lifecycle`, `allowInternetAccess`, and `network`. Because egress rules can hold secrets, rules themselves are omitted and indicated only by `"rulesPresent": true` when rules are the sole egress policy.

### 2. Explicit pause and resume

```python
sandbox.pause()  # save snapshot and free CPU/memory
# ...
sandbox = Sandbox.connect(sandbox.sandbox_id, timeout=300)  # restore and update timeout
sandbox.run_code("print('back!')")
```

- **State fidelity**: CPU registers, process memory, filesystem changes, and internal sockets are preserved across pause/resume. **Outbound TCP connections initiated by the sandbox are dropped on pause** and must be reconnected by the application after resume.
- **When pause is blocked**: Open `cubecli exec` or interactive sessions reject pause while leaving the sandbox `running` (not failed). Pause succeeds (and auto-pause retries) once those sessions close.
- **Retrying an incomplete pause**: Retrying an incomplete pause is safe — if a previous pause already finished on the node before the control plane recorded completion, retrying completes the record and returns success. If a pause is still in progress on the node, the request returns `HTTP 409`; retry shortly. Retrying a pause that has already fully completed returns an error saying a pause snapshot already exists.
- **`connect(timeout=...)` renewal rules**: Works on both `paused` and `running` sandboxes. For a running sandbox, a positive `N` starts a `max(remaining, N)` window from now (**never shortens** an existing timeout — use `set_timeout()` to shorten it). `None` keeps the current timeout, `-1` sets never-timeout, and `0` or `< -1` returns `400`.
- **Concurrency responses**: If another pause/resume/delete operation holds the sandbox lock, connect returns `HTTP 503` + `Retry-After: 2`. If a concurrent request already finished resuming, `connect()` succeeds normally while the deprecated `POST /sandboxes/<id>/resume` returns `409`.

> For cross-node resume on shared backends (Cubestor / JuiceFS), see [Cross-Node Migration](./cross-node-snapshot/requirements.md).

### 3. Explicit destroy

```python
sandbox.kill()
```

- **Irreversible**: Even with `on_timeout="pause"`, `kill()` immediately terminates the sandbox and discards its snapshot.
- **Deleting a `paused` sandbox does not wake the VM**: The control plane removes the snapshot and metadata directly without emitting a `resumed` event or consuming node resume capacity. It returns `204 No Content` synchronously once cleanup finishes, or `503 Service Unavailable` + `Retry-After: 2` if another lifecycle operation holds the lock (the client must retry).

If a previous resume failed and is still cleaning up, retrying Resume returns HTTP 503 with `Retry-After: 2`. `DELETE` waits for cleanup and continues deleting the sandbox if cleanup finishes within the request budget; otherwise, it returns HTTP 503 with `Retry-After: 2`. Cleanup continues in the background. After a 503 response, wait at least `Retry-After` seconds and retry the request.

### 4. Timeouts, auto-pause, and auto-resume

Ideal for bursty AI Agent workloads ("run code → wait for LLM/user → run code again"): let the platform automatically destroy or pause/wake idle sandboxes to cut compute costs:

```python
sandbox = Sandbox.create(
    template="<your-template-id>",
    timeout=300,                 # trigger on_timeout after 5 min idle
    lifecycle={
        "on_timeout": "pause",   # pause on timeout (default is "kill")
        "auto_resume": True,     # transparently resume on next request
    },
)
```

`timeout` sets the sandbox idle timeout in seconds. E2B uses milliseconds for `timeoutMs`.

- If omitted, the cluster's default idle timeout applies. The default is `-1`.
- A positive integer `N` triggers `on_timeout` after `N` idle seconds.
- `-1` (`NEVER_TIMEOUT`) disables idle timeouts.
- `0` starts the timeout check immediately. The sandbox is not destroyed synchronously.

> You can change the cluster default in the CubeMaster configuration file. See [Cluster default idle timeout](#cluster-default-idle-timeout-default-timeout-insec).

### Resetting the idle timer

Cube updates the sandbox's last activity time based on **inbound TCP traffic forwarded to mapped sandbox ports**.

| Operation | Resets the idle timer? |
| --- | --- |
| Run a command with `commands.run()` | ✅ |
| Execute code with `run_code()` | ✅ |
| Upload or download files | ✅ |
| Access a web service exposed by the sandbox | ✅ |
| Query sandbox information with `get_info()` | ❌ |
| Perform continuous CPU computations inside the sandbox | ❌ |
| Call an external API from inside the sandbox | ❌ |

**CPU activity inside the sandbox does not reset the idle timer** because Cube cannot tell whether the CPU is idle or performing useful work.

> For long-running tasks like these, call `sb.set_timeout()` to adjust the timeout before submitting the task.

### What happens when a sandbox times out?

**By default, Cube destroys a running sandbox when its idle timeout expires.** `on_timeout` determines what happens when the sandbox times out.

- **`"kill"` (default)** destroys the sandbox and releases its resources.
- **`"pause"`** saves a snapshot and pauses the sandbox.

Idle timeouts apply only to running sandboxes. Whether paused manually or automatically, a paused sandbox will never be destroyed by an idle timeout.

#### How does a paused sandbox resume?

`auto_resume` controls whether a new request can wake a paused sandbox. It cannot restore a destroyed sandbox.

- With **`False` (default)**, ordinary requests leave the sandbox paused. You must resume it manually.
- With **`True`**, an authorized request automatically resumes the sandbox and resets the idle timer.

> During automatic resume, CubeProxy returns `403` for unauthorized requests and `502` if CubeMaster confirms it cannot restore the sandbox. If CubeMaster is busy, CubeProxy returns `503` with `Retry-After: 2`. Retry after two seconds.

End-to-end examples in the repository:
- Auto-pause + auto-resume: [`examples/code-sandbox-quickstart/auto-resume.py`](https://github.com/tencentcloud/CubeSandbox/blob/master/examples/code-sandbox-quickstart/auto-resume.py)
- Auto-kill: [`examples/code-sandbox-quickstart/auto-kill.py`](https://github.com/tencentcloud/CubeSandbox/blob/master/examples/code-sandbox-quickstart/auto-kill.py)
- Manual pause & resume: [`examples/code-sandbox-quickstart/pause.py`](https://github.com/tencentcloud/CubeSandbox/blob/master/examples/code-sandbox-quickstart/pause.py)

---

## 4. Restart after exit

Automatic restart on failure is enabled by default (`restartPolicy: "OnFailure"`): a sandbox restarts when its main process exits abnormally, runs out of memory, or crashes, while a clean exit (`0`) stays stopped. Restarts operate on the **entire microVM**: disk, network, volume mounts, and sandbox ID are preserved, while memory is cold-started fresh.

| `restartPolicy` | When it restarts |
| --- | --- |
| `OnFailure` (default) | Non-zero exit, OOM, sandbox crash, or failed liveness probe |
| `Always` | Any exit (including exit code `0`) or failed liveness probe |
| `Never` | Never restarts (cannot be combined with a liveness probe) |

### Backoff and liveness probes

Repeated failures back off exponentially starting at `10s` (doubling up to `300s`). Running stably for **10 minutes** resets the restart counter. Restarts stop once `maxRestarts` is reached (`0` = unlimited by default).

By default, restarts are triggered solely by the container main process state — no liveness probe runs unless you configure one. If an application inside the sandbox can hang while the main process stays alive, add an optional `livenessProbe` (`httpGet` or `tcpSocket`, choose one):

```json
{
  "restartBackoff": {
    "initialIntervalSecond": 10,
    "multiplier": 2,
    "maxIntervalSecond": 300,
    "maxRestarts": 5
  },
  "livenessProbe": {
    "httpGet": { "path": "/health", "port": 8080 },
    "initialDelaySecond": 30,
    "periodSecond": 10,
    "probeTimeoutSecond": 1,
    "failureThreshold": 3
  }
}
```

> All probe durations are in seconds. Defaults when omitted or non-positive: `30s` initial delay, `10s` period, `1s` timeout, and `3` consecutive failures.

### Restart status (`restartStatus`)

When `restartPolicy` is `OnFailure`/`Always` or the sandbox has exited, list and detail endpoints include an independent `restartStatus` object (which does not alter `state`). Its `restartState` values are:

| `restartState` | Meaning |
| --- | --- |
| `Running` | Restart state machine is idle (created or last restart succeeded; check `state` to see if the VM is running) |
| `Restarting` | Destroying the old VM and cold-starting a new one (transient) |
| `BackOff` | Exited and waiting for backoff until `nextRestartAt` (transient) |
| `GaveUp` | Hit `maxRestarts` or an unrecoverable disk/rebuild failure; no more retries (terminal) |
| `Succeeded` | Main process exited cleanly (code `0`) and policy declines restart (terminal) |
| `Failed` | Main process exited abnormally and policy declines restart (terminal) |

Key notes:
- **`errorReason` vs `restartStatus.lastExitReason`**: Use `restartStatus.lastExitReason` as the source of truth when debugging restarts (covers `LivenessProbeFailed`, host-crash `SandboxCrashed`, etc.).
- **Interaction with pause/timeout**: Auto-pause is skipped during `Restarting`/`BackOff`, while idle timeout still applies. Pausing and resuming does **not** reset `restartCount`.
- **Host crash vs Cubelet restart**: After an unexpected host reboot, sandboxes without a recorded exit are classified as `SandboxCrashed` (so `OnFailure` sandboxes restart instead of stalling in `Succeeded`). A Cubelet-only restart leaves running VMs intact and reattaches probes.

---

## 5. Operational Notes

### Cluster default idle timeout (`default_timeout_insec`)

When a client omits `timeout`, CubeMaster applies `cubelet_conf.default_timeout_insec` from `CubeMaster/conf.yaml` (one-click path: `/usr/local/services/cubetoolbox/CubeMaster/conf.yaml`):

| Config value | Effect when client omits `timeout` |
| --- | --- |
| Unset or `<= 0` (default `-1`) | No cluster-wide idle TTL — sandboxes never time out automatically |
| Positive integer `N` | Default idle TTL of **N seconds** |

Restart CubeMaster after changing this value. `create_timeout_insec` in the same section only bounds create/scheduling RPC deadlines and is unrelated to idle TTL. See [Service Management](service-management.md#cubemaster-settings).

### Paused resource release ratio (`paused_resource_release_ratio`)

Paused sandboxes free physical CPU and memory, while `paused_resource_release_ratio` controls what fraction of their scheduling quota is released back to the scheduler (range `[0, 1]`):

- **Fresh installs with shared storage** (Cubestor or JuiceFS enabled in Helm or One-Click): CubeOps automatically bootstraps the cluster default to **`1.0`** at first startup so paused sandboxes do not block scheduling and full nodes trigger cross-node resume naturally.
- **Local XFS or upgraded existing clusters**: stays at **`0.0`** by default (`helm upgrade` detects the live `cube-ops` Deployment via `lookup`, One-Click pins legacy upgrades to `0`, and CubeOps also guards on existing node registrations or an existing sentinel row). For offline GitOps upgrades (such as ArgoCD, where `lookup` is disabled) of a zero-node legacy cluster, set `cubeOps.defaultPausedReleaseRatio: "0"` explicitly to keep `0.0`.

To tune the ratio live across the cluster (or override a single node) via `cubeopscli`, no restart is required:

```bash
# Cluster-wide default (fans out to inheriting nodes via ops-agent)
cubeopscli -a <cubeops-ip> -p 3010 cluster quota-defaults set 0.5 --operator <name>

# Single-node override (or edit host.quota.paused_resource_release_ratio in Cubelet/dynamicconf/conf.yaml when unmanaged)
cubeopscli -a <cubeops-ip> -p 3010 node quota set <node-id> --paused-ratio 0.5 --operator <name>
```

| Value | Behavior | Best for |
| --- | --- | --- |
| `0.0` | Retains full quota; resume is always guaranteed | Local XFS, single-node, or availability-first workloads |
| `1.0` | Releases full quota to the scheduler; resume is best-effort (or falls back cross-node on shared storage) | Shared-storage clusters (fresh-install default) and maximum density |
| `0 < r < 1` | Releases fraction `r` and reserves `1-r` headroom, naturally deprioritizing pause-heavy nodes | Balancing density and same-node resume headroom |

When `ratio > 0` and a node lacks free quota at resume time, resume returns **`HTTP 409`** (retriable, or falls back to another compatible node on shared storage backends). Disk and `MvmNum` quotas are unaffected.

---

## Retrying sandbox creation

Send an optional `Idempotency-Key` on `POST /sandboxes` or `POST /v2/sandboxes`. Use 1–255 lowercase ASCII letters, digits, or hyphens. Generate one key per intended sandbox and keep the key, endpoint, credential, and effective create parameters when retrying after a timeout or disconnect. CubeMaster compares the normalized create input before resolving the template. Per-call request IDs and JSON object field order do not affect the comparison. An omitted network setting inherits the template; an explicit `network.allowPublicTraffic: true` is an override, so use the same form when retrying. Using the same key on the other endpoint conflicts while the record is retained. A request rejected before dispatch leaves the key available.

Keyed creates use the `cube` handler even when the template omits it. Configure this handler to use the Cube microVM runtime on every eligible node. If the resolved template selects another handler such as `runc`, CubeMaster rejects the request before dispatch (HTTP 400). The key remains available. Unkeyed creates keep their usual runtime selection.

Explicit restart policy aliases such as `Never` and `RESTART_POLICY_NEVER` are equivalent. Omitting `restartPolicy` can inherit the template's policy and is distinct from an explicit override.

| HTTP result | `error_code` | `Should-Retry` header and behavior |
| --- | --- | --- |
| 201 | | A successful create or replay. The original `sandboxID` is returned for 24 hours after success. |
| 409 | `idempotency_request_mismatch` | `false`. Use the original request. |
| 409 | `idempotency_in_progress` | `true`. Retry with the same key and request. |
| 422 | `idempotency_outcome_unknown` | `false`. The first response may include a numeric create error code for diagnosis. A VM may have started even in that case. The key stays reserved. |
| 503 | `idempotency_unavailable` | `true` for a temporary outage or gateway timeout. Retry the original request with the same key. `false` when this deployment lacks support. |
| 503 | `idempotency_replay_route_missing` | `false`. The private sandbox route is absent. The successful create record stays reserved for the rest of its replay window. |

CubeAPI authorizes every HTTP attempt. Static-key deployments share a scope among users of that key, whether it is sent as Bearer or `X-API-Key`. Callback auth scopes the operation to the approved credential and its header kind because the callback supplies an authorization decision without a stable account ID. Rotating a credential creates a new scope. Replay requires the original scope. Deployments without authentication use a shared anonymous scope and reject keyed private creates. A private replay reads current route and token metadata, including metadata retained on a paused sandbox. A paused sandbox may need to resume before accepting traffic.

Requests with a key reject MCP setup and `secure=false` before dispatch. Omitting `secure` and setting it to `true` use the same create semantics.

The replay window starts when CubeMaster records success. Deleting a public sandbox does not invalidate its create record: a replay within the window still returns the original ID, not a replacement sandbox. Use `GET /sandboxes/{sandboxID}` to check whether it still exists. Once the window ends, a confirmed success can be replaced by a new operation. A dispatch with an unknown outcome stays reserved even after 24 hours. An empty node lookup and a missing route cannot establish that a VM never started. If the Master loses the create result before recording confirmed completion, a later retry can still return 422 even when the VM is running.

Each unresolved dispatch can retain one row indefinitely, even after a node reports an error. To track growth, count dispatches past their response deadline. On PostgreSQL, replace MySQL's `UNIX_TIMESTAMP()` below with `FLOOR(EXTRACT(EPOCH FROM clock_timestamp()))::bigint`.

```sql
SELECT COUNT(*) FROM sandbox_create_operation
WHERE state = 'dispatched' AND expires_at <= UNIX_TIMESTAMP();
```

For each case, match `request_id`, `sandbox_id` and `node_id` against Master and Cubelet logs. Deleting a row or switching keys based on age alone can create a second VM.

Apply the database migration and upgrade CubeMaster and every CubeAPI instance serving keyed traffic before relying on retries. A new CubeAPI sends keyed requests to a dedicated Master route and returns 503 when the route is missing. An old CubeAPI ignores the header. Keep the Master endpoint inside the trusted control plane and retain the operation table when rolling back binaries.

## Next Steps

- [Lifecycle Webhooks](./webhooks.md) — subscribe to sandbox created, resumed, paused, checkpointed, updated, and killed events.
- [Templates Overview](./templates.md) — learn how sandbox templates work.
- [Quick Start](./quickstart.md) — run through the shortest "create → execute → destroy" path.
