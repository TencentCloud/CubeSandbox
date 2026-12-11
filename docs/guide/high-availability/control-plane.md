---
title: Control Plane High Availability
lang: en-US
---

# Control Plane High Availability

This guide explains how to make the CubeSandbox control plane highly available: the architecture, production settings, expected failover behavior, and common pitfalls.

The core design is straightforward: **keep every control-plane service stateless with multiple replicas, and move all persistent state to external HA storage.**

::: tip Key Takeaways (v0.9.0+)
- **Stateless services are multi-replica by default**: fresh Helm installs run control-plane services with `replicas: 2` and store template artifacts in S3 (`s3Backed: true`).
- **Built-in storage is still single-node**: the bundled MySQL, Redis, and MinIO are single-replica StatefulSets for evaluation only. **Production HA requires external HA replacements.**
- **Recommended topologies**: use **Full Kubernetes** or **[Hybrid Deployment](../hybrid-deploy.md)** (K8s control plane + bare-metal/VM compute nodes). One-Click installs use a single control node and are best for testing or small setups.
:::

---

## 1. HA Architecture

### 1.1 Overall Topology

Spread control-plane Pods across at least **3 dedicated Kubernetes control-plane nodes** (ideally across hosts or availability zones), backed by external HA database, Redis, and object storage:

![CubeSandbox Control Plane HA Architecture](../../assets/ha-control-plane-arch.svg)

### 1.2 How Each Component Stays Highly Available

| Component | Recommended Replicas | Stateless Requirement | How Multi-Replica Coordination Works |
| --- | --- | --- | --- |
| `cube-api` | `≥ 2` | Stateless out of the box | Talks directly to DB and `cube-master`; scales horizontally |
| `cube-webui` | `≥ 2` | Stateless out of the box | Static Nginx reverse-proxying to `cube-ops` |
| `cube-master` | `≥ 2` | S3 artifact store enabled & local PVC off (or RWX volume) | State lives in DB/Redis; Redis locks serialize per-sandbox ops; route updates broadcast to peer replicas and all `cube-proxy` instances |
| `cube-templatecenter` | `≥ 2` | S3 artifact store enabled + per-Pod ephemeral scratch disk (50Gi default) | DB locks deduplicate concurrent builds; a 10m background reconciler cleans up jobs interrupted by Pod restarts |
| `cube-ops` | `≥ 2` | S3 warehouse backend (default); FS mode needs RWX PVC | Writes node heartbeats to DB and syncs live IPs to Redis; DB leases prevent concurrent import conflicts |
| `cube-node-operator` | `2` (K8s compute only) | State stored on K8s StatefulSet annotations | Active/Standby via K8s Lease (15s failover); traffic routes strictly to the active leader |
| `cubemastercli` | `1` | Admin CLI Pod | Used only for `kubectl exec`; serves no user traffic |

### 1.3 External HA Dependencies (Required for Production)

Once control-plane services are stateless, availability hinges on three external systems:

1. **HA Database (MySQL 8.0+ / PostgreSQL)**
   Stores templates, sandbox metadata, nodes, and quotas. Use managed primary-standby, MGR, or Patroni. Setting `mysql.host` or `postgres.host` automatically disables the bundled single-replica MySQL.
2. **HA Redis**
   Stores sandbox routes, live node IPs, distributed locks, and the `cube-proxy` registry. Three external HA modes are supported:
   - **Managed HA single endpoint** (`redis.host`);
   - **External Redis Sentinel** (`redis.masterName` + `redis.sentinelNodes`);
   - **Native Redis Cluster** (`redis.clusterNodes`, requires `db: 0`; see [Redis Cluster Deployment and Migration](../redis-cluster.md)).
3. **HA Object Storage (S3 / COS / External HA MinIO)**
   Stores template artifacts, CubeOps packages, and S3 Volumes. Disable built-in MinIO (`minio.enabled: false`). In hybrid deployments, external compute nodes cannot reach in-cluster MinIO, so shared external S3/COS is mandatory.

### 1.4 Compute Node Connectivity

