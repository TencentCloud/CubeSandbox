# Volume Plugin Development

If you need to connect a custom distributed filesystem, internal object store, block storage service, or other proprietary storage backend to CubeSandbox, you can extend the platform by building a **Volume Plugin**.

> If you only want to deploy and use the ready-made S3, JuiceFS, NFS, or COS plugins, see [Using Volumes](./volume.md).

This guide is organized into two parts: first, **how the Volume framework works under the hood** (architecture, mount chain, reference counting, and hook protocol); second, **a hands-on walkthrough to build, test, and deploy your first Volume plugin**.

---

## 1. How Volume Works Under the Hood

> **Diagram legend:** blue fill = Cube platform components; orange fill = Volume Plugin (implemented by you).

### 1.1 Dual-Role Model: Controller vs. Node

Inspired by Kubernetes CSI, CubeSandbox splits Volume plugin responsibilities into **Control Plane (Controller)** and **Data Plane (Node)** hooks invoked by separate components:

| Role | Invoked By | Hooks | Responsibility |
|------|------------|-------|----------------|
| **Controller** | CubeMaster | `Create` / `Destroy` / `Presign` (optional) | Provision or delete backend resources; optionally issue `token`, persist opaque `private_data`, and sign presigned object-store URLs for direct SDK reads |
| **Node** | Cubelet | `Attach` / `Detach` | Mount or unmount backend storage on the compute node, returning a `hostPath` inside `volumeBaseDir` |

The same Hook contract can be implemented as a **binary** (executable invoked per call) or **rpc** (long-running gRPC service) plugin. All four core hooks (plus optional `Presign`) can live in a single executable/service or be split by role.

#### Control Plane (Controller)

```mermaid
flowchart LR
    subgraph Cube["Cube Platform"]
        SDK1["SDK / REST"]
        API1["CubeAPI"]
        CM["CubeMaster"]
        DB[("t_cube_volume")]
        SDK1 --> API1 --> CM --> DB
    end

    subgraph PluginC["Volume Plugin · Controller"]
        CH1["Create"]
        CH2["Destroy"]
        CH3["Presign (optional)"]
    end

    BE[("Storage Backend")]

    CM -->|"POST /volumes · /v2/volumes"| CH1
    CM -->|"DELETE /volumes/:id"| CH2
    CM -->|"POST /volumes/:id/content-url"| CH3
    CH1 --> BE
    CH2 --> BE
    CH3 -.->|"local SigV4 signing, no backend I/O"| SDK1

    style PluginC fill:#fff3e0,stroke:#e65100,stroke-width:2px
    style Cube fill:#e3f2fd,stroke:#1565c0,stroke-width:1px
```

#### Data Plane (Node)

```mermaid
flowchart LR
    subgraph Cube2["Cube Platform"]
        CM2["CubeMaster"]
        CL["Cubelet"]
        VF["virtiofs<br/>bind-mount / HotplugVirtioFs"]
        SB["MicroVM"]
        CM2 -->|"plugin-volume-mounts /<br/>plugin-volume-sources /<br/>attach-volume"| CL
        CL --> VF --> SB
    end

    subgraph PluginN["Volume Plugin · Node"]
        NH1["Attach"]
        NH2["Detach"]
    end

    HP["hostPath<br/>(Cubelet mntns)"]

    CL -->|"Sandbox create / runtime attach"| NH1
    CL -->|"Sandbox destroy / rollback"| NH2
    NH1 --> HP
    NH2 --> HP
    HP --> VF

    style PluginN fill:#fff3e0,stroke:#e65100,stroke-width:2px
    style Cube2 fill:#e3f2fd,stroke:#1565c0,stroke-width:1px
```

### 1.2 Data-Plane Mount Chain & Mount Namespace

Understanding how your plugin's `hostPath` reaches the MicroVM is essential for writing reliable Node hooks. Inside Cubelet (`Cubelet/storage/pluginvolume.go` and `Cubelet/services/cubebox/volume_hotplug.go`), the pipeline executes as follows:

1. **Metadata injection**: On sandbox creation, CubeAPI forwards `volumeMounts` to CubeMaster. CubeMaster looks up each Volume in `t_cube_volume` to resolve `driver` and `private_data`, and injects `plugin-volume-mounts` and `plugin-volume-sources` annotations into the Cubelet create request. On runtime attach (`POST /sandboxes/{id}/volumes`, Cube ≥ 0.9.0), CubeMaster sends `driver`, `private_data`, target mount path, and `readOnly` to Cubelet via an `attach-volume` update request and merges the mount into the sandbox's cold-start spec.
2. **Driver routing & serialization**: Cubelet's `volume.Manager` routes by exact `driver` name and acquires a per-`volumeID` mutex (`volMu`) to serialize concurrent `Attach` / `Detach` calls on the same volume. This prevents two concurrent first-attaches from both seeing `refCount == 0` or an attach/detach race on the shared host mount.
3. **Host path enforcement**: After `Attach` returns, Cubelet validates `hostPath` via `validateHostPathUnderBase`: it must be an absolute path strictly inside `volume_plugin_base_dir` (default `/data/cube-shared/volume`). If invalid, Cubelet immediately calls `Detach` to roll back and fails sandbox creation or runtime attach.
4. **Per-sandbox bind mount → virtiofs**: Cubelet bind-mounts `hostPath` (`MS_BIND | MS_REC`) into the sandbox's virtiofs share directory `/data/cubelet/hostdir/<sandboxID>/<rw|ro>/<volumeName>`. When the sandbox requests `readOnly: true`, Cubelet performs an additional `MS_BIND | MS_REMOUNT | MS_RDONLY` remount — so **plugins do not need to enforce per-sandbox read-only mode themselves**. For runtime attach, Cubelet then invokes CubeShim's extension ttrpc RPC `ShimExtService.HotplugVirtioFs` to hot-add the virtiofs share into the running MicroVM and mount it inside the target container's mount namespace (see [`CubeShim/docs/shimapi/hotplug-virtiofs.md`](https://github.com/TencentCloud/CubeSandbox/blob/master/CubeShim/docs/shimapi/hotplug-virtiofs.md)).
5. **Teardown**: When a sandbox is destroyed, Cubelet calls `Detach` (the plugin unmounts the shared backend only if `refCount == 0`), then calls `umount(MNT_DETACH)` on the per-sandbox bind mount.

#### Mount Namespace Isolation

Cubelet runs inside an **isolated mount namespace** created via `unshare(CLONE_NEWNS)`:

- Any mount created by `Attach` (FUSE, NFS, bind mount, etc.) must be visible inside **Cubelet's mount namespace**; host root mntns `/proc/mounts` usually will not show it.
- **`binary` plugins** are forked directly by Cubelet and **inherit Cubelet's mount namespace automatically** — no extra setup needed.
- **`rpc` plugins** run as separate long-lived daemons in their own mount namespace; Node-side RPC plugins must ensure mounts appear inside Cubelet's mount namespace (e.g., via mount propagation or entering Cubelet's mntns).

### 1.3 Two-Level RefCount & End-to-End Lifecycle

A Volume may be shared concurrently by multiple sandboxes on the same node or across multiple nodes. CubeSandbox coordinates mounts and delete safety with two levels of reference counting:

- **Node-local RefCount (managed by Cubelet)**: Cubelet persists a per-`(namespace, volumeID)` sandbox count in `refcount.Store`:
  - Before calling `Attach`, Cubelet calls `Acquire` and passes the **pre-attach count** in `refCount`: `0` means the volume is not mounted on this node (perform backend mount): either this is the first sandbox here, or the host rebooted since the existing holders mounted it, so the mount is gone; `> 0` means already mounted (return the existing `hostPath`). If the plugin fails, Cubelet rolls back the local count.
  - Before calling `Detach`, Cubelet calls `Release` and passes the **post-detach count** in `refCount`: `0` means last sandbox on this node (tear down host mount while **keeping persistent data**); `> 0` is a no-op. If the plugin fails, Cubelet rolls back the local count.
- **Cluster-wide RefCount (managed by CubeMaster)**: Only when a node's local count transitions **`0 → 1`** or **`1 → 0`** does Cubelet emit an event in the sandbox create, runtime-attach, or destroy response `ext_info["cube-volume-refcount-events"]` (`referenced=1` or `referenced=0`; failed rollbacks never emit events). CubeMaster applies `+1` / `-1` (clamped at 0) to `t_cube_volume.refcount`. While `refcount ≠ 0` or any create attempt still holds an unresolved volume reservation (`in_flight_creates ≠ 0`), `DELETE /volumes/:id` is rejected with HTTP **409**.

```mermaid
flowchart TD
    A["Attach(refCount)"] --> B{"refCount == 0 ?"}
    B -->|yes| C["First attach on this node: mount backend"]
    B -->|no| D["Reuse existing hostPath on this node"]

    E["Detach(refCount)"] --> F{"refCount == 0 ?"}
    F -->|yes| G["Last detach on this node: umount (keep data)"]
    F -->|no| H["Other sandboxes still attached: no-op"]
```

#### End-to-End Sequence

```mermaid
sequenceDiagram
    box rgba(227,242,253,1) Cube Platform
        participant U as User / SDK
        participant API as CubeAPI
        participant M as CubeMaster
        participant L as Cubelet
        participant VM as MicroVM
    end
    box rgba(255,243,224,1) Volume Plugin
        participant P as Controller Plugin
        participant N as Node Plugin
    end

    Note over U,VM: ① Create Volume (control plane)
    U->>API: POST /volumes or POST /v2/volumes
    API->>M: POST /cube/volume
    M->>P: Create(volumeID, name, private_data)
    P-->>M: {"token":"...","private_data":"...","error":""}
    M->>M: write t_cube_volume
    M-->>U: {volumeID, name, token}

    Note over U,VM: ② Create sandbox with mount (data plane)
    U->>API: POST /sandboxes {volumeMounts: [{name, path, readOnly}]}
    API->>M: sandbox create + plugin-volume-mounts
    M->>L: plugin-volume-sources (driver, private_data)
    L->>N: Attach(refCount=0, volumeBaseDir, private_data)
    N-->>L: {host_path, metadata, error:""}
    L->>L: validate host_path → bind-mount (rw/ro) → virtiofs
    L-->>M: ext_info (node refcount 0→1)
    M->>M: t_cube_volume.refcount += 1
    L->>VM: /workspace ready

    Note over U,VM: ③ Destroy sandbox (data plane)
    U->>API: DELETE /sandboxes/:id
    L->>N: Detach(refCount=0, metadata)
    N-->>L: {"error":""}
    L->>L: unmount per-sandbox bind-mount
    L-->>M: ext_info (node refcount 1→0)
    M->>M: t_cube_volume.refcount -= 1

    Note over U,VM: ④ Delete Volume (control plane)
    U->>API: DELETE /volumes/:id
    API->>M: DELETE /cube/volume/:id
    M->>M: refcount ≠ 0 or in_flight_creates ≠ 0 → HTTP 409
    M->>P: Destroy(volumeID, stored private_data) (refcount == 0)
    P-->>M: {"error":""}
    M->>M: hard-delete DB record
```

### 1.4 Plugin Types: `binary` vs. `rpc`

| Aspect | `binary` (recommended first) | `rpc` (long-running gRPC) |
|--------|------------------------------|---------------------------|
| Invocation | Fork subprocess per hook; CLI flags in, single JSON object on stdout | gRPC calls over `socket_path` (Unix socket or TCP) |
| Language | Any (Go, Shell, Python, Rust, …) | Any language with gRPC support |
| Mount namespace | Forked by Cubelet — **inherits Cubelet mntns automatically** | Separate process — must coordinate with Cubelet mntns |
| Operations | Zero daemon management | Requires process supervision (systemd / DaemonSet) |
| Best for | Most backends (S3, JuiceFS, NFS, COS default all use binary) | Connection pools, in-memory caches, high-frequency low-latency calls |

In both modes, CubeMaster and Cubelet select the plugin by configured `name` (`driver`) **before** invoking a hook — **`driver` is not a hook argument**.

