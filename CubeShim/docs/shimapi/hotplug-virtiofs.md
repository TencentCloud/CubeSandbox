# HotplugVirtioFs

Hot-add a virtiofs share to a running sandbox and mount it into a container.

## Overview

The containerd shim v2 task API cannot carry operations like this, and
`Task.Update` annotations are not a request API. HotplugVirtioFs is the first
RPC of CubeShim's extension ttrpc service (`ShimExtService`), defined in
`CubeShim/protoc/protos/shim_ext.proto`. Shim owns the proto; Cubelet imports
that file and generates its client from it.

The shim serves the extension service as a companion ttrpc daemon (sharing the
containerd shim's Tokio runtime) on
`/run/vc/vm/<sandbox id>/shim-ext.sock` (mode `0600`). That directory also
holds the cloud-hypervisor socket. Cubelet dials this path from the sandbox
id. Shim exit and `delete_shim` both remove the socket; deleting the VM
directory removes it again.

```
Cubelet ──HotplugVirtioFs (ttrpc, /run/vc/vm/<id>/shim-ext.sock)──▶ CubeShim
                                                            │ hot-add virtiofs (VMM VmAddFs)
                                                            │ MountVirtioFs (cube-agent)
                                                            ▼
                                                         guest container
```

1. Cubelet prepares the host directory (for example through the volume
   plugin's Node Attach) and sends tag, shared_dir, container_id,
   mount_path and read_only.
2. The shim asks the VMM to hot-add the virtiofs device. A tag that already
   shares a different directory is rejected.
3. The shim asks cube-agent to mount the share at `/run/virtiofs/<tag>` in
   the guest and bind it over `mount_path` in the container's mount
   namespace (`open_tree` + `move_mount`).

The call is synchronous: on success the mount is visible in the container.
Repeating a call with the same tag, shared_dir and mount_path is a no-op.
There is no detach RPC in v1; the mount is removed with the sandbox.

The shim records the share only in the running process. A pause or
snapshot taken before that process exits still sees the device. A shim
restart, pause/resume, and create-from-snapshot rebuild the virtiofs list
from `cube.virtiofs.volumes`, which does not contain this share. A direct
shim caller must include the volume in that annotation on every later
Create; CubeMaster's attach API persists the mount automatically.

## Request fields

| Field | Required | Description |
|---|---|---|
| `tag` | Yes | Virtiofs tag; also the device id. Unique per sandbox, no `/`. |
| `shared_dir` | Yes | Host directory shared by the virtiofs backend. |
| `container_id` | No | Target container. Empty selects the sandbox's only container. |
| `mount_path` | Yes | Absolute path inside the container, below `/`. Created if missing. |
| `read_only` | No | Mount read-only in the guest and in the container. |
| `xattr` | No | Enable virtiofs extended attributes (also enables `killpriv_v2`). Defaults to `false`. |
| `thread_pool_size` | No | Worker threads for the virtiofs request queue (`0` = serial). |
| `cache` | No | Cache policy: `""` or `"auto"` (default), `"always"`, `"none"`. |
| `writeback` | No | Enable writeback caching (ignored when `read_only` or `cache` is `none`). |
| `no_readdirplus` | No | Disable FUSE `READDIRPLUS`. Defaults to `false`. |

## Errors

A failure is a ttrpc error, not a field on `HotplugVirtioFsResponse`.
Application errors use the format `code: reason` (transport or timeout
failures have no code).

| Code | When |
|---|---|
| `shim_error_hotplug_invalid_argument` | Tag, shared_dir, or mount_path is not usable. |
| `shim_error_hotplug_not_running` | The sandbox is not running. |
| `shim_error_hotplug_frozen` | A snapshot freeze is in progress. |
| `shim_error_hotplug_conflict` | The tag already shares another directory, or a read-only host share is asked to mount read-write. |
| `shim_error_hotplug_unavailable` | The VMM or the guest agent is not connected. |
| `shim_error_hotplug_device_failed` | The VMM rejected the hot-added device. |
| `shim_error_hotplug_mount_failed` | The guest agent could not mount the share. The agent reason follows the code. |