- **Full Kubernetes**: compute nodes connect via in-cluster `ClusterIP` Services load-balanced across all Ready replicas.
- **Hybrid (bare-metal / VM)**: expose `cube-master:8089` and `cube-ops:3010` behind an **HA internal LoadBalancer**. The compute reporting client also accepts comma-separated endpoints and fails over automatically on network errors.

---

## 2. Production Configuration

### 2.1 Prerequisites

1. **Provision at least 3 control-plane nodes** (`>= 4C8G` each) and label them (optionally add a taint to keep other workloads off):

```bash
for node in control-01 control-02 control-03; do
  kubectl label nodes "$node" cube.tencent.com/cube-control=true --overwrite
  # Optional: keep unrelated workloads off control-plane nodes
  kubectl taint nodes "$node" cube.tencent.com/control=true:NoSchedule --overwrite
done
```

2. **Sync clocks**: run `chrony` / `ntpd` across all control-plane and compute nodes so clock skew stays **well under 15 seconds** (the node heartbeat timeout).
3. **Verify network access**: ensure all control-plane nodes (and compute nodes pulling templates) can reach external DB, Redis, and S3/COS.

### 2.2 Helm HA Configuration (Recommended: External S3 + Multi-Replica)

Merge the following into your `values.yaml`:

```yaml
# --- 1. External HA Database (setting host disables built-in single-replica MySQL) ---
database:
  driver: mysql                   # Use postgres and configure postgres.* for PostgreSQL
mysql:
  host: "<ha-mysql-vip-or-fqdn>"
  port: 3306
  database: "cube_mvp"
  user: "cube"
  password: "<strong-mysql-password>"

# External HA PostgreSQL example:
# postgres:
#   host: "<ha-pg-vip-or-fqdn>"
#   port: 5432
#   database: "cube_mvp"
#   user: "cube"
#   password: "<strong-pg-password>"

# --- 2. External HA Redis (pick one mode; disables built-in single-replica Redis) ---
redis:
  # Option A: Managed HA Redis single endpoint (use FQDN or IP)
  host: "<ha-redis-vip-or-fqdn>"
  port: 6379
  password: "<strong-redis-password>"
  db: 0

  # Option B: External Redis Sentinel (leave host empty)
  # host: ""
  # masterName: "mymaster"
  # sentinelNodes: "10.0.0.11:26379,10.0.0.12:26379,10.0.0.13:26379"
  # sentinelPassword: ""

  # Option C: External native Redis Cluster (leave host & masterName empty; db must be 0)
  # host: ""
  # clusterNodes: "10.0.0.21:6379,10.0.0.22:6379,10.0.0.23:6379"
  # db: 0

# --- 3. External HA Object Storage (disable built-in single-replica MinIO) ---
minio:
  enabled: false

volumeS3:
  endpoint: "https://<ha-s3-or-cos-endpoint>"
  accessKeyId: "<s3-access-key>"
  secretAccessKey: "<s3-secret-key>"
  bucket: "cube-volumes"
  region: "ap-guangzhou"
  # Uncomment for path-style S3 or external HA MinIO
  # extraOpts: "-ouse_path_request_style"

# --- 4. Multi-Replica Control Plane ---
controlPlane:
  enabled: true
  deploymentStrategy:
    type: RollingUpdate
    rollingUpdate:
      maxUnavailable: 0
      maxSurge: 1

  artifactStore:
    s3Backed: true                # Store templates in S3 so Master & TC scale across nodes
    # Set to "virtual" for COS/OBS endpoints requiring virtual-hosted style
    s3AddressingStyle: ""         # "", "auto", "path", or "virtual"

  master:
    replicas: 2                   # Recommended 2-3
    persistence:
      enabled: false              # Must be false when s3Backed=true

  templateCenter:
    replicas: 2                   # Recommended >= 2
    colocateWithMaster: false
    scratch:
      enabled: true               # Per-Pod ephemeral disk, cleaned up when Pod exits
      size: 50Gi                  # Must exceed max unpacked base image + writable layer
      storageClassName: ""        # Prefer WaitForFirstConsumer SC on multi-AZ cloud K8s

  api:
    replicas: 2                   # Recommended 2-3
    sandboxDomain: "sandbox.example.com"

cubeOps:
  enabled: true
  replicas: 2
  s3:
    bucket: "cube-ops"            # Reuses volumeS3 endpoint/credentials with its own bucket
    addressingStyle: ""           # Set to "virtual" alongside artifactStore if required

webui:
  enabled: true
  replicas: 2

# Full K8s compute mode (cubeNode.enabled=true) only: Active/Standby Operator
nodeRollout:
  operator:
    replicas: 2
```