> **Error reporting**: `binary` plugins signal failure via non-zero exit code and/or a non-empty `"error"` field in stdout JSON; controller hooks (`Create`/`Destroy`) may add an `error_kind` classification so the platform can distinguish provable no-ops from unknown outcomes (see [Failure Atomicity and Error Classification](#failure-atomicity-and-error-classification)); `rpc` plugins return a gRPC error status (protobuf responses have no `error` field and no error kinds yet).

### 1.5 Hook Protocol Specification

#### Create

| Direction | Field | Type | Description |
|-----------|-------|------|-------------|
| Input | `volumeID` | string | Stable ID (caller-supplied `name` or server-generated UUID) |
| Input | `name` | string | Display name |
| Input | `private_data` | string | Optional opaque caller input forwarded unchanged by CubeMaster (max **1024** UTF-8 bytes). binary: `--private-data`, omitted when empty |
| Output | `token` | string | Optional auth token returned to SDK |
| Output | `private_data` | string | Opaque plugin state (max **1024** bytes) persisted in `t_cube_volume` and forwarded to **Attach**, **Destroy**, and **Presign**; omitted from Volume API/SDK responses. May be empty |
| Output | `error` | string | `""` on success (binary stdout JSON only) |
| Output | `error_kind` | string | Optional closed-set error classification for binary Create failures; **must be omitted** on success |

**binary example:**

```bash
# Input (--private-data is omitted when caller input is empty)
/opt/cube-plugins/my-plugin --op create --volume-id my-vol --name my-vol \
  --private-data '{"bucket":"bucket-a","prefix":"workspaces/a/","cred_ref":"user-a"}'

# Success output (stdout JSON, exit 0)
{"token":"","private_data":"{\"v\":1,\"bucket\":\"bucket-a\",\"prefix\":\"workspaces/a/\",\"cred_ref\":\"user-a\"}","error":""}
```

**Typed binary Create errors (`error_kind`):**

Plugins return an error kind rather than an HTTP status or CubeMaster `ret_code`:

```json
{"error":"cred_ref is required","error_kind":"invalid_argument"}
```

For Create, `error_kind` is a closed set containing only `invalid_argument`; all other values are treated as unknown:

| `error_kind` | CubeMaster `ret_code` | CubeAPI HTTP Status | Behavior |
| --- | --- | --- | --- |
| `invalid_argument` | `130400` | `400` | Caller input error on binary Create |
| Missing, unknown, or malformed | `130593` | `500` | Generic plugin failure |

Protocol rules:
- Emit one complete JSON object with a non-empty `error`, and exit non-zero (e.g. `exit 1`) so older CubeMasters still treat it as a failure.
- A response containing `error_kind` (even `""` or `null`) without a non-empty `error` is a protocol failure.
- Process startup failures and processes interrupted by cancellation, timeouts, or signals remain execution failures regardless of stdout.
- Public `error` messages must **never** include credentials, credential-file paths, or raw `private_data`. The driver does not append stderr to typed caller errors; stderr remains a diagnostic channel.
- `Destroy` defines its own error kinds; see [Failure Atomicity and Error Classification](#failure-atomicity-and-error-classification). `Attach` failures are always treated as not mounted; the plugin must undo any partial host-side state before returning an error. RPC plugins have no error kinds and use generic error handling.

#### Destroy

| Direction | Field | Type | Description |
|-----------|-------|------|-------------|
| Input | `volumeID` | string | Volume to delete in the backend |
| Input | `private_data` | string | Plugin-returned state from `t_cube_volume` (or Create's returned state during create-failure rollback). binary: `--private-data`, omitted when empty |
| Output | `error` | string | `""` on success (binary stdout JSON only) |
| Output | `error_kind` | string | Optional closed-set classification for binary Destroy failures: `destroy_not_started` or `destroy_retryable`; **must be omitted** on success |

Use `volumeID` and `private_data` to delete only resources belonging to that volume. Destroy does **not** auto-Detach running sandboxes.

```bash
# Input (--private-data is omitted when stored state is empty)
/opt/cube-plugins/my-plugin --op destroy --volume-id my-vol \
  --private-data '{"v":1,"bucket":"bucket-a","prefix":"workspaces/a/","cred_ref":"user-a"}'

# Success output (stdout JSON, exit 0)
{"error":""}
```

#### Attach

| Direction | Field | Type | Description |
|-----------|-------|------|-------------|
| Input | `sandboxID` | string | Sandbox being created or hot-attached |
| Input | `namespace` | string | containerd namespace |
| Input | `volumeID` | string | Volume ID (matches `volumeMounts[].name`) |
| Input | `refCount` | int64 | Sandbox count **on this node before** attach; `0` = mount needed (first attach on this node, or the mount was lost in a host reboot) |
| Input | `volumeBaseDir` | string | Required parent dir; `hostPath` **must** be strictly inside it |
| Input | `private_data` | string | Persisted state returned by Create; omitted as `--private-data` when empty |
| Output | `hostPath` | string | Absolute path in Cubelet mntns (recommended `<volumeBaseDir>/<driver>-<volumeID>`) |
| Output | `metadata` | map[string]string | Opaque map persisted by Cubelet and echoed unchanged on Detach |
| Output | `error` | string | `""` on success (binary stdout JSON only) |

```bash
# Input
/opt/cube-plugins/my-plugin --op attach \
  --sandbox-id sb-001 --namespace default \
  --volume-id my-vol --ref-count 0 \
  --volume-base-dir /data/cube-shared/volume

# Success output (stdout JSON, exit 0)
{"host_path":"/data/cube-shared/volume/demo-my-vol","metadata":{"mount_dir":"/data/cube-shared/volume/demo-my-vol"},"error":""}
```

#### Detach

| Direction | Field | Type | Description |
|-----------|-------|------|-------------|
| Input | `sandboxID` | string | Same as Attach |
| Input | `namespace` | string | Same as Attach |
| Input | `volumeID` | string | Same as Attach |
| Input | `refCount` | int64 | Sandbox count **on this node after** detach; `0` = last sandbox on this node. Must succeed when the host mount is already gone (e.g. after a host reboot); a failure keeps the sandbox holding the volume |
| Input | `metadata` | map[string]string | Exact map returned by Attach (JSON object string for binary) |
| Output | `error` | string | `""` on success (binary stdout JSON only) |

```bash
# Input
/opt/cube-plugins/my-plugin --op detach \
  --sandbox-id sb-001 --namespace default \
  --volume-id my-vol --ref-count 0 \
  --metadata '{"mount_dir":"/data/cube-shared/volume/demo-my-vol"}'

# Success output (stdout JSON, exit 0)
{"error":""}
```

#### Presign (optional, Cube ≥ 0.9.0)

CubeMaster calls Presign when the SDK reads volume content (`Volume.read_file`, `list`, `get_info`, `exists`). The plugin returns presigned object-store URLs; the SDK sends them to the store itself, so file bytes never pass through Cube. binary plugins implement it as `--op presign`, rpc plugins as `VolumeControllerService.Presign` with the same fields (`op` for `--content-op`, `expires_at_unix` for `expires_at`; errors as a gRPC status). An rpc server that leaves `Presign` unimplemented, and a builtin driver, return HTTP 501. A binary plugin without the op fails the call with HTTP 500 and its own error, so report an unknown `--op` as a normal error reply. CubeMaster runs at most 32 Presign calls at a time and answers 429 beyond that. Presign must not contact the store: SigV4 signing is local.

| Direction | Field | Type | Description |
|-----------|-------|------|-------------|
| Input | `--volume-id` | string | Volume to read |
| Input | `--private-data` | string | Persisted state returned by Create; omitted when empty |
| Input | `--content-op` | string | `read`, `stat` or `list` |
| Input | `--path` | string | Volume-relative path, validated by CubeMaster (no leading `/`, no `.`/`..`/empty segment); omitted for the root. `read` is never called for the root |
| Input | `--recursive` | bool | `list` only: list without a delimiter |
| Input | `--continuation` | string | `list` only: `NextContinuationToken` of the previous page |
| Output | `urls` | map[string]string | `read`: `file` (GET on the object). `stat`: `file` (HEAD on the object), `dir` (HEAD on `<key>/`), `list` (ListObjectsV2 of `<key>/`, `max-keys=1`); only `dir` (HEAD on the volume prefix) for the root. `list`: `list` (ListObjectsV2) |
| Output | `prefix` | string | `list` only: the key prefix the list URL lists under |
| Output | `expires_at` | int64 | Unix seconds; CubeMaster rejects a reply that is already expired |
| Output | `error` | string | `""` on success |

The plugin chooses the bucket, prefix, credentials, endpoint and lifetime from `private_data`, and is responsible for scoping: the URLs must not reach keys outside the volume. CubeMaster only checks that the URLs the op needs are present and not expired; it does not check their host or key.

```bash
/opt/cube-plugins/my-plugin --op presign --volume-id my-vol --content-op read --path data/a.csv

{"urls":{"file":"https://s3.example.com/bucket/volumes/my-vol/data/a.csv?X-Amz-Signature=..."},"expires_at":1767000000,"error":""}
```

#### Failure Atomicity and Error Classification

**Plugins must guarantee the atomicity of their own hooks**: a failed hook must not leave side effects that the platform does not know about. Before returning an error from `Create`, a plugin must undo whatever partial work it already did; before returning an error from `Attach`, it must undo all host-side state created by that call (for example unmount a failed FUSE mount, remove a mountpoint directory, delete per-volume credential files, release locks). `Destroy` and `Detach` failures may legitimately leave partial state (see `destroy_retryable` and the detach note below), but must leave a self-consistent state that a retry can finish. Cubelet treats **every attach failure as "not mounted"**: it ignores the error code, releases its local holder, and takes no further action — it does not call `Detach` or clean up anything for a failed `Attach`. The plugin is solely responsible for rolling back partial host state before returning the error.

**How create reservations are settled.** Before dispatching sandbox creation, CubeMaster reserves every referenced volume in `t_cube_volume.in_flight_creates` so a concurrent `DELETE /volumes/:id` cannot destroy backend data that the create may already be mounting. The reservation is settled only when the create response proves the outcome:

- the create succeeded and reports any node refcount change; or
- Cubelet attests that no attachment survives — either the attach never started (`cube-volume-attach-not-started`, for example spawn failure) or the attach failed and was treated as not mounted, in which case Cubelet marks the create response with `cube-volume-create-rolled-back` (with no node refcount change).

This applies to every attach failure regardless of the plugin's exit path (exit code, error JSON, timeout, killed process, or RPC error). While `in_flight_creates ≠ 0`, `DELETE /volumes/:id` returns HTTP **409**. Because Cubelet releases the reservation on any attach failure, a plugin that leaves a half-mounted backend, credential file, or stale mount entry behind after reporting failure causes the platform to believe the volume is not mounted on the node; subsequent attaches or volume deletion can then race with that leftover state. Plugins must therefore make `Attach` atomic on failure and never touch mounts or state owned by existing holders.

**Binary `error_kind` values by hook:**

| Hook | `error_kind` | Plugin attestation | Platform behavior |
|------|--------------|--------------------|-------------------|
| `create` | `invalid_argument` | Caller input was rejected before any backend change; `error` is safe to show to the caller | CubeMaster `ret_code=130400`; CubeAPI HTTP 400 |
| `destroy` | `destroy_not_started` | Destroy never touched backend data (it did not start) | CubeMaster clears the delete claim if the volume was not already being deleted; the same `DELETE` can be retried |
| `destroy` | `destroy_retryable` | Destroy started, has stopped, and may have removed part of the data; calling Destroy again with the same `private_data` is safe | CubeMaster keeps `deleting=true` with `delete_retryable=true`; a later `DELETE /volumes/:id` retries Destroy |

Unlisted or unknown `error_kind` values on controller hooks are treated as untyped errors.

**Protocol rules (binary plugins):**

- Emit exactly one complete JSON object on stdout. On success use exit code 0 with an empty `error` and omit `error_kind` (`omitempty` in Go). On failure exit non-zero (for example `exit 1`) with a non-empty `error`; controller hooks (`create`/`destroy`) may include the matching `error_kind`.
- An `error_kind` without a non-empty `error` is a protocol failure. Controller hooks only support the kinds listed in the table above; unknown kinds are ignored.
- Process startup failures, timeouts, cancellation, signals, and unparseable stdout are all execution failures. For `Attach` they are simply failed attaches and are treated as not mounted like any other error, with no follow-up cleanup by Cubelet. Keep the attach work bounded so it can roll back before Cubelet's call timeout; a plugin killed mid-attach must be able to recover any leftover state on its next `Attach` (for example by detecting and replacing a stale mount).
- Public `error` messages must never contain credentials, credential-file paths, or raw `private_data`; stderr is the diagnostics channel (see [Create](#create) for the full create-error rules).
- RPC plugins return plain gRPC error statuses and have no error kinds. Their failed `Attach` calls are also treated as not mounted.

**Checklist for `Attach` failure handling:**

- If the plugin created any host or backend state for this call (mount, mountpoint directory, per-volume credential or state file, lock), undo all of it before returning an error. Cubelet will release its local holder and treat the volume as unmounted.
- Never disturb a healthy shared mount that existing holders are using when a new attach fails (`refCount > 0` path). Only clean up mounts or stale state that this attempt created or proved stale.
- Success means the returned `hostPath` is ready inside `volumeBaseDir`; if Cubelet later rejects `hostPath`, fails the bind mount, or the sandbox fails further down, Cubelet calls `Detach` itself and reports the rollback — the plugin does not need to detect those failures.
- A failed `Detach` rolls back Cubelet's local count and does not report a `1 → 0` node event to CubeMaster; the plugin must leave enough state in place for a retry to succeed.

### 1.6 `private_data` Contract

- Legacy `POST /volumes` keeps its existing `name` / `driver` schema; `POST /v2/volumes` accepts optional `private_data` and forwards it unchanged to CubeMaster `POST /cube/volume`.
- **Content rules**: Both caller input **A** and plugin-returned state **B** must be valid UTF-8, at most **1024 bytes** (`len`, not character count), contain no NUL bytes, and contain only BMP characters (≤ U+FFFF). CubeMaster treats the value as opaque (no JSON parsing, trimming, or normalization) and returns HTTP 400 (`ret_code = 130400`) on violation.
- **State flow**: Create receives **A** and may return normalized state **B**. CubeMaster **persists only B** and forwards B to Attach, Destroy, and Presign. Returning an empty string stores empty — CubeMaster never falls back to A.
- **Create rollback**: If Create succeeds but validation of B or DB persistence fails, CubeMaster performs a best-effort rollback `Destroy(volumeID, B)` (logging only `volume_id`, `driver`, `phase`, and a fixed error class on failure — never the state or raw plugin error).
- **Security rule**: `private_data` is stored in plaintext in the DB and passed via annotations/CLI args. Carry only bucket, prefix, region, or a **credential reference (`cred_ref`)** — **never plaintext secrets**. Plugins must never log `private_data` or echo it in error messages.

### 1.7 rpc Plugin Proto Definition

RPC plugins implement the two gRPC services in [`pkgs/proto/services/volumeplugin/v1/volumeplugin.proto`](https://github.com/TencentCloud/CubeSandbox/blob/master/pkgs/proto/services/volumeplugin/v1/volumeplugin.proto), whose fields match the Hook specification above:

| Service | Caller | RPCs |
|---------|--------|------|
| `VolumeControllerService` | CubeMaster | `Create`, `Destroy`, `Presign` (optional) |
| `VolumePluginService` | Cubelet | `Attach`, `Detach` |

| File | Description |
|------|-------------|
| [`volumeplugin.proto`](https://github.com/TencentCloud/CubeSandbox/blob/master/pkgs/proto/services/volumeplugin/v1/volumeplugin.proto) | Protocol source |
| [`volumeplugin.pb.go`](https://github.com/TencentCloud/CubeSandbox/blob/master/pkgs/proto/services/volumeplugin/v1/volumeplugin.pb.go) | Generated Go messages |
| [`volumeplugin_grpc.pb.go`](https://github.com/TencentCloud/CubeSandbox/blob/master/pkgs/proto/services/volumeplugin/v1/volumeplugin_grpc.pb.go) | Generated gRPC stubs |

Regenerate stubs after editing the proto with `cd pkgs/proto && make proto`.

---

## 2. Build Your First Volume Plugin

In this walkthrough, you will build a complete, runnable `binary` plugin named **`cube-volume-demo`** using only the Go standard library (zero external dependencies).

It uses `/var/lib/cube-demo-volumes/<volumeID>` on the host as a simulated storage backend while demonstrating every production requirement:
- All four hooks (`create`, `destroy`, `attach`, `detach`);
- Typed caller validation errors (`error_kind: "invalid_argument"`) and `private_data` persistence in `create`;
- `refCount` handling, `--volume-base-dir` path enforcement, idempotent `mount --bind` / `umount`, and `metadata` echo-back in `attach` / `detach`;
- Strict separation of stdout (single JSON protocol object) and stderr (diagnostics).

> For a real storage backend, replace the directory create/remove calls with your storage control-plane API calls, and replace `mount --bind` / `umount` with your FUSE client, block-device mount, or network filesystem mount command.

### Step 1: Initialize the Project

```bash
mkdir -p cube-volume-demo && cd cube-volume-demo
go mod init cube-volume-demo
```

### Step 2: Implement the Plugin (`main.go`)

Create `main.go`:

```go
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var validVolumeID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

type createResp struct {
	Token       string `json:"token"`
	PrivateData string `json:"private_data"`
	Error       string `json:"error"`
	ErrorKind   string `json:"error_kind,omitempty"` // MUST be omitted on success
}

type attachResp struct {
	HostPath string            `json:"host_path"`
	Metadata map[string]string `json:"metadata,omitempty"`
	Error    string            `json:"error"`
}

type basicResp struct {
	Error string `json:"error"`
}

func storageRoot() string {
	if v := strings.TrimSpace(os.Getenv("CUBE_DEMO_STORAGE_ROOT")); v != "" {
		return filepath.Clean(v)
	}
	return "/var/lib/cube-demo-volumes"
}

// resolveUnderRoot verifies candidate resolves strictly inside root.
func resolveUnderRoot(root, candidate string) (string, error) {
	cleanRoot := filepath.Clean(root)
	cleanPath := filepath.Clean(candidate)
	rel, err := filepath.Rel(cleanRoot, cleanPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path is outside allowed root")
	}
	return cleanPath, nil
}

func writeJSON(v any) {
	_ = json.NewEncoder(os.Stdout).Encode(v)
}

func failBasic(msg string) {
	writeJSON(basicResp{Error: msg})
	os.Exit(1)
}

func failCreate(msg, kind string) {
	writeJSON(createResp{Error: msg, ErrorKind: kind})
	os.Exit(1)
}

func isMountPoint(path string) bool {
	return exec.Command("mountpoint", "-q", path).Run() == nil
}

func handleCreate(volumeID string) {
	if !validVolumeID.MatchString(volumeID) {
		failCreate("volume_id has an invalid format", "invalid_argument")
	}

	root := storageRoot()
	backingDir, err := resolveUnderRoot(root, filepath.Join(root, volumeID))
	if err != nil {
		failCreate("invalid volume_id", "invalid_argument")
	}
	if err := os.MkdirAll(backingDir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir %s: %v\n", backingDir, err)
		failCreate("failed to provision backend directory", "")
	}

	// Return resolved backend path as private_data; CubeMaster persists it
	// and forwards it to Attach and Destroy.
	writeJSON(createResp{
		Token:       "",
		PrivateData: backingDir,
		Error:       "",
	})
}

func handleDestroy(volumeID, privateData string) {
	if !validVolumeID.MatchString(volumeID) {
		failBasic("invalid volume_id")
	}

	root := storageRoot()
	candidate := privateData
	if candidate == "" {
		candidate = filepath.Join(root, volumeID)
	}
	backingDir, err := resolveUnderRoot(root, candidate)
	if err != nil {
		failBasic("invalid backing path")
	}
	if err := os.RemoveAll(backingDir); err != nil {
		fmt.Fprintf(os.Stderr, "remove %s: %v\n", backingDir, err)
		failBasic("failed to remove backend directory")
	}
	writeJSON(basicResp{Error: ""})
}

func handleAttach(volumeID, volumeBaseDir, privateData string, refCount int64) {
	if !validVolumeID.MatchString(volumeID) {
		failBasic("invalid volume_id")
	}
	if volumeBaseDir == "" || !filepath.IsAbs(volumeBaseDir) {
		failBasic("volume-base-dir must be an absolute path")
	}

	// hostPath MUST stay strictly under volumeBaseDir.
	mountDir, err := resolveUnderRoot(volumeBaseDir, filepath.Join(volumeBaseDir, "demo-"+volumeID))
	if err != nil {
		failBasic("invalid mount_dir")
	}

	// Mount only on the first attach on this node (refCount == 0); reuse when refCount > 0.
	if refCount == 0 {
		root := storageRoot()
		candidate := privateData
		if candidate == "" {
			candidate = filepath.Join(root, volumeID)
		}
		backingDir, err := resolveUnderRoot(root, candidate)
		if err != nil {
			failBasic("invalid backing path")
		}
		if _, err := os.Stat(backingDir); err != nil {
			fmt.Fprintf(os.Stderr, "stat %s: %v\n", backingDir, err)
			failBasic("backing storage does not exist")
		}
		if err := os.MkdirAll(mountDir, 0755); err != nil {
			fmt.Fprintf(os.Stderr, "mkdir %s: %v\n", mountDir, err)
			failBasic("failed to prepare mount directory")
		}
		if !isMountPoint(mountDir) {
			if out, err := exec.Command("mount", "--bind", backingDir, mountDir).CombinedOutput(); err != nil {
				fmt.Fprintf(os.Stderr, "mount --bind %s %s: %v (%s)\n", backingDir, mountDir, err, strings.TrimSpace(string(out)))
				failBasic("failed to mount volume")
			}
		}
	}

	writeJSON(attachResp{
		HostPath: mountDir,
		Metadata: map[string]string{"mount_dir": mountDir},
		Error:    "",
	})
}

func handleDetach(metadataRaw string, refCount int64) {
	// No-op while other sandboxes on this node still hold the volume.
	if refCount > 0 {
		writeJSON(basicResp{Error: ""})
		return
	}

	var meta map[string]string
	if metadataRaw != "" {
		if err := json.Unmarshal([]byte(metadataRaw), &meta); err != nil {
			fmt.Fprintf(os.Stderr, "parse metadata: %v\n", err)
			failBasic("invalid metadata json")
		}
	}

	mountDir := meta["mount_dir"]
	if mountDir != "" && isMountPoint(mountDir) {
		if out, err := exec.Command("umount", mountDir).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "umount %s: %v (%s)\n", mountDir, err, strings.TrimSpace(string(out)))
			failBasic("failed to unmount volume")
		}
		// Remove only the empty mountpoint; keep persistent data in backingDir.
		_ = os.Remove(mountDir)
	}
	writeJSON(basicResp{Error: ""})
}

func main() {
	op := flag.String("op", "", "hook operation: create | destroy | attach | detach")
	volumeID := flag.String("volume-id", "", "stable volume identifier")
	_ = flag.String("name", "", "human-readable volume name")
	_ = flag.String("sandbox-id", "", "sandbox identifier")
	_ = flag.String("namespace", "", "containerd namespace")
	refCount := flag.Int64("ref-count", 0, "pre-attach or post-detach ref count")
	volumeBaseDir := flag.String("volume-base-dir", "", "required parent directory for host_path")
	privateData := flag.String("private-data", "", "opaque plugin state")
	metadata := flag.String("metadata", "", "JSON metadata echoed back on detach")
	flag.Parse()

	switch *op {
	case "create":
		handleCreate(*volumeID)
	case "destroy":
		handleDestroy(*volumeID, *privateData)
	case "attach":
		handleAttach(*volumeID, *volumeBaseDir, *privateData, *refCount)
	case "detach":
		handleDetach(*metadata, *refCount)
	default:
		failBasic(fmt.Sprintf("unsupported op: %q", *op))
	}
}
```

### Step 3: Build & Manually Test All Hooks

Before registering the plugin with the cluster, simulate CubeMaster and Cubelet directly from the command line:

```bash
go build -o cube-volume-demo .

# Install outside the cubetoolbox tree so Cube upgrades never reset it
sudo install -d -m 0755 /opt/cube-plugins
sudo install -m 0755 cube-volume-demo /opt/cube-plugins/cube-volume-demo

P=/opt/cube-plugins/cube-volume-demo

# 1. Simulate Controller Create
sudo $P --op create --volume-id test-vol --name test-vol
# Expected: {"token":"","private_data":"/var/lib/cube-demo-volumes/test-vol","error":""}

# 2. Simulate first Attach (ref-count=0)
sudo $P --op attach \
  --sandbox-id sb-1 --namespace default \
  --volume-id test-vol --ref-count 0 \
  --volume-base-dir /data/cube-shared/volume \
  --private-data /var/lib/cube-demo-volumes/test-vol
# Expected: {"host_path":"/data/cube-shared/volume/demo-test-vol","metadata":{"mount_dir":"/data/cube-shared/volume/demo-test-vol"},"error":""}

# 3. Write a file and simulate a second sandbox reusing the mount (ref-count=1)
echo "hello plugin" | sudo tee /data/cube-shared/volume/demo-test-vol/msg.txt
sudo $P --op attach \
  --sandbox-id sb-2 --namespace default \
  --volume-id test-vol --ref-count 1 \
  --volume-base-dir /data/cube-shared/volume \
  --private-data /var/lib/cube-demo-volumes/test-vol

# 4. First sandbox detaches (ref-count=1 → must NOT unmount)
sudo $P --op detach \
  --sandbox-id sb-1 --namespace default \
  --volume-id test-vol --ref-count 1 \
  --metadata '{"mount_dir":"/data/cube-shared/volume/demo-test-vol"}'
cat /data/cube-shared/volume/demo-test-vol/msg.txt   # still reads: hello plugin

# 5. Last sandbox detaches (ref-count=0 → unmounts mountpoint, preserves backend data)
sudo $P --op detach \
  --sandbox-id sb-2 --namespace default \
  --volume-id test-vol --ref-count 0 \
  --metadata '{"mount_dir":"/data/cube-shared/volume/demo-test-vol"}'
cat /var/lib/cube-demo-volumes/test-vol/msg.txt     # backend data intact: hello plugin

# 6. Simulate Controller Destroy (cleans up backend data)
sudo $P --op destroy --volume-id test-vol \
  --private-data /var/lib/cube-demo-volumes/test-vol
# Expected: {"error":""}
```

### Step 4: Register with CubeMaster & Cubelet and Verify End-to-End

Append the driver to **CubeMaster** (`conf.yaml`), keeping your existing default driver first:

```yaml
volume_plugins:
  # ... keep existing default driver (e.g. s3) first ...
  - name: demo
    type: binary
    binary_path: /opt/cube-plugins/cube-volume-demo
```

Append the matching `name` to **Cubelet** (`config.toml`):

```toml
[[plugins."io.cubelet.internal.v1.storage".volume_plugins]]
  name        = "demo"
  type        = "binary"
  binary_path = "/opt/cube-plugins/cube-volume-demo"
```

Restart CubeMaster and Cubelet, then verify end-to-end with the Python SDK:

```python
from cubesandbox import Sandbox, Volume

vol = Volume.create("hello-demo", driver="demo")

with Sandbox.create(volume_mounts={"/workspace": vol}) as sb:
    sb.files.write("/workspace/test.txt", "my first volume plugin!")

with Sandbox.create(volume_mounts={"/workspace": vol}) as sb:
    print(sb.files.read("/workspace/test.txt"))  # → my first volume plugin!

Volume.destroy(vol.volume_id)
```

> **Note:** This demo simulates the backend with a local host directory for single-node development and protocol testing. Production multi-node plugins should back Create/Destroy and Attach/Detach with shared storage accessible from every eligible node (object storage, distributed FS, NFS, or cloud block storage). On Kubernetes (Helm), register third-party drivers through `volumePlugins.extra` instead of editing these files directly — see [Using Volumes — Kubernetes Helm Registration](./volume.md#kubernetes-helm-registration).

### Step 5: When to Build an RPC Plugin Instead

If your plugin needs persistent backend connection pools, in-memory caches, or lower per-call overhead than subprocess forks, implement `type: rpc`:

1. Import `github.com/tencentcloud/CubeSandbox/pkgs/proto/services/volumeplugin/v1` and implement `VolumeControllerServiceServer` (`Create` / `Destroy` / optional `Presign`) and `VolumePluginServiceServer` (`Attach` / `Detach`).
2. Serve on a Unix socket (e.g. `/run/my-plugin.sock`) or TCP address and configure `type: rpc` with `socket_path` on both CubeMaster and Cubelet.
3. Ensure Node-side mounts are visible in Cubelet's mount namespace.

See [`examples/volume/cos/rpc/README.md`](https://github.com/TencentCloud/CubeSandbox/blob/master/examples/volume/cos/rpc/README.md) for a complete Go gRPC reference implementation.

---

## 3. Plugin Development Guidelines

| # | Guideline | Description |
|---|-----------|-------------|
| 1 | **Mount namespace** | Node hooks must mount inside **Cubelet's mntns**; binary plugins inherit it automatically via fork |
| 2 | **Idempotent Attach & RefCount** | When `refCount > 0`, return the existing `hostPath` without remounting; keep `refCount == 0` idempotent against stale mounts |
| 3 | **Keep `hostPath` under `volumeBaseDir`** | Return an absolute path strictly inside `volumeBaseDir` (recommended `<volumeBaseDir>/<driver>-<volumeID>`), or Cubelet rejects and rolls back |
| 4 | **Detach preserves data** | Node Detach tears down only the host mount (e.g. FUSE/NFS unmount) — **never delete backend data** |
| 5 | **Separate stdout & stderr** | Binary plugins must write only one valid JSON object to stdout; send all logs and child-command output to stderr |
| 6 | **Secrets & redaction** | Manage credentials via plugin-owned config/env; never place secrets in `private_data`, logs, or public `error` messages |
| 7 | **Aligned driver name & upgrade-safe path** | Register the exact same `name` on CubeMaster and every Cubelet; install third-party plugins outside `/usr/local/services/cubetoolbox` |
| 8 | **Atomic failure (plugins guarantee their own atomicity)** | Every failed hook must undo its partial side effects before returning. Cubelet treats every `Attach` failure as not mounted, so a plugin that leaves a mount or per-volume state behind breaks node and Master accounting; binary controller hooks should still emit `invalid_argument` / `destroy_not_started` / `destroy_retryable` when the failure is provably side-effect-free |

---

## Debugging and Troubleshooting

### Inspecting Cubelet's Mount Namespace

Because Cubelet runs in an isolated mount namespace, running `mount` or `cat /proc/mounts` on the host root namespace normally won't show plugin FUSE or bind mounts. Inspect them inside Cubelet's mntns instead:

```bash
CPID=$(pgrep -f "cubelet --config" | head -1)
nsenter -t "$CPID" -m -- mount | grep -E 'volume|fuse'
```

Likewise, manually mounting a path in the host root mntns will not make it visible inside sandboxes — trigger `Attach` through Cubelet or test inside Cubelet's mntns.

### Common Development Pitfalls

| Symptom | Likely Cause | Fix |
|---------|--------------|-----|
| `decode stdout: invalid character ...` | Binary plugin wrote logs or child stdout to stdout | Redirect all logs and child-command stdout to stderr (`>&2`) |
| `host_path "..." must be a subdirectory of required base dir` | Returned `host_path` escapes `--volume-base-dir` | Construct `<volumeBaseDir>/<driver>-<volumeID>` and validate with `filepath.Rel` |
| `invalid error_kind response` | Success JSON included `error_kind`, or `error_kind` was set with an empty `error` | Omit `error_kind` on success (use `omitempty` in Go) |
| Host mount succeeds but sandbox sees an empty directory | RPC plugin or manual test mounted in host root mntns instead of Cubelet mntns | Let Cubelet fork binary plugins; ensure RPC plugins mount inside Cubelet mntns |
| Sibling sandbox I/O fails on detach | `Detach` unmounted the shared mount when `refCount > 0` | Unmount only when `refCount == 0` |
| Sandbox creation fails at volume attach but the node still shows a mount, mountpoint directory, or per-volume credential file | Cubelet treats every attach failure as not mounted and releases the create reservation; it does not clean up after the plugin | Roll back all partial host state inside the plugin before returning an attach error, and remove any leftover mount manually before retrying or deleting the volume |
| `DELETE /volumes/:id` returns 409 after a failed Destroy | Binary Destroy returned an untyped error (outcome unknown): the row stays claimed (`deleting=true`, `delete_retryable=false`) | Return `destroy_not_started` when nothing was touched, or `destroy_retryable` when retrying with the same `private_data` is safe |

### Rolling Upgrade Compatibility

Volumes require **both** CubeMaster and Cubelet to run a Volume-capable release:

| CubeMaster | Cubelet | Volume Create / Delete | Sandbox `volumeMounts` |
|---|---|---|---|
| New | New | Supported | Supported |
| New | Old (e.g. v0.5.x) | Supported | No-op (create does not fail; volume is not mounted) |
| Old (e.g. v0.5.x) | New / Old | Unsupported | Unsupported; do not send `volumeMounts` |

### `private_data` upgrade order

Before calling `POST /v2/volumes` or the new SDK methods (`create_with_private_data` / `CreateVolumeWithPrivateData` / `createWithPrivateData`):

1. **Upgrade Controller and Node plugins first**: ensure Create accepts caller input A, Attach and Destroy consume returned state B, and existing volumes remain compatible during the transition.
2. **Upgrade all CubeMasters serving volume operations**: complete the Master rollout before creating volumes that depend on per-volume A/B so no old Master handles those volumes.
3. **Deploy CubeAPI with `/v2/volumes` support**, then start calling the new API or SDK methods.

Important compatibility details:
- A new CubeAPI talking to an old Master can return **201** while the old Master silently drops A and omits B on Destroy. There is no automatic downstream capability probe.
- Empty Create input and empty Destroy state omit `--private-data`, preserving the legacy binary CLI invocation; however, if an older plugin returns non-empty state from Create, Destroy (including rollback) will receive `--private-data`, so verify both operations.
- CubeMaster never retries a failed Destroy without `private_data` to avoid acting on the wrong backend resource.

### Known Platform Limitations

| Item | Description |
|------|-------------|
| Delete guard | `DELETE /volumes` is rejected (409) whenever `t_cube_volume.refcount ≠ 0` or an unresolved create reservation exists (`in_flight_creates ≠ 0`); running sandboxes are never auto-detached |
| Cross-node RefCount drift | Node `0→1` / `1→0` events ride on sandbox create, runtime-attach, and destroy **responses**; node crashes or lost responses can cause temporary drift |
| Plugin-owned attach rollback | Cubelet treats every `Attach` failure as not mounted and releases CubeMaster's create reservation; plugins must guarantee their own atomicity and undo any partial host-side state before returning an error. Cleanup or accounting mistakes in a failing plugin's rollback are not detected by Cubelet. For `Destroy`, an untyped failure (or timeout/killed process) keeps the delete claim and blocks removal; there is no automatic expiry/reconciliation yet — clear it manually after cleaning up the node |
| FUSE POSIX semantics | Hard links, atomic rename, and locking semantics depend on the underlying backend and FUSE driver |

---

## Reference Implementations & Source Index

### Official Reference Plugins

| Plugin | Docs & Code | Key Takeaways |
|--------|-------------|---------------|
| **S3 (`s3`)** | [`examples/volume/s3/README.md`](https://github.com/TencentCloud/CubeSandbox/blob/master/examples/volume/s3/README.md) | Production Go binary plugin: built-in S3 client, dynamic `private_data`, credential refs, `Presign` direct reads, `error_kind`, lockfiles |
| **NFS (`nfs`)** | [`examples/volume/nfs/README.md`](https://github.com/TencentCloud/CubeSandbox/blob/master/examples/volume/nfs/README.md) | Static Go binary plugin: pre-provisioned directory claiming/binding, timeout contexts, retain-on-destroy |
| **JuiceFS (`juicefs`)** | [`examples/volume/juicefs/README.md`](https://github.com/TencentCloud/CubeSandbox/blob/master/examples/volume/juicefs/README.md) | Shell binary plugin: persistent control-plane mount + per-volume `--subdir` isolation, timeout locks |
| **Tencent Cloud COS (`cos` / `cos-rpc`)** | [`examples/volume/cos/README.md`](https://github.com/TencentCloud/CubeSandbox/blob/master/examples/volume/cos/README.md) | Both Shell binary (`cos/binary/`) and Go gRPC (`cos/rpc/`) reference implementations |

### Platform Source Index

| Module | Path | Description |
|--------|------|-------------|
| Node interface | `Cubelet/plugins/volume/interface.go` | `VolumePlugin` interface |
| Node request types | `Cubelet/plugins/volume/context.go` | `AttachRequest` / `DetachRequest` |
| Node manager & locks | `Cubelet/plugins/volume/manager.go` | Driver routing, `volMu` serialization, local RefCount |
| Node binary driver | `Cubelet/plugins/volume/binary/driver.go` | Node Hook → CLI / JSON mapping |
| Node rpc driver | `Cubelet/plugins/volume/rpc/driver.go` | Node Hook → gRPC client |
| Node mount & virtiofs | `Cubelet/storage/pluginvolume.go` | `hostPath` check, bind-mount + read-only remount, RefCount event reporting |
| Node runtime attach | `Cubelet/services/cubebox/volume_hotplug.go` | Runtime volume attach and `ShimExtService.HotplugVirtioFs` call |
| Controller interface | `CubeMaster/pkg/volume/plugin/plugin.go` | `ControllerPlugin` / `ContentSigner` interfaces & registry |
| Controller binary driver | `CubeMaster/pkg/volume/plugin/binary/driver.go` | Controller Hook → CLI / JSON / `error_kind` / `Presign` handling |
| Controller rpc driver | `CubeMaster/pkg/volume/plugin/rpc/driver.go` | Controller Hook → gRPC client (including `Presign`) |
| Volume HTTP handlers | `CubeMaster/pkg/service/httpservice/cube/volume.go` | Volume CRUD, `private_data` validation & rollback |
| Volume presign handler | `CubeMaster/pkg/service/httpservice/cube/volume_content.go` | `POST /cube/volume/{id}/content-url` validation, concurrency cap & `Presign` |
| Control-plane runtime attach | `CubeMaster/pkg/service/sandbox/volume_hotplug.go` | `AttachVolume` validation, dispatch & cold-start spec persistence |
| Cross-node RefCount | `CubeMaster/pkg/volume/refcount/refcount.go` | Parse `ext_info` events and update `t_cube_volume.refcount` |
| Volume DB model | `CubeMaster/pkg/base/db/models/volume.go` | `VolumeRecord` schema |
| gRPC protocol | `pkgs/proto/services/volumeplugin/v1/volumeplugin.proto` | RPC plugin protobuf contract |
