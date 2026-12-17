# CubeSandbox Kubernetes/TKE Helm Chart

This chart delivers CubeSandbox on Kubernetes/TKE as chart-managed resources. See [Lifecycle prerequisites](#lifecycle-prerequisites) before upgrading from releases with `cube-lifecycle-manager`.

Current compute-plane shape (per compute node):

- **`cube-node` (Big Pod)**: one operator-managed StatefulSet per compute node. Pod networking is the default; `pause-resume` also supports host networking. Existing DaemonSet releases must drain before migrating.
- **`cube-node-installer`**: per-node StatefulSet that stages shim / kernel / guest into the host toolbox tree.
- **`cube-node-bootstrap`**: per-node StatefulSet that runs `wait-pvm-host` + `cube-node-init`, then writes `node-prep-ready`.
- **`cube-cubestor`**: per-node StatefulSet (enabled by default).
- **`cube-juicefs` and `node-otelcol`**: optional per-node StatefulSets. `component-otelcol` stays a DaemonSet.
- **`cube-node-pvm`**: per-node StatefulSet scheduled only via `placement.pvm` (`allow-pvm-bootstrap`); installs PVM host kernel and writes fingerprint `pvm-host-ready`. Non-PVM compute nodes never pull this image.

Control-plane vs compute scheduling uses `placement.controlPlane` and `placement.compute`. PVM host install uses `placement.pvm`. MySQL schema migration is embedded in CubeMaster. Control-plane and runtime components use separate images.

## Directory

```text
deploy/kubernetes/chart/
  Chart.yaml
  values.yaml
  templates/
```

## Documentation

Official docs (source of truth; do not keep a parallel copy under this chart):

- [Kubernetes Deployment](https://cubesandbox.com/guide/kubernetes/) — overview and install order
- [Helm Install](https://cubesandbox.com/guide/kubernetes/install) — prerequisites through `helm test`
- [Architecture](https://cubesandbox.com/guide/kubernetes/architecture) — component layering, compute StatefulSets, DNS / Proxy / Egress, compute-only mode
- [Upgrade](https://cubesandbox.com/guide/kubernetes/upgrade) — control plane can roll; compute upgrades recreate the Big Pod
- [FAQ](https://cubesandbox.com/guide/kubernetes/faq) — common install and runtime issues
- Chinese: [https://cubesandbox.com/zh/guide/kubernetes/](https://cubesandbox.com/zh/guide/kubernetes/)

## Sandbox observability

Observability is disabled by default. Add
`--set observability.enabled=true` to the normal Helm install or upgrade to
deploy the compute-node Collector (`node-otelcol`), `component-otelcol`
DaemonSet, Prometheus, and Grafana (metrics are on by default). Log collection
and the bundled log backend remain opt-in: add
`--set observability.logs.enabled=true` to also deploy Loki (default) or set
`observability.logs.backend=elasticsearch` to use Elasticsearch instead.
**Upgrading from earlier releases:** `observability.logs.enabled` now defaults
to `false`; existing releases that use bundled Loki/Elasticsearch or log
collection must pass `--set observability.logs.enabled=true` when upgrading.
Leaving it at `false` removes the Loki/Elasticsearch Deployment and Collector
log pipelines, and PVCs created by earlier chart versions do not yet carry
`helm.sh/resource-policy: keep` (only newly rendered PVCs do), so annotate
existing PVCs or upgrade once with `observability.logs.enabled=true` before
turning logs off.

The compute-node Collector reads Cubelet sandbox CPU/memory/count metrics,
Cubelet `/v1/metrics`, host metrics (`hostmetrics`), OTel Collector self-metrics,
and (when `observability.logs.enabled=true`) sandbox `stdout`/`stderr` logs. The
`component-otelcol` DaemonSet runs on control-plane nodes
(`placement.controlPlane`) and scrapes component `/metrics` from
`observability.metrics.components.targets` (on by default: CubeMaster `:8089`,
CubeTemplateCenter `:8090`, CubeAPI `:13000`, CubeOps `:3010`, plus CubeProxy
when `cubeProxy.metrics` is enabled on a non-loopback listen). `node-otelcol`
also scrapes node-local CubeEgress (`127.0.0.1:9091`, when
`cubeNode.hostNetwork=true`) and, when Cubestor is
enabled, Cubestor (`127.0.0.1:19092`). Setting both `observability.logs.enabled=true` and
`observability.logs.components.enabled=true` adds component logs:
`component-otelcol` tails allowlisted control-plane containers under
`/var/log/pods`, and `node-otelcol` tails the
Cubelet container and node-side component log files (`cubelet`, `cube-egress`,
`cubestord`, `CubeShim`, `CubeVmm`, `cubecow`, `rcow`, `template`), all mounted
read-only. Control-plane components emit business logs to `stdout`/`stderr` by
default (`controlPlane.logs.console.enabled=true`; set to `false` to restore
local file logging). Collector
and backend Pods carry readiness/liveness probes. The chart also generates a random Grafana admin password in a
release-scoped Secret unless `observability.backend.grafana.existingSecret` is
set. See `observability` in [values.yaml](values.yaml) for endpoints,
credentials, persistence, and retention settings. Backend and Collector details
are documented in the
[observability guide](../../../docs/guide/observability.md).

## Architecture

See the [Architecture](https://cubesandbox.com/guide/kubernetes/architecture) guide for component layering, core and optional compute StatefulSets, DNS/Proxy/Egress flows, and external control plane / compute-only mode.

## Image responsibilities

| Image | Role |
|---|---|
| `cube-pvm-host-bootstrap` | **cube-node-pvm** init. Installs/configures PVM host kernel and may reboot the node. |
| `cube-node-init` | Bootstrap workload: `wait-pvm-host` + `cube-node-init`. Loads KVM, prepares host paths, validates `/dev/kvm` and XFS. |
| `cube-wait-node-prep` | Big Pod `wait-node-prep` initContainer (poll `node-prep-ready` then exit), bootstrap write-ready, and PVM hold container. |
| `cube-shim` / `cube-kernel` / `cube-guest` / `cube-agent` | Installer containers; stage artifacts into `/usr/local/services/cubetoolbox` (`cube-image/`, `cube-agent/cube-agent.ext4`, …). |
| `cubelet` | Big Pod runtime container (self-stage then run; includes embedded network runtime and CubeVS tools). |
| `cube-master` | Control-plane master; embedded schema migrations. |
| `cube-api` | External E2B-compatible HTTP API. |
| `cube-ops` | Ops/admin backend (JWT) + WebUI SDK proxy to CubeMaster. |
| `cubemastercli` | Operational CLI for exec-based ops. |
| `cube-proxy` | Data-plane proxy (control-plane placement when enabled). |
| `cube-egress` / `cube-egress-net` | Transparent outbound proxy + host TPROXY helper (Big Pod sidecars). |
| `cube-webui` | WebUI static assets and OpenResty. |
| `cube-observability` | Grafana OSS image plus CubeSandbox dashboards; build with `deploy/kubernetes/images/build-cube-images.sh cube-observability` and set `observability.backend.grafana.image`. |

## Node selection

The chart separates placement into dedicated control-plane nodes and compute
nodes. Control-plane Deployments, StatefulSets, and `cube-proxy` use
`placement.controlPlane`; `cube-node` / installer / bootstrap use
`placement.compute`. PVM host install (`cube-node-pvm`) uses `placement.pvm`
and requires `cube.tencent.com/allow-pvm-bootstrap=true` so non-PVM compute
nodes never pull the heavy PVM bootstrap image. In-cluster `*.cube.app` is
wired automatically when CubeProxy is enabled: the chart patches cluster
CoreDNS so the domain rewrites to the CubeProxy Service.

The chart refuses to render host-mutating compute components without
`placement.compute.nodeSelector`. When `bootstrap.pvmHostKernel.enabled=true`,
`placement.pvm.nodeSelector` must include `allow-pvm-bootstrap`, and that key
must **not** appear under `placement.compute`.

Default placement values:

```yaml
global:
  timezone: Asia/Shanghai
  # Non-default cluster DNS domain (empty falls back to cluster.local).
  clusterDomain: ""
  # Optional private-registry host: rewrites the official Cube TCR host
  # on Cube-owned images; other repositories are left as declared.
  imageRegistry: ""

# StorageClass — off by default so PVCs use the cluster's default
# StorageClass. Set create=true + provide provisioner to have the chart
# manage its own SC. See values-tke.yaml for the TKE CBS preset.
storageClass:
  create: false
  name: ""
  provisioner: ""
  volumeBindingMode: WaitForFirstConsumer

placement:
  controlPlane:
    nodeSelector:
      cube.tencent.com/cube-control: "true"
    tolerations:
      - key: cube.tencent.com/control
        operator: Equal
        value: "true"
        effect: NoSchedule

  compute:
    nodeSelector:
      cube.tencent.com/cube-node: "true"
    tolerations:
      - key: cube.tencent.com/compute
        operator: Equal
        value: "true"
        effect: NoSchedule

  pvm:
    nodeSelector:
      cube.tencent.com/cube-node: "true"
      cube.tencent.com/allow-pvm-bootstrap: "true"
    tolerations:
      - key: cube.tencent.com/compute
        operator: Equal
        value: "true"
        effect: NoSchedule
```

Recommended labels:

```bash
kubectl label node <control-node>   cube.tencent.com/cube-control=true   --overwrite

kubectl taint node <control-node>   cube.tencent.com/control=true:NoSchedule   --overwrite

kubectl label node <compute-node>   cube.tencent.com/cube-node=true   --overwrite

kubectl taint node <compute-node>   cube.tencent.com/compute=true:NoSchedule   --overwrite

# Nodes that should install the PVM host kernel (apply both labels together):
kubectl label node <pvm-compute-node> \
  cube.tencent.com/cube-node=true \
  cube.tencent.com/allow-pvm-bootstrap=true \
  --overwrite
# For intentional PVM host kernel/bootArgs upgrades,
# see https://cubesandbox.com/guide/kubernetes/upgrade (value=maintenance).
```

The chart does not label nodes or apply role taints; prepare those before install. The PVM startup-gate taint is written by the preflight Hook when the node is not fingerprint-ready.
All chart-managed Cube containers and init containers receive `TZ` from
`global.timezone`.

## Cubelet data path

`bootstrap.nodeInit.dataCubelet.loopback.enabled` defaults to `true` so the
chart can create and mount a loopback XFS image for `/data/cubelet` during
bootstrap. Production environments that pre-provision `/data/cubelet` as XFS
can set it to `false`.

## Cube Node one-click parity

`cube-node` mirrors the one-click runtime layout:

- runtime tools are available through `/usr/local/bin/containerd-shim-cube-rs`, `/usr/local/bin/cube-runtime`, `/usr/local/bin/cubecli`, and `/usr/local/bin/cubevsmapdump`;
- `cubeNode.network.autoDetectEthName=true` detects the primary NIC of the Big Pod and sets Cubelet `eth_name`.
- To use the node IP, set `cubeNode.hostNetwork: true` with `pause-resume`. Switching an existing release requires [draining and retiring the old workloads](../../../docs/guide/kubernetes/upgrade.md#switching-the-big-pod-network-mode).
- `hostPaths.devShm` (default `/dev/shm`) is mounted at cubelet's `/dev/shm`. That host per-boot tmpfs holds network recovery state (`/dev/shm/cubelet/network-runtime/state`), CubeVS policy snapshots, and ivshmem segments. It survives Pod recreation and is cleared on node reboot. The first upgrade that adds this mount recreates the Big Pod while the previous state is still in the old container's private tmpfs — drain before that upgrade.
- `cubeNode.network.cidr` patches Cubelet cubevs/sandbox CIDR (default `172.16.0.0/18`, chosen to avoid common cluster Service CIDR `192.168.0.0/16` while keeping a /18 pool). A Helm `pre-install`/`pre-upgrade` Hook fails fast when this range overlaps the cluster Service CIDR or existing ClusterIPs; set `cubeNode.network.cidrSkipConflictCheck=true` only if you accept that risk. On a cluster whose Service CIDR is `172.16.0.0/16` (e.g. TKE) layer the provider preset, such as `values-tke.yaml`.
- `cubeNode.network.mtu` patches Cubelet `mvm_mtu`, the MTU the sandbox tap is created with and, via `VIRTIO_NET_F_MTU`, the MTU the guest configures. It must not exceed the MTU of the interface the traffic leaves through — the CNI interface, which encapsulates below 1500 (Flannel VXLAN is 1450; Calico's documented IPIP default is 1480). A guest on a 1500 tap emits frames the CNI drops, and it cannot recover on its own, because inbound ICMP fragmentation-needed is not forwarded into it, so connections stall rather than fail. The default `auto` lowers `mvm_mtu` to the detected NIC's MTU and never raises it, so it is a no-op wherever the CNI interface is already >= the packaged value; set an integer in `1280`..`65535` to pin it, or `0` to keep the packaged Cubelet `config.toml` value.
- `cubeNode.hostNetworkChangeAck` is only for one-time migration from drained legacy DaemonSets, not ordinary StatefulSet upgrades.

The `cube-node` Pod defaults `kubectl exec` to its `cubelet` container, where `cubecli` uses the node-local Cubelet and containerd sockets. In a multi-node cluster, select the Pod scheduled on the compute node you want to inspect:

```bash
kubectl get pods -n cube-system \
  -l app.kubernetes.io/component=cube-node -o wide
kubectl exec -n cube-system <cube-node-pod> -- cubecli ls
```

### Guest kernel (bm vs PVM)

What actually decides the guest kernel on a node:

1. **Node decision** — bootstrap writes `effective-pvm` (`1` = PVM guest, `0` = bm). Nodes with `cube.tencent.com/allow-pvm-bootstrap=true` get `1` after the PVM host is ready; others get `0`.
2. **Keep what the node already runs** — if there is no `effective-pvm` yet, an upgrade keeps the previous guest kernel (so Chart defaults cannot silently flip a PVM node to bm).
3. **Chart default for first install** — `cubeNode.pvmGuestKernel.enabled` (default `true`) only matters when the node has no prior choice; it is the first-install intent, not a force switch.

To **turn off PVM on one node**: remove the `allow-pvm-bootstrap` label. Bootstrap then writes `effective-pvm=0` and the guest kernel switches to bm. Setting `pvmGuestKernel.enabled=false` alone does **not** override a node that already runs PVM.

`bootstrap.pvmHostKernel.enabled` (default `true`) installs/configures the **host** PVM kernel on labeled nodes (`cube-node-pvm`) and may reboot. Boot args default to `nopti pti=off` (`kvm_pvm` does not support host KPTI). `cube-node-init` fail-fast checks match one-click (memory, glibc, cgroup v2 cpu, cubecow, KVM, XFS, PVM consistency): it fails if `kvm_pvm` is loaded but PVM is off for that node, or if PVM is on but the host has not booted a PVM kernel.

Host kernel dev packages (`kernel-devel`, `kernel-headers`) are not installed by default. CubeSandbox does not need them; set `bootstrap.pvmHostKernel.package.installDevPackages=true` only when building out-of-tree host modules.

## Build and push images

```bash
PUSH=1 REGISTRY=cube-sandbox-int.tencentcloudcr.com/cube-sandbox IMAGE_TAG=v0.9.0 ./deploy/kubernetes/images/build-cube-images.sh
```

Cube-owned images default to `imagePullPolicy: IfNotPresent`. To pick up a
registry rebuild that reuses the same tag, change the tag, delete the local
image on the node, or override `pullPolicy: Always` for that image.

If the target registry requires authentication, create a Kubernetes
`kubernetes.io/dockerconfigjson` Secret in the release namespace and pass it to
the chart:

```yaml
imagePullSecrets:
  - name: <registry-pull-secret>
```

## Install

```bash
helm upgrade --install cube ./deploy/kubernetes/chart   -n cube-system   --create-namespace   -f <runtime-values.yaml>   --wait   --timeout 90m
```

> Do not store SSH passwords or node login credentials in this chart. Host mutation is performed through Kubernetes privileged Pods, not through SSH.

## Use third-party MySQL, PostgreSQL, or Redis

`database.driver` picks the control-plane database engine, and each engine keeps its own connection section. The section that does not match the driver is ignored, and no value is inferred across sections.

| Goal | Values |
| --- | --- |
| Built-in MySQL (default) | `database.driver: mysql`, `mysql.enabled: true`, `mysql.host: ""` |
| External MySQL | `database.driver: mysql`, `mysql.host: <addr>` (plus `mysql.port` / `user` / `password` / `database`) |
| External PostgreSQL | `database.driver: postgres`, `postgres.host: <addr>` (plus `postgres.port` / `user` / `password` / `database`) |

The chart installs the `cube-mysql` StatefulSet only when the driver is `mysql`, `mysql.enabled=true`, and `mysql.host` is empty. `mysql.rootPassword` is used only by that StatefulSet.

PostgreSQL is external-only: the chart never deploys it, so `postgres.host` is required. It then skips the built-in MySQL StatefulSet, writes `driver: postgres` into the CubeMaster config, and sets CubeOps/CubeAPI `DATABASE_URL` to a `postgresql://` URL sourced from the release Secret.

```yaml
database:
  driver: postgres
postgres:
  host: "10.0.0.10"
  port: 5432
  user: postgres
  password: "replace-me"
  database: cube_mvp
```

The chart installs the `cube-redis` StatefulSet only when `redis.enabled=true` and no external host, Sentinel master, or Cluster seeds are configured.
Set `redis.host` to use an existing Redis service; the chart will not install `cube-redis`.
CubeProxy registry heartbeats resolve Redis by hostname, so a redis Pod IP change self-heals.
Use an FQDN or IP literal: nginx's `resolver` does not apply search domains.

## S3 addressing for artifacts and warehouse

| Value | Consumer |
| --- | --- |
| `controlPlane.artifactStore.s3AddressingStyle` | CubeMaster and CubeTemplateCenter with `s3Backed=true` |
| `cubeOps.s3.addressingStyle` | CubeOps warehouse |

Both accept `auto`, `path`, and `virtual`, ignoring case and surrounding
whitespace. Leave the value empty to keep the existing path-style setting.
Helm checks the effective literal value after environment overrides. The
bundled MinIO guard covers literal styles and endpoints for CubeOps and for
the artifact store with `s3Backed=true`. Values supplied through `valueFrom`
are resolved at runtime. With `s3Backed=false`, a complete `CUBE_S3_*`
environment can still enable S3 in the artifact services, outside this Helm
guard. Bundled MinIO only supports `path`; `virtual` fails at render time.
`virtual` requires an external DNS endpoint that supports bucket subdomains.

## MinIO and the S3 volume plugin

`minio.*` only installs MinIO (image, port, root user/password, bucket, PVC).
`volumeS3.*` is the source of truth for the S3 volume plugin: `volume-s3.conf`
is always rendered from effective S3 fields, never from `minio.*` as a plugin
config source.

When `minio.enabled=true` (the default) and the operator left
`volumeS3.endpoint` / `existingSecret` empty, the chart **fills** those S3
fields from the chart MinIO (in-cluster endpoint, `rootUser` / generated
password, `bucket`, path-style s3fs options) — same model as one-click
`CUBE_S3_*` after local MinIO. Leave `minio.rootPassword` empty to generate a
password on first install (reused from the existing Secret on upgrade).

To use an existing S3-compatible store, set `minio.enabled=false` and
`volumeS3.endpoint` (or `volumeS3.existingSecret`). Combining both fails render.

| Goal | Values |
| --- | --- |
| Built-in MinIO (default) | `minio.enabled: true`, leave `volumeS3.endpoint` empty |
| External S3 | `minio.enabled: false` plus `volumeS3.endpoint` / `accessKeyId` / `secretAccessKey` / `bucket` |
| Existing Secret | `minio.enabled: false` plus `volumeS3.existingSecret: <secret with key volume-s3.conf>` |
| Dynamic S3 `cred_ref` files | `volumeS3.credentialsExistingSecret: <secret with <cred_ref>.conf keys>` (mounted read-only at `/etc/cube/s3-credentials` on CubeMaster and Cubelet) |
| No S3 backend | `minio.enabled: false` and leave `volumeS3.endpoint` empty |

> When `minio.enabled: false`, also configure `cubeCubestor.storage.bucket` (with credentials) or set `cubeCubestor.enabled: false`.

The Python SDK reads volume content (`Volume.read_file`, `list`, `get_info`)
straight from the store with URLs the plugin presigns for its endpoint. Chart
MinIO's endpoint is a cluster-internal name, so SDK clients outside the
cluster need the store exposed (for example through a NodePort or ingress)
and `volumeS3.contentEndpoint` set to that address; it is rendered as
`CONTENT_ENDPOINT` and works with chart MinIO or `volumeS3.endpoint`. With
`existingSecret`, add `CONTENT_ENDPOINT=` to the Secret's `volume-s3.conf`.

```yaml
# Point the S3 volume plugin at your own store (MinIO off):
minio:
  enabled: false
volumeS3:
  endpoint: "https://s3.example.com"
  accessKeyId: "AKIA..."
  secretAccessKey: "..."
  bucket: "cube-volumes"
  region: us-east-1
  extraOpts: "-ouse_path_request_style"   # path-style endpoints
```

When `minio.rootPassword` is set, it must be at least 8 characters (MinIO
requirement).

## JuiceFS volume plugin

Disabled by default. Before enabling it, format a JuiceFS file system (see
[`examples/volume/juicefs/README.md`](../../../examples/volume/juicefs/README.md))
and create a Secret holding the metadata engine password under key
`meta-password`:

```bash
kubectl -n cube-system create secret generic cube-volume-juicefs-meta \
  --from-literal=meta-password='<metadata-engine-password>'
```

Then enable it in Helm values (do not embed the password in `metaURL`):

```yaml
volumeJuicefs:
  enabled: true
  metaURL: "redis://metadata.example.com:6379/0"
  metaPasswordSecretName: cube-volume-juicefs-meta
  cacheSizeMB: 102400    # optional: local node read cache in MiB
  mountOpts: ""          # optional: extra `juicefs mount` flags, e.g. "--writeback"
  controller:
    replicas: 2
    networkPolicy:
      enabled: true      # restrict controller ingress to CubeMaster and CubeOps Pods
```

Notes:
- Updating `volumeJuicefs` values rolls the JuiceFS controller and compute-node Pods automatically. If you rotate the password Secret, restart those Pods manually for the new password to take effect.
- The controller runs unprivileged without FUSE; `cube-master` requires no extra privileges.
- `controller.networkPolicy` takes effect only on clusters whose CNI enforces `NetworkPolicy`.

## Private-CA registry trust (trustedCACerts)

If the image registries the TemplateCenter pod pulls from sit behind a
private CA, enable the feature and the pod trusts those registries in
addition to the public roots (Go's `SSL_CERT_DIR`; default-off renders
byte-identical to a release without it):

```yaml
trustedCACerts:
  enabled: true
  certs:
    - |
      -----BEGIN CERTIFICATE-----
      ...your CA PEM...
      -----END CERTIFICATE-----
```

- Multiple entries (and multi-cert chain files) are supported; each entry
  becomes a key in a chart-managed ConfigMap mounted at `/etc/cube/trusted-ca`.
- `certs` and `existingConfigMap` are mutually exclusive; with
  `existingConfigMap: <name>` the chart mounts your own ConfigMap (same
  namespace) instead of rendering one. Certificate blocks only — a pasted
  private key fails the render.
- Certificate changes (inline certs or `existingConfigMap` edits) take
  effect after the pods restart — inline certs roll automatically via a
  checksum annotation, `existingConfigMap` needs a manual restart.

## CubeMaster configuration

The `cube-master` image is built like CI from `CubeMaster/docker/Dockerfile` (repository-root context) and does not carry a Kubernetes-specific entrypoint or bundled `conf.yaml`.
The chart stores the One-click `CubeMaster/conf.yaml` at `deploy/kubernetes/chart/files/cube-master/conf.yaml`, renders MySQL/Redis values into it, creates a release-scoped Secret named `<release>-master-config`, and mounts it to `/usr/local/services/cubetoolbox/CubeMaster/conf.yaml` (same path as one-click); `CUBE_MASTER_CONFIG_PATH` points CubeMaster to that mounted file.

During the `CREATING_TEMPLATE` phase, the CubeMaster-to-Cubelet `AppSnapshot`
RPC defaults to a 300-second deadline. Increase
`controlPlane.master.appSnapshotTimeoutSeconds` for large templates or slow
networks/disks. Non-positive values fall back to 300 seconds.

CubeMaster artifact storage maps to `/data/CubeMaster/storage`, matching one-click.
The chart uses PVC-backed persistence by default so state can survive
rescheduling across dedicated control nodes:

```yaml
# Optional: pin stateful PVCs (including optional JuiceFS Redis) at once.
persistence:
  storageClassName: ""   # empty → cluster default SC

controlPlane:
  master:
    persistence:
      enabled: true
      hostPath: ""
      storageClassName: ""   # empty → persistence.storageClassName → cluster default
mysql:
  persistence:
    enabled: true
    hostPath: ""
    storageClassName: ""
redis:
  persistence:
    enabled: true
    hostPath: ""
    storageClassName: ""
minio:
  persistence:
    enabled: true
    hostPath: ""
    storageClassName: ""
```

Set `persistence.storageClassName` (or a component-level
`*.persistence.storageClassName`) to a specific class (e.g. `gp3` on EKS,
`premium-rwo` on GKE, `managed-csi` on AKS, `local-path`, or `cube-cbs-wffc`
via `values-tke.yaml`) if you need to pin PVCs. Empty falls back to the
cluster's default StorageClass, which works out of the box for most
self-hosted / EKS / GKE / AKS clusters. Use `hostPath` only for
single-node throwaway environments; multi-control-node deployments must
use PVCs or external MySQL / Redis / S3. `existingClaim` overrides both
`storageClassName` and `hostPath`. Warehouse blobs live in S3 (chart MinIO
by default); CubeOps unpack scratch is an `emptyDir`. `cubeOps.replicas`
may be greater than 1; the default strategy is RollingUpdate with
`maxUnavailable: 0`. If a previous release set `cubeOps.persistence`,
remove it — Helm fails render rather than silently dropping that key.

Do not confuse `storageClass.*` (whether the chart **creates** a
StorageClass) with `persistence.storageClassName` (which SC **name** PVCs
bind to).

Built-in MySQL and Redis use StatefulSet `volumeClaimTemplates` by default.
For a release named `cube`, the generated claims are owned by the StatefulSet
Pod, such as `mysql-data-cube-mysql-0` and `redis-data-cube-redis-0`.

### Tencent Cloud TKE preset

Layer `runtime-values.yaml` on top of `values-tke.yaml` to have the chart
provision a CBS-backed StorageClass named `cube-cbs-wffc` and pin every
PVC to it:

```bash
helm upgrade --install cube ./deploy/kubernetes/chart \
  -f deploy/kubernetes/chart/values-tke.yaml \
  -f runtime-values.yaml \
  -n cube-system --create-namespace
```

The preset uses `volumeBindingMode: WaitForFirstConsumer` so CBS disks
are provisioned in the same zone as the scheduled control-plane Pod on
multi-AZ TKE clusters. On non-TKE clusters do NOT include this file;
provide the cluster's own StorageClass name instead.

It also exposes CubeProxy as a `LoadBalancer` Service (CLB) with Ingress
disabled, and sets TKE CLB annotations for `pass-to-target` plus a
`CHANGE_ME_TKE_CLB_SECURITY_GROUP` sentinel on
`service.cloud.tencent.com/security-groups`. Helm fails render until you
override that value in runtime values (comma-separated for multiple SGs),
or set it to `""` if you manage CLB security groups outside Helm.

### China registry preset (`values-cn.yaml`)

Default Chart values pull Cube images from TCR **int**
(`cube-sandbox-int.tencentcloudcr.com`). Users in mainland China should layer
`values-cn.yaml` so component images, plus mirrored MySQL / Redis / MinIO / kubectl,
come from TCR **cn** (`cube-sandbox-cn.tencentcloudcr.com`):

```bash
helm upgrade --install cube ./deploy/kubernetes/chart \
  -f deploy/kubernetes/chart/values-cn.yaml \
  -f runtime-values.yaml \
  -n cube-system --create-namespace
```

`global.imageRegistry` (set by `values-cn.yaml`) only rewrites the official
Cube TCR hosts, so per-image overrides pointing at other hosts are left as
declared. On TKE in China, also combine with `values-tke.yaml` (StorageClass /
PVC / LoadBalancer only — it does not set `global.imageRegistry`).

## Database migration

The chart does not deliver a separate DB migration Job or image. CubeMaster and CubeOps share the `pkgs/cubedb` migrator and apply the embedded SQL under `pkgs/cubedb/migrate/migrations/{mysql,postgres}` at process startup.

- CubeMaster and CubeOps use the configured database endpoint, user, password, and database.
- The chart does not package or maintain SQL files under `files/`; do not add migration SQL copies to the chart.
- Applied versions are recorded in `goose_db_version`. Concurrent migration attempts are serialized by the cluster lock in `pkgs/cubedb`.
- There is no chart-managed SQL data seed, and the one-click single-node seed file `sql/002_seed_single_node.sql` is intentionally not rendered by the chart. Node registration must come from real Cube Node Pods selected by `placement.compute.nodeSelector`.
- When using a third-party database, set `mysql.host` or `postgres.host` (matching `database.driver`) and ensure the configured user can create/alter tables in that database.

## cubemastercli operational CLI

`cubemastercli.enabled=true` installs a chart-managed
`<release>-cubemastercli` Deployment. The image is built like CI from
`CubeMaster/docker/Dockerfile.cubemastercli` and contains the real
`cmd/cubemastercli` binary at `/usr/local/bin/cubemastercli`; it does not
provide a wrapper or fake `ctl` command. Interactive bash sessions may use a
bashrc helper that injects `--address` / `--port` from env; non-interactive
`kubectl exec` commands should still pass those flags explicitly.

The chart injects `CUBEMASTERCLI_ADDRESS` and `CUBEMASTERCLI_PORT` from the
current CubeMaster endpoint. Because upstream `cubemastercli` does not read
environment variables as flag defaults, commands should pass those values to
the real binary:

```bash
kubectl exec -n cube-system deploy/cube-cubemastercli -- cubemastercli --help
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubemastercli --address "$CUBEMASTERCLI_ADDRESS" --port "$CUBEMASTERCLI_PORT" cubebox list'
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubemastercli --address "$CUBEMASTERCLI_ADDRESS" --port "$CUBEMASTERCLI_PORT" template list'
```

The `cubemastercli` image is intentionally independent from `cube-master` and
`cube-node`. It contains CLI/operator tooling only; the runtime images do not
carry this operational entry point.

## cubeopscli operational CLI

The `cubeopscli` binary (from CubeOps, for node management: list/isolate/unisolate)
is bundled inside the `cubemastercli` image. There is no separate
`<release>-cubeopscli` Deployment — both CLIs live in the same
`<release>-cubemastercli` Pod.

When CubeOps is enabled (`cubeOps.enabled` or `externalControlPlane.enabled`),
the chart injects `CUBEOPSCLI_ADDRESS` and `CUBEOPSCLI_PORT` into the
cubemastercli Pod so both CLIs are usable via `kubectl exec`:

```bash
kubectl exec -n cube-system deploy/cube-cubemastercli -- cubeopscli --help
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" node list'
```

## Cube Proxy Node

`cube-proxy` is a Cube data-plane component. It is enabled by default to match one-click behavior and is installed, upgraded, and uninstalled with the Cube release as a control-plane Deployment.

The default TLS mode is `selfSigned`, matching the one-click mkcert-style test experience. Production environments should provide a real TLS certificate for CubeProxy. External clients reach `cubeProxy.domain` / `*.domain` through the chart Ingress (SSL passthrough; TLS still terminates in CubeProxy). The image reuses `CubeProxy/Dockerfile`; the chart does not override nginx with a Kubernetes-only configuration.

### Lifecycle prerequisites

CubeProxy sends cold-route wake requests to CubeMaster over the internal network (`CUBE_IDLE_MASTER_ADDR`), and Cubelet reports idle candidates over the same internal network like `/internal/v1/sandbox-status:batch`. Use matching API, Master, Proxy and Cubelet images and a trusted internal Master `host:port` without a scheme. Protect the endpoint and its transport from untrusted workloads. `cubeProxy.adminToken` is used by Master to invalidate Proxy route caches; by default the chart generates and persists it.

**Upgrading from an earlier release:** stop new lifecycle actions, drain accepted work, and reconcile sandbox policies and bindings. Suspend any automation that would recreate the old executor. Remove its Deployment with foreground propagation and wait until its ReplicaSets and Pods are gone. Scaling to zero alone is not sufficient. For example, inspect `kubectl -n cube-system get deploy,rs,pods -l app.kubernetes.io/instance=cube,app.kubernetes.io/component=lifecycle-manager` (substitute your release and namespace). A live Helm upgrade checks for all three kinds and refuses to proceed while any match; it does not delete them. The Helm user needs permission to list these resources in the release namespace. Offline `helm template` cannot inspect a cluster; use `helm upgrade --dry-run=server` for a live preflight. Do not roll back to an image that starts another executor.

Node-local idle detection tracks mapped TCP ingress on each compute node (same-node and cross-node Proxy requests, direct mapped ports, and hairpin traffic). Same-node requests to unmapped ports can still be forwarded but do not renew the timer; probes to mapped ports do renew it. No special Proxy packet mark is required.

### Production TLS Secret

```yaml
cubeProxy:
  enabled: true
  domain: sandbox.example.com
  tls:
    mode: existingSecret
    existingSecret: cube-proxy-certs
    certSecretKey: tls.crt
    keySecretKey: tls.key
```

The Secret keys are mounted to the file names required by the `CubeProxy` image:

- `cube.app+3.pem`
- `cube.app+3-key.pem`

The certificate SAN should cover the sandbox domain used by CubeAPI, typically:

```text
sandbox.example.com
*.sandbox.example.com
```

Keep `controlPlane.api.sandboxDomain` and `cubeProxy.domain` consistent. Configure DNS so the domain and wildcard subdomains resolve to the CubeProxy entrypoint.

### cert-manager TLS

When cert-manager is installed in the cluster, let the chart create a `Certificate`:

```yaml
controlPlane:
  api:
    sandboxDomain: sandbox.example.com
cubeProxy:
  enabled: true
  domain: sandbox.example.com
  tls:
    mode: certManager
    certManager:
      issuerRef:
        kind: ClusterIssuer
        name: letsencrypt-prod
      dnsNames:
        - sandbox.example.com
        - "*.sandbox.example.com"
```

The chart does **not** derive `*.domain` for `certManager` mode. Set
`certManager.dnsNames` explicitly to the base domain and its wildcard. Wildcard
public certificates usually require a DNS-01 issuer.

### Self-signed TLS for test only

For offline test environments, explicitly opt in to a chart-generated self-signed certificate:

```yaml
controlPlane:
  api:
    sandboxDomain: sandbox.example.com
cubeProxy:
  enabled: true
  domain: sandbox.example.com
  tls:
    mode: selfSigned
    selfSigned:
      # Optional extra SANs. cubeProxy.domain and *.cubeProxy.domain are
      # always added automatically.
      dnsNames:
        - localhost
      ipAddresses:
        - 127.0.0.1
```

For the default `cube.app` quick start, keep `domain: cube.app` and omit the
`controlPlane` override; the chart's default `dnsNames` already covers
`cube.app` and `*.cube.app`.

The chart always adds `cubeProxy.domain` and `*.${cubeProxy.domain}` to the
certificate SANs when `cubeProxy.domain` is set, so sandbox hosts such as
`49999-<sandboxId>.sandbox.example.com` verify correctly. `selfSigned.dnsNames`
is additive, not a replacement for those two entries. Keep
`controlPlane.api.sandboxDomain` equal to `cubeProxy.domain`; otherwise CubeAPI
returns a different sandbox host and this certificate is not used.

This mode creates a release-scoped Secret with `tls.crt`, `tls.key`, and
`ca.crt`. Import `ca.crt` into clients if browser or SDK trust is required.
Do not use this mode for production.

IP-based access (Pod IP or NodePort IP) is not covered unless you add the IP to
`selfSigned.ipAddresses`.

#### Rotating the self-signed certificate

By default the chart reuses an existing `<fullname>-proxy-certs` Secret across
upgrades. Changing `cubeProxy.domain`, `selfSigned.dnsNames`, or
`selfSigned.ipAddresses` does **not** re-issue the certificate unless you enable
rotation:

```yaml
cubeProxy:
  tls:
    mode: selfSigned
    selfSigned:
      rotateOnSanChange: true
```

With `rotateOnSanChange: true`, the chart records a hash of the desired
certificate spec (common name, DNS SANs, IP SANs, and validity) on the Secret.
When that spec changes — or when you enable the flag on an existing release for
the first time — it re-issues the certificate **and the CA**, and updates a Pod
annotation so the proxy Deployment rolls. Because the CA changes, clients that
imported the old `ca.crt` must re-import it. Back up the Secret before enabling
rotation; `helm rollback` is not a certificate rollback.

```bash
kubectl -n <namespace> get secret <fullname>-proxy-certs -o yaml > proxy-certs-backup.yaml
```

To rotate manually (for example, when `rotateOnSanChange` is false):

```bash
kubectl -n <namespace> delete secret <fullname>-proxy-certs
helm upgrade --install <release> ./deploy/kubernetes/chart \
  -n <namespace> -f runtime-values.yaml
kubectl -n <namespace> rollout restart deploy/<fullname>-proxy
kubectl -n <namespace> get secret <fullname>-proxy-certs \
  -o jsonpath='{.data.tls\.crt}' | base64 -d | openssl x509 -noout -ext subjectAltName
# Re-import ca.crt into clients:
kubectl -n <namespace> get secret <fullname>-proxy-certs \
  -o jsonpath='{.data.ca\.crt}' | base64 -d > ca.crt
```

`<fullname>` is the Helm fullname: the release name if it already contains
`cube`, otherwise `<release>-cube`. For release `cube`, the objects are
`cube-proxy-certs` and `cube-proxy`; for release `prod`, they are
`prod-cube-proxy-certs` and `prod-cube-proxy`.

`cube-proxy` uses `placement.controlPlane`. The chart does not create node labels.

CubeProxy runs on the **Pod network**, regardless of the Big Pod's network mode. Traffic path:

1. External clients → Ingress Controller → ClusterIP Service → CubeProxy Pod
2. In-cluster clients / sandbox guests → CoreDNS rewrite → same ClusterIP Service

TLS for `cube.app` / wildcards still terminates **inside CubeProxy**. The default Ingress annotations enable nginx-ingress SSL passthrough + HTTPS backend; override `cubeProxy.ingress.className` / `annotations` for TKE CLB or other controllers. Set `cubeProxy.ingress.enabled=false` if you manage the entrypoint yourself (keep the Service as backend).

Without an Ingress / cloud LB, set `cubeProxy.service.type` / `controlPlane.api.service.type` to `NodePort` (or `LoadBalancer`) and optionally pin host ports via `cubeProxy.service.nodePorts.*` / `controlPlane.api.service.nodePort` (Kubernetes range `30000-32767`; empty keeps auto-allocation). Explicit `nodePort` values are rejected when `type` is still `ClusterIP`.

CubeProxy uses Redis routing metadata to reach the compute owner at its Big Pod IP and allocated port. The chart patches the nginx listeners to `cubeProxy.ports.*.containerPort` (default `80` / `443`).

CubeMaster sends route-cache invalidations to the registered Pod IP:`adminPort` (default `8082`); helm test uses the Service admin port. Probes send the admin token header.

CubeProxy reads sandbox routing metadata from Redis in nginx Lua. Because nginx
does not automatically inherit Kubernetes DNS resolution for Lua cosocket
connections, the chart renders an nginx `resolver` into
`/usr/local/openresty/nginx/conf/global/global.conf`. By default the proxy
discovers resolver addresses from the Pod `/etc/resolv.conf`, which resolves the
chart-managed `cube-redis.<namespace>.svc.cluster.local` Service name and
third-party Redis DNS names. Override only when the cluster requires explicit
DNS servers. The default `cubeProxy.resolver.valid: 5s` lets the proxy discover a changed Redis address after a restart.

```yaml
cubeProxy:
  resolver:
    addresses:
      - 172.18.0.10
    valid: 5s
    timeout: 5s
    ipv6: false
```

## Host-port endpoint lookup

`controlPlane.api.allowGetHostPort` (default `false`) controls whether CubeAPI
returns a sandbox's `nodeIP:hostPort` from
`GET /sandboxes/{id}/exposed-ports/{port}` (SDK `get_exposed_port_endpoint`),
which sandbox-to-sandbox access over host-port mapping needs. While it is off
the lookup answers 403. It renders `CUBE_API_ALLOW_GET_HOST_PORT` on the
CubeAPI container.

This only hides the address and is not a security boundary: CubeVS accepts
host-port traffic from any source that can reach the node IP, bypassing
CubeProxy's routing and traffic-token checks. Restrict access to node IPs with
network policy and firewalls. See
[Sandbox-to-Sandbox Access](../../../docs/guide/sandbox-to-sandbox.md).

## Cluster DNS for sandbox domain

When CubeProxy is enabled, the chart patches **cluster CoreDNS** so
`cubeProxy.domain` / `*.domain` rewrite to the CubeProxy Service FQDN
(ClusterIP). Users only set the domain:

```yaml
cubeProxy:
  domain: cube.app                 # change this if you use a custom domain
  configureClusterDNS: true        # set false only if kube-system/coredns must not be patched
cubeNode:
  dns:
    sandbox:
      followNodeDns: true          # guests use node/cluster DNS (nameservers+search+options)
                                   # explicit nameservers[] overrides and disables follow-node
```

## WebUI and CubeOps

Upgraded CubeOps instances require the `t_cube_node_inventory` table, which
the default automatic migration creates. See the
[CubeOps upgrade and rollback instructions](../../../CubeOps/README.md#node-inventory-during-a-rolling-upgrade)
for schema migration, backup, and binary rollback requirements.

`webui.enabled=true` delivers the one-click WebUI by default and **requires** `cubeOps.enabled=true`:

- `cube-webui` image packages one-click `webui/dist` static assets;
- a chart-rendered nginx config proxies `/opsapi/` and `/cubeapi/v1/` (SDK) to the CubeOps Service (`0.0.0.0:3010` in-pod, ClusterIP);
- `/sandbox/` proxies to CubeProxy; static assets are unchanged;
- the Service listens on port `12088`, matching one-click `WEB_UI_HOST_PORT`.

Warehouse import allow-lists and tokens are the same `CUBE_OPS_WAREHOUSE_*` env vars as one-click. Set them via `cubeOps.warehouse` (empty lists omit the env so CubeOps defaults apply):

```yaml
cubeOps:
  warehouse:
    githubRepos: ["TencentCloud/CubeSandbox"]
    cnbRepos: ["CubeSandbox/CubeSandbox"]
    # Prefer a Secret for private-repo tokens:
    githubTokenSecret:
      name: my-warehouse-tokens
      key: github-token
    cnbTokenSecret:
      name: my-warehouse-tokens
      key: cnb-token
```

These render as `CUBE_OPS_WAREHOUSE_GITHUB_REPOS`, `CUBE_OPS_WAREHOUSE_CNB_REPOS`, `CUBE_OPS_WAREHOUSE_GITHUB_TOKEN`, and `CUBE_OPS_WAREHOUSE_CNB_TOKEN`. Object storage is `cubeOps.s3` (bucket `cube-ops`; endpoint and inline AK/SK fall back to `volumeS3` then chart MinIO). `cubeOps.replicas` may be greater than 1; the default strategy is RollingUpdate with `maxUnavailable: 0`. `cubeOps.defaultPausedReleaseRatio` sets `CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO` for fresh-install cluster bootstrap: empty (default) resolves to `"1"` when `cubeCubestor.enabled` or `cubeJuiceFS.enabled` is true and `"0"` otherwise; existing clusters upgraded from older releases keep `0` unless changed via `cubeopscli cluster quota-defaults set`.

Chart MinIO is a single StatefulSet. For warehouse HA, set `cubeOps.s3.endpoint` (and `nodeEndpoint` for compute nodes outside cluster DNS) to external S3/COS. Credentials are always injected via `secretKeyRef` (`s3-access-key-id` / `s3-secret-access-key`). `cubeOps.s3.existingSecret` must use those keys; it cannot reuse `volumeS3.existingSecret` (`volume-s3.conf`). Sharing a store can reuse the endpoint and inline AK/SK only.

When no cubeOps.s3 / volumeS3 / MinIO endpoint is set, Helm still renders; CubeOps starts and returns `501 warehouse_disabled` on warehouse routes. Helm fails when an endpoint is set without CubeOps credentials.

Template artifacts and the CubeOps warehouse default to S3. For disk/PVC instead, set `controlPlane.artifactStore.backend: fs` and `cubeOps.store.backend: fs` (see `values.yaml`). S3 volumes still need a real S3 API.

CubeAPI serves external E2B-compatible SDK clients.

Expose the WebUI externally by changing `webui.service.type` or by adding your platform's ingress/load balancer configuration.

## Diagnostics

One-click delivers `cube-diag` scripts on the host. The Kubernetes chart delivers the equivalent operational entry point as a ConfigMap when `diagnostics.enabled=true`:

```bash
kubectl get configmap -n cube-system cube-diagnostics -o jsonpath='{.data.cube-diag-k8s\.sh}' > /tmp/cube-diag-k8s.sh
sh /tmp/cube-diag-k8s.sh cube-system cube
```

The script collects Pods, DaemonSets, Deployments, StatefulSets, Services, Endpoints, Events, Helm values/manifests, Pod descriptions, and recent logs for Cube components into a timestamped directory.

## Tracing (optional)

Off by default. Set `observability.enabled=true` and
`observability.traces.enabled=true` to export sandbox-lifecycle spans through the
Collectors to an in-cluster Tempo (or `observability.traces.otlpEndpoint`), with a
`cubesandbox-traces` Grafana dashboard. Existing per-component
`OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, or
`cubeProxy.tracing.endpoint` values keep exporting directly. See
[Helm Install · Tracing configuration](https://cubesandbox.com/guide/kubernetes/install#_8-4-tracing-configuration).

Chinese: [Helm 安装 · 链路追踪配置](https://cubesandbox.com/zh/guide/kubernetes/install#_8-4-链路追踪配置).

For the traced workflows, the span attributes to query on, and how to read stage
durations, see [Distributed Tracing](https://cubesandbox.com/guide/tracing) /
[分布式链路追踪](https://cubesandbox.com/zh/guide/tracing).

## CubeEgress

CubeEgress always runs inside the Cube Node Big Pod:

- `cube-egress` mounts `/etc/cube/ca` and exposes the loopback admin API on `127.0.0.1:9091` by default (`cubeEgress.adminPort` / `CUBE_EGRESS_ADMIN_PORT`);
- `cube-egress-net` waits for the `cube-dev` interface, applies the upstream `CubeEgress/scripts/cube-egress-iptables-init.sh` rules, periodically reapplies them, and removes them on Pod termination;
- CubeMaster and CubeAPI both mount the same CA Secret at `/etc/cube/ca` so template CA bake and AgentHub/OpenClaw CA injection use the same trust root.

Default CA mode is `selfSigned`; the chart creates and reuses a release-scoped Secret named `<release>-egress-ca` with:

```text
cube-root-ca.crt
cube-root-ca.key
placeholder.crt
placeholder.key
```

For production CA lifecycle control, pre-create a Secret and use:

```yaml
cubeEgress:
  ca:
    mode: existingSecret
    existingSecret: cube-egress-ca
```

Do not rotate the CubeEgress CA casually: templates baked with the old CA and sandboxes trusting the old CA must be considered during rotation.

<details>
<summary>Upgrading from v0.9.x with the removed CubeS3lvol backend</summary>

`CubeS3lvol` (`cubeS3lvol.enabled=true`, `backend=s3`) was removed in v1.0.0; use `cubeCubestor.enabled=true` (`backend=cubestor`) or `cubeJuiceFS.enabled=true` (`backend=jfs`) for cross-node workloads instead.

If `helm upgrade` stops because `cube-s3lvol` sidecars or its Secret are still present, drain or delete existing `s3` sandboxes and snapshots (there is no in-place `s3` data migration), then re-run with `--set migration.s3lvolRemovalAck=true`. This flag also sets `CUBE_CONFIRM_S3LVOL_REMOVAL=1` on CubeMaster so it can start with the confirmed historical `s3` database records.

</details>

## Render and lint

```bash
helm lint ./deploy/kubernetes/chart
helm template cube ./deploy/kubernetes/chart -n cube-system > /tmp/cube-rendered.yaml
```

## Verify

```bash
kubectl get pods -n cube-system -o wide
kubectl get statefulset -n cube-system -l app.kubernetes.io/component=cube-node
kubectl -n cube-system get statefulsets -l app.kubernetes.io/instance=cube,app.kubernetes.io/component=cube-node-pvm
kubectl get deploy -n cube-system cube-proxy
kubectl get sts -n cube-system cube-mysql cube-redis
kubectl logs -n cube-system -l app.kubernetes.io/component=cube-node-pvm -c pvm-host-bootstrap --tail=100
kubectl logs -n cube-system -l app.kubernetes.io/component=cube-node-bootstrap -c wait-pvm-host --tail=100
kubectl logs -n cube-system -l app.kubernetes.io/component=cube-node-bootstrap -c cube-node-init --tail=100
kubectl logs -n cube-system -l app.kubernetes.io/component=cube-node -c cubelet --tail=100
kubectl logs -n cube-system -l app.kubernetes.io/component=cube-node -c wait-node-prep --tail=50
kubectl logs -n cube-system deploy/cube-master -c cube-master --tail=100
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubemastercli --address "$CUBEMASTERCLI_ADDRESS" --port "$CUBEMASTERCLI_PORT" cubebox list'
helm test cube -n cube-system --timeout 20m
```

`helm test` pods except `node-runtime-test` use `cube.testPlacement` (both
plane taints, no nodeSelector): health, cubemastercli, cubeopscli, mysql,
redis, proxy, dns, and node-image. `node-runtime-test` uses
`cube.computePlacement` and is skipped when `cubeNode.enabled=false`.

`proxy-control-test` GETs `/admin/healthz` on the proxy Service admin port with
`X-Cube-Admin-Token` (Secret `cube-admin-token`) and requires HTTP 200.
Dataplane `/` returns 400.

Health / proxy / node-image use `curl -4`; dns-test uses `getent ahostsv4`.
Override `helmTest.image` with curl+sh+awk+getent. `helmTest.dnsImage` is
busybox for node-runtime-test only.

## StatefulSet Big Pods

StatefulSet is the only supported Big Pod workload: the operator keeps one
replica on each selected compute node and rolls at most
`nodeRollout.maxUnavailable` nodes at a time. `ops-agent` moves into
the Big Pod when enabled. Use a Cubelet image that contains `cube-net-init`;
the chart ships `images.cubeNodeOperator` at the same version.
`nodeRollout.upgradeStrategy.type` defaults to `pause-resume`, which snapshots running
sandboxes before Pod replacement and restores them afterward. It requires
CubeOps and CubeMaster, does not migrate TAPs, and leaves already-paused
sandboxes alone. It does not preserve active connections. Its drain timeout
and pause/resume concurrency settings live under `nodeRollout.upgradeStrategy.pauseResume`.

`pauseResume.uploadPolicy` defaults to `local`: only storage replacement waits for
its remote pause snapshots. Use `upload` to wait during Big Pod upgrades as well.
See the [pause snapshot upload policy](https://cubesandbox.com/guide/kubernetes/upgrade#pause-snapshot-upload-policy).

Before rolling a healthy node to new runtime images, the operator
runs a temporary `*-prepull` Pod on that node. The old Big Pod stays up until
the pre-pull succeeds. If it is stuck, check the pre-pull Pod events for image
or registry errors. Use an immutable tag or digest with `IfNotPresent` so the
replacement reuses the cached image without querying the registry.

Fixed Pod IPs are not required for `pause-resume`. The TKE profile still requests
fixed IPs for cube-node in Pod network mode and requires shared-ENI VPC-CNI with
fixed Pod IP support.

Migrating an existing DaemonSet release is a one-time drain-and-switch; see the
[Upgrade guide](https://cubesandbox.com/guide/kubernetes/upgrade#migrating-from-legacy-daemonsets).
Do not roll back to a DaemonSet revision.

To retire a compute node while keeping the release, drain its sandboxes and
remove its compute label. Retirement does not automatically restore sandboxes
paused by an interrupted upgrade. With `deleteOnUnlabel: true`, the operator scales the
node's StatefulSet to zero and waits for the Pod to disappear. On TKE it
releases the IP claim only while the Node reports Ready. Cordoning alone does
not retire a node. If a node is
unreachable, isolate its old workload before force-deleting its Pod: the
forced delete can hand the fixed Pod IP to a replacement while the old node
still holds it. On high-risk clusters, `deleteOnUnlabel: false` keeps retirement
manual behind the `cube.tencent.com/allow-sts-delete` annotation. Check the
operator and managed sets with `helm test cube -n cube-system`.

## Upgrade policy

`cube-node` runs as one StatefulSet per compute node. Bumping Big Pod runtime images
(`images.cubelet`, `images.waitNodePrep`, …) or changing the Pod template
**recreates** the Big Pod (Pod UID change). The operator pauses running sandboxes
before replacement and resumes them afterward. Clients must reconnect.
Artifact images bump only `cube-node-installer`; node-init
images bump `cube-node-bootstrap`; PVM host image bumps only `cube-node-pvm`.
See [Upgrade](https://cubesandbox.com/guide/kubernetes/upgrade).

Use `nodeRollout.enabled`, `nodes`, `nodeSelector`, and `excludeNodes` to freeze or select a compute batch. All compute workloads share `nodeRollout.maxUnavailable`; unchanged templates do not restart. PVM kernel/boot-argument changes require draining the selected nodes first.

## Rollback warning

Helm rollback only rolls back Kubernetes resources. It does not undo host kernel, GRUB, udev, fstab, or XFS changes made by the bootstrap workload.
Prepare a separate host-kernel rollback runbook for production.

For a stuck Big Pod, restore only its last working template while keeping the
current Operator. See [stalled rollout recovery](https://cubesandbox.com/guide/kubernetes/upgrade#recovering-a-stalled-big-pod-rollout).

## Uninstall cleanup

`helm uninstall cube -n cube-system` removes chart-managed Kubernetes resources, including CubeProxy, CubeDNS, WebUI, CubeEgress, MySQL/Redis when they are chart-managed, and diagnostic ConfigMaps. It intentionally does not remove:

- operator-provided node labels/taints;
- external MySQL/Redis resources;
- hostPath data such as `/data/CubeMaster/storage`, `/data/cubelet`, `/data/cube-shim`, `/data/cube-shared`, `/data/shared`, `/data/snapshot_pack`, and logs;
- host kernel, GRUB, udev, fstab, or XFS changes made by bootstrap containers;
- external DNS or load balancer records.

Clean those items using the platform runbook for the target environment.

### Platform global egress policy

CubeOps uses these values to seed a policy **only when the database has none**.
Helm still validates chart values on upgrade and CubeOps checks boolean settings
on startup. Restarts and upgrades never replace an existing policy.

```yaml
cubeNode:
  network:
    globalEgressDenyEnabled: false  # node-local Cubelet switch (common.global_egress_deny_enabled)
    globalEgressPolicy:
      initialDenyOut: null  # 14 special-use IPv4 CIDRs; [] for none, or supply a replacement list
      initialAllowOut: []   # additional grants; does not disable automatic DNS grants
```

For a **first install** with reviewed network ranges and a verified DNS service,
merge the following into your `values.yaml` instead of the defaults above.
This enables node-local denylist enforcement immediately and **replaces all 14 default CIDRs**.
The automatic grants for `10.96.0.10` on TCP/UDP 53 take precedence over the
deny for `10.0.0.0/8`. If you still need to verify the rules, leave
`globalEgressDenyEnabled: false` and enable protection per node (or via Helm upgrade) later.

**首次安装示例：** 确认网段和 DNS 服务后，将以下配置合并到 `values.yaml`，替换上面的默认配置。
示例立即在计算节点开启黑名单，并**替换全部 14 条默认网段**。`10.96.0.10` 的 TCP/UDP 53 自动放行规则优先于
`10.0.0.0/8` 的拒绝规则。若尚未完成核对，请保留 `globalEgressDenyEnabled: false`，验证后再按节点或通过 Helm 升级开启保护。

```yaml
cubeNode:
  dns:
    sandbox:
      followNodeDns: false
      nameservers:
        - "10.96.0.10"
  network:
    globalEgressDenyEnabled: true
    globalEgressPolicy:
      initialDenyOut:
        - "10.0.0.0/8"
        - "172.16.0.0/12"
        - "192.168.0.0/16"
        - "169.254.0.0/16"
      initialAllowOut:
        - "10.0.0.123:123:udp"
        - "10.0.0.80:443:tcp"
```

`initialAllowOut` adds grants for **all sandboxes** even when `globalEgressDenyEnabled` is
false. Use one IPv4 CIDR (all ports), `IP:port:tcp`, `IP:port:udp` or `IP:icmp`
per item. The example adds NTP and HTTPS alongside DNS. The initial allowlist
combines these entries with platform DNS, removes
duplicates and is limited to 512 entries. `[]` adds no extra grants.

**Upgrading from v0.9.0 and earlier:** new installations no longer support
`cubeNode.operatorAllowOut`. On `helm upgrade`, preserve the old release's values
(for example, save `helm get values cube -n cube-system -o yaml` to a protected
file and pass it as the first `-f` before new overrides): the chart preserves
already-configured `cubeNode.operatorAllowOut` into Cubelet's `common.operator_allow_out`
(layered into sandbox-level `allow_out`, preserving L7 precedence and preventing upgrade
outages, separate from cluster `global_allow_out`). Before enabling `globalEgressDenyEnabled=true`,
add any required targets inside `global_deny_out` to `global_allow_out` via the CLI/API.

**Changing DNS during the first upgrade from `v0.9.0` or earlier:** Helm sees only the final
`nameservers` list. A later `-f` replaces the old list, even if you loaded the old
release values first. Prefer upgrading with DNS unchanged, then follow
[changing platform DNS](../../../docs/guide/network-policy.md#changing-platform-dns).
If you must switch during bootstrap, add both port 53 grants for each old IPv4
resolver to `initialAllowOut`, keeping any other grants. For example, to switch
from `10.96.0.10` to `10.96.0.11`, the chart adds the new resolver automatically:

**从 `v0.9.0` 及之前版本首次升级时更换 DNS：** Helm 只读取最终的 `nameservers` 列表。即使先传入旧配置，
后续 `-f` 中的新列表也会替换旧列表。建议先保留原 DNS 完成升级，再按[更换平台 DNS](../../../docs/zh/guide/network-policy.md#更换平台-dns)操作。
若必须在首次初始化时切换，请在 `initialAllowOut` 中保留其他放行项，并为每个旧 IPv4 DNS 补齐 TCP/UDP 53。
以下示例从 `10.96.0.10` 切换到 `10.96.0.11`，新地址由 Chart 自动放行：

```yaml
cubeNode:
  dns:
    sandbox:
      nameservers: ["10.96.0.11"]
  network:
    globalEgressPolicy:
      initialAllowOut:
        - "10.96.0.10:53:udp"
        - "10.96.0.10:53:tcp"
```

Helm rejects invalid nameserver addresses, invalid `initialAllowOut` rules and blank or invalid IPv4 CIDRs in
`initialDenyOut`. IPv6 nameservers are valid for the guest but do not create global rules.
Each IPv4 address in `cubeNode.dns.sandbox.nameservers` adds only `:53:udp` and
`:53:tcp` to the initial allow list. With `followNodeDns: true` and no explicit
nameservers, CubeOps reads its Pod's `/etc/resolv.conf` once. Discovery failure
logs a warning and does not block startup. Verify the actual guest resolvers
on every node and add missing entries manually; node-specific DNS and per-sandbox
overrides are not collected or tracked.
If both follow-node DNS and explicit nameservers are off, the chart seeds TCP/UDP
53 for the packaged Cubelet default (`119.29.29.29`).

Check that the denylist covers sandbox hosts and control plane services.
Global grants override both global denies and sandbox policy. Matching traffic
bypasses CubeEgress L7 filtering, auditing and credential injection. Limit grants
to shared services such as DNS, NTP and package repositories that every sandbox may access.
**We strongly recommend enabling `cubeNode.network.globalEgressDenyEnabled=true` (or `common.global_egress_deny_enabled: true` on canary nodes first) after reviewing both lists,
confirming node convergence and testing essential services.**

Use the CLI or CubeOps API for subsequent list edits. `--allow` and `--deny` each
replace the entire supplied list, so include all entries to keep, including DNS.

```bash
cubeopscli cluster global-egress get
```

When [changing platform DNS](../../../docs/guide/network-policy.md#changing-platform-dns),
allow TCP/UDP 53 globally for both old and new resolvers before rolling out
new DNS settings. Rebuild affected memory snapshot templates. Keep both sets
of grants until the old templates are out of use and no sandbox needs the old resolvers.

See [global egress policy](../../../docs/guide/network-policy.md#platform-global-egress-policy)
and [upgrade compatibility](../../../docs/guide/network-policy.md#upgrade-compatibility)
for DNS in existing sandboxes and HostPort connections after idle expiry.

**从 v0.9.0 及之前版本升级：** 新版本全量安装不再提供 `cubeNode.operatorAllowOut` 配置项。
升级时用 `helm get values cube -n cube-system -o yaml` 将旧配置保存到受保护的文件并用第一个 `-f` 传入：
Chart 仅在 `helm upgrade` 路径下保留存量节点已配置的 `cubeNode.operatorAllowOut` 到计算节点的 `common.operator_allow_out`（并入沙箱级 `allow_out`，不绕过 L7，独立于集群 `global_allow_out`），避免升级断网；开启节点黑名单前，再按需将位于黑名单网段内的目标写入集群 `global_allow_out`。
`cubeNode.network.globalEgressDenyEnabled` 默认 `false`，决定计算节点上的 Cubelet 是否执行全局黑名单；`initialDenyOut` 为 `null` 时使用 14 条内置特殊用途 IPv4 网段，`[]` 表示空列表。
`initialAllowOut` 为**所有沙箱**添加放行项，即使黑名单关闭也生效。每项填写一个 IPv4 CIDR（全部端口）、
`IP:端口:tcp`、`IP:端口:udp` 或 `IP:icmp`。上例在 DNS 之外放行 NTP 和 HTTPS。
初始化时与平台 DNS 合并去重，白名单上限为 512 条。`[]` 表示不额外放行。
Helm 会拒绝非法 DNS 地址、非法 `initialAllowOut` 规则及 `initialDenyOut` 中的空白或非法 IPv4 CIDR。IPv6 DNS 可供沙箱使用，但不生成全局规则。
显式配置的 IPv4 DNS 仅添加 UDP/TCP 53 端口。未指定 DNS 且 `followNodeDns: true` 时，CubeOps 从自身 Pod
探测 DNS，失败只告警。未指定 DNS 且关闭跟随时，初始化放行 Cubelet 内置 DNS `119.29.29.29` 的 UDP/TCP 53。
请逐台核对实际 DNS 并手动补齐。已有数据库策略不会被覆盖，后续用 CLI 或 API 修改；
`--allow` 和 `--deny` 分别替换整个列表，注意保留 DNS。

[更换平台 DNS](../../../docs/zh/guide/network-policy.md#更换平台-dns) 时，先在全局白名单中同时放行新旧 DNS 的 TCP/UDP 53，再更新节点 DNS 配置并重建受影响的内存快照模板。停用旧模板且存量沙箱不再依赖旧 DNS 后，再撤销旧地址的放行项。

请确认黑名单覆盖宿主机和管控服务。白名单优先于黑名单和沙箱策略，命中后直接转发，不经过 CubeEgress 的 L7 过滤、审计或凭证注入。
仅为允许所有沙箱访问的 DNS、NTP、软件源等通用服务设置白名单。
**强烈建议核对两个列表、确认各节点同步并验证必需服务可达后，通过 `cubeNode.network.globalEgressDenyEnabled=true`（或先在金丝雀节点修改 `common.global_egress_deny_enabled: true`）开启黑名单保护。**
旧运维白名单与 L7 规则的兼容性、存量沙箱的 DNS 放行和 HostPort 会话超时后的重连要求见[升级兼容性](../../../docs/zh/guide/network-policy.md#升级兼容性)。