::: details No external S3? Use ReadWriteMany shared storage instead
If external S3/COS is unavailable but you have a `ReadWriteMany` filesystem (such as CFS or NFS), multi-replica control plane still works:

```yaml
minio:
  enabled: false

controlPlane:
  artifactStore:
    backend: fs
    s3Backed: false               # Must be false in fs mode
  master:
    replicas: 2
    persistence:
      enabled: true
      storageClassName: "<rwx-storage-class>"
      accessModes:
        - ReadWriteMany
  templateCenter:
    replicas: 2
    colocateWithMaster: false

cubeOps:
  replicas: 2
  store:
    backend: fs
    fs:
      publicURL: "http://<compute-reachable-cubeops-addr>:3010"
      signingKey: ""              # Auto-generated in a shared Secret when empty
      persistence:
        enabled: true
        storageClassName: "<rwx-storage-class>"
        accessModes:
          - ReadWriteMany
```

Note: In `fs` mode, Helm blocks `replicas > 1` with a `ReadWriteOnce` PVC so the second replica never gets stuck `Pending`.
:::

### 2.3 Production Hardening: Keep Replicas on Separate Hosts

Right now, `placement.controlPlane` only sets `nodeSelector` and `tolerations` — it **does not add `topologySpreadConstraints` or `PodDisruptionBudget` (PDB) automatically**. After node restarts, multiple replicas can still land on the same host.

For production, add two safeguards:
1. **Create a PDB per core control-plane Deployment** so node maintenance never evicts all replicas at once:

```yaml
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: cube-control-plane-pdb
  namespace: cube-system
spec:
  minAvailable: 1
  selector:
    matchLabels:
      app.kubernetes.io/instance: cube
      app.kubernetes.io/component: master
# Repeat with minAvailable: 1 for api, ops, templatecenter, and cube-node-operator
```

2. **Add cross-node / cross-zone spreading** (`topologySpreadConstraints` on `kubernetes.io/hostname` or `topology.kubernetes.io/zone`) via a Helm `--post-renderer` (such as Kustomize).

### 2.4 Upgrading from Legacy Local PVC to HA S3 Mode

If an existing cluster stored templates on a local PVC (`master.persistence.enabled: true`), upgrading directly to v0.9.0's S3 default is blocked by Helm so old templates are not silently lost.

To switch cleanly:
1. Verify external S3/COS connectivity and ensure legacy templates are migrated or ready to rebuild.
2. Run the upgrade with `storageMigrationAck=true`:

```bash
helm upgrade cube ./deploy/kubernetes/chart \
  -n cube-system \
  -f ha-control-plane-values.yaml \
  --set controlPlane.artifactStore.storageMigrationAck=true \
  --wait --timeout 30m
```

3. Remove `storageMigrationAck` afterward and verify all replicas are `Running` on separate nodes.

### 2.5 Post-Deployment Check

```bash
# 1. Confirm >= 2 replicas per service across distinct control-plane nodes
kubectl get pods -n cube-system -o wide \
  -l 'app.kubernetes.io/component in (master,templatecenter,api,ops,webui,cube-node-operator)'

# 2. Confirm cube-node-operator elected one leader (full K8s compute only)
kubectl get pods -n cube-system \
  -l app.kubernetes.io/component=cube-node-operator \
  -L cube.tencent.com/operator-leader

# 3. Confirm bundled single-replica MySQL / Redis / MinIO are gone (should be empty)
kubectl get statefulset -n cube-system \
  -l 'app.kubernetes.io/component in (mysql,redis,minio)'

# 4. Run Helm health tests
helm test cube -n cube-system --timeout 10m --logs
```

---

## 3. Expected Behavior & Common Pitfalls

