# Data plane

Frontends turn NBD / NVMe / ublk into the same operations: byte-range read, write, flush, write-zeroes, and extent query. The protocol layer does not interpret the volume format. The volume backend uses the block map to decide where data comes from and where writes go.

Data is persisted before the map points at it. The local backend has no shared baseline but can follow a parent in the same directory; after open it holds less state, and the flush order matches overlay.

## Protocol to volume

```text
client block request
  → protocol frontend (rate limit, split)
  → Session: pread / pwrite / flush / write_zeroes / extents
  → open volume (overlay or local)
```

Requests on one connection (or one ublk hardware queue) are handled serially by a worker (see `conn-batch` and the ublk worker pool in the architecture doc). Different connections, queues, and volumes can run in parallel; locks below coordinate one volume.

## State after open

Concurrent opens of one name share a single open-and-lock. The session lasts until the last user closes:

```text
open volume
  ├── file + exclusive lock
  ├── block map (demand-loaded by page)
  ├── allocation + delta bitmaps
  ├── optional CRC table (DATA_VERIFY)
  ├── capacity, flags, identity
  ├── optional parent
  ├── 1024 page locks
  └── one flush gate
```

A map page is one block long. The 1024 page locks keep unrelated virtual pages from waiting on each other.

## Lock order

Open and close never hold the in-memory volume lock across disk I/O. The data path only nests locks in this direction:

```text
write / write-zeroes
  page lock → volume metadata write lock → parent lock when needed

read / extent query
  volume metadata read lock → parent read lock

flush
  record the round and release the gate
    → take pending changes and release the metadata lock
    → write and sync without holding that lock
```

One write cycle takes one page lock. Aligned data is written outside the metadata lock; the map update enters the lock afterward. Reads do not take page locks. The page lock always surrounds the metadata lock; the flush gate does not wait while holding it.

## Read path

Split the byte range into virtual blocks and process them (with coalescing):

```text
take volume metadata read lock; load the chunk map page as needed
  ├── explicit zero     → return zeroes
  ├── local map entry
  │     ├── delta bit 0 and follow allowed → try parent chunk-local block
  │     │                                   └── else read local file
  │     └── otherwise → read local file
  │           (CRC check under DATA_VERIFY / verify-policy)
  └── hole (does not follow parent)
        ├── shared has a block → read shared
        │     └── optional: drop read lock, page-lock cache fill, mark FROM_SHARED
        └── none → zeroes
```

Details:

1. One coalesced read does not cross a chunk boundary.
2. Holes (`ABSENT`) do **not** follow the parent; they go straight to the shared baseline or return zeroes.
3. Copying shared data into local does not hold the volume write lock, so one shared read does not stall other readers on the volume. If another thread already filled the map, the cache fill is abandoned; the read itself still succeeds.
4. Extent queries use the same classification for NBD block status.

Follow enable and detach rules are in [overlay-backend.md](overlay-backend.md).

## Write path

Split the byte range into virtual blocks. Full-block and partial writes differ:

```text
take the page lock for that virtual page
  ├── aligned full block
  │     ├── reusable physical block → pwrite data outside the metadata lock
  │     └── else allocate in-chunk, then pwrite
  │     → under metadata write lock: update map, set delta bit
  │       (clear FROM_SHARED if set; update CRC when DATA_VERIFY)
  └── partial
        → under metadata write lock, assemble the old page via the read path
        → write the full block and update map / delta as above
```

Notes:

1. The in-memory map entry is published only after `pwrite` succeeds. On write failure, uncommitted map changes and the delta bit roll back.
2. Overwriting a `FROM_SHARED` block clears that bit and keeps the block number; the page now differs from the baseline and must be published later.
3. FUA runs a flush after that page completes.
4. `write_zeroes` also takes the page lock and makes an explicit-zero entry. Aligned multi-block ranges coalesce contiguous physical blocks into a single `FALLOC_FL_PUNCH_HOLE` call when `!NO_HOLE`; isolated single-block discards zero-fill in place only when the offset is already a private written local extent (avoiding splitting contiguous extents with 4 KiB holes), while sparse holes and reflink-shared extents still punch to stay sparse and avoid CoW splits. `NO_HOLE` keeps allocation and zero-fills in place. `FAST_ZERO` requires block-aligned offset and length, or returns unsupported.
5. A published local layer rejects device writes; clone a new layer to keep changing data.
6. Under low-space fallback, new data goes to the shared baseline and the local map returns to a hole (see [reclaim-and-fallback.md](reclaim-and-fallback.md)).

