# Upgrade

The chart runs one `cube-node` StatefulSet per compute node. Big Pod template changes recreate Pods; the operator limits concurrent recreation with `cubeNode.statefulSet.maxUnavailable`. Use standard `helm upgrade` for rollouts that keep the same network mode.

`cubeNode.statefulSet.upgradeStrategy.type` defaults to `pause-resume`, which requires CubeOps and CubeMaster. It blocks new placement during drain, pauses running sandboxes, and resumes only those paused by the upgrade after the replacement Pod is healthy. Fixed Pod IPs are not required, and existing connections are not preserved. Snapshots with a ready remote copy can restore to another compatible node if the original is unavailable to the scheduler.

For `pause-resume`, tune `drainTimeoutSeconds`, `pauseConcurrency`, and `resumeConcurrency` under `cubeNode.statefulSet.upgradeStrategy.pauseResume`, along with the Helm rollout timeout, for high-density nodes. A drain timeout blocks Pod replacement. To cancel an active rollout, reapply the previous settings with a chart and operator that support `pause-resume` so the operator can restore the paused sandboxes and remove its isolation.

## Control-plane-only and canary upgrades

Use `cubeNode.statefulSet.rollout` to control whether `helm upgrade` rolls compute nodes and which nodes it targets (defaults to all compute nodes):

| Option | Default | Description |
| --- | --- | --- |
| `enabled` | `true` | Set to `false` to freeze existing compute nodes (no Big Pod restarts), ideal for control-plane-only upgrades |
| `nodes` | `[]` | Target specific nodes by Kubernetes node name (also the CubeSandbox node ID) or `InternalIP` |
| `nodeSelector` | `{}` | Select a canary batch by node labels; intersected with `nodes` when both are set |
| `excludeNodes` | `[]` | Skip specific nodes; takes precedence over both `nodes` and `nodeSelector` |

### Control-plane-only upgrade

Disable compute rollouts and clear any leftover filters (prefer component-specific control-plane image tags so auxiliary DaemonSets are not touched):

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system --reuse-values --wait \
  --set-string images.api.tag=<tag> \
  --set cubeNode.statefulSet.rollout.enabled=false \
  --set 'cubeNode.statefulSet.rollout.nodes={}' \
  --set cubeNode.statefulSet.rollout.nodeSelector=null \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}'
```

### Canary upgrade for compute nodes

Start with a small set of nodes:

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system --reuse-values --wait \
  --set-string images.cubelet.tag=<tag> \
  --set cubeNode.statefulSet.rollout.enabled=true \
  --set 'cubeNode.statefulSet.rollout.nodes={worker-01}'
```

To expand the rollout, replace `nodes` with the next batch. Once verified, clear all filters to resume a full rollout (nodes already on the target template are not restarted):

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system --reuse-values --wait \
  --set cubeNode.statefulSet.rollout.enabled=true \
  --set 'cubeNode.statefulSet.rollout.nodes={}' \
  --set cubeNode.statefulSet.rollout.nodeSelector=null \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}'
