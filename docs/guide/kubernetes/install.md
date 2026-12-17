# Helm Install

Complete a Helm install of CubeSandbox on an existing Kubernetes cluster.


## Install process

```text
① Cluster ready
    ↓
② Label nodes (and role taints)
    ↓
③ Prepare values
    ↓
④ helm upgrade --install
    ↓
⑤ Verify
```


## 1. Prerequisites

See [Sandbox lifecycle](../lifecycle.md) for node-local idle detection, upgrades and rollback.

| Item | Requirement |
| --- | --- |
| Kubernetes | **≥ v1.24+** |
| Tools | `kubectl`, Helm v3.10+ |
| Storage | A usable StorageClass in the cluster |
| Image pull | Nodes can reach the Internet to pull images |

### Node roles

CubeSandbox uses **labels** to distinguish two kinds of nodes:

| Role | Suggested size | Purpose |
| --- | --- | --- |
| **Control-plane node** | ≥ 1; production suggests 3+; ≥ 4C8G | Runs Cube's control-plane components |
| **Compute node** | ≥ 1; suggest 16C32G+ | Runs sandboxes |

::: tip Recommendation
Use dedicated machines for compute nodes.
:::

::: details What is PVM? (Technical background)
PVM (Pagetable-based Virtual Machine) is a **pagetable-based nested virtualization framework** built on top of KVM. Unlike traditional nested virtualization, PVM does not rely on the host hypervisor exposing Intel VT-x / AMD-V hardware virtualization extensions to the guest. Instead, it performs privilege-level switching and memory virtualization inside the guest kernel layer through shared-memory regions and shadow page tables, and is fully transparent to the host hypervisor.

