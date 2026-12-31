# Local space reclamation

Device writes always target the local layer. Reclaim runs independently and cannot guarantee enough free space for a write. If the filesystem fills or the local quota is exhausted, writes can fail with `ENOSPC` or `EDQUOT`. Monitor both limits.

Reclaim deletes only `overlay` local layers. Shared baseline data, allocation bits, and physical blocks are never reclaimed because other nodes' maps may still reference them. The `local` backend has no reclaim path and rejects `reclaim*` config keys.

Reclaim also drops that copy's local cache overrides. `sync` never writes them into the shared cache template. When the baseline remains, [prepare](../operations/cubestorcli.md#prepare) or automatic `attach` rebuilds the local layer from the original template by default. Pass host-specific options to `prepare` before attaching to restore them.

The daemon and `cubestorcli reclaim` share the same file checks. Before deleting a file, reclaim reopens it with `O_NOFOLLOW`, takes an exclusive lock, verifies the inode and header identity, and re-checks the shared baseline. Any mismatch skips the file — preferring to leave a file behind rather than ever deleting a local layer with unpublished writes.

## Levels

| Level | Behavior |
| --- | --- |
| 0 | Delete nothing; on CLI, dry-run that lists level 1 / 2 candidates |
| 1 | Delete local layers whose matching shared baseline no longer exists (orphans) |
| 2 | Run level 1 first, then delete local layers marked `SYNCED` or `RECLAIMABLE` (with a matching `FULL` shared baseline) from lowest `priority` to highest until free space reaches `reclaim-high` (default) |

`WRITE_ERROR_SEEN` does not change reclaim eligibility. If the shared baseline is gone, level 1 still applies. If the baseline exists, a write failure alone never makes unpublished data eligible for level 2.

With the shared baseline present, level 2 skips:

- Unsynced local layers without the `RECLAIMABLE` local flag (writes not yet published to the shared baseline)
- Volumes carrying the legacy `FALLBACK` flag (also skipped at level 1)
- Volumes currently open by a daemon / device

The daemon schedules a pass every `reclaim-interval` seconds (default 60, must be > 0). Level 0 does not start a reclaim thread.

At level 2, the same thread checks local free space with `statvfs()` once a second between passes. The check does not enumerate volumes or access shared storage. When free space falls below `reclaim-low`, the daemon runs an early pass. Periodic passes continue, but another early pass requires free space to recover to `reclaim-high` first. A long pass can delay the next check.

Level 2 also checks free space at startup. Below `reclaim-low` or when a check fails, the daemon pauses new `shared-cache` fills across the backend until free space reaches `reclaim-high`. Existing local hits and device writes are unaffected. A batch that has already claimed blocks can finish.

NBD, NVMe and ublk send the read reply after reading and verifying the data. The same worker then fills the local cache synchronously from the response buffer. ublk submits the current batch of completions to the kernel before filling the cache, without waiting for new requests to fill the batch. Cache writes still occupy the worker and can delay subsequent requests.

`ENOSPC` or `EDQUOT` during block allocation, cache writes or cache metadata publication cannot change the reply. At level 2 these errors also pause new fills. Unrecoverable metadata errors still fence the volume. Source read and verification errors are handled before replying.

`local-dir/.reclaim.lock` serializes `sync` and `reclaim` so reclaim never deletes a volume while `sync` is publishing it. The overlay daemon tries to create the file at startup even at level 0, without taking the lock or truncating it. This avoids needing a new inode on a full filesystem. A failed attempt only logs a warning; later creation on a full disk may still fail.

For the built-in directory backend, the daemon records the filesystem type and mountpoint state of `shared-dir` at startup and checks them before acquiring `.reclaim.lock`. A non-FUSE directory (including an ordinary XFS subdirectory) must retain its device number and inode. FUSE remounts can change both. Ensure the intended storage is mounted at startup and on remount: the fingerprint does not identify a particular JuiceFS volume.

Before accepting `ENOENT` or evicting a local copy backed by a `FULL` image, both the daemon and CLI check that the current path still points to the directory opened for this pass (mount ID when available, device number and inode). A mismatch aborts the pass.

