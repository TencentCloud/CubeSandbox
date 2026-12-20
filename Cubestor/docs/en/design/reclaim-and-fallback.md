# Reclaim and fallback

When local disk space gets tight: delete disposable local layers, or redirect new writes to the shared baseline.

Reclaim deletes only `overlay` local layers. Shared baseline data, allocation bits, and physical blocks are never reclaimed because other nodes' maps may still reference them. The `local` backend has no reclaim path and rejects `reclaim*` config keys.

Reclaim also drops that copy's local cache overrides. `sync` never writes them into the shared cache template. When the baseline remains, [prepare](../operations/cubestorcli.md#prepare) or automatic `attach` rebuilds the local layer from the original template by default. Pass host-specific options to `prepare` before attaching to restore them.

The daemon and `cubestorcli reclaim` share the exact same rules. Before deleting a file, reclaim reopens it with `O_NOFOLLOW`, takes an exclusive lock, verifies the inode and header identity, and re-checks the shared baseline. Any mismatch skips the file — preferring to leave a file behind rather than ever deleting a local layer with unpublished writes.

## Levels

| Level | Behavior |
| --- | --- |
| 0 | Delete nothing; on CLI, dry-run that lists level 1 / 2 candidates |
| 1 | Delete local layers whose matching shared baseline no longer exists (orphans) |
| 2 | Run level 1 first, then delete local layers marked `SYNCED` or `RECLAIMABLE` (with a matching `FULL` shared baseline) from lowest `priority` to highest until free space reaches `reclaim-high` (default) |

Never deleted at level 2:

- Unsynced local layers without the `RECLAIMABLE` local flag (writes not yet published to the shared baseline)
- Volumes with `FALLBACK` active (currently redirecting writes to the baseline)
- Volumes currently open by a daemon / device

The daemon runs a pass every `reclaim-interval` seconds (default 60, must be > 0). Level 0 does not start a reclaim thread.

`local-dir/.reclaim.lock` serializes `sync` and `reclaim` so reclaim never deletes a volume while `sync` is publishing it.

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
   - **Entering `shared_fallback`**: `enter_shared_fallback()` explicitly clears `RECLAIMABLE`.
   - **Resizing (`cubestorcli resize`)**: Rejects volumes carrying `READONLY`; clears `RECLAIMABLE` when growing a writable volume.
   - **Offline repair (`cubestorcli check --fix`)**: Regular metadata repair leaves valid `READONLY | RECLAIMABLE` flags intact (so repaired read-only caches remain reclaimable); `check --fix` clears `RECLAIMABLE` only when it detects an inconsistent flag combination (e.g., `RECLAIMABLE` without `READONLY` or on a local-backend image).
5. **Never inherited by `clone`**: A child inherits neither `RECLAIMABLE` nor `READONLY`. `clone` accepts `--readonly` but rejects `--reclaimable` because the copied local layer may contain unpublished writes. A successful `sync` of the child sets both flags.

Log reporting preserves backward compatibility: level-2 candidates report `reason=synced` when `sync_state == SYNCED`, and `reason=reclaimable` when eligible solely via `CUBESTOR_L_F_RECLAIMABLE`. Both `0x8` and `0x10` are compatible local flags safely ignored by older binaries.

## Watermarks

Configured in MiB. When omitted:

- `low = max(1 GiB, min(filesystem_size / 10, 5 GiB))`, raised above the fallback band (at least `2 * fallback_low`, and strictly above `fallback_high` when `fallback_high != 0`).
- `high = 2 * low` by default.
- Explicit `high` must be greater than `low`, and neither may be `0`.

## Relationship to disk-pressure fallback

Both reclaim and fallback respond to low local disk space, with different roles:

**Fallback** acts on the device write path: when local free space drops to or below `shared-fallback-low` (default 2048 MiB), new device writes go to the shared baseline instead of the local layer, the local map entry clears to `ABSENT`, and `FALLBACK` is set. Writes return to the local layer once free space recovers to `shared-fallback-high` (default 4096 MiB). This is a single-node emergency escape hatch, not a multi-writer protocol — concurrent fallback writes from multiple nodes to the same baseline would overwrite each other.

- Non-remap volumes merge the loaded local `alloc_bitmap` prefix into shared on fallback entry so shared never allocates a block already claimed locally.
- Volumes with `CUBESTOR_L_INCOMPAT_BLOCK_REMAP` isolate the shared bitmap in a lazily initialized `SharedAllocTrack`: local `alloc_bitmap` is never merged into shared, local `alloc_loaded` is preserved, and moving a page to shared releases its old local `lblk` bit so repeated fallback cycles never leak local block slots. Level 2 reclaim still skips remap volumes while `FALLBACK` or `UNSYNCED` without `RECLAIMABLE`, and can safely reclaim them once `SYNCED` or marked `RECLAIMABLE` (with a `FULL` shared baseline).

Because fallback puts the hot path onto shared storage, performance and stability drop sharply. Monitor local capacity in production and treat fallback strictly as a last resort.

`shared-fallback-high = 0` resumes local writes as soon as free space exceeds `low`. Setting `shared-fallback-low = 0` (with `high` omitted or `0`) disables fallback; `low = 0` with a positive `high` is rejected.

**Reclaim** does not alter the write path; it frees local space by deleting disposable local layers so writes can stay local:

```
normal local writes
  → free space drops to reclaim-low   → reclaim synced local layers
  → reaches reclaim-high              → stop reclaim pass
  → if still drops to fallback-low    → redirect new writes to shared baseline (fallback)
  → recovers to fallback-high         → resume local writes
```

That is why default reclaim watermarks sit above the fallback band: reclaim tries to free local space before fallback triggers, and hysteresis prevents flapping around a single threshold. See [overlay-backend.md](overlay-backend.md) for write-path details.