PVM was originally proposed in the paper [*PVM: Efficient Shadow Paging for Deploying Secure Containers in Cloud-native Environment*](https://dl.acm.org/doi/10.1145/3600006.3613158). Tencent Cloud has since done substantial feature and performance work on top of it, fixed many bugs, and open-sourced the upstreamed kernel changes in [OpenCloudOS Kernel](https://gitee.com/OpenCloudOS/OpenCloudOS-Kernel.git) for the community. Over the years we have deployed a large fleet of PVM instances in Tencent Cloud production, and its reliability has been validated in production.
:::


---

## 2. Confirm the cluster is ready

```bash
kubectl get nodes -o wide
kubectl get storageclass # Must not be empty
helm version --short # ≥ v3.10
```

Note the node names you will use later. Confirm at least one node for the control plane and another for the compute plane.


## 3. Label nodes and roles

### 3.1 Multi-node (control / compute split, recommended)

Under normal circumstances, add at least 2 machines to Kubernetes and deploy with the control plane and compute plane separated:

Run the following commands to label the relevant nodes:

```bash
# Control-plane nodes
kubectl label nodes <control-node> cube.tencent.com/cube-control=true --overwrite

# Bare-metal compute nodes (stock host kernel)
kubectl label nodes <compute-node> cube.tencent.com/cube-node=true --overwrite

# PVM compute nodes (apply both labels together to install PVM automatically)
kubectl label nodes <pvm-compute-node> \
  cube.tencent.com/cube-node=true \
  cube.tencent.com/allow-pvm-bootstrap=true \
  --overwrite
```

Apply both labels together when adding a new PVM node. Running non-PVM compute nodes cannot be switched to PVM in place because sandbox templates use different kernels—migrate sandboxes off the node, follow [Upgrade · Retiring a compute node](./upgrade.md#retiring-a-compute-node), reinstall the OS, and rejoin the cluster with both labels.

Set role taints (to keep unrelated workloads off these nodes):

```bash
# Optional
# kubectl taint nodes <control-node> cube.tencent.com/control=true:NoSchedule --overwrite

# Required for compute nodes
kubectl taint nodes <compute-node> cube.tencent.com/compute=true:NoSchedule --overwrite
```

### 3.2 Single-node (not recommended)

::: tip Hint

For a single-node setup, we recommend deploying via [Quick Start](../quickstart.md) instead of Kubernetes.
:::

::: details Single-node labels and taints
If your Kubernetes cluster has only one machine, you can try the following labels and taints (not recommended):

```bash
export NODE=<your-node-name>

kubectl label nodes "$NODE" \
  cube.tencent.com/cube-control=true \
  cube.tencent.com/cube-node=true \
  cube.tencent.com/allow-pvm-bootstrap=true \
  --overwrite

kubectl taint nodes "$NODE" cube.tencent.com/control=true:NoSchedule --overwrite
kubectl taint nodes "$NODE" cube.tencent.com/compute=true:NoSchedule --overwrite
```
:::


## 4. Prepare the values file

Create the configuration file:

```bash
cp deploy/kubernetes/chart/runtime-values.example.yaml runtime-values.yaml
```

Edit it to fit your needs. At minimum, fill in the following:

```yaml
cubeProxy:
  advertiseIP: "10.0.1.10"
  domain: "cube.app"
  tls:
    mode: selfSigned         # Trial; production: existingSecret / certManager

# Required
mysql:
  host: ""                   # Empty = use built-in MySQL
  password: "replace-me-mysql-password"
  rootPassword: "replace-me-mysql-root-password"
redis:
  host: ""
  password: "replace-me-redis-password"
```



### More configuration

**Control-plane PVC configuration**

See [8.1 Control-plane PVC configuration](#_8-1-control-plane-pvc-configuration).

**Compute node data disk**

Cube writes data to the host at `/data/cubelet`, which must be an **XFS** filesystem. For a smoother first-time experience, we create a 25 GB **loopback image file** and mount it by default.

For production deployments, or to adjust related configuration, see [8.2 Compute node data disk configuration](#_8-2-compute-node-data-disk-configuration).

**Compute node networking**

::: warning Fixed Pod IPs require CNI support
The operator deploys one `cube-node` StatefulSet per compute node. **Pod networking (`cubeNode.hostNetwork: false`) is the default and recommended mode**; host networking is also available with `pause-resume`. See [8.3 cube-node networking and Pod recreation](#_8-3-cube-node-networking-and-pod-recreation).

:::

**Platform global egress policy**

Set these fields under `cubeNode.network.globalEgressPolicy` in `runtime-values.yaml`:

- `denyEnabled: false` disables the denylist by default. The allowlist always applies.
- `initialDenyOut: null` uses 14 built-in special-use IPv4 CIDRs. Use `[]` for none or supply a replacement list.
- `initialAllowOut: []` adds no extra grants by default. Use one rule per item, for example `10.0.0.123:123:udp`. Bootstrap merges and deduplicates these rules with platform IPv4 DNS grants (TCP/UDP 53) and operator CIDRs imported on upgrade. It does not replace them.

Helm validates values on upgrade, but CubeOps only initializes a missing policy. See the [Chart README](https://github.com/TencentCloud/CubeSandbox/blob/master/deploy/kubernetes/chart/README.md#platform-global-egress-policy) for complete examples. If you also change DNS during an upgrade, [check grants for the old resolvers](../network-policy.md#first-bootstrap-and-upgrades) first.

**Tracing (optional)**

To export sandbox-lifecycle spans to an external OTLP/gRPC receiver, add `OTEL_EXPORTER_OTLP_ENDPOINT` to the per-component `env` arrays — see [8.4 Tracing configuration](#_8-4-tracing-configuration).

**Cross-node storage**

Cubestor is enabled by default (create templates with `--backend cubestor` for cross-node snapshots and pause/resume). To turn it off, switch to JuiceFS, or use external object storage, see [8.5 Cross-node storage configuration](#_8-5-cross-node-storage-configuration).


## 5. Helm install

::: tip Users in Mainland China
Add `-f deploy/kubernetes/chart/values-cn.yaml` to whichever install command you use below to pull images from the China registry.
:::


Run the following commands from the repository root to complete the install:

Because this process downloads many resources and runs initialization actions, it can take some time depending on your machine performance and network conditions.

Standard multi-node deployment:

```bash
# Standard multi-node
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system \
  --create-namespace \
  -f runtime-values.yaml \
  --wait \
  --timeout 90m
```

Tencent Cloud TKE:

```bash
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system \
  --create-namespace \
  -f deploy/kubernetes/chart/values-tke.yaml \
  -f runtime-values.yaml \
  --wait \
  --timeout 90m
```

Single-node trial:

```bash
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system \
  --create-namespace \
  -f deploy/kubernetes/chart/values-single-node.yaml \
  -f runtime-values.yaml \
  --wait \
  --timeout 90m
```


## 6. Verify the deployment

```bash
# 1) Are Pods Ready?
kubectl get pods -n cube-system -o wide

# 2) Have compute nodes registered with CubeOps?
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" node list'

# 3) Built-in end-to-end tests (a few minutes)
helm test cube -n cube-system --timeout 20m --logs
```

Expect:

- `cube-node` Ready count = number of nodes labeled `cube-node=true`
- All services in the `cube-system` namespace are Ready
- `helm test` passes

**Access the Cube WebUI:**

```bash
kubectl -n cube-system port-forward svc/cube-webui 12088:12088
# Open http://127.0.0.1:12088 in your browser
```



## 7. Uninstall

```bash
helm uninstall cube -n cube-system
kubectl delete namespace cube-system
```

Uninstall **does not** automatically clean up:

- Cube labels / role taints on nodes
- Compute-node hostPath data
- PVM host kernel changes


## 8. Advanced configuration

### 8.1 Control-plane PVC configuration

- Default: CubeMaster / MySQL / Redis / MinIO use the cluster **default StorageClass**
- To specify an SC: set `persistence.storageClassName: <name>` in `runtime-values.yaml`
- Single-node / no CSI: switch to hostPath (see comments in `runtime-values.example.yaml`)


### 8.2 Compute node data disk configuration

For **production deployments**, we recommend provisioning a dedicated data disk for each compute node, formatting it as XFS, and mounting it under `/data/cubelet`. This gives the best performance and stability. Then configure `runtime-values.yaml`:

```yaml
bootstrap:
  nodeInit:
    dataCubelet:
      loopback:
        enabled: false
```

If your nodes have no dedicated data disk, by default we mount a 25 GB loop device at `/data/cubelet` during compute-node initialization.

::: warning Only affects the "first" creation
By default, the disk image file is created automatically only when **`/data/cubelet-xfs.img` does not exist**. Subsequent config changes **do not** auto-expand. To resize, manual steps in a maintenance window are required.
:::

To customize the data disk configuration before install:

| values path | Default | Description |
| --- | --- | --- |
| `bootstrap.nodeInit.dataCubelet.loopback.enabled` | `true` | When `true`, bootstrap creates and mounts a loopback XFS on the node |
| `bootstrap.nodeInit.dataCubelet.loopback.imagePath` | `/data/cubelet-xfs.img` | Path to the image file |
| `bootstrap.nodeInit.dataCubelet.loopback.size` | `25G` | Size when the image is **first created** (`truncate -s`) |

```yaml
bootstrap:
  nodeInit:
    dataCubelet:
      loopback:
        enabled: true
        size: 200G   # Size to capacity plan; must be less than free space on the filesystem holding the image
```


### 8.3 cube-node networking and Pod recreation

**For new deployments, we recommend keeping the default Pod network (`cubeNode.hostNetwork: false`):**

- **Avoids CNI conflicts**: `hostNetwork: true` is known to conflict with CNIs such as Cilium and Calico, which can break connectivity or render CubeEgress egress policies ineffective. Pod networking provides a cleaner, isolated network model.
- **No interference with host services**: Under host networking, `cubevs` traffic interception and host port usage can disrupt other services running directly on the node. Pod networking avoids this interference.
- **Modest performance overhead**: With small-packet workloads over overlay CNIs such as Flannel, Pod networking increases host CPU usage by roughly 10% compared to `hostNetwork`, which is acceptable for most workloads.

If you choose `cubeNode.hostNetwork: true` to use the node IP, verify up front that it does not conflict with your CNI (e.g. Cilium or Calico) or other host-level services, and confirm host ports and sandbox CIDRs do not overlap. Switching `hostNetwork` mode on an existing release requires draining and **rebooting the compute node machines**; see [Upgrade · Switching the Big Pod network mode](./upgrade.md#switching-the-big-pod-network-mode).

Both network modes use `pause-resume` for rolling upgrades. A fixed Pod IP is not required, and clients must reconnect after the sandbox resumes. The TKE profile requests fixed IPs only in Pod network mode and requires shared-ENI VPC-CNI with fixed Pod IP support.

### 8.4 Tracing configuration

Tracing is off by default, and the chart never installs a receiver. To export
sandbox-lifecycle spans, configure it **before install** by adding
`OTEL_EXPORTER_OTLP_ENDPOINT` to the existing per-component `env` arrays in
`runtime-values.yaml`.

The receiver is an externally supplied OTLP/**gRPC** receiver — an OpenTelemetry
Collector or a Tempo OTLP/gRPC receiver. The value is
`http://<receiver-host>:<OTLP-gRPC-port>` for plaintext, where `receiver-host`
and `OTLP-gRPC-port` are the receiver's actual IP or DNS name and gRPC listener
port. Use the receiver's OTLP/gRPC address, not a Grafana/Tempo query URL. For
example:

```yaml
controlPlane:
  api:
    env:
      - name: OTEL_EXPORTER_OTLP_ENDPOINT
        value: http://10.0.0.5:4317
  master:
    env:
      - name: OTEL_EXPORTER_OTLP_ENDPOINT
        value: http://10.0.0.5:4317
  templateCenter:
    env:
      - name: OTEL_EXPORTER_OTLP_ENDPOINT
        value: http://10.0.0.5:4317
cubeNode:
  env:
    - name: OTEL_EXPORTER_OTLP_ENDPOINT
      value: http://10.0.0.5:4317
```

These are ordinary Helm values, so the overlay is merged by the same
`helm upgrade --install` command as section 5 and works for both a fresh install
and an upgrade. A component's `env` array **replaces** the chart default, so keep
any entries the chart already sets for that component rather than replacing the
whole list.

To disable tracing again, set the endpoint to an explicit empty string
(`value: ""`) for each component and re-apply with the same
`helm upgrade --install` command — an empty value turns the exporter off.

`cubeNode.env` reaches Cubelet **and** the CubeShim it launches. Helm applies the
updated env to the compute Pods — no extra manual rollout is needed — so the
CubeMaster/Cubelet request spans for existing sandboxes work once the Pods pick
up the change.

The CubeShim is a separate process started by Cubelet's embedded
containerd shim manager: an already-running shim keeps its previous setting, and
only a newly created shim inherits the updated env, so CubeShim spans alone
depend on a new shim process being created.

Each service exports under its own name
(`cube-api`, `cubemaster`, `cubetemplatecenter`, `cubelet`, `cube-shim`), so do
**not** set a shared `OTEL_SERVICE_NAME`. CubeOps does not emit spans.

To inspect a trace, look it up in your backend by trace ID or with
TraceQL, e.g.

```traceql
{ resource.service.name = "cubelet" && name = "cubelet.sandbox.pause" }
```

For the traced workflows, the span attributes to search on, and how to read stage
durations, see [Distributed Tracing](../tracing.md).

### 8.5 Cross-node storage configuration

**Cubestor** is enabled by default (local XFS writable layer plus a shared tier), deploying a dedicated metadata Redis, a one-time format Job, and per-node storage workloads backed by the built-in MinIO (suitable for evaluation; if you disable built-in MinIO, configure an external bucket and credentials for Cubestor).

If you only need node-local XFS, disable Cubestor, or switch to JuiceFS instead:

```yaml
# Disable Cubestor (node-local XFS only)
cubeCubestor:
  enabled: false

# Or use JuiceFS (shared FUSE filesystem) instead
# cubeJuiceFS:
#   enabled: true
```

- **External metadata / object store, verification, and production notes**: see [Cubestor Service](../cross-node-snapshot/cubestor.md#kubernetes-deployment) or [JuiceFS Service](../cross-node-snapshot/juicefs.md#kubernetes-helm-deployment) (see [Migration Overview](../cross-node-snapshot/requirements.md) for backend selection).
- **Enabling or disabling on an existing release**: requires draining compute nodes and setting `lifecycleChangeAck: true` — see [Upgrade · Changing independent storage enablement or configuration](./upgrade.md#changing-independent-storage-enablement-or-configuration).


---

## FAQ quick reference

| Symptom | What to do |
| --- | --- |
| Control-plane Pods stay Pending | By default nodes need `cube-control=true` (or your custom nodeSelector); also check taints / tolerations |
| `cube-node` DESIRED=0 | Are compute nodes labeled `cube-node=true`? |
| Helm reports `CHANGE_ME_*` / validation failure | Check that passwords and `placement` in `runtime-values.yaml` are complete |
| First install is slow / nodes reboot | Expected when PVM is enabled; wait for fingerprints to be ready and gates cleared, then check bootstrap / Big Pod |

More detail in the other docs in this directory:

- [Architecture](./architecture.md)
- [Upgrade](./upgrade.md)
- [FAQ](./faq.md)

---

## Next steps

- **Verify [global egress policy](../network-policy.md#platform-global-egress-policy)**: Use `cubeopscli cluster global-egress get` to check that the denylist covers sandbox hosts and control plane services and that the allowlist includes the platform IPv4 resolvers actually used on each node (TCP/UDP 53) and any expected extra grants. **We strongly recommend running `cubeopscli cluster global-egress set --deny-enabled=true` after reviewing both lists, confirming node convergence and testing essential services.**
- [Kubernetes Deployment Overview](./index.md)
- [Architecture](./architecture.md)
- [Upgrade](./upgrade.md)
- [FAQ](./faq.md)
- [Connect Clients to the Cluster](../multi-node-deploy.md#connect-clients-to-the-cluster)
- [WebUI Console](../webui.md)
- [Authentication](../authentication.md)