### Local extent preallocation and metadata materialization

To keep XFS extent counts low under frequent flushes and random-logical writes without causing space amplification on sparse clones or overlay overwrites, writable local images apply two coordinated mechanisms controlled by `local-prealloc-window` (default `8M`, `0` disables both):

1. **Sequential data-frontier preallocation**: When a new physical block is allocated sequentially (`fresh == true`) past the chunk's high-water mark, `cubestord` runs `fallocate(FALLOC_FL_KEEP_SIZE)` outside the volume write lock for up to `local-prealloc-window` bytes (capped at the end of the current allocation-bitmap page, e.g., 128 MiB at 4 KiB blocks). Overwrites of existing blocks and overlay copy-ups that reuse shared block indices never trigger preallocation. On volume close, daemon drain, or shared-fallback entry, unused unallocated tail blocks inside recorded windows are reclaimed with `FALLOC_FL_PUNCH_HOLE` while checking the resident allocation bitmap so live blocks are never touched.
2. **Lazy banded metadata materialization**: Because `local_map`, `alloc_bitmap`, and `delta_bitmap` are updated randomly via `MAP_SHARED` `mmap`, plain unwritten `fallocate` would split extents on every 4 KiB page write. Instead, on the first metadata write hitting a 512 KiB band (capped by `local-prealloc-window`), `cubestord` probes the band with `FS_IOC_FIEMAP` (falling back to `SEEK_DATA`/`SEEK_HOLE`). Already-materialized private written bands are skipped with zero extra writes on reopen. Sparse or reflink-shared bands first reserve backing blocks via `fallocate(FALLOC_FL_KEEP_SIZE)` (skipping cleanly on `ENOSPC` instead of risking `SIGBUS`), then perform a lossless atomic in-place touch across each 4 KiB page so XFS merges the entire band into one contiguous written extent on flush. Untouched bands stay sparse, and `clone` punches `delta_bitmap` as a 4 KiB-aligned hole so cloning remains fast with zero extra allocation.
3. **Local Block Remap (`local-block-remap`)**: For sparse overlay local images created via `prepare` / `attach` with `local-block-remap = true`, Cubestor records `CUBESTOR_L_INCOMPAT_BLOCK_REMAP` (`0x1`) in `local_incompat_features`. Local physical block indices and `alloc_bitmap` are decoupled from the shared layer (starting from an independent zero bitmap), so random overwrites of existing shared blocks and `shared-cache` copy-ups allocate sequentially (`fresh == true`) and benefit from the sliding preallocation window even when the shared baseline is 100% full. `WRITE_ZEROES` on unmapped shared pages records `CUBESTOR_ZERO` locally without allocating a local block. During `cubestorcli sync`, dirty local blocks map back by logical page: overwrites update `shared[sblk]` in place without touching `shared_map` or `shared_alloc`, brand-new pages allocate sequential `sblk`s from `shared_map`'s live set (sorted by `lblk` so both local reads and shared writes are sequential), `CUBESTOR_FROM_SHARED` cached pages are skipped, and `CUBESTOR_ZERO` discards `shared[sblk]` in place. Under `shared_fallback`, local and shared allocation bitmaps stay isolated via a lazily initialized `SharedAllocTrack`, and moving a page to shared releases its local block slot to prevent leaks across repeated fallback transitions.

## Flush and crash semantics

The flush gate allows only one real flush per volume at a time. If the volume is already clean, later flushes return immediately. Writers that join an in-flight round wait for it to finish.

Data blocks are already written on the write path. Flush pushes dirty metadata to stable storage in a fixed order:

```text
1. data blocks already written on the write path
  → 2. allocation + delta bitmaps (+ optional CRC table), then fdatasync
  → 3. block map last, then fdatasync
```

If the process dies in the middle:

- Old map: readers see pre-crash content. New data may sit in the file with no map entry pointing at it.
- New map: the data and bitmaps it depends on were already synced. The map does not become durable before the data or the allocation bitmap.

The allocation bitmap precedes the map so a reader that sees a new map entry also sees the physical block claimed, and will not hand that block number out again.

`check --fix` repairs metadata that these rules can infer (for example map vs bitmap mismatch). It does not rebuild user data inside blocks.

Within one process, the in-memory map updates as soon as the data write finishes, so later reads see new data without waiting for flush. The two crash outcomes above describe what a reopen sees after a mid-flush death.

## Close

When the last user closes, Cubestor flushes without holding the volume cache lock, then releases the file and exclusive lock. Daemon shutdown does the same for writable volumes that remain open.
