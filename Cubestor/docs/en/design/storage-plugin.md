# Storage plugins

> **Under active development — interface not yet frozen**
>
> Storage plugin features, ABI details, and reference implementations may still evolve. Recompile and re-verify custom plugins when upgrading Cubestor.

The local layer is always a local file. The shared baseline can be backed by three implementations sharing one uniform volume contract: built-in directory, in-process C ABI (`.so`), or gRPC.

Volume format, block-map semantics, publish ordering, and reclaim policy stay inside Cubestor itself so they never diverge across implementations. The shared store layer moves bytes by offset and handles create, remove, resize, sync, and locking while Cubestor parses volume headers, virtual sizes, and maps.

Related docs: [volume-format.md](volume-format.md), [overlay-backend.md](overlay-backend.md), [control-plane.md](control-plane.md), [data-plane.md](data-plane.md), [reclaim-and-fallback.md](reclaim-and-fallback.md), [configuration.md](../operations/configuration.md).

## Three implementations

| Implementation | Config key |
| --- | --- |
| Built-in directory | `shared-dir` |
| In-process C ABI `.so` | `shared-plugin-so` (with `shared-plugin-so-config`) |
| gRPC | `shared-plugin-grpc` |

Exactly one of the three may be configured.

```
cubestord / cubestorcli
        ↓  uniform volume ops
   ┌────┴────────────┬────────────────┐
   ↓                 ↓                ↓
directory        C ABI .so          gRPC
shared-dir   shared-plugin-so  shared-plugin-grpc
direct I/O    in-process call   forwarded to remote service
```

The built-in directory backend treats its value as a filesystem directory. `shared-plugin-so-config` is passed opaquely to the `.so` plugin (path, address, or custom config) without interpretation by Cubestor. The gRPC service takes its own storage target arguments while Cubestor stores only the gRPC endpoint address.

The built-in directory performs direct file I/O on the hot path; `.so` and gRPC do not expose raw file descriptors and are called by byte range.

## Data operations

Data operations are fixed at ABI v1. One plugin is loaded per process. Version and required function pointers are validated at load time so missing symbols fail immediately rather than on first I/O.

A plugin must implement:

- Initialization from a config string and teardown on unload (re-initializing before unload returns `EBUSY`).
- Capability reporting (whether fallback writes to the shared baseline are permitted under local disk pressure).
- Volume enumeration (`list_volumes`); Cubestor does not scan the plugin config string as a directory.
- Opening and closing volumes by name (read-only or read-write).
- Full `read_at` / `write_at` by byte offset.
- Returning the backend object's current byte length (`get_size`, i.e. physical object size rather than header virtual size).
- Persisting data for an open volume (`sync_data`).

Data operations do not expose file descriptors or acquire volume locks. The daemon opens shared volumes read-only and does not take exclusive shared locks on normal data-path reads.

## Control operations

Control operations are also v1 and optional. Older plugins may provide data operations only, in which case control calls return `EOPNOTSUPP`. Once a plugin declares control support, it must supply the full v1 control vtable or fail to load:

- `create_volume`: create a volume of a given byte length; fail with `EEXIST` if it already exists.
- `remove_volume`: delete a volume and report whether it existed.
- `set_size`: grow or shrink an open volume; extended tail reads as zeroes.
- `lock_exclusive` / `unlock`: acquire and release advisory locks (`nonblock` returns `EAGAIN` when contended).
- `zero_range`: zero a byte range without changing volume length (hole punching is optional).
- `sync_namespace`: persist creation, rename and removal metadata (may be a no-op on object stores without directories).

Optional clone/link extensions:

- `cubestor_shared_plugin_clone_v1` (gRPC `CloneVolume`): fast server-side copy (`FICLONE` / `copy_file_range` / read-write fallback).
- `cubestor_shared_plugin_link_v1` (gRPC `LinkVolume` / `MaterializeVolume`): O(1) hard-link clone (`link_volume`) and copy-on-write break-link (`materialize_volume`) for `shared-fast-clone`. Plugins and gRPC servers advertise support via `CUBESTOR_SHARED_CAP_FAST_CLONE` (`1 << 2`) in `capabilities()`; older `.so` plugins, older gRPC servers, or servers started with `cubestor-shared-fs-grpc --fast-clone=false` omit that capability bit so `clone` skips `link_volume` and degrades directly to regular copy (while existing hard-linked volumes can still materialize cleanly). All three backends enforce an `st_nlink > 1 -> EMLINK` guard on writable opens so hard-linked baselines cannot be corrupted in place.

gRPC exposes the same operation set with per-call error codes in responses. Future RPCs can be added incrementally, whereas an in-process `.so` plugin either omits the entire control table or implements all v1 entries.

## Atomic import

`import` additionally requires `rename_volume_noreplace(src, dst)`. Implement it via the optional `.so` symbol `cubestor_shared_plugin_rename_v1` or advertise `CAP_RENAME_NOREPLACE` and implement the gRPC `RenameVolumeNoReplace` RPC. Older plugins still load; missing support fails import before staging.

Create staging names under the reserved `.import.` prefix, omit them from listings and allow their removal. Rename must atomically move the source to a previously absent target, returning `EEXIST` without changing either name on collision. Never use a pre-check followed by ordinary rename. A filesystem that cannot perform the operation must return `ENOTSUP`. The CLI syncs the data and header before rename and the namespace afterwards.

## Lock ownership

| Lock | Protects |
| --- | --- |
| `local-dir/.reclaim.lock` | Serializes `sync` and `reclaim` |
| Exclusive lock on open local volume | Blocks local `sync` and `delete` while in use |
| Exclusive lock on shared volume | Control operations (`create`, `clone`, offline `sync`, `delete`) |

Directory and `.so` backends lock the underlying file; gRPC locks the file on the server side for the duration of the operation.

Data-path reads, writes, cache fills, and fallback writes do not take the shared volume lock. Expected lifecycle: one writer publishes the baseline, then many nodes read it.

Among CLI commands, `info`, `check`, `list`, `diff`, `export`, `prepare`, and `reclaim` do not take the shared exclusive lock. `create`, `clone`, offline `sync`, and `delete` acquire it per volume. When the local file is already locked by a running daemon, `sync` runs online without locking the shared volume (the daemon itself blocks reclaim).

`delete` locks the shared volume first, then the local layer, before removing files — preventing the shared baseline from disappearing while the local layer is busy.

Whether file locks work across nodes on a network filesystem depends on that filesystem; the plugin contract specifies local advisory locking with `EAGAIN` on contention.

## How CLI commands use plugins

With `shared-dir`, `cubestorcli` operates on directory files directly. Without `shared-dir`, `create`, `sync`, `clone`, `delete`, `info`, `check`, `list`, `prepare`, `diff`, and `export` route through the configured `.so` or gRPC plugin.

`check`, `diff`, and `export` stage plugin volumes into temporary sparse files. `prepare` stages only the prefix before chunk 0 metadata. All four commands validate the shared image headers before staging. If decoding fails, they stop without copying a partial image. `check --fix` publishes the staged volume only if the check succeeds.

Volume growth builds on `set_size` by appending chunks per [volume-format.md](volume-format.md) (grow-only).

`reclaim` still deletes only local files, querying the plugin for shared existence instead of scanning a filesystem path.

## Contract invariants and extensibility

The v1 data vtable remains stable; future capabilities belong in optional control ops or unused capability bits. Incomplete vtables and unrecognized versions are rejected at load time.

All three implementations enforce identical error semantics: missing volume -> `ENOENT`, empty or slash-containing name -> `EINVAL`, symlink open -> `ELOOP`, duplicate create -> `EEXIST`, removing a missing volume -> `removed = false`, contended non-blocking lock -> `EAGAIN`, `zero_range` reads back zeroes, and `get_size` returns physical backend length rather than virtual volume size.
