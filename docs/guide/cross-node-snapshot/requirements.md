# Cross-node migration overview

Cross-node migration restores a sandbox’s saved state on another node so the task can continue where it left off.

## Why migrate across nodes?

1. **Keep your progress.** If the source node goes offline, an agent can resume from an uploaded snapshot or pause package without repeating setup or computation.
2. **Reduce maintenance disruptions.** Move sandboxes before upgrading, restarting, or retiring a host without waiting for long-running tasks to finish.
3. **Reduce resource contention.** When several agents compile code at once, move some tasks to idle nodes to free up CPU and memory.

## Active migration

Use active migration when you want to move a task to another node. For example, if a host is scheduled for retirement but still accepts workloads, you can use the SDK to select other nodes before the host goes offline.

> During a [Kubernetes rolling upgrade](../kubernetes/upgrade.md#key-behaviors-and-operational-notes), the Operator isolates the node and pauses running sandboxes by default. Once the new Pod is ready, it resumes those sandboxes. If the source node cannot accept workloads and the pause data has finished uploading, sandboxes can resume on other compatible nodes. Before permanently retiring a node, you still need to move or remove its sandboxes.

Choose an approach based on whether you need to keep the sandbox ID.

- **Keep the original sandbox ID.** Call `pause`, [wait for the upload to finish](#shared-data-readiness-check), then call `connect` to resume the sandbox on another node.
- **Create a new sandbox.** Take a full snapshot, wait for the upload to finish, then call `create` with the snapshot ID.

The examples below move a workload from `node-a` to `node-b`. You can also supply multiple node IDs or host IP addresses. **Exclude the source node from the list** to ensure the workload moves. Otherwise, Cube prefers the source node when available.

::: code-group

```python [Python]
from cubesandbox import Sandbox

# Resume the original sandbox
resumed = Sandbox.connect(sandbox_id, distribution_scope=["node-b"])

# Or create a new sandbox from a snapshot
created = Sandbox.create(template=snapshot_id, distribution_scope=["node-b"])
```

```go [Go]
client := cubesandbox.NewClient(cubesandbox.Config{})

// Resume the original sandbox
resumed, err := client.Connect(ctx, sandboxID, cubesandbox.ConnectOptions{
    DistributionScope: []string{"node-b"},
})

// Or create a new sandbox from a snapshot
created, err := client.Create(ctx, cubesandbox.CreateOptions{
    TemplateID: snapshotID,
    Extra:      map[string]any{"distributionScope": []string{"node-b"}},
})
```

```ts [Node.js]
import { Sandbox } from "@cubesandbox/sdk";

// Resume the original sandbox
const resumed = await Sandbox.connect(sandboxId, { distributionScope: ["node-b"] });

// Or create a new sandbox from a snapshot
const created = await Sandbox.create({
  template: snapshotId,
  extra: { distributionScope: ["node-b"] },
});
```

:::

## Passive migration

Sandboxes created from templates that use a shared backend (`cubestor` or `jfs`) support passive migration by default. During restore, Cube automatically selects another eligible node if the source node lacks resources or cannot accept workloads for another reason.

## Requirements

Both active and passive migration require the following conditions.

1. **Shared storage.** The template or snapshot uses `cubestor` or `jfs`, and the target node can access the saved data.
2. **Completed upload.** The [remote status](#shared-data-readiness-check) of the snapshot or pause package must be `ready`. Local availability alone is insufficient.
3. **An eligible target node.** The node must accept workloads and have enough resources. Restoring memory also requires CPU, kernel, and KVM compatibility checks.
4. **Accessible mounts.** The sandbox must be able to run without local directories on the source node. For Plugin Volumes, the target node needs the appropriate driver and access to the storage backend.

For active migration, Cube only considers nodes in the specified list. The request fails if none qualify.

### Create a template with a shared backend

The default `xfs` backend stores data locally and cannot support cross-node restores. Mount the same shared storage on all participating nodes before creating the template. Choose [Cubestor](./cubestor.md) (`--backend cubestor`) or [JuiceFS](./juicefs.md) (`--backend jfs`).

This example uses JuiceFS.

```bash
cubemastercli tpl create-from-image \
  --image <img> \
  --writable-layer-size 4Gi \
  --backend jfs \
  --expose-port 49983 \
  --probe 49983 \
  --probe-path /health
```

Check `BACKEND` with `cubemastercli cubebox template list`. Existing `xfs` or `jfs` templates and snapshots cannot be changed in place, but can be converted into a new `cubestor` copy (the original and its alias/name stay untouched):

```bash
cubemastercli tpl convert --template-id <template-id-or-alias> --backend cubestor
cubemastercli snapshot convert --snapshot-id <snapshot-id-or-name> --backend cubestor
```

### Check external mounts

- **host-mount** binds a local directory on the source node and prevents cross-node restore. Filesystem-only (fs-only) snapshots omit mounts, so specify them again when creating a sandbox from one.
- **Plugin Volumes** support cross-node restore. Verify that the target node has the required driver and can reach the storage backend. Cube does not check volume availability automatically. See [Using volumes](../volume.md#_4-7-snapshots-rollback-clone-cross-node-restore).

### Check node compatibility

By default, resuming a paused sandbox or restoring a full snapshot requires matching CPU features and host kernel versions on both nodes. Filesystem-only snapshots skip these checks because they do not restore memory.

Run `cubeopscli node groups` to find nodes with matching CPU features and host kernel versions.

```bash
$ cubeopscli node groups
GROUP    CPU_VENDOR     CPU_MODEL             COUNT  NODES
type-1   GenuineIntel   Intel(R) Xeon(R) ...  3      node-1,node-2,node-3
type-2   AMD            AMD EPYC 7B13 ...     2      node-4,node-5
```

Per-node `HostFacts` are also available with `cubeopscli node list --json`.

| Field | Meaning | Requirement |
|---|---|---|
| `cpuid_hash` | CPU identity and feature hash | Must match |
| `host_kernel_release` | `uname -r` | Must match |
| `kvm_module_taint` | Forced, out-of-tree, or unsigned KVM module marker | Must be empty on the target |

If the CPUs match and only the host kernel patch versions differ, you can waive the kernel version check by assigning a [machine type](../node-operations.md#machine-types).

## Shared data readiness check

After a snapshot or pause succeeds, the data is immediately available on the source node. Cube uploads it to shared storage in the background. **Cross-node restores fail during upload.** Wait until the snapshot’s `remoteStatus` or the paused sandbox’s `pauseRemoteStatus` is `ready` before restoring on another node.

::: code-group

```python [Python]
from cubesandbox import Sandbox

# Snapshot: ready on the origin as soon as the API returns
sbx = Sandbox.create(template="<shared-backend-template>")
snap = sbx.create_snapshot("v1")

# Query snapshot status once
snap = Sandbox.get_snapshot(snap.snapshot_id)
print(snap.remote_status)

# Wait for remote upload to finish
snap = Sandbox.wait_snapshot_remote_ready(snap.snapshot_id, timeout=300)
assert snap.is_remote_ready  # snap.remote_status == "ready"

# Pause: ready on the origin as soon as the API returns
sbx.pause()

# Query pause status once
info = sbx.get_info()
print(info.backend, info.pause_snapshot_id, info.pause_remote_status)

# Poll until pause remote upload finishes
info = sbx.wait_pause_remote_ready(timeout=300)
assert info.is_pause_remote_ready
```

```go [Go]
client := cubesandbox.NewClient(cubesandbox.Config{})

// Snapshot: ready on the origin as soon as the API returns
sbx, err := client.Create(ctx, cubesandbox.CreateOptions{TemplateID: "<shared-backend-template>"})
snap, err := sbx.CreateSnapshot(ctx, "v1")

// Query snapshot status once
snap, err = client.GetSnapshot(ctx, snap.SnapshotID)
fmt.Println(snap.RemoteStatus)

// Wait for remote upload to finish
snap, err = client.WaitSnapshotRemoteReady(ctx, snap.SnapshotID, 5*time.Minute, time.Second)
// snap.IsRemoteReady() == true  // snap.RemoteStatus == "ready"

// Pause: ready on the origin as soon as the API returns
err = sbx.Pause(ctx, cubesandbox.PauseOptions{})

// Query pause status once
info, err := sbx.GetInfo(ctx)
fmt.Println(info.Backend, info.PauseSnapshotID, info.PauseRemoteStatus)

// Poll until pause remote upload finishes
info, err = sbx.WaitPauseRemoteReady(ctx, 5*time.Minute, time.Second)
// info.IsPauseRemoteReady() == true
```

```ts [Node.js]
import { Sandbox } from "@cubesandbox/sdk";

// Snapshot: ready on the origin as soon as the API returns
const sbx = await Sandbox.create({ template: "<shared-backend-template>" });
let snap = await sbx.createSnapshot("v1");

// Query snapshot status once
snap = (await Sandbox.getSnapshot(snap.snapshotId))!;
console.log(snap.remoteStatus);

// Wait for remote upload to finish
snap = await Sandbox.waitSnapshotRemoteReady(snap.snapshotId, { timeoutMs: 300_000 });
// snap.isRemoteReady === true  // snap.remoteStatus === "ready"

// Pause: ready on the origin as soon as the API returns
await sbx.pause();

// Query pause status once
let info = await sbx.getInfo();
console.log(info.backend, info.pauseSnapshotID, info.pauseRemoteStatus);

// Poll until pause remote upload finishes
info = await sbx.waitPauseRemoteReady({ timeoutMs: 300_000 });
// info.pauseRemoteStatus === "ready"
```

:::

You can also query the status directly via CubeAPI HTTP endpoints:

```bash
# Query snapshot remoteStatus (filtered by snapshotID)
curl -H "X-API-Key: <api-key>" \
  "http://<cubeapi-host>:3000/snapshots?name=<snapshot-id>"

# Query paused sandbox pauseRemoteStatus
curl -H "X-API-Key: <api-key>" \
  "http://<cubeapi-host>:3000/sandboxes/<sandbox-id>"
```

Key response fields:

```json
// GET /snapshots?name=<snapshot-id>
[
  {
    "snapshotID": "snap-01abc",
    "backend": "cubestor",
    "remoteStatus": "ready"
  }
]

// GET /sandboxes/<sandbox-id>
{
  "sandboxID": "sb-01abc",
  "state": "paused",
  "backend": "cubestor",
  "pauseSnapshotID": "snap-pause-01abc",
  "pauseRemoteStatus": "ready"
}
```

::: details Upgrading from v0.9.x (CubeS3lvol removed)

`CubeS3lvol` (`backend=s3`) was removed in v1.0.0. Old `s3` templates, snapshots, and paused sandboxes cannot be restored or migrated in place — delete them and recreate on `cubestor` or `jfs` (or `xfs` for single-node).

If the old CubeS3lvol data plane (`s3lvol_tgt`) is still present, the one-click installer stops before changing anything and prints the commands to shut it down. Run them and re-run the installer.

- **One-click**: `yes` / `ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=1` only confirms old data; it does not bypass a running data plane. A stopped but enabled old unit is removed automatically.
- **Helm**: re-run with `--set migration.s3lvolRemovalAck=true` to confirm old `s3` records.
- **Standalone CubeMaster**: set `CUBE_CONFIRM_S3LVOL_REMOVAL=1` for the same confirmation.

After the data plane is stopped, the upgrade removes the old program tree, unit, and logrotate rule. Old data files and the bucket are kept for manual cleanup:

```bash
sudo rm -f /data/cubelet/s3.cfg /data/cubelet/rcow/wal_bdev.img
sudo rm -rf /data/cubelet/storage/s3
# Remove the dedicated object-store bucket (choose either CLI):
mc rb --force <ALIAS>/cube-s3lvol
aws s3 rb s3://cube-s3lvol --force
```

:::
