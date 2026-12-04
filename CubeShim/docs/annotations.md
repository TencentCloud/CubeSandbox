# Sandbox annotations

Cubelet passes sandbox configuration to CubeShim as OCI annotations on the
sandbox spec. `Config::new` in `shim/src/sandbox/config.rs` is the reader.
This page defines the virtiofs annotations. Other keys live next to
`ANNO_*` in that file.

Hot-plug of a virtiofs share is not an annotation. It is the
`HotplugVirtioFs` RPC. See [hotplug-virtiofs.md](./shimapi/hotplug-virtiofs.md).
The shim keeps that share only in the running process, so a pause or
snapshot in that process still sees it. A shim restart, pause/resume, and
create-from-snapshot rebuild the device list from `cube.virtiofs.volumes`.
The caller has to include the hot-plugged volume in that annotation on
every later Create, or the volume is not restored.

## `cube.virtiofs` and `cube.virtiofs.volumes`

`cube.virtiofs` is the legacy channel list (`virtio_ro`, `virtio_rw`) plus the
`cube.propagation.*` annotations. An older shim mounts volumes through that
list. Cubelet still sends it.

`cube.virtiofs.volumes` is one device per volume. The current shim reads
only this key and `open_tree`s each `mounts[]` entry. It is paired with the
agent that mounts by `MountVirtioFs`. An older shim ignores this key and
uses `cube.virtiofs` with the propagation annotations; that shim is paired
with the agent that applies those exec mounts. Cubelet sends both sets and
does not choose between them.

One element of `cube.virtiofs.volumes` is one virtiofs device, and one device
is one volume.
Create, create-from-template, template build, Cubelet restart, machine
restart, pause/resume, and create-from-snapshot (including cross-node) all
use this array. Hostdir volumes and plugin volumes are the same element
shape.

The shim creates these devices with the VM. After the container is up it
`open_tree`s each `mounts[]` entry into the container.

Pause/resume and create-from-snapshot restore a guest whose mount table
already contains these virtiofs mounts. Cubelet marks that restore with
`cube.master.pause.snapshot.id` or `cube.master.runtime.snapshot.id`, and
sets `remap_filter` so the hypervisor reconnects the host directory. The
shim does not mount `/run/virtiofs/<id>` again and does not `open_tree`
again; both are already in the restored guest and a second mount returns
EBUSY. Create-from-template also restores memory, but that memory does not
contain this sandbox's volumes, so those two ids stay unset and the shim
still applies `mounts`.

Cubelet omits a key it is not using. This is a cold start with no filesystem
QoS:

```json
[
  {
    "id": "vol-data",
    "backendfs_config": {
      "shared_dir": "/data/cubelet/hostdir/sb/rw/vol-data",
      "read_only": false,
      "cache": 3
    },
    "mounts": [
      { "container_path": "/data", "read_only": false }
    ]
  }
]
```

| Field | When present | Meaning |
|---|---|---|
| `id` | Always | Device id and virtiofs tag. The volume name. One path segment, no `/`. |
| `backendfs_config.shared_dir` | Always | Host directory that is the virtiofs root for this volume. The volume's own bind path, not a parent directory shared with other volumes. |
| `backendfs_config.read_only` | Always | Host share is read-only. |
| `backendfs_config.cache` | Always | Cache mode. Cubelet sends `3` (none). |
| `backendfs_config.remap_filter` | Memory restore only | `true` on pause/resume and create-from-snapshot, including cross-node. Absent otherwise. The hypervisor treats the host path as authoritative. |
| `backendfs_config.allowed_dirs` | Only when set | Filter roots. Absent when the share root is the volume itself. |
| `mounts` | Startup | Container paths served by this device. Each entry is `{ "container_path", "read_only" }`. `container_path` is absolute. The shim `open_tree`s these after the container is created, except on the memory restore described above. |
| `rate_limiter_config` | Filesystem QoS only | Copied from `cube.master.fs.qos`. Absent when that annotation is unset. Shape is `{ "bandwidth": { "size", "one_time_burst", "refill_time" }, "ops": { "size", "one_time_burst", "refill_time" } }`, and each side is omitted when unset. |

A hot-plugged share is not written into this annotation. The running shim
remembers it in memory, with `mounts` empty, because the `HotplugVirtioFs`
call already mounted it. That memory is gone when the shim process exits.
