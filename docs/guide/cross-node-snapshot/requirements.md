# Cross-node migration overview

**Cross-node migration** here means restoring a Pause package or starting from a Snapshot on another node with Resume / FromSnap. It is not live migration of a running VM.

The default `xfs` backend keeps rootfs, memory, and metadata on the origin. Cross-node migration uses a shared backend mounted by every eligible node:

- **Cubestor (`cubestor`, Preview)**: keeps runtime I/O on a node-local XFS working volume and uploads only dirty blocks to a shared JuiceFS baseline, keeping the hot path local while templates, snapshots, and pause packages remain visible to every node. See [Cubestor service configuration](./cubestor.md).
- **JuiceFS (`jfs`, Preview)**: stores files on one JuiceFS mounted by every eligible node. See [JuiceFS service configuration](./juicefs.md).

See also [Snapshot, Rollback & Clone](../snapshot-rollback-clone.md).

## Requirements

Cross-node Resume / FromSnap requires all conditions below.

### Use a shared backend

Pass `--backend cubestor|jfs` when building the template. Templates, sandboxes, pause packages, and snapshots inherit that choice; a derived chain cannot change backend. Omitting the flag selects `xfs`.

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

### The origin cannot schedule

The scheduler always prefers the origin:

1. Restore on the origin while it is healthy and schedulable.
2. When the origin is offline or [isolated](../node-operations.md), check shared-data readiness and host compatibility.
3. Select a compatible node only when all gates pass; otherwise return an error.

External storage adds placement constraints:

- A **host mount** has no cluster-wide identity and pins the sandbox to its origin. A sandbox created from a filesystem-only snapshot records no mounts, so re-declare them on the create request and it is scheduled like any other new sandbox.
- A **Plugin Volume** can move with the sandbox only when every eligible node has its driver and backend access. A missing Volume or driver, or a failed `Attach`, aborts restore.
- FromSnap may attach the same read-write Volume while the source still runs. Stop the source or use read-only access unless the backend safely supports that sharing pattern.

### Shared data is ready

Master evaluates persisted database state:

> Cross-node placement is allowed when the template uses a shared backend (`cubestor` or `jfs`) and `remote_status == ready`.

The state machine is `pending → inprogress → ready / failed`. `ready` means rootfs, memory, and metadata are complete on the shared backend. Data that is not ready remains usable on the origin but cannot migrate. `xfs` leaves the status empty and therefore restores only on the origin.

### CPU and kernel compatibility

Restoring memory state requires the origin and the target node to be CPU- and kernel-compatible.

To see the cluster's compatibility classes directly, run `cubeopscli node groups`: it groups every node by the two equality gates (`cpuid_hash` + `host_kernel_release`) and shows how many node types the cluster mixes and which nodes belong to each class.

```bash
$ cubeopscli node groups
GROUP    CPU_VENDOR     CPU_MODEL             COUNT  NODES
type-1   GenuineIntel   Intel(R) Xeon(R) ...  3      node-1,node-2,node-3
type-2   AMD            AMD EPYC 7B13 ...     2      node-4,node-5
```

Per-node `HostFacts` are also available with `cubeopscli node list --json`.

| Field | Meaning | Current gate |
|---|---|---|
| `cpuid_hash` | CPU identity and feature hash | Equality |
| `host_kernel_release` | `uname -r` | Equality |
| `kvm_module_taint` | Forced, out-of-tree, or unsigned KVM module marker | Reject non-empty target |

By default, both equality gates apply. Machines that share a CPU and differ only by a host-kernel patch level can be exempted from the kernel gate by binding them to a [machine type](../node-operations.md#machine-types).

## Shared data readiness check

Creating a snapshot or pausing a sandbox runs in two stages:

- The artifact is already ready on the origin when the API returns, so you can **immediately restore or start from it on the origin node**.
- Remote upload continues asynchronously in the background; while uploading, **starting from the snapshot or resuming on a non-origin node fails immediately**.
- Once the upload finishes (`remote_status == ready`), every compatible node can restore or start from it.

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