Daemon level-1 deletion requires continuous absence for `reclaim-orphan-grace` seconds (default `600`, `0` disables). A detected outage or remount resets the timers, even if the remount completed between two healthy scans. This wait does not apply to level-2 eviction of synced or reclaimable volumes. Manual `cubestorcli reclaim` has neither the daemon's startup fingerprint nor its grace window.

Higher `priority` values are evicted later at level 2. `--type temporary|snapshot|checkpoint|template|image` simply sets priority to 0 / 10 / 20 / 30 / 40 at creation time.

## `RECLAIMABLE` and `READONLY` local policy flags

Level-2 reclaim treats a local layer as disposable whenever **either** `sync_state == SYNCED` **or** `local_flags` carries **both** `CUBESTOR_L_F_RECLAIMABLE` (`0x8`) and `CUBESTOR_L_F_READONLY` (`0x10`), provided the matching shared baseline exists, carries `CUBESTOR_G_F_FULL`, and passes all safety checks (compatible geometry, no `FALLBACK`, no `follow` cycle, and exclusive lock acquired; follow children are ordered before their parent via `dynamic_priority`). **Writable volumes cannot carry `RECLAIMABLE`.**

`CUBESTOR_L_F_READONLY` (`0x10`) provides volume-level write protection: `device_writes_closed()` rejects all device writes with `EROFS` and `Session::info()` reports `writable = false` so NBD / NVMe / ublk frontends advertise the device read-only, while **keeping `shared -> local` `shared-cache` read copy-up active**.

Lifecycle and control-plane usage:

1. **Automatically set on publication (`sync` / overlay `import`)**: On the origin node, `sync` and overlay `import` mark the local layer `SYNCED` along with both `CUBESTOR_L_F_RECLAIMABLE` and `CUBESTOR_L_F_READONLY` (`SYNCED` itself still enforces published immutability, and setting `READONLY` aligns origin-node caches with cross-node read-only caches).
2. **Explicitly tagged by the control plane (`attach` / `prepare` / `set-local-flags` / `clear-local-flags`)**: Plain `prepare` does not set `RECLAIMABLE` or `READONLY` automatically. When attaching cross-node read-only caches (such as shared OS `image` volumes, cross-node `template`/`snapshot`/`checkpoint` rootfs parents, and snapshot memory volumes), prefer `cubestorcli attach --readonly --reclaimable`, which defers setting `READONLY | RECLAIMABLE` until `cubestord` holds the volume's exclusive file lock (avoiding any reclaim race between `prepare` and `attach`). `prepare --readonly --reclaimable` remains available for offline materialization (`--reclaimable` without `READONLY` is rejected; similarly, `clear-local-flags --readonly` is rejected while `RECLAIMABLE` remains set unless `--reclaimable` is also cleared). Offline flag updates use `cubestorcli set-local-flags` and `cubestorcli clear-local-flags` (exposing only `--readonly` and `--reclaimable`; internal flags `follow`, `delta`, and `fallback` cannot be modified manually).
3. **Preserved on reads and `shared-cache` copy-up**: Caching clean baseline pages into the local layer (`CUBESTOR_FROM_SHARED`) creates no unpublished writes and preserves both `RECLAIMABLE` and `READONLY`.
4. **Automatically clearing `RECLAIMABLE` on unpublished local changes**:
   - **First device write** (`pwrite` / `write_zeroes`): On writable volumes without `READONLY`, `stamp_device_write()` clears `RECLAIMABLE` in memory and in the mapped local header and marks `flags_dirty` so flush persists it.
   - **Resizing (`cubestorcli resize`)**: Rejects volumes carrying `READONLY`; clears `RECLAIMABLE` when growing a writable volume.
   - **Offline repair (`cubestorcli check --fix`)**: Regular metadata repair leaves valid `READONLY | RECLAIMABLE` flags intact (so repaired read-only caches remain reclaimable); `check --fix` clears `RECLAIMABLE` only when it detects an inconsistent flag combination (e.g., `RECLAIMABLE` without `READONLY` or on a local-backend image).
5. **Never inherited by `clone`**: A child inherits neither `RECLAIMABLE` nor `READONLY`. `clone` accepts `--readonly` but rejects `--reclaimable` because the copied local layer may contain unpublished writes. A successful `sync` of the child sets both flags.