### 3.1 What Happens During Failures?

| Failure | Running Sandboxes | Control-Plane API / Ops | Recovery & Expected RTO |
| --- | --- | --- | --- |
| **Single `master` / `api` / `ops` / `webui` Pod dies** | **Unaffected** | In-flight requests on that Pod fail; retry succeeds | Seconds-level failover (10s readiness probe) |
| **Single `templatecenter` Pod dies mid-build** | **Unaffected** | **Builds running on that Pod fail**; peer replicas keep taking new builds | New builds route immediately; stalled jobs are marked `FAILED` by the reconciler so clients can retry |
| **`cube-node-operator` leader dies** | **Unaffected** | Node upgrade callbacks briefly get `503` and retry | Standby takes leadership after 15s Lease expiry and resumes pending rollouts |
| **External Redis primary switch** | Cached proxy traffic continues | Brief errors on create/pause/resume during switchover | Services refresh topology and retry once; transport drops return to callers for retry |
| **External DB failover / blip** | **Unaffected** (running sandboxes do not query DB) | DB-backed APIs briefly fail | Connection pools reconnect automatically once DB is back |
| **External S3 / COS brief outage** | Unaffected unless using S3 Volumes | Template builds/downloads, warehouse, and S3 Volumes fail | Retry once S3 recovers; node template downloads support resume |

### 3.2 Common Pitfalls

1. **Avoid cross-node Resume while `CubeMaster` is mid-upgrade**
   Mixed old/new replicas during a rolling upgrade can leave stale routes in older replicas. Wait for all `cube-master` Pods to finish upgrading first. If rolling back, **roll back `cube-proxy` before `cube-master`** (see [Node Operations](../node-operations.md#how-control-plane-and-data-plane-track-ip-changes)).

2. **Nodes flapping between healthy and `(down)`**
   Usually caused by clock drift. The heartbeat window is only **15 seconds** — verify NTP/Chrony sync across all control-plane and compute nodes.

3. **PostgreSQL `SQLSTATE 0A000` when upgrading from `<= v0.8.0`**
   `ADD COLUMN` migrations can break cached statements on old connections. Drain and stop old control-plane replicas reading affected tables before running the migration (see [Kubernetes Upgrade](../kubernetes/upgrade.md#database-and-version-migration-notes)).

4. **Three limits of native Redis Cluster**
   Requires `db: 0`; supports IPv4 + password only (no TLS or ACL usernames); control-plane Pods and `cube-proxy` must reach **every advertised Cluster node IP directly** rather than through a single LB (see [Redis Cluster Deployment and Migration](../redis-cluster.md)).

5. **`CubeTemplateCenter` out of disk or stuck mounting scratch PVC**
   Increase `scratch.size` (default 50Gi) when building very large images. On multi-AZ cloud Kubernetes, bind `scratch.storageClassName` to a `WaitForFirstConsumer` StorageClass so the disk and Pod land in the same zone.

6. **COS / OBS addressing style & `volumeS3.existingSecret`**
   - Set both `controlPlane.artifactStore.s3AddressingStyle` and `cubeOps.s3.addressingStyle` to `"virtual"` when required by COS/OBS.
   - When using `volumeS3.existingSecret`, Helm cannot extract keys for `master` and `templatecenter` automatically — also set `CUBE_S3_ENDPOINT` / `BUCKET` / `ACCESS_KEY_ID` / `SECRET_ACCESS_KEY` in `global.env`.

7. **Slow route refreshes after editing `cubeProxy.adminToken` manually**
   Changing the token via Helm rolls both `cube-master` and `cube-proxy` automatically. If you edit the Secret manually, restart both Deployments — otherwise cache purges return `403` and stale routes linger up to 65 seconds.

---

## Related Documentation

- [Data Plane High Availability](./data-plane.md)
- [Hybrid Deployment (K8s Control Plane + Bare-Metal / VM Data Plane)](../hybrid-deploy.md)
- [Kubernetes Architecture](../kubernetes/architecture.md)
- [Kubernetes Upgrade](../kubernetes/upgrade.md)
- [Redis Cluster Deployment and Migration](../redis-cluster.md)