```

### Rolling back a canary

- If the target historical revision had compute rollouts enabled and included the canary node, run `helm rollback` directly (nodes already on that revision are not restarted).
- If that revision was frozen or excluded the canary node, use `helm upgrade` to reapply the previous image tags with an explicit canary target so the node is not left frozen.

### Notes

- **Persisted filters**: Helm remembers the previous rollout scope; with `--reuse-values`, explicitly clear any filters you no longer need.
- **Verify node entries**: An unmatched entry in `nodes` or a filter matching zero compute nodes fails the rollout hook and prevents new compute Pod replacements, even if some entries match. Recovery for Pods already replaced continues.
- **Retry failed pre-pulls**: After fixing the pull failure, rerun `helm upgrade` with the same values. The new attempt reuses in-progress pre-pulls and replaces failed pre-pull Pods from earlier attempts.
- **Cancellation and scaling**: Freezing cancels upgrades still in preparation, while an already-replaced Pod still finishes resuming its sandboxes. Newly added nodes still join on the desired template, and node retirement continues as usual. This gate does not govern auxiliary DaemonSets.
- **Verification and first rollout**: `helm upgrade --wait` waits only for target nodes and in-progress recovery; `helm test` also verifies that unselected nodes remain healthy at their current revision, and unhealthy nodes still count toward the global `maxUnavailable` budget. When first adopting this feature, upgrade the Chart and Operator together before relying on the rollout gate.

## Migrating from legacy DaemonSets

1. Isolate the compute nodes, wait for in-flight scheduling to stop, and drain all sandboxes. See [Node Operations](../node-operations.md).
2. Remove the legacy `cube-node` and standalone `ops-agent` DaemonSets and wait for their Pods to exit. Run `cleanup-node-host.sh` on the drained nodes with `CUBE_NETWORK_CIDR` set to the old sandbox CIDR.
3. Remove `cubeNode.workloadMode: daemonset` from your values, choose the network mode with `cubeNode.hostNetwork`, and replace any `cubeNode.updateStrategy` setting with `cubeNode.statefulSet.maxUnavailable`. Upgrade once with `cubeNode.hostNetworkChangeAck: true`, then remove the acknowledgement. It does not change the Pod template.
4. Run `helm test` and verify the operator-managed StatefulSets before restoring scheduling.

The migration is not a live network migration. Do not use `helm rollback` or `--atomic` to return to a DaemonSet revision: a rollback replays the old chart and may bypass the migration check. Already-migrated releases do not need the acknowledgement for normal upgrades. Drain before removing a compute label; cordoning alone does not retire a StatefulSet.

## Switching the Big Pod network mode

`cubeNode.hostNetwork` defaults to `false`. `true` uses the node IP and requires `pause-resume`. Make sure the host's runtime ports are free and the sandbox CIDR does not overlap host routes.

1. Keep the old network settings active. Stop new sandbox placement and drain the compute nodes. Remove their compute labels so the Operator retires their `cube-node` StatefulSets. If `cubeNode.statefulSet.deleteOnUnlabel=false`, first enable it with the **old** network settings.
2. Wait for the old StatefulSets and their Pods to disappear. On TKE, also verify retained `VpcIPClaim`s from Pod network mode are gone. Before reusing the nodes, check for stale Cube networking state and remove any leftovers without deleting runtime data.
3. Run `helm upgrade` with the new `cubeNode.hostNetwork` value. While Helm waits, confirm the release's `cube-node-template` ConfigMap shows the new mode, then restore the compute labels. Wait for the upgrade to finish and nodes to register, then run `helm test` and restore sandbox placement.

Changing modes is not a rolling upgrade. Do not use the legacy host cleanup script for a StatefulSet mode switch: it removes runtime data. To switch back, repeat the drain and retirement; do not use a cross-mode `helm rollback` or `--atomic`, particularly with older revisions that do not have the guard.

## Recovering a stalled Big Pod rollout

Use `helm rollback cube <revision> -n cube-system --wait --timeout 20m` to return to a healthy revision that includes the rollout hook. The Operator replaces a stuck, unready Pod only after the StatefulSet has observed the restored template and the Pod still belongs to the wrong revision. A rollback to a revision without the hook does not wait for the compute rollout; keep the current Operator image when reapplying older Big Pod settings via `helm upgrade`.

To retire a compute node: (1) cordon it and stop new Cube sandbox placement, (2) drain existing sandboxes, (3) remove the compute label, and (4) verify that its Big Pod disappears and, on TKE, that its `VpcIPClaim` is removed. On TKE, if the Node is missing or not Ready, the Operator retains the claim and the scaled-down StatefulSet. For a permanently lost node, confirm the old instance is stopped and its CNI attachment is gone before manually deleting the claim and StatefulSet.

## Changing JuiceFS enablement or storage configuration

When JuiceFS is enabled, its mount DaemonSet uses `OnDelete`: ordinary Helm
upgrades do not automatically unmount a live node. Enabling, disabling, or
changing the mount path, root, metadata/object backend, image, or mount options
on an existing release is blocked by the same preflight Hook.

Drain every compute node first, set `cubeJuiceFS.lifecycleChangeAck: true` for
that upgrade, and remove it afterwards. For an enabled-to-enabled change,
delete each `cube-juicefs` Pod only after its node is drained so the new
`OnDelete` template takes effect. Disabling JuiceFS deletes the DaemonSet and
unmounts every node, so no JFS-backed sandbox may remain.

Do not use `helm rollback` to return to a revision that predates this preflight
Hook: the older target cannot block an unsafe unmount. `helm upgrade --atomic`
can also roll back to such an ungated revision after a failed upgrade. Drain
all compute nodes before either operation; to change or disable JuiceFS, prefer
an acknowledged `helm upgrade`.

## What are you upgrading, and which workload do you change?

The compute plane is split into four lines. For day-to-day upgrades, **only change the image tags of the matching components**—avoid casually changing Big Pod env / volumeMount / container lists (those also recreate the Pod).

| What you want to upgrade | Which workload | What to change in values | Will it recreate the Big Pod? |
| --- | --- | --- | --- |
| cubelet / wait-node-prep / slot images or resources | **Big Pod** (`cube-node`) | `images.cubelet`, etc. | **Yes** (see warning above) |
| shim / kernel / guest artifacts | **Installer** | `images.cubeShim`, etc. | No (Big Pod template unchanged) |
| node-init / node preflight logic | **Bootstrap** | `images.nodeInit` | No (Big Pod template unchanged) |
| PVM host kernel-swap scripts | **cube-node-pvm** | `images.pvmHostBootstrap` | No (but the node may reboot) |

```text
Upgrade runtime components  →  only change Big Pod related images.*.tag (recreates Big Pod)
Upgrade toolbox artifacts   →  only change Installer related images.*.tag
Upgrade node preflight      →  only change images.nodeInit.tag
Upgrade PVM kernel swap     →  only change images.pvmHostBootstrap.tag
```

---

## Day-to-day upgrade (recommended path)

::: warning Database schema upgrades
For MySQL and PostgreSQL, complete the required schema migrations before routing traffic to upgraded components that use the new schema. CubeMaster, CubeOps, and CubeTemplateCenter can run migrations at startup. With `CUBE_AUTO_MIGRATION=false`, apply the migrations out of band before starting upgraded components that use the new schema.

When upgrading from v0.8.0 or earlier, a PostgreSQL migration that adds a column to an existing table (`ADD COLUMN`) can cause a cached read on an older component's connection to fail with `SQLSTATE 0A000`. Drain traffic to every old instance that reads the affected tables, wait for in-flight requests to finish, and stop those instances. Then start the upgraded CubeOps, CubeMaster, or CubeTemplateCenter instances that run migrations automatically, or start the out-of-band migration. Resume traffic after the migration succeeds and the replacement instances establish fresh database connections. [Issue #2380](https://github.com/TencentCloud/CubeSandbox/issues/2380)

CubeOps defaults to `RollingUpdate` with `maxSurge: 1`. Even with one CubeOps replica, its new Pod can start migrations while old CubeOps or CubeMaster Pods are still running. CubeMaster's default `Recreate` strategy orders Pod replacement within its own Deployment. With `controlPlane.master.deploymentStrategy.type: RollingUpdate` (for ReadWriteMany or S3-only artifact storage), old and new CubeMaster Pods can overlap. If `controlPlane.master.replicas` is greater than one, verify that every old replica has stopped after draining before starting migrations.
:::

1. In your local `runtime-values.yaml` (the same values file used at first install), update the image **tags** you want to bump, for example:

```yaml
images:
  cubelet:
    tag: v0.8.0
  # Add others only if you need them together, e.g.:
  # cubeShim:
  #   tag: v0.8.0
