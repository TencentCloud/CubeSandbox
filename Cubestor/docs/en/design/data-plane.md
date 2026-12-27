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
  volume metadata read lock → parent read lock when needed
  aligned shared read outside fallback, epoch unchanged:
    release metadata read lock → rate limit and read → reacquire lock and check epoch

flush
  record the round and release the gate
    → take pending changes and release the metadata lock
    → write and sync without holding that lock
```

Aligned local writes hold page stripes across data I/O and reacquire the volume metadata lock to update the map. Reads on writable `writearound` images also take page stripes, in read mode. Page stripes always precede the metadata lock; the flush gate does not wait while holding it.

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
        ├── shared has a block
        │     ├── aligned, no fallback since read start → read outside the volume lock
        │     │     └── reacquire lock; if epoch changed, resolve and retry under lock
        │     ├── partial page or fallback → read under lock
        │     └── optional: drop read lock, page-lock cache fill, mark FROM_SHARED
        └── none → zeroes
```

Details:

1. One coalesced read does not cross a chunk boundary.
2. Holes (`ABSENT`) do **not** follow the parent; they go straight to the shared baseline or return zeroes.
3. Outside shared fallback, aligned shared data reads release the volume read lock during I/O. Map lookups, CRC checks, partial pages and fallback reads remain locked. If fallback started during I/O, the reader resolves the current run again and finishes the request under the lock.
4. Copy-up remains synchronous. It takes page stripes and briefly locks the volume to claim blocks and publish mappings, skipping pages already mapped by another writer. Entering fallback invalidates outstanding copy-ups, even if fallback ends before publication.
5. Extent queries use the same classification for NBD block status.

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

### Local page-cache policy (`local-cache-policy`)

On dense hosts, guests already cache data, and dirty host pages can stall writeback or memory reclaim. Both `overlay` and `local` resolve the Local Header's policy and threshold independently against [daemon defaults](../operations/configuration.md#local-cache-defaults) once per open volume, not per connection. The Global Header template is only for initialization; it is never a runtime fallback. Settings stay fixed until the last close.

The policy affects local data writes (`>= data_begin`); `MAP_SHARED` metadata and data reads stay buffered in every mode:

- **`writeback`** (default): Standard buffered `pread`/`pwrite` on `local_fd`.
- **`writebehind`**: Buffered writes request background writeback without evicting clean pages or guaranteeing durability on write completion. Each volume tracks 8 MiB regions relative to the start of each chunk's data area. Within a batch, each distinct 4 KiB unit touched counts once, even for partial writes. A region becomes eligible at the volume's resolved `local-cache-writebehind-threshold` (default `4M`, or 1024 units) or `local-cache-writebehind-max-age-ms` (default `1000` ms) after the first write. Rewrites do not extend the deadline. Shared fallback expedites pending regions.

  Writable `writebehind` images share up to `local-cache-writebehind-threads-max` shards (default 4). The ID assigned at open modulo the shard count selects one shard for all connections to that image. Each shard starts one thread on first use, separate from frontend I/O workers. Images sharing a worker keep independent thresholds, timers and batches. Idle threads sleep, remain available after the last image closes and exit when the backend is dropped.

  After taking an eligible batch, the worker releases the queue lock and issues `sync_file_range(SYNC_FILE_RANGE_WRITE)` over each contiguous touched run from the region bitmap (coalescing clean gaps up to 16 KiB without scanning across large holes) without holding image or page locks. During back-to-back submissions, double-buffered pacing waits for the previous batch via `SYNC_FILE_RANGE_WAIT_BEFORE` before starting the next one so each shard keeps at most one prior batch in flight; when the shard goes idle, the previous descriptor reference is dropped immediately. Concurrent writes start a new batch. Closing an image unregisters pending work; an in-flight call keeps a reference to the original descriptor so it cannot target a reused descriptor number.

  Each shard budgets `local-cache-writebehind-max-dirty / local-cache-writebehind-threads-max` (with `local-cache-writebehind-max-dirty` defaulting to `256M`) for queued and in-flight hints, rounded down to whole 4 KiB units with a minimum of 8 MiB (64 MiB by default). The budget counts units touched, not kernel dirty pages or disk I/O. When the queue fills, the worker expedites pending hints. Foreground writes do not wait for space; excess hints may be dropped. Kernel writeback still applies.

  Linux rounds the byte range to host pages. `EINVAL` drops just that hint. `ENOSYS` or `EOPNOTSUPP` disables hints for that image until it is reopened. Flush/FUA and close still use `fdatasync`; a successful sync clears queued hints only if no new write was recorded in the meantime.

- **`writearound`**: Writable opens attach a second `O_WRONLY | O_DIRECT` descriptor (`local_write_fd`, verified against the flocked `local_fd`'s `(st_dev, st_ino)` and requiring 4 KiB-aligned `block_size >= 4096`) for all local data-region writes, including copy-up and in-place zero-fills. To prevent stale page-cache reads, `local_fd` must disable readahead with `POSIX_FADV_RANDOM`. If `fadvise_random` fails, the writable open fails.

  NBD, NVMe/TCP and ublk use 4 KiB-aligned write buffers. Aligned data can go straight to `pwrite` without a backend bounce copy. Unaligned slices still use a thread-local buffer in chunks of up to 512 KiB. NBD workers release scratch buffers larger than 4 MiB after a batch. Each NVMe worker caches at most one completed write buffer (up to 128 KiB). For R2T transfers it takes a buffer when the first data segment arrives, not when the command is queued. Partially received and rate-limited writes retain their own payloads.

  On a writable image, even a read-only session must take shared page-stripe locks before `inner` to synchronize with direct writes. It releases them before `cache_shared_pages`. An image opened read-only has no direct writer and skips these locks. Attempts to open it for writing fail with `EROFS` until the image is closed.

## Flush and crash semantics

The flush gate allows one explicit flush at a time per volume. Concurrent flushes wait for that round and return if the image is clean, or flush again if it is dirty. FUA writes and FUA zeroes use this same synchronization path after the write. They do not rely on background writeback hints for durability.

The local write path writes data blocks and then updates `MAP_SHARED` metadata (allocation and delta bitmaps, optional CRC table, map and header fields) under the image lock. Subsequent reads see the update immediately. Flush snapshots dirty state under the lock, then uses one `fdatasync` outside the lock to persist both local data and metadata. It never rewrites an old snapshot over concurrent changes. A failed local sync restores dirty state and returns an error. Dirty shared data from shared fallback is synchronized separately.

**Visibility is not durability.** If power is lost before flush/FUA succeeds, do not assume that data, bitmaps and maps reached storage in program order or that the update was atomic. `check --fix` can repair errors inferable from existing metadata, such as a map/bitmap mismatch. It cannot reconstruct user data.

## Close

When the last user closes, Cubestor flushes without holding the volume cache lock, then releases the file and exclusive lock. Daemon shutdown does the same for writable volumes that remain open.
