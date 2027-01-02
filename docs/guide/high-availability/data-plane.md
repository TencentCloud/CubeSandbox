---
title: Data Plane High Availability
lang: en-US
---

# Data Plane High Availability

This guide explains how to design and configure a highly available CubeSandbox data plane, what happens during failures or upgrades, and how to handle a down compute node.

::: info One Core Boundary to Know First
A running MicroVM lives on a single compute host and **does not live-migrate while running**.

Data plane HA focuses on **shrinking blast radius and speeding up recovery** by combining multi-replica proxies, a multi-node homogeneous compute pool, cross-node shared storage, and automated restart/rebuild workflows.
:::

---

## 1. HA Architecture

### 1.1 Overall Topology

![CubeSandbox Data Plane HA Architecture](../../assets/ha-data-plane-arch.svg)

### 1.2 How the Four Layers Work Together

1. **Ingress Proxy Layer (Multi-replica `cube-proxy` + Dynamic IP Tracking)**
   - `cube-proxy` runs stateless with 2+ replicas behind an HA LoadBalancer or SSL Passthrough Ingress.
   - Each replica registers its admin URL in Redis every 5s. When a sandbox restarts or moves nodes, `CubeMaster` immediately purges cached routes on every replica (with a 65s natural expiry fallback).
   - Routes track a stable `node_id` and refresh the live `HostIP` every 10s, so compute Pod IP changes require zero manual intervention.

2. **Compute Node Layer (Homogeneous Pool + Safe Rollouts)**
   - Run at least **3 compute nodes with matching CPUs** in production (minimum 2) with N+1 headroom so isolating or losing a node never starves traffic.
   - **Kubernetes compute**: `cube-node-operator` protects each node StatefulSet with a `PodDisruptionBudget` (`minAvailable: 1`) and splits routine toolchain updates out of the `cube-node` Big Pod. When the Big Pod must recreate, `nodeRollout` runs batched `pause-resume` upgrades automatically.
   - **Hybrid bare-metal / VM**: systemd-managed hosts are insulated from Kubernetes upgrades and support zero-disruption blue-green upgrades via `cubeopscli node isolate`.

3. **Cross-Node Shared Storage Layer (`Cubestor` Recommended)**
   The default local `xfs` backend keeps everything on one host, so a lost host means lost sandboxes. **Production HA requires shared storage**, with **Cubestor** as the default choice:

| Dimension | Local `xfs` (Single-Node Default) | `Cubestor` (Recommended) | `JuiceFS` (`jfs`) |
| --- | --- | --- | --- |
| Runtime disk I/O | Local XFS speed | **Local XFS read/write (near-local speed)** | FUSE shared writes + local read cache |
| Cross-node warm resume (memory + disk) | No | **Yes** (async background sync to shared tier) | **Yes** |
| Down-node cold rebuild (`evacuate`) | No | **Yes** (on by default; excludes `Never` and `host-mount`) | **Yes** (same) |
| Storage daemon restart impact | No daemon | **`nvme` reconnects in kernel; VMs stay alive** (`nbd` breaks VMs) | FUSE restart breaks active VMs |
| External HA requirements | None | **Dedicated HA metadata engine** (never share business Redis) + **external S3/COS** | Same |

4. **Self-Healing & Recovery Layer (Three Recovery Paths)**
   - **Local auto-restart**: starting in v0.9.0, `Cubelet` persists state on disk. Restarting `Cubelet` alone does not interrupt running VMs. Even after an unexpected host reboot, sandboxes cold-restart automatically on the host under the default `OnFailure` policy.
   - **Cross-node warm resume**: paused sandboxes synced to shared storage resume with full memory and disk on another compatible node when the origin host is unavailable or full.
   - **Down-node cold rebuild (`evacuate`)**: after an operator confirms a dead host is powered off, eligible sandboxes are cold-rebuilt on healthy nodes with the same `sandboxID` from their latest synced snapshot or original template.

---

## 2. Production Configuration

### 2.1 Data-Plane Proxy (`cube-proxy`) HA