```

Only change the keys you truly need to bump; leave other images alone. Full key names are in the [appendix](#appendix-image-key-cheat-sheet) at the end.

2. Run the upgrade with the same `-f` combination used at install:

**⚠️ Warning:** In production, canary-upgrade node by node and component by component. A full-fleet upgrade is very dangerous!

::: warning Preview version warning
Big Pod runtime image changes recreate Pods. Drain first if the workload cannot tolerate the pause or reconnect.
:::

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml --wait --timeout 20m
# For TKE / single-node, continue to layer the same values-tke.yaml / values-single-node.yaml used at first install
```

### How do you confirm the upgrade succeeded?

With hooks enabled, Helm's rollout Job only succeeds after every selected compute node runs the desired revision and its Big Pod is Ready. On failure, inspect the retained `*-node-rollout-wait` Job logs. Keep the compute node selector unchanged in ordinary image releases. For larger fleets, increase both `cubeNode.statefulSet.rolloutTimeoutSeconds` and Helm `--timeout`; allow enough time for the full rollout, not one Pod.

```bash
# Verify the replacement Pod is Ready and keeps its IP when fixed IPs are enabled.
kubectl get pods -n cube-system -l app.kubernetes.io/component=cube-node -o wide
kubectl get statefulset -n cube-system -l app.kubernetes.io/component=cube-node

# Control-plane Deployments roll as usual
kubectl get deploy -n cube-system
kubectl rollout status deploy/cube-master -n cube-system
```

Expect:

- Control-plane Pods completed the upgrade according to each Deployment's configured strategy
- Compute: matching StatefulSet or node preparation DaemonSet Pods run the new images and are Ready
- If you bumped Big Pod runtime: new sandboxes can be created and the node has re-registered with CubeOps. Readiness is not a guarantee that existing connections survived.

---

## Upgrade order

