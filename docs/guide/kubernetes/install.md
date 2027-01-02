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
| Compute node kernel | Compute-node Linux kernel **≥ 5.4.259** for CubeEgress. See [Egress Proxy · Host kernel](../security-proxy.md#host-kernel). |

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

**Host directory mounts**

Host directory mounts (`metadata["host-mount"]`) are disabled by default. To enable them, set the following in `runtime-values.yaml`:

```yaml
hostMount:
  enabled: true
```

Create the target directories under `hostPaths.dataShared` (default `/data/shared`) on compute nodes before mounting them into sandboxes.

**Control-plane PVC configuration**

See [8.1 Control-plane PVC configuration](#_8-1-control-plane-pvc-configuration).

**Compute node data disk**

Cube writes data to the host at `/data/cubelet`, which must be an **XFS** filesystem. For a smoother first-time experience, we create a 25 GB **loopback image file** and mount it by default.

For production deployments, or to adjust related configuration, see [8.2 Compute node data disk configuration](#_8-2-compute-node-data-disk-configuration).

**Compute node networking**

::: warning Fixed Pod IPs require CNI support
The operator deploys one `cube-node` StatefulSet per compute node. **Pod networking (`cubeNode.hostNetwork: false`) is the default and recommended mode**; host networking is also available with `pause-resume`. See [8.3 cube-node networking and Pod recreation](#_8-3-cube-node-networking-and-pod-recreation).

:::

**Platform global egress policy and global allowlist**

New node deployments of this release enable the global denylist by default. Helm does not set the denylist. Edit `common.global_egress_policy` in each compute node's `Cubelet/dynamicconf/conf.yaml`. Fresh nodes enable `deny_enabled: true` with 14 IPv4 CIDRs. Reusing a toolbox hostPath with an existing file preserves the entire block, including absence or `null` (disabled with no list) and omitted fields.

To let sandboxes reach a service inside a denied range, add that service's CIDR, single IP as `IP/32`, or `IP+protocol+port` to the global allowlist. If compute nodes or control-plane services use public IPs, add those public IPs as `IP/32` or CIDRs to the denylist. The 14 prefilled CIDRs do not include ordinary public addresses.

The packaged denylist includes `10.0.0.0/8`, `172.16.0.0/12`, and `192.168.0.0/16`. Those ranges typically cover the cluster Service CIDR and Pod CIDR. After a new node enables the default denylist, sandboxes that must reach cluster Service or Pod addresses, including the CubeProxy ClusterIP, need the corresponding CIDR or `IP:port:tcp` on `cubeNode.operatorAllowOut`. Node IPv4 DNS is added to the allowlist for TCP/UDP 53 only, so a successful ClusterIP lookup still needs an allowlist entry for the later connection. The chart Service CIDR preflight checks that the sandbox CIDR stays disjoint from the cluster Service CIDR. Sandbox egress to Service or Pod ranges is a separate `cubeNode.operatorAllowOut` setting. Keep that list empty unless sandboxes need those destinations; add only the CIDR or `IP:port:tcp` they require.

Configure the global allowlist in `runtime-values.yaml`:

- `cubeNode.operatorAllowOut: []` configures `common.operator_allow_out` (IPv4 CIDRs, `<ip>[/32]:<port>:tcp|udp` or `<ip>[/32]:icmp`). When enforcement is on, these targets and explicit node IPv4 DNS servers (TCP/UDP 53) are on the global allowlist. The denylist and allowlist use the longest matching mask; identical keys favor the denylist. A winning allowlist match still requires sandbox policy. The global allowlist merges into each sandbox's `allow_out_v3` at policy install/update without bypassing L7.

The container applies the global allowlist at startup. See the [Chart README](https://github.com/TencentCloud/CubeSandbox/blob/master/deploy/kubernetes/chart/README.md#platform-global-egress-policy-and-global-allowlist) for complete examples.

**Tracing (optional)**

To export sandbox-lifecycle spans, set `observability.traces.enabled=true` with the observability stack — see [8.4 Tracing configuration](#_8-4-tracing-configuration).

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
- On each new compute node, `sudo cubevsmapdump --map global_egress` shows the default denylist and only the intended global-allowlist entries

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

Tracing is off by default. Enable it in `runtime-values.yaml` alongside the observability stack and apply with `helm upgrade --install`:

```yaml
observability:
  enabled: true
  traces:
    enabled: true
    # Optional: sample 10% of new root requests (empty = full sampling)
    # sampleRatio: "0.1"
    # Optional: also pull cube-agent spans from newly started sandboxes
    # guest:
    #   enabled: true
    # Optional: forward to an external OTLP/gRPC receiver instead of bundled Tempo
    # otlpEndpoint: "http://10.0.0.10:4317"
```

- **Out of the box**: deploys an in-cluster Tempo and provisions the `cubesandbox-traces` dashboard in Grafana (skipped when an external `otlpEndpoint` is set).
- **Rollout impact**: toggling tracing rolls CubeAPI, CubeMaster, CubeTemplateCenter, CubeProxy, and `cube-node` Pods once. Running sandboxes are unaffected; new sandboxes pick up the change. Any component that already sets `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, or `cubeProxy.tracing.endpoint` keeps exporting directly.
- **Turn off**: set `observability.traces.enabled: false` and re-run `helm upgrade --install`.

For traced workflows, sampling, external backend auth, direct export, and Grafana/TraceQL queries, see [Distributed Tracing](../tracing.md).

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

- **Verify [global egress policy](../network-policy.md#platform-global-egress-policy)**: New nodes enable the global denylist by default. Before scheduling, run `sudo cubevsmapdump --map global_egress` on each new node. Check that hosts and control-plane services are protected and that only intended global-allowlist entries apply. If compute nodes or control-plane services use public IPs, add those addresses as `IP/32` or CIDRs to the denylist. For private host ports, add `<nodeIP>:<hostPort>:tcp` to the global allowlist. If sandboxes must reach cluster Service or Pod addresses, including the CubeProxy ClusterIP, add the corresponding CIDR or `IP:port:tcp` to `cubeNode.operatorAllowOut`. Fresh nodes use `dns_learn_server_ip_check_enabled: true`.
- [Kubernetes Deployment Overview](./index.md)
- [Architecture](./architecture.md)
- [Upgrade](./upgrade.md)
- [FAQ](./faq.md)
- [Connect Clients to the Cluster](../multi-node-deploy.md#connect-clients-to-the-cluster)
- [WebUI Console](../webui.md)
- [Authentication](../authentication.md)
