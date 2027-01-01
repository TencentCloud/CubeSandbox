# Design assumptions and constraints

This document collects the operating assumptions, boundaries, and explicitly unsupported scenarios for the current Cubestor design. Usage outside these assumptions is not covered by correctness or security guarantees.

## Platform and network boundaries

- **Linux only (`x86_64` / `aarch64`)**: Cubestor calls Linux-specific APIs directly (`epoll`, `io_uring`, `eventfd`, `timerfd`, `pipe2`, `fallocate`, `flock`, and kernel NBD / NVMe-oF TCP / `ublk_drv`). `--frontend ublk` requires Linux >= 6.6 with `ublk_drv` loaded and `CAP_SYS_ADMIN`. macOS, BSD, and Windows are not supported.
- **Frontend listeners accept TCP loopback only**: `cubestord` NBD, NVMe/TCP, and ublk control listeners enforce `is_loopback()` (`127.0.0.1` / `::1`). **Unix domain sockets and non-loopback addresses are not supported on frontend listeners.**
- **Control channel is local only**: the daemon accepts only a local Unix path (mode `0600`, default `/run/cubestor/control/<ip>-<port>.ctl` for root or `$XDG_RUNTIME_DIR`/`$TMPDIR` for non-root) or loopback TCP. Online flag updates (`SET_LOCAL_FLAGS`) and managed device light flush checks (`CHECK_WRITE`) require a Unix control socket.
- **No built-in network auth or TLS**: the data plane relies on loopback isolation; `shared-fs-grpc` has no built-in authentication or TLS and restricts `--listen` to loopback addresses by default (binding a non-loopback address inside a trusted isolated network requires explicitly passing `--allow-non-loopback`).

## Volume lifecycle and write concurrency

- **Single writer per local volume**: writable local volumes are mutually excluded via `flock`. Only one read-write export or mount may write to a local volume at a time; concurrent multi-writer access to the same local file is unsupported.
- **Synced local layers are immutable**: once `sync` publishes a local layer and marks it `SYNCED`, device writes are rejected. Further writes require cloning a new layer first.
- **Split control and data planes**: `cubestord` only exports existing volumes and never creates or deletes them on open. Offline verification and repair (`cubestorcli check --fix`) require no active writer on the target volume.
- **No cross-volume transactions**: `flush` / `FUA` ordering and crash-consistency guarantees apply per volume.

## Emergency

**Emergency describes low space across a backend. `WRITE_ERROR_SEEN` records a previous write failure on one local volume.** Entering Emergency does not mean a volume is damaged, and leaving it does not restore missing writes. Both `local` and `overlay` are affected. See [entry and recovery thresholds](reclaim.md#emergency).

### Performance impact

- **Shared reads (overlay only)**: new `shared-cache` fills pause. Emergency does not evict existing cached blocks. Repeated misses on the same block may keep going to shared storage, increasing bandwidth consumption and read tail latency. Cold starts and cross-node restores may slow down. At level 2, raising the usual defaults from 10% / 20% to 20% / 40% can start eviction and pause fills earlier. Fills may remain paused until `reclaim-high` even after Emergency ends.
- **Local writes**: sequential preallocation pauses. Allocating new blocks on demand can increase filesystem metadata work and fragmentation, reducing sustained write throughput. On entry the daemon tries to release unused preallocation on open volumes, revisiting busy volumes later. Scanning allocation bitmaps and punching holes under the volume write lock may briefly delay reads and writes on that volume. Ordinary writes do not switch to synchronous I/O or `O_DIRECT`.
- **Snapshots, Pause and control requests**: normally a managed [device light flush](../operations/cubestorcli.md#flush) verifies the binding and sends one Unix control request. In Emergency the CLI also waits for a device `fsync` and checks again. Control workers check in-memory state and the local header without performing the flush. Large dirty volumes, slow disks or concurrent snapshots can still increase device latency and prolong a VM freeze. The 2-second socket timeouts on `CHECK_WRITE` apply to connect, read and write operations, not kernel device writeback or `fsync`.

### Protection limits and recovery

A successful buffered device write may mean only that the kernel accepted the data into its page cache. Even after device writeback, data can remain in the local image's page cache. Quiesce writers and check the light flush result before taking a snapshot. Outside Emergency a successful light flush does not guarantee local durability: later writeback or `sync` may still fail. Even a successful local sync in Emergency does not publish data to shared storage.

Neither [`cubestorcli detach`](../operations/cubestorcli.md#detach) nor an implicit [last close](data-plane.md#close) guarantees local durability. If the data must survive a host crash, stop writers and verify that `cubestorcli flush --device PATH` succeeds before detaching or closing the volume. Device `FLUSH` and `FUA` still wait for completion.

Ordinary last close does not initiate writeback of the local image. The kernel decides when to write the remaining dirty pages. A host crash can lose data or the filesystem metadata needed to recover it. A later writeback failure may leave `WRITE_ERROR_SEEN` unset, and `sync` on a new file descriptor may miss it.

The threshold reserves no space and may not trigger before the disk fills. Bursts can outpace sampling and a directory quota can run out first. The backend neither rejects writes nor waits for space solely because of the threshold. New writes and overwrites requiring copy-on-write or metadata updates can still fail with `ENOSPC` or `EDQUOT`. Monitor both free space and quotas, and free space or add capacity promptly.

When a device write or writeback failure may leave data incomplete, the daemon tries to persist `WRITE_ERROR_SEEN` in the local header. Managed device light flush, cloning from that volume, `sync` and `export --format cubestor` fail. The marker does not change [reclaim eligibility](reclaim.md#levels). Do not rely on it to retain the local copy.

Check [`info` and daemon logs](../operations/cubestorcli.md#info), stop using suspect snapshots and recreate them from trusted data. Successful later writes, reattachment and `check --fix` cannot restore lost data or clear a persisted marker. To recover data, [export a raw file](../operations/cubestorcli.md#export) before reclaim removes the local layer and verify the contents independently.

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
