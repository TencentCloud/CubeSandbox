# Design assumptions and constraints

This document collects the operating assumptions, boundaries, and explicitly unsupported scenarios for the current Cubestor design. Usage outside these assumptions is not covered by correctness or security guarantees.

## Platform and network boundaries

- **Linux only (`x86_64` / `aarch64`)**: Cubestor calls Linux-specific APIs directly (`epoll`, `io_uring`, `eventfd`, `timerfd`, `pipe2`, `fallocate`, `flock`, and kernel NBD / NVMe-oF TCP / `ublk_drv`). `--frontend ublk` requires Linux >= 6.6 with `ublk_drv` loaded and `CAP_SYS_ADMIN`. macOS, BSD, and Windows are not supported.
- **Frontend listeners accept TCP loopback only**: `cubestord` NBD, NVMe/TCP, and ublk control listeners enforce `is_loopback()` (`127.0.0.1` / `::1`). **Unix domain sockets and non-loopback addresses are not supported on frontend listeners.**
- **Control channel is local only**: the daemon control socket (serving `cubestorcli stats`, `perf`, and online local-flag updates) accepts only a local Unix path (mode `0600`, default `/run/cubestor/control/<ip>-<port>.ctl` for root or `$XDG_RUNTIME_DIR`/`$TMPDIR` for non-root) or loopback TCP and is not intended for remote access; mutating commands (`SET_LOCAL_FLAGS`) are accepted on Unix control sockets only.
- **No built-in network auth or TLS**: the data plane relies on loopback isolation; `shared-fs-grpc` has no built-in authentication or TLS and restricts `--listen` to loopback addresses by default (binding a non-loopback address inside a trusted isolated network requires explicitly passing `--allow-non-loopback`).

## Volume lifecycle and write concurrency

- **Single writer per local volume**: writable local volumes are mutually excluded via `flock`. Only one read-write export or mount may write to a local volume at a time; concurrent multi-writer access to the same local file is unsupported.
- **Synced local layers are immutable**: once `sync` publishes a local layer and marks it `SYNCED`, device writes are rejected. Further writes require cloning a new layer first.
- **Split control and data planes**: `cubestord` only exports existing volumes and never creates or deletes them on open. Offline verification and repair (`cubestorcli check --fix`) require no active writer on the target volume.
- **No cross-volume transactions**: `flush` / `FUA` ordering and crash-consistency guarantees apply per volume.

## Clones and parent follow (`FOLLOW`)

- **A followed parent must remain immutable**: `FOLLOW` lets multiple local clones read unchanged blocks from the parent file to share the kernel page cache; it is **not** a live view of a mutable parent. Once a `FOLLOW` child exists, the parent must not receive further writes (deleting or reclaiming the parent is allowed — children automatically fall back to their own local copy).
- **Opt into `--follow true` only when the parent is immutable**: `cubestorcli clone` and `local clone` default to `--follow false` (the daemon-side `follow` option defaults to `true`, permitting follow on volumes carrying the `FOLLOW` header flag). If the parent will continue to be written after cloning, keep the default `--follow false` (or set `follow = false` on the daemon to disable follow globally).
- **Same node and matching geometry only**: `FOLLOW` activates only when parent and child live in the same `local-dir`, match `base_uuid`, share identical `block_size` / `chunk_blocks` / `chunk_meta_offset` / `chunk_meta_bytes`, and the parent covers the child's chunk count and virtual size. It does not span nodes.
- **Holes do not follow**: `ABSENT` pages fall through to the shared baseline or zeroes rather than the parent.

## Volume format and data verification

- **Fixed geometry after creation**: `block_size`, `chunk_blocks`, and chunk metadata layout are fixed at `create` / `import` time.
- **Online grow only, no shrink**: `resize` appends chunks to grow virtual capacity; shrinking is not supported.
- **`DATA_VERIFY` is chosen at creation**: the per-chunk CRC32C table (`DATA_VERIFY`) is enabled or omitted at `create` / `import --verify` time and cannot be added or removed in place. `--verify-policy` (`off`/`warn`/`error`/`fence`/`abort`) only selects runtime mismatch handling without changing the on-disk layout.
- **Matching overlay layout**: an overlay's local layer and shared baseline must share the same block size, chunk geometry, and `DATA_VERIFY` setting (both on or both off).

## Shared store and plugin contracts

- **Regular files only**: directory and plugin stores operate on regular volume files and reject symlinks and invalid export names.
- **Durability and locking contract**: `shared-plugin-so` and `shared-plugin-grpc` must honor `sync_data` / `sync_namespace` durability ordering and exclusive volume locking (`lock_volume` / `unlock_volume`) expected by control-plane operations.
- **`shared-fs-grpc` is a reference forwarder**: abrupt client disconnects do not automatically reclaim open server-side handles or locks; callers should close/unlock cleanly or manage lifecycle externally.

## Local storage capacity assumptions

- **Local free space is a key factor for performance and stability**: for both `overlay` and `local` backends, data-plane writes land on the local directory (`local-dir` / `dir`), and `overlay` `shared-cache` fills also rely on local space to keep reads off shared storage. Deployments should maintain adequate local headroom through capacity planning, disk monitoring, and timely `sync` / `reclaim`.
- **`local-space-reserve` is a soft guard, not a hard quota**: `cubestord` runs a background `fstatvfs` probe (1s while healthy, 200ms while low, plus an early inline probe on large write bursts) and pauses `shared-cache` fills while deferring incoming writes to the frontend timer wheel whenever free space falls below `local-space-reserve` (default `min(100 MiB, 5% of local filesystem total)`, strictly below `reclaim-low` when `reclaim = 2`). Keep these boundaries in mind:
  - It observes `fstatvfs` (`f_bavail * f_frsize`) and cannot see directory quotas hidden from `statvfs` or sudden consumption by external processes.
  - Deferred retries remain bounded by `local-nospace-retry-timeout` and host kernel block-device I/O timeouts (typically ~30s); if free space does not recover in time, or if a real underlying `ENOSPC`/`EDQUOT` occurs mid-write, the write still fails upward.
  - If an explicit `local-space-reserve` exceeds reachable filesystem capacity or is `>= reclaim-low` with `reclaim = 2`, `cubestord` logs a warning and auto-adjusts it to a safe effective value (`reclaim-low / 2` or the automatic default) so level-2 reclaim and startup are never blocked.