Configure multi-replica `cubeProxy`, production TLS, and Redis registry sync in `values.yaml` (see [Control Plane HA](./control-plane.md#_2-2-helm-ha-configuration-recommended-external-s3-multi-replica) for external HA Redis):

```yaml
cubeProxy:
  enabled: true
  replicas: 2                       # Recommended >= 2 behind an HA LB or Ingress
  domain: "sandbox.example.com"     # Must match controlPlane.api.sandboxDomain

  # Use a real TLS Secret or certManager in production (never selfSigned)
  tls:
    mode: existingSecret
    existingSecret: "cube-proxy-tls-prod"

  # Keep enabled so CubeMaster can purge stale routes across every replica
  registry:
    enabled: true
    heartbeatIntervalMs: 5000

  # Fallback route-cache expiry window (seconds)
  timeout:
    min: 55
    max: 65

  # Option 1: SSL Passthrough Ingress (TLS terminates in cube-proxy)
  service:
    type: ClusterIP
  ingress:
    enabled: true
    annotations:
      nginx.ingress.kubernetes.io/ssl-passthrough: "true"
      nginx.ingress.kubernetes.io/backend-protocol: "HTTPS"

  # Option 2: Direct cloud LoadBalancer (disable Ingress above)
  # service:
  #   type: LoadBalancer
  # ingress:
  #   enabled: false
```

### 2.2 Cross-Node Shared Storage (`Cubestor`) HA

The bundled `cube-cubestor-redis` and MinIO are single-replica. Replace them with a **dedicated external HA metadata engine** (external HA Redis / MySQL / TiKV — **never share Cube's business Redis**) and **external HA S3/COS**.

#### Kubernetes (Helm)

Create Secrets for external metadata and object storage credentials:

```bash
kubectl -n cube-system create secret generic cube-cubestor-meta \
  --from-literal=meta-password='<ha-meta-password>'

kubectl -n cube-system create secret generic cube-cubestor-object \
  --from-literal=access-key='<s3-access-key>' \
  --from-literal=secret-key='<s3-secret-key>'
```

Configure `cubeCubestor`:

```yaml
cubeCubestor:
  enabled: true
  volumeName: cubestor

  # Keep nvme in production so cubestord restarts reconnect cleanly in kernel
  frontend:
    type: nvme
    ioQueues: 4

  # Keep --writeback=false so shared snapshots hit object storage before ready
  mountOptions:
    - --writeback=false
    - --prefetch
    - "16"
    - --max-fuse-io
    - 1M
    - --cache-large-write

  # Local XFS quota & reclaim watermarks (host /data/cubelet needs prjquota)
  # Leave commented out to use Cubestor's built-in 10% / 20% capacity-based watermarks
  localQuota: "1024G"
  daemon:
    # reclaimLowMB: 10240           # Start reclaim below 10 GiB free
    # reclaimHighMB: 102400         # Stop reclaim at 100 GiB free
    reclaimInterval: 60

  # Dedicated external HA metadata engine (setting url disables bundled Redis)
  metadata:
    url: "redis://<ha-cubestor-redis-host>:6379/0"   # or mysql://... / tikv://...
    existingSecret: cube-cubestor-meta
    secretRevision: "v1"            # Bump after rotating password to roll pods

  # External HA object storage (S3 / COS example)
  storage:
    type: s3
    bucket: "https://<bucket>-<appid>.cos.<region>.myqcloud.com/cubestor"
    existingSecret: cube-cubestor-object
```

::: details Hybrid / bare-metal Cubestor HA configuration
Set matching metadata, object storage, and `nvme` settings in `.env` on the control node (run `init.sh` once) and every compute node (see [Cubestor Service](../cross-node-snapshot/cubestor.md)):

```bash
ONE_CLICK_ENABLE_CUBESTOR=1
CUBE_CUBESTOR_FRONTEND=nvme
CUBE_CUBESTOR_MOUNT_OPTS=--writeback=false

# Dedicated external HA metadata engine (must match on all nodes)
CUBE_CUBESTOR_META_URL="redis://<ha-cubestor-redis-host>:6379/0"
CUBE_CUBESTOR_META_PASSWORD="<ha-meta-password>"

# External HA object storage
CUBE_CUBESTOR_STORAGE="cos"
CUBE_CUBESTOR_BUCKET="https://<bucket>-<appid>.cos.<region>.myqcloud.com"
CUBE_CUBESTOR_ACCESS_KEY="<COS-SecretId>"
CUBE_CUBESTOR_SECRET_KEY="<COS-SecretKey>"

CUBE_CUBESTOR_LOCAL_QUOTA=1024G
CUBE_CUBESTOR_MAX_OPEN_FILES=1048576
```

Also make sure each compute node has:
- `/data/cubelet` on a dedicated XFS disk mounted with `prjquota` (e.g. `mount -t xfs -o prjquota /dev/sdb1 /data/cubelet`);
- Container runtime default `RLIMIT_NOFILE >= 524288` to avoid `EMFILE` under high density.
:::

#### Build Shared-Storage Templates & Pre-Warm Nodes

Only templates built with `--backend cubestor` (or `jfs`) support cross-node resume and evacuation (existing templates cannot switch backends in place):

```bash
# 1. Create a Cubestor template
cubemastercli tpl create-from-image \
  --image cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 2G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe 49999 \
  --backend cubestor

# 2. Optional: homogeneous Cubestor nodes reuse the shared image/template directly.
#    Run tpl redo --node only when adding a new CPU/kernel compatibility group,
#    or to pre-warm jfs/xfs nodes immediately without waiting for automatic backfill.
cubemastercli tpl redo --template-id <template-id> --node <new-node-id>
```

### 2.3 Safe Kubernetes Compute Rollouts

```yaml
nodeRollout:
  enabled: true
  maxUnavailable: 1                 # Upgrade 1 node at a time
  prepullTimeoutSeconds: 300
  rolloutTimeoutSeconds: 1800       # Must exceed drainTimeoutSeconds + uploadTimeoutSeconds
  upgradeStrategy:
    type: pause-resume
    pauseResume:
      drainTimeoutSeconds: 600
      pauseConcurrency: 8
      resumeConcurrency: 8
      # local (default): wait for uploads only when replacing storage Pods
      # upload (recommended for HA): always wait for remote uploads so cross-node fallback is ready
      uploadPolicy: upload
      uploadTimeoutSeconds: 600

# Fresh shared-storage installs auto-set paused resource release to 1.0 so full nodes fall back across nodes
cubeOps:
  defaultPausedReleaseRatio: ""
```

> For production upgrades, follow [Kubernetes Batched Blue-Green Upgrades](../kubernetes/upgrade.md#blue-green-batched-rolling-upgrade-for-compute-nodes-recommended) or [Hybrid In-Cluster Blue-Green Upgrades](../hybrid-deploy.md#option-a-in-cluster-blue-green).

### 2.4 Machine-Type Grouping & Sandbox Self-Healing

1. **Group same-CPU nodes into a `machine-type`**
   Cross-node warm resume checks that both CPU and host kernel versions match. Binding homogeneous nodes into one `machine-type` allows minor kernel differences across rolling OS updates while still enforcing CPU compatibility:

```bash
# Inspect hardware compatibility groups
cubeopscli node groups

# Bind same-CPU nodes into one machine type
cubeopscli machine-type create intel-prod-pool \
  --display-name "Intel Production Pool" \
  --nodes node-1,node-2,node-3
```

2. **Configure auto-pause/resume and optional probes**
   - Auto-restart on failure is enabled by default (`restartPolicy: "OnFailure"`): crashed or host-rebooted sandboxes recover automatically, and `node evacuate` can cold-rebuild them on permanent host loss. Add `livenessProbe` only if you need to detect application hangs.
   - Set `lifecycle: {"on_timeout": "pause", "auto_resume": true}`: snapshots idle sandboxes and wakes them transparently on demand (crossing to another compatible node if needed).

```python
from cubesandbox import Sandbox

sbx = Sandbox.create(
    template="<cubestor-template-id>",
    timeout=600,
    lifecycle={
        "on_timeout": "pause",
        "auto_resume": True,
    },
    # Auto-restart (OnFailure) is enabled by default; tune backoff or add a liveness probe as needed:
    # restartBackoff={"initialIntervalSecond": 10, "multiplier": 2, "maxIntervalSecond": 300, "maxRestarts": 5},
    # livenessProbe={"httpGet": {"path": "/health", "port": 8080}, "initialDelaySecond": 30, "periodSecond": 10, "failureThreshold": 3},
)

# Wait for shared-tier sync before planned node maintenance or cross-node resume
sbx.pause()
info = sbx.wait_pause_remote_ready(timeout=300)
assert info.is_pause_remote_ready
```

---

## 3. Expected Behavior & Common Pitfalls

### 3.1 What Happens During Failures or Maintenance?

| Scenario | Sandbox State & Data | Network Connections | How It Recovers |
| --- | --- | --- | --- |
| **Single `cube-proxy` dies or rolls** | **Unaffected** | Active long-lived streams (WS/SSE/gRPC) on that replica drop | Clients reconnect to healthy replicas via LB; new requests are unaffected |
| **Bare-metal `Cubelet` restarts** (host stays up) | **Running VMs stay alive**; paused VMs stay intact | **Existing connections stay up** | `Cubelet` reattaches running shims and disks; APIs pause briefly during restart |
| **K8s `cube-node` Pod recreates** | Memory and disk kept via `pause-resume` | **Active connections drop**; clients reconnect | Operator isolates → pauses → recreates Pod → resumes → unisolates; new IP syncs to `cube-proxy` |
| **`cubestord` crashes or upgrades** | **`nvme` / `ublk`: VMs stay alive**. `nbd`: VMs fail | Brief I/O pause under `nvme` / `ublk` | Kernel `nvme-tcp` reconnects automatically; `ublk` recovers via `USER_RECOVERY`; with `nbd`, drain node first |
| **`cube-juicefs` FUSE restarts** | Active `jfs` VMs fail with I/O errors | Connections drop | On K8s, Operator pauses and uploads before replacing Pod; on bare metal, drain first |
| **`cube-egress` restarts** | VMs stay alive | **Active outbound TCP connections drop** | Reloads policies automatically; new outbound connections succeed |
| **Compute host loses power / reboots** | Memory lost; persistent disk & paused state kept | All connections drop | On boot, `OnFailure`/`Always` sandboxes **cold-restart locally** (same ID & disk) and routes refresh; paused sandboxes stay resumable |
| **Compute host permanently fails** | Marked `(down)` after 15s and skipped for scheduling; **never auto-evacuated** | All connections drop | Once host is powered off/fenced, run `mark-down` + `evacuate`: eligible shared-storage VMs **cold-rebuild** on healthy nodes (same ID; no CPU/kernel gate); synced paused VMs warm-resume directly |

### 3.2 Runbook: Handling a Permanently Down Node

To prevent split-brain writes to shared storage, cross-node evacuation is **always operator-triggered** (see [Node Operations · Handle a down node](../node-operations.md#handle-a-down-node)):

```bash
# 1. Mark the host down (stops scheduling; does not dial the host)
cubeopscli node mark-down <failed-node-id>

# 2. Preview which sandboxes will cold-rebuild vs. be skipped
cubeopscli node evacuate <failed-node-id> --dry-run

# 3. Confirm the host is powered off or completely network-fenced, then evacuate (idempotent)
cubeopscli node evacuate <failed-node-id> --confirm-host-down

# 4. Clean up skipped sandboxes (local xfs, restartPolicy=Never, host-mount)
cubeopscli node destroy-sandboxes <failed-node-id>

# 5. If repaired, restore scheduling; otherwise remove with `node rm --force`
cubeopscli node recover <failed-node-id>
cubeopscli node unisolate <failed-node-id>
```

### 3.3 Common Pitfalls

1. **Running `evacuate` before the dead host is fenced (split-brain risk)**
   If the host is only partitioned and still writing to shared storage, `--confirm-host-down` can corrupt sandbox data. **Always power off or hard-fence the host first.**

2. **Cross-node resume fails right after `pause()` (`remote_status: inprogress`)**
   `pause()` and `create_snapshot()` return as soon as the local write finishes; uploading to shared storage runs asynchronously. Call `wait_pause_remote_ready()` before switching nodes, or set `uploadPolicy: upload` for K8s upgrades.

3. **Warm resume rejected as incompatible**
   Cross-node warm resume requires matching CPUs and (without a `machine-type`) matching host kernel versions. After host kernel updates, run `cubeopscli node groups` and bind same-CPU nodes into a `machine-type`. (`evacuate` is a cold boot and does not require CPU/kernel equality.)

4. **Volume rules across nodes**
   - **`host-mount`**: bound to one host; **supports neither cross-node resume nor `evacuate`**.
   - **Plugin Volumes (S3 / COS / NFS)**: supported across nodes, but ensure every compute node has identical plugin drivers and storage permissions.

5. **Never use `kubectl drain` or `--force` Pod deletes on K8s compute nodes**
   `kubectl drain` is blocked by the Operator's PDB; retire nodes with `cubeopscli node isolate` and label removal. Never pass `--force --grace-period=0` when deleting a compute Pod — it skips `pause-resume` and loses state.

6. **Never upgrade active bare-metal nodes with `install-compute.sh --mode=upgrade` in place**
   The script restarts `cube-egress` and `juicefs`, cutting live traffic. Always `cubeopscli node isolate`, wait at least **60 seconds** for in-flight scheduling to finish, drain sandboxes, then upgrade.

7. **`HTTP 409` on resume or `HTTP 503` on concurrent calls**
   - **`409`**: origin node is out of quota and no compatible node has capacity (local `xfs` can only resume on its origin node).
   - **`503` (`Retry-After: 2`)**: the sandbox is busy pausing/resuming; retry with backoff.

8. **Cubestor `EDQUOT` or high-density `EMFILE` errors**
   - `EDQUOT` with free disk remaining means the `localQuota` XFS project quota was hit — raise `localQuota` or run `cubestorcli reclaim --level 2`.

---

## Related Documentation

- [Control Plane High Availability](./control-plane.md)
- [Cross-Node Migration Overview](../cross-node-snapshot/requirements.md)
- [Cubestor Service](../cross-node-snapshot/cubestor.md)
- [Node Operations (Down-Node Recovery & Machine Types)](../node-operations.md)
- [Sandbox Lifecycle (Auto-Pause, Resume & Auto-Restart)](../lifecycle.md)
- [Kubernetes Upgrade (Batched Blue-Green & Upload Policy)](../kubernetes/upgrade.md)
