# Upgrade

CubeSandbox control-plane services run as stateless Deployments and roll with standard `helm upgrade`. On the compute plane, the Operator manages node-local workloads per node and supports unified batched blue-green / canary upgrades via `nodeRollout`. **Updating `cube-node` runtime images or changing its Pod template recreates the Big Pod**, so for production compute-node upgrades we **strongly recommend batched blue-green / canary rolling upgrades** — dividing existing compute nodes into groups, upgrading and verifying one batch at a time, and shifting traffic cleanly to keep blast radius strictly bounded.

## Choosing an upgrade path

| Scenario | Recommended approach | Impact on running sandboxes |
| --- | --- | --- |
| Compute-node runtime upgrade (production) | **[Batched blue-green / canary rolling upgrade](#blue-green-batched-rolling-upgrade-for-compute-nodes-recommended)** | **Bounded risk**: unselected batches stay untouched; pre-draining the target batch achieves zero disruption, or `pause-resume` pauses and resumes sandboxes automatically |
| Control-plane-only upgrade | **[Control-plane-only upgrade](#control-plane-only-upgrade)** | **None** (compute rollouts are frozen; only control-plane Deployments roll) |
| Toolchain artifacts only (shim / kernel / guest) | Bump only the matching Installer image tags (can also be batched via `nodeRollout`) | **None** (Big Pod is not recreated; affects newly created sandboxes only) |

::: tip Before you upgrade
- **Preserve egress settings:** Back up each node's `Cubelet/dynamicconf/conf.yaml`. Same-node upgrades preserve node-local network settings, including `common.dns_learn_server_ip_check_enabled` (missing key staged as `false`). After upgrade the node keeps the previous DNS learning path until an operator sets that key to `true`. See [platform global egress policy](../network-policy.md#platform-global-egress-policy). Keep DNS and the global allowlist `cubeNode.operatorAllowOut` in `-f runtime-values.yaml` on every upgrade; use `[]` to clear the allowlist.
- **Compute-node kernel:** CubeEgress requires Linux kernel **≥ 5.4.259** on compute nodes. See [Egress Proxy · Host kernel](../security-proxy.md#host-kernel).
- **Upgrade Cubelet and CubeEgress together:** Shared-IP L3 fallback is written by CubeVS into `ingress_sessions` and read by CubeEgress. In the same compute-node upgrade, apply the new chart and bump `images.nodeInit`, `images.cubelet`, and `images.cubeEgress`. The chart mounts only the host directory `/sys/fs/bpf/cube-egress` into CubeEgress, and node-init creates that directory. CubeEgress keeps `CAP_SYS_ADMIN` and root workers so it can look up `ingress_sessions`. The chart sets CubeEgress `seccompProfile: RuntimeDefault`; Docker and containerd RuntimeDefault allow `bpf()` when the container has `CAP_SYS_ADMIN`. Cubelet still pins `ingress_sessions` at `/sys/fs/bpf/ingress_sessions` and publishes a second pin of the same map at `/sys/fs/bpf/cube-egress/ingress_sessions`. After that subdirectory is mounted at `/sys/fs/bpf`, CubeEgress sees `/sys/fs/bpf/ingress_sessions`. After opening that map, the master process and worker 0 allow lookup, `BPF_OBJ_GET`, and map info so a replaced export pin can trigger a reload; other workers may only lookup. CubeEgress waits up to 10 seconds for the host export pin `/sys/fs/bpf/cube-egress/ingress_sessions` (container path `/sys/fs/bpf/ingress_sessions`). If that pin is still missing, named L7 rules keep serving, L3 fallback stays closed, and `/admin/v1/health` reports `fallback_ready: false`. When the pin later appears, worker 0 reloads nginx. After Cubelet recover re-attaches the TAP program, it converges leftover `/56` and `/48` L7 rows to `/58` and bumps `policy_version` only when that rewrite happened, so established L7 sessions restamp. Until that converge finishes, a leftover `/56` or `/48` L7 row can hide a shorter L3 allow during the `/56` fallback lookup.
- **Global egress:** Reusing an existing node file preserves the whole `common.global_egress_policy` block, including missing fields. An absent or `null` block stays disabled with no list. New nodes without an old file enable the global denylist by default with 14 IPv4 CIDRs. To let sandboxes reach a service inside a denied range, add that service's CIDR, single IP as `IP/32`, or `IP+protocol+port` to the global allowlist `cubeNode.operatorAllowOut`. After a new node enables this denylist, sandboxes that must reach cluster Service or Pod addresses, including the CubeProxy ClusterIP, need the corresponding CIDR or `IP:port:tcp` on that allowlist. Node IPv4 DNS is added to the allowlist for TCP/UDP 53 only, so a successful ClusterIP lookup still needs an allowlist entry for the later connection. The chart Service CIDR preflight checks that the sandbox CIDR stays disjoint from the cluster Service CIDR. Sandbox egress to Service or Pod ranges is a separate `cubeNode.operatorAllowOut` setting. If compute nodes or control-plane services use public IPs, add those addresses as `IP/32` or CIDRs to the denylist. If denies were already enabled, check overlapping global-allowlist entries and explicit node DNS (TCP/UDP 53): the longest matching mask wins, and a winning allowlist match still requires sandbox policy, including L7. Verify `sudo cubevsmapdump --map global_egress` on a canary. Rolling back to the deny-only version restores deny precedence and may break access. If `conf.yaml` is missing on a node that already has a Cubelet binary, staging stops; restore the file before retrying.
- **Upgrading from `v0.9.0` or earlier:** Configure the intended `deny_out` CIDRs before enabling enforcement. If compute nodes or control-plane services use public IPs, add those public IPs as `IP/32` or CIDRs to the denylist. Sandbox DNS grants still require domain or L7 domain rules. Test `dns_learn_server_ip_check_enabled: true` on a canary and verify `dns_learn_ipchk` before rollout. See the [upgrade plan](../network-policy.md#upgrade-from-v0-9-0).
- **Upgrading from `v0.8.0` or earlier to `v0.9.0`**: Compute workloads moved from legacy DaemonSets to per-node StatefulSets, so existing sandboxes on old nodes cannot be preserved across the upgrade. See [Migrating from legacy DaemonSets (`v0.8.0` to `v0.9.0`)](#migrating-from-legacy-daemonsets) first.
- If your upgrade includes database schema changes (especially upgrading PostgreSQL from `v0.8.0` or earlier), review [Database and version migration notes](#database-and-version-migration-notes) first.
- Change only the image `tag` keys you intend to bump in `runtime-values.yaml`. See [Workload boundaries and recreate rules](#workload-boundaries-and-recreate-rules) to check which workload each image targets.
- This release enables Cubestor by default. A cluster that had it off must set `cubeCubestor.enabled: false` to upgrade without turning it on.
- This release emits control-plane business logs to `stdout`/`stderr` by default. Set `controlPlane.logs.console.enabled=false` to keep container-local file logging (only `cubeProxy.logs.hostPath` stays on the host); see [Database and version migration notes](#database-and-version-migration-notes) for upgrade details.
- This release defaults new sandboxes to `restartPolicy: OnFailure` and disables the implicit `envd` liveness probe by default. To keep the previous behavior, set `controlPlane.master.defaultRestartPolicy: Never` in `runtime-values.yaml` and/or `common.default_liveness_probe.enabled: true` in `Cubelet/dynamicconf/conf.yaml`.
- This release disables host directory mounts by default on fresh installs. Existing clusters keep their current setting automatically when upgrading with this chart (set `hostMount.enabled: false` to turn it off); for offline/GitOps renders (`helm template`, Argo CD, Flux), set `hostMount.enabled` explicitly (`true` to keep host-mount enabled).
:::

**Crossing the lifecycle coordinator change is not a rolling upgrade.** Fence lifecycle writes and ingress wake requests. Drain work accepted by the old coordinator and suspend any automation that could recreate it. Then delete its Deployment using foreground propagation and wait for all of its ReplicaSets and Pods to disappear. Scaling the Deployment to zero is not enough.

The chart checks for these resources by release instance and component labels in the target namespace. It does not delete them or check other releases or namespaces. Use `helm upgrade --dry-run=server` with your release, chart and namespace to run the live check; `helm template` cannot do this. Upgrade `cube-master` before `cube-api`; when upgrading directly from `v0.8.0` (before route dial-field stripping on pause), manually `resume` or `connect` pre-existing paused sandboxes if you rely on traffic wake. Rollback requires the reverse handoff and matching control-plane, node, proxy, chart and configuration versions; `helm rollback` alone is not enough. Follow [Sandbox lifecycle](../lifecycle.md) before the steps below.

---

## Blue-green / batched rolling upgrade for compute nodes (recommended)

Use `nodeRollout` to roll **existing compute nodes** in controlled batches — either by label groups (such as green / blue) or by explicit node names:

- **Isolated blast radius**: Each `helm upgrade` replaces only the changed compute workloads on the selected batch. **All other batches remain on the old version with zero restarts or disruption.**
- **Two drain options per batch**:
  - **Zero-disruption cutover (recommended for sensitive production workloads)**: Isolate the target batch with `cubeopscli node isolate` so new sandboxes land on the other batches, wait for existing sandboxes on the target batch to finish naturally, then upgrade that batch.
  - **Automatic pause-resume (default)**: If workloads tolerate a brief pause and reconnect, run `helm upgrade` directly; the Operator isolates each node, pauses running sandboxes, replaces the Pod, and resumes only the sandboxes paused by the upgrade.
- **No duplicate restarts**: Once the first batch is verified, move on to the remaining batches — nodes already on the target template are **not** restarted again.

```mermaid
flowchart LR
  A["1. Group existing compute nodes<br/>(e.g. green / blue or explicit batches)"] --> B["2. Upgrade first batch (green)<br/>(blue keeps serving on old version)"]
  B --> C["3. Verify green nodes Ready<br/>&amp; test sandbox creation"]
  C --> D["4. Shift traffic to green<br/>&amp; upgrade remaining batch (blue)"]
  D --> E["5. Clear rollout filters<br/>&amp; run helm test"]
```

### Rollout scope options

Control which existing compute nodes `helm upgrade` rolls via `nodeRollout` (defaults to all compute nodes):

| Option | Default | Description |
| --- | --- | --- |
| `enabled` | `true` | Set to `false` to freeze all existing compute nodes (no Big Pod restarts); ideal for control-plane-only upgrades |
| `nodes` | `[]` | Target specific nodes by Kubernetes node name (CubeSandbox node ID) or `InternalIP` |
| `nodeSelector` | `{}` | Select a rollout batch by node labels (e.g. blue/green groups); intersected with `nodes` when both are set |
| `excludeNodes` | `[]` | Skip specific nodes; takes precedence over `nodes` and `nodeSelector` |

### Step 1: Group existing compute nodes into batches

For multi-node clusters, label existing compute nodes into groups (for example, `green` and `blue`, or staged batches like `canary` / `batch-1` / `batch-2`):

```bash
# First batch (green / canary group; start with a small subset)
kubectl label nodes <worker-01> <worker-02> cube.tencent.com/upgrade-group=green --overwrite

# Second batch (blue / remaining nodes)
kubectl label nodes <worker-03> <worker-04> cube.tencent.com/upgrade-group=blue --overwrite
```

> For small clusters, you can skip labeling and list node names directly under `nodes` in the Step 2 batch file.

### Step 2: Update image tags and upgrade the first batch (green)

Update the target image `tag` values in your local `runtime-values.yaml` (the same values file used during installation):

```yaml
images:
  cubelet:
    tag: v1.0.0-rc2
  cubeEgress:
    tag: v1.0.0-rc2
  nodeInit:
    tag: v1.0.0-rc2
  # Add control-plane or toolchain tags only if upgrading them together, e.g.:
  # master:
  #   tag: v1.0.0-rc2
  # cubeShim:
  #   tag: v1.0.0-rc2
```

This release's shared-IP L3 fallback needs those three tags in the same compute-node upgrade. See the tip at the top of this page.

Keep batch filters out of `runtime-values.yaml`. Put this release's scope in a separate file, for example `rollout-green.yaml`:

```yaml
nodeRollout:
  nodeSelector:
    cube.tencent.com/upgrade-group: green
```

To select nodes by name or `InternalIP` instead, replace `nodeSelector` with `nodes: [worker-01, worker-02]`. Apply the batch file last, after your base and any environment overrides. The blue batch stays on its old version:

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml -f rollout-green.yaml --wait --timeout 20m
```

### Step 3: Verify the green batch

Confirm the green nodes' `cube-node` Pods are running the new image and are `Ready`:

```bash
kubectl get pods -n cube-system -l app.kubernetes.io/component=cube-node -o wide
kubectl get statefulset -n cube-system -l app.kubernetes.io/component=cube-node
```

Confirm the green nodes re-registered as healthy in CubeOps, then create a test sandbox to verify behavior:

```bash
kubectl -n cube-system exec deploy/cube-cubemastercli -- \
  sh -lc 'cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" node list'
```

If `helm upgrade` fails, inspect the logs via `kubectl logs -n cube-system job/<release>-node-rollout-wait-...` (image pull failures report the exact node, container, and image), fix the issue, and rerun `helm upgrade`.

### Step 4: Shift and upgrade the remaining batch (blue)

Once the green batch is verified and serving traffic cleanly, use a `rollout-blue.yaml` with the blue label or node list:

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml -f rollout-blue.yaml --wait --timeout 20m
```

Repeat for additional batches. Once every batch is upgraded, omit the batch file to restore the default full-fleet scope (**nodes already on the target version are not restarted**):

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml --wait --timeout 20m
```

### Step 5: Final verification

```bash
helm test cube -n cube-system --timeout 20m --logs
```

### Rolling back a batch

If you detect an issue during green-batch verification, the blue batch remains completely unaffected:

- **Isolate the affected batch**: `cubeopscli node isolate <worker-01> <worker-02>` so new traffic stays on the untouched blue nodes.
- **Revert the version**:
  - If the target historical revision had compute rollouts enabled and included the green nodes, run `helm rollback cube <revision> -n cube-system --wait --timeout 20m` (blue nodes already on that revision are not restarted).
  - If that revision was frozen or excluded the green nodes, use `helm upgrade` to reapply the previous image tags with the green batch explicitly targeted so those nodes are not left frozen.
- **Canceling an active `pause-resume` rollout**: Reapply the previous settings with a chart and Operator that support `pause-resume` so the Operator restores paused sandboxes and clears its isolation.

### Key behaviors and operational notes

- **Default `pause-resume` strategy**: Before replacing a `cube-node` Pod, the Operator isolates the node and pauses running sandboxes, then **resumes only the sandboxes paused by the upgrade** once the new Pod is healthy. Fixed Pod IPs are not required, and **existing network connections are not preserved** (clients must reconnect). Snapshots with a ready remote copy may restore to another compatible node if the original is unavailable.
- **Concurrency and timeouts**: `nodeRollout.maxUnavailable` (default `1`) limits how many compute nodes update concurrently across all compute workloads. For high-density nodes, tune `drainTimeoutSeconds`, `pauseConcurrency`, and `resumeConcurrency` under `nodeRollout.upgradeStrategy.pauseResume`, and increase both `nodeRollout.rolloutTimeoutSeconds` and Helm `--timeout`. A drain timeout blocks Pod replacement.
- **Persisted rollout filters**: When using `--reuse-values`, explicitly clear any rollout filters you no longer need. `nodeRollout.enabled=false` cannot be combined with non-empty `nodes`, `nodeSelector`, or `excludeNodes`.
- **Strict node matching**: An unmatched entry in `nodes` or a filter matching zero compute nodes fails `helm upgrade` immediately to prevent accidental changes.
- **Retries and verification scope**: After fixing image pull errors, simply rerun `helm upgrade`. `helm upgrade --wait` waits only for the current batch; `helm test` checks the health of all nodes in the cluster.

### Pause snapshot upload policy

The default (`uploadPolicy: local`) fits most clusters: Big Pod upgrades resume locally without restarting storage Pods, while upgrading an independent storage workload (JuiceFS or Cubestor) waits for its pause snapshots to finish uploading first.

Set `uploadPolicy: upload` if you also want Big Pod upgrades to wait for remote pause snapshots (for example, to preserve cross-node recovery):

| What is being upgraded? | `local` (default) | `upload` |
| --- | --- | --- |
| Big Pod only | Resume locally without waiting for remote uploads (independent storage Pods stay running) | Wait for remote pause snapshots to upload before replacing the Big Pod |
| Independent storage (JuiceFS / Cubestor) | Wait for pause snapshots on the storage being replaced to upload | Wait for all remote pause snapshots to upload before replacing storage |

```yaml
nodeRollout:
  upgradeStrategy:
    pauseResume:
      uploadPolicy: upload
      uploadTimeoutSeconds: 600 # Upload wait timeout, separate from drainTimeoutSeconds
```

- Changing `uploadPolicy` or `uploadTimeoutSeconds` does not change Pod templates, but can unblock a rollout already waiting for uploads.
- After an upload timeout, the Operator does not replace Pods automatically, even if uploads finish later. Increase `uploadTimeoutSeconds` to continue the rollout, or reapply the previous workload settings to cancel it and resume sandboxes.
- When raising timeouts, make sure `nodeRollout.rolloutTimeoutSeconds` and Helm `--timeout` cover both drain and upload.

::: tip Alternative: scaling in fresh nodes to replace old ones
Use this approach only after [the first migration to unified compute workloads](#migrating-from-legacy-daemonsets) is complete.

If your cluster has spare capacity and you prefer not to wait for existing nodes to drain before shifting traffic, you can also use `nodeRollout.enabled=false`: run `helm upgrade` with `nodeRollout.enabled=false` to freeze existing nodes and update the template → provision and label new compute nodes with `cube.tencent.com/cube-node=true` (include `allow-pvm-bootstrap=true` in the same command if the node needs PVM) → verify the new nodes, isolate the old ones, and unlabel/retire the old nodes once drained → re-enable `nodeRollout.enabled=true`.
:::

---

## Control-plane-only upgrade

> If you are upgrading from `v0.8.0` or earlier, complete [Migrating from legacy DaemonSets](#migrating-from-legacy-daemonsets) first before using control-plane-only upgrades.

To upgrade only control-plane services (such as `cube-api`, `cube-master`, `cube-ops`, or `cube-webui`), set `nodeRollout.enabled=false` to freeze all existing compute nodes (no compute Pods are restarted):

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system -f runtime-values.yaml --wait \
  --set-string images.api.tag=<tag> \
  --set nodeRollout.enabled=false
```

Verify control-plane Deployments rolled cleanly:

```bash
kubectl get deploy -n cube-system
kubectl rollout status deploy/cube-master -n cube-system
```

---

## Workload boundaries and recreate rules

The Operator manages the following per-node workloads. For routine releases, **change only the image tags for the components you are upgrading** to avoid unintentional Big Pod recreations. `component-otelcol` is a separate DaemonSet, outside compute rollouts.

### Image key reference

| Component to upgrade | Workload | Values image key | Recreates Big Pod? |
| --- | --- | --- | --- |
| `cubelet` (includes embedded network runtime) | **Big Pod** (`cube-node` StatefulSet) | `images.cubelet` | **Yes** |
| `cube-egress` (L7 proxy) | **Big Pod** (`cube-node` StatefulSet) | `images.cubeEgress` | **Yes** |
| `cube-egress-net` (host TPROXY rules) | **Big Pod** (`cube-node` StatefulSet) | `images.cubeEgressNet` | **Yes** |
| `wait-node-prep` init / Bootstrap ready marker | **Big Pod** / **Bootstrap** / **JuiceFS** / **Cubestor** | `images.waitNodePrep` | **Yes** |
| shim / kernel / guest artifacts / sandbox agent disk | **Installer** (`cube-node-installer`) | `images.cubeShim`, `images.cubeKernel`, `images.cubeGuest`, `images.cubeAgent` | No |
| node-init / node preflight logic | **Bootstrap** (`cube-node-bootstrap`) | `images.nodeInit` | No |
| PVM host kernel-swap scripts | **PVM** (`cube-node-pvm`) | `images.pvmHostBootstrap` | No (node may reboot on policy changes) |
| Node-local JuiceFS mount | **JuiceFS** (`cube-juicefs`) | `images.juicefs` | Only if the Big Pod template also changes; both share one pause/resume cycle |
| Node-local Cubestor mount & daemon | **Cubestor** (`cube-cubestor`) | `images.cubestord`, `images.juicefs` | Only if the Big Pod template also changes; both share one pause/resume cycle |
| Node telemetry | **Node Collector** (`node-otelcol`) | `observability.otelCollector.image` | No |

This release's shared-IP L3 fallback needs `images.cubelet` and `images.cubeEgress` bumped together in the same compute-node upgrade, plus `images.nodeInit` so bootstrap creates `/sys/fs/bpf/cube-egress`. See the tip at the top of this page.

### Other changes that recreate the Big Pod

Beyond Big Pod image bumps, the following changes also alter the Pod template and recreate Big Pods (schedule them in a maintenance window or roll them out in batches):

- Adding or removing Big Pod containers, or editing container names, `volumeMount`, `securityContext`, or resource settings
- Changing `cubeNode.env`, `cubeNode.podAnnotations`, network-related env, or `global.timezone`
- Changing `wait-node-prep` env or mounts
- Manually deleting a `cube-node` Pod

---

## Special maintenance and recovery operations

The sections below cover infrequent infrastructure changes, recovery procedures, and legacy migrations. They are not required for routine image upgrades.

### Restarting a compute workload

To restart a node's Big Pod, JuiceFS, or Cubestor workload without rolling out template changes, delete its Pod normally (one node at a time, waiting for the replacement to become Ready and sandboxes to recover before proceeding):

```bash
kubectl -n cube-system delete pod <pod-name>
```

The Operator pauses running sandboxes and resumes them once the replacement Pod is ready. This works even when `nodeRollout.enabled=false` and does not apply pending template changes. Manual deletion is limited by the Pod's termination grace period. To ensure snapshots finish uploading before storage is replaced, use `helm upgrade`.

- **Do not use `--force` or `--grace-period=0`**: forced deletion skips sandbox pause, losing unsnapshotted memory and potentially leaving orphaned sandbox runtimes in Pod network mode.
- **Do not run `kubectl drain` directly on active compute nodes**: PodDisruptionBudgets block eviction; follow **Retiring a compute node** below for node maintenance.

### Upgrading the PVM host kernel on existing nodes

Routine `helm upgrade` does **not** upgrade the host kernel or reboot nodes that already run a PVM kernel (only newly added PVM nodes install the kernel and reboot automatically).

To upgrade existing PVM nodes during a maintenance window, roll them out one node or batch at a time:

1. Isolate the target node so it stops accepting new sandboxes: `cubeopscli node isolate <node>`, plus `kubectl cordon <node>`. The upgrade pauses existing sandboxes and waits for JuiceFS / Cubestor pause snapshots to finish uploading before reboot. Migrate or remove sandboxes first if you want a shorter window.
2. Mark the node for maintenance so the upgrade is authorized to reboot it:

```bash
kubectl taint node <node> cube.tencent.com/pvm-not-ready=maintenance:NoSchedule --overwrite
```

3. Upgrade only the targeted node(s):

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system -f runtime-values.yaml --wait --timeout 20m \
  --set bootstrap.pvmHostKernel.upgradePolicy=Always \
  --set "nodeRollout.nodes={<node>}"
```

   The upgrade stops before draining, changing kernels, or rebooting any node without the `maintenance` taint.

4. After the node reboots, confirm the new kernel (`uname -r`) and `modprobe kvm_pvm`. The maintenance taint is cleared automatically once the node is ready. Uncordon the node, repeat for the remaining batches, and return `bootstrap.pvmHostKernel.upgradePolicy` to its default (`IfAbsent`) when finished.

### Retiring a compute node

1. Isolate the node and stop scheduling: `cubeopscli node isolate <node>` and `kubectl cordon <node>`.
2. Drain existing sandboxes; run `cubeopscli node rm --dry-run <node>` to confirm no sandboxes or pending uploads remain.
3. Remove the compute label: `kubectl label nodes <node> cube.tencent.com/cube-node-`.
4. Wait for the Big Pod to disappear and the node to be removed from `cubeopscli node list` (the Operator handles isolation verification, upload waiting, Pod scale-down, TKE `VpcIPClaim` cleanup, and `node rm` automatically).

> In an emergency, annotate the Kubernetes Node with `cube.tencent.com/force-retire=true` to bypass the healthy-node drain gate.

::: tip Switching a non-PVM compute node to PVM
In-place conversion of a running non-PVM compute node is not supported because sandbox templates use different guest kernels. Migrate sandboxes off the node and follow the retirement steps above, reinstall the OS, and rejoin the cluster with both `cube.tencent.com/cube-node=true` and `cube.tencent.com/allow-pvm-bootstrap=true` to run PVM bootstrap.
:::

::: tip Permanently lost TKE nodes
On TKE, if a Node is missing or stays `NotReady`, the Operator retains its `VpcIPClaim` and zero-replica StatefulSet. Confirm the old instance is stopped and its CNI attachment is gone before manually deleting the claim and StatefulSet.
:::

### Recovering a stalled Big Pod rollout

Roll back to a healthy revision:

```bash
helm rollback cube <revision> -n cube-system --wait --timeout 20m
```

After rollback, the Operator automatically replaces the stuck Pod. Alternatively, revert `runtime-values.yaml` to the previous settings and rerun `helm upgrade`.

### Switching the Big Pod network mode

`cubeNode.hostNetwork` defaults to `false` (**recommended Pod network**, which avoids conflicts with Cilium/Calico CNIs and host services; see [Install · cube-node networking](./install.md#_8-3-cube-node-networking-and-pod-recreation)). Setting it to `true` uses the node IP and requires `pause-resume`; verify up front that it does not conflict with your CNI, host services, runtime ports, or host routes.

Switching network modes is **not** a rolling upgrade, and **switching `hostNetwork` mode requires rebooting the compute node machines** to completely clear stale host networking state:

1. Keep the old network settings active. Stop new sandbox placement, drain the compute nodes, and remove their compute labels so the Operator retires their `cube-node` StatefulSets (if `nodeRollout.deleteOnUnlabel=false`, enable it first under the **old** network settings).
2. Confirm the old StatefulSets and Pods are gone (on TKE, also confirm retained `VpcIPClaim`s from Pod network mode are removed), then **reboot the compute node machines**.
3. Run `helm upgrade` with the new `cubeNode.hostNetwork` value. While Helm waits, confirm the `cube-node-template` ConfigMap reflects the new mode, then restore the compute labels. Wait for nodes to register, run `helm test`, and restore sandbox placement.

Do not use the legacy host cleanup script for a mode switch (it deletes runtime data), and do not use cross-mode `helm rollback` or `--atomic`.

### Changing independent storage enablement or configuration

Applies to `cubeJuiceFS` and `cubeCubestor`:

- **Routine rollouts**: Once enabled, changes to images, mount options, or Cubestor daemon settings follow `nodeRollout`; the Operator waits for pause snapshots on that storage backend to finish uploading before replacing the storage Pod. The Big Pod is recreated alongside storage only when its own template also changes (for example, changing `cubeCubestor.frontend.type` or `port`), sharing one pause/resume cycle.
- **Enabling or disabling**: To enable or disable JuiceFS or Cubestor on an existing release, drain compute nodes first, use an unfiltered `nodeRollout`, and temporarily set `lifecycleChangeAck: true` (`cubeJuiceFS.lifecycleChangeAck` or `cubeCubestor.lifecycleChangeAck`). Before disabling, remove all sandboxes backed by that storage (including paused ones) and confirm there are no pending uploads. Remove the acknowledgement and run `helm upgrade` once more afterward to clear it without restarting workloads.

**Do not switch the underlying storage backend during a routine rolling upgrade.** Helm does not migrate data when you change the object storage, metadata backend, or volume name (`volumeName`), so switching directly can make existing sandboxes, snapshots, and templates inaccessible. Drain compute nodes and complete data migration separately before switching.

### Changing PVM kernel pattern / boot args (will reboot)

Routine bumps of only `images.pvmHostBootstrap` with a matching fingerprint generally do **not** reapply the `pvm-not-ready` gate or reboot nodes.

When changing `bootstrap.pvmHostKernel.bootArgs` or the kernel pattern, select the PVM nodes with `nodeRollout`, drain their sandboxes, and apply a maintenance gate (`value=maintenance`) before `helm upgrade`. The PVM phase can reboot nodes and does not preserve their running sandboxes. If the old and new PVM kernels use different naming series, first widen `desiredKernelPattern` so it matches both the current and target kernels (for example `cubesandbox\.\(oc9\|oc10\|pvm\.host\)`), and narrow it only after every PVM node has finished the batched upgrade:

```bash
# 1. Confirm CNI and kube-proxy tolerate this NoSchedule taint
kubectl taint node <pvm-node> \
  cube.tencent.com/pvm-not-ready=maintenance:NoSchedule --overwrite

# 2. Update bootstrap.pvmHostKernel in runtime-values.yaml, then upgrade
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml
```

After the node reboots and the new PVM init confirms the live fingerprint matches, it clears the maintenance taint automatically. To disable PVM on a node, remove its `allow-pvm-bootstrap` label (do not rely on changing `cubeNode.pvmGuestKernel.enabled=false` alone). See [Architecture · PVM](./architecture.md#pvmcube-node-pvm).

### Database and version migration notes

::: warning Database schema migrations
- For MySQL and PostgreSQL, complete required schema migrations before routing traffic to upgraded components that depend on the new schema. CubeMaster, CubeOps, and CubeTemplateCenter run migrations automatically at startup; with `CUBE_AUTO_MIGRATION=false`, apply migrations out of band first.
- **PostgreSQL upgrades from `v0.8.0` or earlier**: A migration that adds a column (`ADD COLUMN`) can cause cached reads on older connections to fail with `SQLSTATE 0A000` ([Issue #2380](https://github.com/TencentCloud/CubeSandbox/issues/2380)). Drain and stop every old instance reading affected tables before starting upgraded components or running out-of-band migrations (note that CubeOps defaults to `RollingUpdate` with `maxSurge: 1`, and multi-replica CubeMaster with `RollingUpdate` can also overlap old and new Pods). Resume traffic after migrations complete and fresh connections are established.
:::

::: warning Private sandboxes updated before GHSA-hrph-w9wm-p3hg
- On affected versions, a network update that omitted `allowPublicTraffic` cleared it from the stored create spec while the running sandbox stayed private. This fix makes inbound settings create-only and keeps their create-time values, but **does not backfill** specs that were already cleared.
- After upgrading, recreate any private sandbox that received such an update before forking or cloning it. Sending `"allowPublicTraffic": false` in a later update no longer repairs the spec — the field is ignored. Until the sandbox is recreated, treat a fork response with no `trafficAccessToken` as a public sandbox.
:::

::: info Control-plane console logging (default on)
- **Rollout and mixed versions**: The first upgrade rolls all five control-plane Deployments. During a mixed-version rollout, keep `controlPlane.logs.console.enabled=false` until all control-plane images are updated.
- **Local retention**: Container logs follow kubelet CRI rotation and are lost when a Pod is recreated. For durable retention, enable centralized component log collection (see [Observability](../observability.md)).
- **External CubeProxy log shippers**: In console mode, CubeProxy writes access and error logs to `stdout`/`stderr` instead of `cubeProxy.logs.hostPath`. Update external log agents to collect container logs from `/var/log/pods` and clean up old host-path files, or set `controlPlane.logs.console.enabled=false` to keep CubeProxy host-path file collection (other control-plane components write container-local files in that mode; `cubeProxy.logs.hostPath` is retained for backward compatibility).
- **Access control**: CubeProxy access logs (including request paths and query parameters) are visible through `kubectl logs`; review namespace Pod-log RBAC in shared clusters.
:::

::: info Legacy cutover order (cube-master to cube-ops)
Only relevant when migrating from legacy deployments without CubeOps to the CubeOps architecture:
1. Bring **CubeOps** up first and verify it is reachable (new cubelets fail-fast if `meta_server_endpoint` is unreachable).
2. Bring **CubeMaster** up after CubeOps (CubeMaster fails-fast if `cube_ops_addr` is configured and unreachable).
3. Do not mix old cubelets (reporting to `:8089`) and new cubelets (reporting to `:3010`) in the same cluster during the cutover; replace nodes cleanly or stop the compute plane before switching.
:::

### Migrating from legacy DaemonSets

Applies to clusters upgrading from `v0.8.0` or earlier to `v0.9.0`. Compute workloads moved from legacy DaemonSets to Operator-managed per-node StatefulSets. **This cross-version upgrade is not a live migration — all existing sandboxes on the old compute nodes must be cleared before upgrading.**

**Note**: Prepare your `runtime-values.yaml` against the new Chart defaults and **do not use `--reuse-values`** for this cross-version migration. Keep the default full-fleet `nodeRollout` settings (no node filters or freeze) for the first migration; batched canary upgrades and freeze mode are available afterward.

After draining, use the following command to remove the legacy compute DaemonSets. This example assumes release `cube` in namespace `cube-system`; verify and substitute your actual rendered names and namespace before running it.

```bash
kubectl -n cube-system delete daemonset --ignore-not-found \
  cube-node cube-ops-agent cube-node-bootstrap cube-node-installer \
  cube-node-pvm cube-juicefs cube-node-otelcol
```

**Recommended path (install `v0.9.0` on fresh compute nodes):**

Because Kubernetes deployments prior to `v0.9.0` were preview releases, we recommend moving to clean compute nodes instead of migrating old hosts in place:

1. Isolate the old compute nodes, wait for in-flight scheduling to finish, and **clear/destroy all existing sandboxes** on them (see [Node Operations](../node-operations.md)).
2. Remove the legacy compute DaemonSets using the command above, wait for their Pods to exit, then unlabel and retire the old compute nodes.
3. Provision, label, and taint the new compute nodes. Migrate values as in step 3 below and set `cubeNode.hostNetworkChangeAck: true` for the first upgrade of an existing release.

**Alternative path (reusing existing compute nodes in place):**

If you must reuse the original machines, follow these steps:

1. Isolate compute nodes, wait for in-flight scheduling to finish, and destroy all existing sandboxes (see [Node Operations](../node-operations.md)).
2. Remove the legacy compute DaemonSets using the command above, wait for old Pods to exit, and run `cleanup-node-host.sh` on drained nodes with `CUBE_NETWORK_CIDR` set to the old sandbox CIDR. If you are also switching `cubeNode.hostNetwork` mode, **reboot the compute node machines**.
3. Remove legacy `cubeNode.workloadMode` and per-component `updateStrategy` settings if present. Choose `cubeNode.hostNetwork` and configure rollout options under top-level `nodeRollout` if needed. Upgrade once with `cubeNode.hostNetworkChangeAck: true`, then remove the acknowledgement (it does not change the Pod template).
4. Run `helm test` and verify the Operator-managed StatefulSets before restoring scheduling.

Do not use `helm rollback` or `--atomic` to revert to a legacy DaemonSet revision.

### Clean uninstall and reinstall (last resort)

```bash
helm uninstall cube -n cube-system
sudo ./deploy/kubernetes/chart/scripts/cleanup-node-host.sh
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system -f runtime-values.yaml
```

This removes Chart-managed Kubernetes objects; hostPath data and host kernel changes require the cleanup script and platform runbooks separately.

---

## Next steps

- [Architecture](./architecture.md)
- [Helm Install](./install.md)
- [Node Operations](../node-operations.md)
- [FAQ](./faq.md)
