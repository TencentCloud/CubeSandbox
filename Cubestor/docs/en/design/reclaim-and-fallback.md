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
| 2 | Run level 1 first, then delete `SYNCED` local layers from lowest `priority` to highest until free space reaches `reclaim-high` (default) |

Never deleted at level 2:

- Unsynced local layers (writes not yet published to the shared baseline)
- Volumes with `FALLBACK` active (currently redirecting writes to the baseline)
- Volumes currently open by a daemon / device

The daemon runs a pass every `reclaim-interval` seconds (default 60, must be > 0). Level 0 does not start a reclaim thread.

`local-dir/.reclaim.lock` serializes `sync` and `reclaim` so reclaim never deletes a volume while `sync` is publishing it.

Higher `priority` values are evicted later at level 2. `--type temporary|snapshot|checkpoint|template|image` simply sets priority to 0 / 10 / 20 / 30 / 40 at creation time.

## Watermarks

Configured in MiB. When omitted:

- `low = max(1 GiB, min(filesystem_size / 10, 5 GiB))`, raised above the fallback band (at least `2 * fallback_low`, and strictly above `fallback_high` when `fallback_high != 0`).
- `high = 2 * low` by default.
- Explicit `high` must be greater than `low`, and neither may be `0`.

## Relationship to disk-pressure fallback

Both reclaim and fallback respond to low local disk space, with different roles:

**Fallback** acts on the device write path: when local free space drops to or below `shared-fallback-low` (default 2048 MiB), new device writes go to the shared baseline instead of the local layer, the local map entry clears to `ABSENT`, and `FALLBACK` is set. Writes return to the local layer once free space recovers to `shared-fallback-high` (default 4096 MiB). This is a single-node emergency escape hatch, not a multi-writer protocol — concurrent fallback writes from multiple nodes to the same baseline would overwrite each other.

- Non-remap volumes merge the loaded local `alloc_bitmap` prefix into shared on fallback entry so shared never allocates a block already claimed locally.
- Volumes with `CUBESTOR_L_INCOMPAT_BLOCK_REMAP` isolate the shared bitmap in a lazily initialized `SharedAllocTrack`: local `alloc_bitmap` is never merged into shared, local `alloc_loaded` is preserved, and moving a page to shared releases its old local `lblk` bit so repeated fallback cycles never leak local block slots. Level 2 reclaim still skips remap volumes while `FALLBACK` or `UNSYNCED`, and can safely reclaim them once `SYNCED`.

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
