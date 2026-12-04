# Upgrade

CubeSandbox control-plane services run as stateless Deployments and roll with standard `helm upgrade`. On the compute plane, the Operator manages one `cube-node` StatefulSet (Big Pod) per compute node. **Updating `cube-node` runtime images or changing its Pod template recreates the Big Pod**, so for production compute-node upgrades we **strongly recommend batched blue-green / canary rolling upgrades** — dividing existing compute nodes into groups, upgrading and verifying one batch at a time, and shifting traffic cleanly to keep blast radius strictly bounded.

## Choosing an upgrade path

| Scenario | Recommended approach | Impact on running sandboxes |
| --- | --- | --- |
| Compute-node runtime upgrade (production) | **[Batched blue-green / canary rolling upgrade](#blue-green-batched-rolling-upgrade-for-compute-nodes-recommended)** | **Bounded risk**: unselected batches stay untouched; pre-draining the target batch achieves zero disruption, or `pause-resume` pauses and resumes sandboxes automatically |
| Control-plane-only upgrade | **[Control-plane-only upgrade](#control-plane-only-upgrade)** | **None** (compute rollouts are frozen; only control-plane Deployments roll) |
| Toolchain artifacts only (shim / kernel / guest) | Bump only the matching Installer image tags | **None** (Big Pod is not recreated; affects newly created sandboxes only) |

::: tip Before you upgrade
- **Upgrading from `v0.8.0` or earlier to `v0.9.0`**: Compute workloads moved from legacy DaemonSets to per-node StatefulSets, so existing sandboxes on old nodes cannot be preserved across the upgrade. See [Migrating from legacy DaemonSets (`v0.8.0` to `v0.9.0`)](#migrating-from-legacy-daemonsets) first.
- If your upgrade includes database schema changes (especially upgrading PostgreSQL from `v0.8.0` or earlier), review [Database and version migration notes](#database-and-version-migration-notes) first.
- Change only the image `tag` keys you intend to bump in `runtime-values.yaml`. See [Workload boundaries and recreate rules](#workload-boundaries-and-recreate-rules) to check which workload each image targets.
:::

**Crossing the lifecycle coordinator change is not a rolling upgrade.** Fence lifecycle writes and ingress wake requests. Drain work accepted by the old coordinator and suspend any automation that could recreate it. Then delete its Deployment using foreground propagation and wait for all of its ReplicaSets and Pods to disappear. Scaling the Deployment to zero is not enough.

The chart checks for these resources by release instance and component labels in the target namespace. It does not delete them or check other releases or namespaces. Use `helm upgrade --dry-run=server` with your release, chart and namespace to run the live check; `helm template` cannot do this. Rollback requires the reverse handoff and matching control-plane, node, proxy, chart and configuration versions; `helm rollback` alone is not enough. Follow [Sandbox lifecycle](../lifecycle.md) before the steps below.

---

## Blue-green / batched rolling upgrade for compute nodes (recommended)

Use `cubeNode.statefulSet.rollout` to roll **existing compute nodes** in controlled batches — either by label groups (such as green / blue) or by explicit node names:

- **Isolated blast radius**: Each `helm upgrade` replaces `cube-node` Big Pods only on the selected batch. **All other batches remain on the old version with zero restarts or disruption.**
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

Control which existing compute nodes `helm upgrade` rolls via `cubeNode.statefulSet.rollout` (defaults to all compute nodes):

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

> For small clusters, you can skip labeling and specify node names directly in Step 2 via `cubeNode.statefulSet.rollout.nodes={worker-01}`.

### Step 2: Update image tags and upgrade the first batch (green)

Update the target image `tag` values in your local `runtime-values.yaml` (the same values file used during installation):

```yaml
images:
  cubelet:
    tag: v0.8.0
  # Add control-plane or toolchain tags only if upgrading them together, e.g.:
  # master:
  #   tag: v0.8.0
  # cubeShim:
  #   tag: v0.8.0
```

Run `helm upgrade` targeting only the green batch (the blue batch stays untouched on the old version):

```bash
# Option A: select the green batch by label
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml --wait --timeout 20m \
  --set cubeNode.statefulSet.rollout.enabled=true \
  --set 'cubeNode.statefulSet.rollout.nodes={}' \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}' \
  --set cubeNode.statefulSet.rollout.nodeSelector.'cube\.tencent\.com/upgrade-group'=green
# Keep layering values-tke.yaml or other environment overrides used at install
```

Or select nodes directly by name (or `InternalIP`) without labels:

```bash
# Option B: target specific nodes by name or InternalIP
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml --wait --timeout 20m \
  --set cubeNode.statefulSet.rollout.enabled=true \
  --set 'cubeNode.statefulSet.rollout.nodes={worker-01,worker-02}' \
  --set cubeNode.statefulSet.rollout.nodeSelector=null \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}'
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

If the rollout hook fails, inspect the retained `*-node-rollout-wait` Job logs.

### Step 4: Shift and upgrade the remaining batch (blue)

Once the green batch is verified and serving traffic cleanly, roll the blue batch:

```bash
# Upgrade the blue batch (Option A: switch to the blue group label)
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml --wait --timeout 20m \
  --set cubeNode.statefulSet.rollout.enabled=true \
  --set 'cubeNode.statefulSet.rollout.nodes={}' \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}' \
  --set cubeNode.statefulSet.rollout.nodeSelector.'cube\.tencent\.com/upgrade-group'=blue
```

Repeat for any additional batches. Once every batch is upgraded, clear all rollout filters to restore the default full-fleet setting (**nodes already on the target version are not restarted**):

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml --wait --timeout 20m \
  --set cubeNode.statefulSet.rollout.enabled=true \
  --set 'cubeNode.statefulSet.rollout.nodes={}' \
  --set cubeNode.statefulSet.rollout.nodeSelector=null \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}'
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
- **Concurrency and timeouts**: `cubeNode.statefulSet.maxUnavailable` (default `1`) limits how many nodes within a batch update concurrently. For high-density nodes, tune `drainTimeoutSeconds`, `pauseConcurrency`, and `resumeConcurrency` under `cubeNode.statefulSet.upgradeStrategy.pauseResume`, and increase both `cubeNode.statefulSet.rolloutTimeoutSeconds` and Helm `--timeout`. A drain timeout blocks Pod replacement.
- **Persisted rollout filters**: Helm remembers the previous rollout scope; with `--reuse-values`, explicitly clear any filters you no longer need. `rollout.enabled=false` cannot be combined with non-empty `nodes`, `nodeSelector`, or `excludeNodes`.
- **Strict node matching**: An unmatched entry in `nodes` or a filter matching zero compute nodes fails the rollout hook and blocks new Pod replacements (already-replaced Pods continue recovering).
- **Pre-pull retries and verification scope**: After fixing image pull errors, rerun `helm upgrade` with the same values; the Operator reuses in-progress pre-pull Pods and replaces failed ones. `helm upgrade --wait` waits only for target nodes and in-progress recovery; `helm test` also checks unselected nodes at their current revision, and unhealthy nodes still count toward `maxUnavailable`.

::: tip Alternative: scaling in fresh nodes to replace old ones
If your cluster has spare capacity and you prefer not to wait for existing nodes to drain before shifting traffic, you can also use `rollout.enabled=false`: run `helm upgrade` with `rollout.enabled=false` to freeze existing nodes and update the template → provision and label new compute nodes with `cube.tencent.com/cube-node=true` (they automatically join on the new template) → verify the new nodes, isolate the old ones, and unlabel/retire the old nodes once drained → re-enable `rollout.enabled=true`.
:::

---

## Control-plane-only upgrade

To upgrade only control-plane services (such as `cube-api`, `cube-master`, `cube-ops`, or `cube-webui`), disable compute rollouts and clear any leftover filters (bump only control-plane image tags so auxiliary DaemonSets are not touched):

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system --reuse-values --wait \
  --set-string images.api.tag=<tag> \
  --set cubeNode.statefulSet.rollout.enabled=false \
  --set 'cubeNode.statefulSet.rollout.nodes={}' \
  --set cubeNode.statefulSet.rollout.nodeSelector=null \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}'
```

Verify control-plane Deployments rolled cleanly:

```bash
kubectl get deploy -n cube-system
kubectl rollout status deploy/cube-master -n cube-system
```

---

## Workload boundaries and recreate rules

The compute plane is split into four workloads. For routine releases, **change only the image tags for the components you are upgrading** to avoid unintentional Big Pod recreations.

### Image key reference

| Component to upgrade | Workload | Values image key | Recreates Big Pod? |
| --- | --- | --- | --- |
| `cubelet` (includes embedded network runtime) | **Big Pod** (`cube-node` StatefulSet) | `images.cubelet` | **Yes** |
| `wait-node-prep` init / Bootstrap ready marker | **Big Pod** / **Bootstrap** | `images.waitNodePrep` | **Yes** |
| shim / kernel / guest artifacts | **Installer** (`cube-node-installer`) | `images.cubeShim`, `images.cubeKernel`, `images.cubeGuest` | No |
| node-init / node preflight logic | **Bootstrap** (`cube-node-bootstrap`) | `images.nodeInit` | No |
| PVM host kernel-swap scripts | **PVM** (`cube-node-pvm`) | `images.pvmHostBootstrap` | No (node may reboot on policy changes) |

### Other changes that recreate the Big Pod

Beyond Big Pod image bumps, the following changes also alter the Pod template and recreate Big Pods (schedule them in a maintenance window or roll them out in batches):

- Adding or removing Big Pod containers, or editing container names, `volumeMount`, `securityContext`, or resource settings
- Changing `cubeNode.env`, `cubeNode.podAnnotations`, network-related env, or `global.timezone`
- Changing `wait-node-prep` env or mounts
- Manually deleting a `cube-node` Pod

After changing node-prep policies such as `bootArgs` or `prepGeneration`, you can verify zero diff on the Big Pod template with:

```bash
sh deploy/kubernetes/chart/scripts/test-big-pod-inplace-guard.sh
```

---

## Special maintenance and recovery operations

The sections below cover infrequent infrastructure changes, recovery procedures, and legacy migrations. They are not required for routine image upgrades.

### Retiring a compute node

1. Isolate the node and stop new sandbox placement: `cubeopscli node isolate <node>`, plus `kubectl cordon <node>`.
2. Drain existing sandboxes on the node.
3. Remove the compute label: `kubectl label nodes <node> cube.tencent.com/cube-node-`.
4. Confirm the Big Pod disappears (and on TKE, that its `VpcIPClaim` is removed), then run `cubeopscli node rm <node>`.

::: tip Permanently lost TKE nodes
On TKE, if a Node is missing or stays `NotReady`, the Operator retains its `VpcIPClaim` and zero-replica StatefulSet. Confirm the old instance is stopped and its CNI attachment is gone before manually deleting the claim and StatefulSet.
:::

### Recovering a stalled Big Pod rollout

Roll back to a healthy revision that includes the rollout hook:

```bash
helm rollback cube <revision> -n cube-system --wait --timeout 20m
```

The Operator replaces a stuck, unready Pod only after the StatefulSet has observed the restored template and the Pod still belongs to the wrong revision. Rolling back to a revision without the hook does not wait for the compute rollout; alternatively, keep the current Operator image and reapply the older Big Pod settings via `helm upgrade`.

### Switching the Big Pod network mode

`cubeNode.hostNetwork` defaults to `false` (**recommended Pod network**, which avoids conflicts with Cilium/Calico CNIs and host services; see [Install · cube-node networking](./install.md#_8-3-cube-node-networking-and-pod-recreation)). Setting it to `true` uses the node IP and requires `pause-resume`; verify up front that it does not conflict with your CNI, host services, runtime ports, or host routes.

Switching network modes is **not** a rolling upgrade, and **switching `hostNetwork` mode requires rebooting the compute node machines** to completely clear stale host networking state:

1. Keep the old network settings active. Stop new sandbox placement, drain the compute nodes, and remove their compute labels so the Operator retires their `cube-node` StatefulSets (if `cubeNode.statefulSet.deleteOnUnlabel=false`, enable it first under the **old** network settings).
2. Confirm the old StatefulSets and Pods are gone (on TKE, also confirm retained `VpcIPClaim`s from Pod network mode are removed), then **reboot the compute node machines**.
3. Run `helm upgrade` with the new `cubeNode.hostNetwork` value. While Helm waits, confirm the `cube-node-template` ConfigMap reflects the new mode, then restore the compute labels. Wait for nodes to register, run `helm test`, and restore sandbox placement.

Do not use the legacy host cleanup script for a mode switch (it deletes runtime data), and do not use cross-mode `helm rollback` or `--atomic`.

### Changing JuiceFS enablement or storage configuration

On an existing release, **enabling, disabling, or changing** JuiceFS settings (mount path, root, metadata/object backend, image, or mount options) is gated by a Helm preflight Hook requiring explicit acknowledgement (`cubeJuiceFS.lifecycleChangeAck: true`), because each change affects compute nodes:

- **Enabling JuiceFS**: alters the `cube-node` Pod template and triggers Big Pod recreation.
- **Disabling JuiceFS**: deletes the `cube-juicefs` DaemonSet and unmounts FUSE on every node, so **no JFS-backed sandboxes may remain** in the cluster.
- **Changing storage/mount settings**: the `cube-juicefs` DaemonSet uses `OnDelete` (so upgrades never unmount a live FUSE mount under running sandboxes); the new template takes effect only after you drain a node's JFS sandboxes and manually delete its `cube-juicefs` Pod.

Steps:

1. Prepare according to the change: remove all JFS-backed sandboxes before disabling; schedule a maintenance window (or drain affected nodes) before enabling or modifying settings.
2. Run `helm upgrade` with `cubeJuiceFS.lifecycleChangeAck: true`.
3. Set `cubeJuiceFS.lifecycleChangeAck` back to `false` and run the same `helm upgrade` again to clear the one-time acknowledgement (does not restart workloads). For configuration updates, delete each `cube-juicefs` Pod only after its node has no active JFS sandboxes so the new `OnDelete` template takes effect.

Do not use `helm rollback` or `helm upgrade --atomic` to return to a revision without this preflight Hook; always prefer an acknowledged `helm upgrade`.

### Changing PVM kernel pattern / boot args (will reboot)

Routine bumps of only `images.pvmHostBootstrap` with a matching fingerprint generally do **not** reapply the `pvm-not-ready` gate or reboot nodes.

When intentionally changing `bootstrap.pvmHostKernel.bootArgs` or the kernel pattern (expecting a fingerprint change and reboot), drain the node first and apply a maintenance gate (`value=maintenance`) before `helm upgrade`:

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

::: info Legacy cutover order (cube-master to cube-ops)
Only relevant when migrating from legacy deployments without CubeOps to the CubeOps architecture:
1. Bring **CubeOps** up first and verify it is reachable (new cubelets fail-fast if `meta_server_endpoint` is unreachable).
2. Bring **CubeMaster** up after CubeOps (CubeMaster fails-fast if `cube_ops_addr` is configured and unreachable).
3. Do not mix old cubelets (reporting to `:8089`) and new cubelets (reporting to `:3010`) in the same cluster during the cutover; replace nodes cleanly or stop the compute plane before switching.
:::

### Migrating from legacy DaemonSets

Applies to clusters upgrading from `v0.8.0` or earlier to `v0.9.0`. Between `v0.8.0` and `v0.9.0`, compute-node `cube-node` workloads moved from legacy DaemonSets to Operator-managed per-node StatefulSets. **This cross-version upgrade is not a live migration — all existing sandboxes on the old compute nodes must be cleared/destroyed before upgrading.**

**Recommended path (install `v0.9.0` on fresh compute nodes):**

Because Kubernetes deployments prior to `v0.9.0` were preview releases, we recommend moving to clean compute nodes instead of migrating old hosts in place:

1. Isolate the old compute nodes, wait for in-flight scheduling to finish, and **clear/destroy all existing sandboxes** on them (see [Node Operations](../node-operations.md)).
2. Remove the legacy `cube-node` and standalone `ops-agent` DaemonSets, unlabel the old compute nodes, and retire the old machines.
3. Provision new compute node machines, label and taint them for the compute role, and install/upgrade to `v0.9.0` (removing deprecated `cubeNode.workloadMode` and `cubeNode.updateStrategy` from your values).

**Alternative path (reusing existing compute nodes in place):**

If you must reuse the original machines, follow these steps:

1. Isolate compute nodes, wait for in-flight scheduling to finish, and destroy all existing sandboxes (see [Node Operations](../node-operations.md)).
2. Remove the legacy `cube-node` and standalone `ops-agent` DaemonSets, wait for old Pods to exit, and run `cleanup-node-host.sh` on drained nodes with `CUBE_NETWORK_CIDR` set to the old sandbox CIDR. If you are also switching `cubeNode.hostNetwork` mode, **reboot the compute node machines**.
3. Remove `cubeNode.workloadMode: daemonset` from your values, choose the network mode via `cubeNode.hostNetwork`, and replace `cubeNode.updateStrategy` with `cubeNode.statefulSet.maxUnavailable`. Upgrade once with `cubeNode.hostNetworkChangeAck: true`, then remove the acknowledgement (it does not change the Pod template).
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