Log reporting preserves backward compatibility: level-2 candidates report `reason=synced` when `sync_state == SYNCED`, and `reason=reclaimable` when eligible solely via `CUBESTOR_L_F_RECLAIMABLE`. Both `0x8` and `0x10` are compatible local flags safely ignored by older binaries.

## Watermarks

Level 2 starts evicting eligible local copies when free space drops below `reclaim-low`. It stops at `reclaim-high` or when no candidates remain. Configure both in MiB, with `0 < low < high`. When both are omitted, the defaults are 20% and 40% of local filesystem capacity, subject to the following bounds:

- `low = min(max(local_filesystem_size / 5, 1 GiB), local_filesystem_size / 4)`
- `high = 2 * low`

Capping the default `low` at 25% keeps `high` at or below 50% of filesystem capacity so small local volumes (under 4 GiB) can still reach `reclaim-high` and resume `shared-cache` fills. If `local-dir` is constrained by a directory quota smaller than the underlying filesystem, set explicit `reclaim-low` and `reclaim-high` values.

Helm and one-click leave both settings empty by default. `cubestord` derives only missing watermarks and never changes explicit values. At level 2, it reads filesystem capacity from `statvfs(local-dir)` (`f_blocks * f_frsize`) and refuses to start unless `0 < low < high < capacity`.

- Only `high` set: for upgrade compatibility, calculate `low` using 10% of capacity with the same bounds as above. If that value equals or exceeds `high`, use half of `high`. For example, setting only high to 100 GiB on a 1 TiB disk gives a low of 50 GiB.
- Only `low` set: use twice `low` for `high`. If doubling low would reach or exceed capacity, use the midpoint between low and capacity instead. For example, setting only low to 60 GiB on a 100 GiB disk gives a high of 80 GiB.

Manual `cubestorcli reclaim` still requires `0 < low < high`, but allows explicit watermarks above capacity to reclaim all eligible copies in one pass. Preview candidates with `--level 0` first. See [configuration](../operations/configuration.md).

## Emergency

Reclaim can only remove eligible local copies. It may free nothing if all volumes are open or contain unpublished data. Emergency runs independently to reduce optional allocations and surface local durability errors before acknowledging a snapshot. It neither deletes volumes nor evicts existing read cache blocks.

Monitoring is enabled by default for `local` and `overlay`, including reclaim levels 0 and 1. Set `local-space-emergency-threshold` in integer MiB. The default is 5% of capacity, capped at one quarter of the effective `reclaim-low` at level 2. Positive values must be strictly below capacity and, at level 2, below `reclaim-low`. Setting `0` disables Emergency only, not reclaim or `WRITE_ERROR_SEEN` checks.

The daemon calls `fstatvfs` on the local directory at startup and roughly once a second, not on each write. Available bytes are `f_bavail * f_frsize`. An initial probe failure prevents startup. During operation, a failed probe or a reading below the threshold activates Emergency. A successful reading at or above the same threshold ends it. There is no separate recovery watermark, so the state can change repeatedly near the threshold.

For example, on a 100 GiB overlay filesystem at level 2 with default watermarks:

1. Below 20 GiB available, the reclaim thread pauses new read cache fills and attempts eviction.
2. Below 5 GiB, Emergency pauses preallocation, tries to release unused preallocated blocks and makes managed device light flushes wait for local durability.
3. At 5 GiB on recovery, Emergency ends and preallocation is allowed again. If level 2 paused cache fills, they remain paused until 40 GiB is available. The two threads sample independently, so bursts can change the order of events.

Use [`cubestorcli stats --source backend`](../operations/cubestorcli.md#stats) to distinguish the two pauses. See [design constraints](constraints.md#emergency) for effects on reads, writes, snapshots and control requests, and for handling failed volumes.

## Upgrading volumes with `FALLBACK`

Older versions could write blocks directly to the shared baseline. The [overlay read path](overlay-backend.md) still follows existing mappings, including blocks stored only on shared. Opening a volume for writing clears the legacy `FALLBACK` flag without migrating data. Reclaim skips the volume while the flag remains set. New writes stay local until explicitly published with `cubestorcli sync`.
