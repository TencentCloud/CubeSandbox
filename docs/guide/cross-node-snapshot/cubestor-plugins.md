# Cubestor shared backend plugins

The default deployment mounts the shared tier as a local POSIX directory (`shared-dir` in `cubestor.conf`) using JuiceFS. When the shared tier is not a filesystem, you can connect it through a C ABI `.so` plugin or gRPC forwarding.

::: warning
Cubestor shared backend plugins are in preview; the plugin interface may still change in later releases.
:::

## Three kinds of shared backend

In the `[backend]` section of `cubestor.conf`, the following three options are **mutually exclusive — pick one**:

| Option | Configuration keys | Best fit |
|---|---|---|
| Built-in directory (default) | `shared-dir` | POSIX directories such as JuiceFS or NFS; the hot path does `pread`/`pwrite` directly |
| C ABI `.so` plugin | `shared-plugin` + `shared-plugin-config` | Shared tier is not a filesystem and you want a zero-cross-process-overhead direct connection |
| gRPC forwarding | `shared-grpc = HOST:PORT` | Adapter logic runs in a separate process, isolated from `cubestord` |

Image format parsing, sparse bitmaps, the `sync` publish flow, and the `reclaim` eviction policy always stay in Cubestor on the host; plugins only implement byte-range data I/O and volume control.

## `.so` plugin interface

- **Data-plane symbols (required)**: export `cubestor_shared_plugin_v1` (ABI 1, contract in `Cubestor/plugins/include/cubestor_shared_plugin.h`), implementing `init`/`shutdown`, `capabilities`, `open_volume`/`close_volume`, `read_at`/`write_at`/`len`/`sync_data`, and a timestamp-conditional `commit_header`.
- **Control-plane symbols (optional)**: export `cubestor_shared_plugin_control_v1` (ABI 1), implementing `create_volume`, `remove_volume`, `set_len`, `lock_exclusive`/`unlock`, `punch_hole`, and `sync_directory`. Once implemented, `cubestorcli` commands such as `create`/`clone`/`sync`/`delete`/`info`/`check`/`reclaim` automatically route through the `.so` plugin.

Reference implementations:

- C ABI plugin: `Cubestor/plugins/shared-fs-so`
- gRPC service: `Cubestor/plugins/shared-fs-grpc`

## Configuration examples

### `.so` plugin

```ini
[backend]
type = overlay
local-dir = /data/cubelet/storage/cubestor/local
shared-plugin = /usr/lib/cubestor/libcubestor_shared_fs_so.so
shared-plugin-config = <configuration text or path passed to the plugin's init()>
follow = true

# If the plugin does not declare CAP_FALLBACK in capabilities, disable fallback writes explicitly
shared-fallback-low = 0
shared-fallback-high = 0
```

### gRPC backend

```ini
[backend]
type = overlay
local-dir = /data/cubelet/storage/cubestor/local
shared-grpc = 127.0.0.1:9101
follow = true
```

## Notes

1. **No cross-version ABI compatibility**: the shared plugin interface and reference implementations are still under development. Pin the Cubestor version before integrating and recompile to verify after upgrades.
2. **Fallback write switch**: when a plugin does not declare `CAP_FALLBACK`, you must set both `shared-fallback-low` and `shared-fallback-high` to `0` explicitly.
3. **one-click integration**: `cubestor-mount.sh` mounts JuiceFS on start and overwrites `cubestor.conf` into `shared-dir` mode. When using a custom backend, maintain `cubestor.conf` and the `cubestord` startup method yourself.
4. **Metadata directory**: Cubelet's template/snapshot metadata directory must still be visible across nodes; plugins are not responsible for it.