When upgrading from v0.8.0 or earlier with a PostgreSQL migration that adds columns, [drain and stop the affected old instances](#day-to-day-upgrade-recommended-path) before starting any component that can run the migration or running it out of band.

During the cube-master → cube-ops migration, components target different endpoints. Apply upgrades in this order to keep the cluster healthy during the cutover:

1. **Bring CubeOps up first (and reachable).** New cubelets with
   `meta_server_endpoint` pointing at cube-ops fail-fast if the address is
   unreachable, so cube-ops must be Ready before any cubelet is upgraded.
2. **Bring CubeMaster up after CubeOps.** CubeMaster fails to start when
   `cube_ops_addr` is set and cube-ops is down, so cube-ops must be reachable
   before cube-master boots.
3. **Do not mix old and new cubelets in one cluster during the cutover.**
   Old cubelets report to cube-master `:8089`; new cubelets report to
   cube-ops `:3010`. A mixed fleet reports inconsistent node state. Roll
   cubelets per node, or take the entire compute plane down before
   upgrading.
4. **Only after the above** can you roll `cube-master`, `cube-api`, and
   compute nodes in the order you prefer.


## Red lines: these operations also recreate the Big Pod

These operations recreate the Big Pod and change its UID. Schedule changes that may interrupt your workloads in a maintenance window.

| Do not do casually | Why |
| --- | --- |
| Add/remove Big Pod containers | Changes the Pod template; the operator rolls the StatefulSets |
| Change volumeMount / securityContext / container name / env directly | Same |
| Change `wait-node-prep` env / mount (bumping image also recreates) | wait is an initContainer; any template change recreates |
| Manually delete the Big Pod | Equivalent to rebuilding the data plane |
| Stuff artifact installs into the Big Pod | Breaks the split of duties; artifacts must go through Installer |

Also: `cubeNode.env`, `cubeNode.podAnnotations`, network-related env, and `global.timezone` also change the Pod template — **not silent day-to-day upgrade items**.

---

## Special cases

### A. Changing PVM kernel pattern / boot args (will reboot)

For day-to-day bumps of only the `images.pvmHostBootstrap` image when the fingerprint still matches, the `pvm-not-ready` gate is generally **not** re-applied.

If you **intentionally change** `bootArgs` / kernel pattern (expecting the fingerprint to change), apply an ops gate **before** `helm upgrade` (`value=maintenance`, different from the Hook’s automatic `true` — old holds do not clear maintenance by default):

```bash
# 1. Confirm CNI and kube-proxy tolerate this NoSchedule taint
kubectl taint node <pvm-node> \
  cube.tencent.com/pvm-not-ready=maintenance:NoSchedule --overwrite

# 2. Update bootArgs / kernel-related config in runtime-values.yaml, then upgrade
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml
```

For example in values:

```yaml
bootstrap:
  pvmHostKernel:
    bootArgs: "nopti pti=off <new-arg>"
```
After the node recovers, only a new PVM init clears maintenance when the live fingerprint matches. Any step failure must not reboot. Details: [Architecture · PVM](./architecture.md#pvmcube-node-pvm).

To disable PVM on a node: remove that node’s `allow-pvm-bootstrap` label. **Do not** expect setting only `cubeNode.pvmGuestKernel.enabled=false` to quietly switch a node already running PVM back to bm.

### B. Clean uninstall and reinstall (last resort)

```bash
helm uninstall cube -n cube-system
sudo ./deploy/kubernetes/chart/scripts/cleanup-node-host.sh
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system -f runtime-values.yaml
```

This removes Chart-managed objects; hostPath / kernel changes need the script and platform runbooks separately.

---

## Appendix: image key cheat sheet

Use this when you need “which image key maps to which container”:

| values key | Workload | Container |
| --- | --- | --- |
| `images.cubelet` | Big Pod | `cubelet` (includes the embedded network runtime) |
| `images.waitNodePrep` | Big Pod / Bootstrap | Big Pod `wait-node-prep` init; Bootstrap write-ready also uses it |
| `images.cubeShim` | Installer | `cube-shim-install` |
| `images.cubeKernel` | Installer | `cube-kernel-install` |
| `images.cubeGuest` | Installer | `cube-guest-install` |
| `images.nodeInit` | Bootstrap | `wait-pvm-host` / `cube-node-init` |
| `images.pvmHostBootstrap` | cube-node-pvm | `pvm-host-bootstrap` / hold reconcile |

After changing policy such as `bootArgs` / `prepGeneration`, if you worry about accidentally touching the Big Pod template, run:

```bash
sh deploy/kubernetes/chart/scripts/test-big-pod-inplace-guard.sh
```

This guard requires **zero diff** on the Big Pod Pod template for those policy changes (so unrelated config bumps do not trigger recreate).

---

## Next steps

- [Architecture](./architecture.md)
- [Helm Install](./install.md)
- [FAQ](./faq.md)
