# Overlay backend

Local layer for writes, shared baseline for reads — keeping the hot path on the local node.

An overlay export consists of two same-named files: a shared baseline readable by many nodes, and a local writable layer serving device I/O on this host. The daemon never creates files on open; `create`, `import`, `prepare`, `clone`, and `resize` belong to `cubestorcli`. Local and shared directories cannot be the same directory.

| File | Location | Role |
| --- | --- | --- |
| Shared baseline | `shared-dir/<name>`, or plugin / gRPC | Published complete copy; readable from multiple nodes |
| Local layer | `local-dir/<name>` | Per-node writable layer; created via `prepare` when absent |

Plugins and gRPC provide the same volume operation contract; see [storage-plugin.md](storage-plugin.md).

## Reads: where data comes from

Written blocks always live on the local layer; only unwritten blocks fall through further.

```
virtual offset → chunk + map entry
  ├── explicit zero     → return zeroes
  ├── local block       → read local layer (or immutable parent when follow applies)
  └── hole (ABSENT)
        ├── shared baseline has block → read shared baseline
        │                                 └── eligible for cache?
        │                                       ├── yes → copy to local, set FROM_SHARED
        │                                       └── no  → return directly
        └── no data → return zeroes
```

Keep these paths distinct:

- **Local block**: data written on this node or cached earlier from the shared baseline. When `FROM_SHARED` (high bit) is set, the content still matches the baseline and reads come from the local file; a later full-block overwrite clears the high bit, keeps the block number, and turns it into dirty local data to publish.
- **Follow parent**: see the next section.
- **Shared baseline**: used when the local map entry is `ABSENT` (for example after `prepare`, where headers exist locally without data blocks).
- **Shared cache**: optional action after a baseline read, enabled by default (`shared-cache = all`). Controlled by `shared-cache-max-io` (default `0` = unlimited; set a positive cap such as `256K` if you want large sequential scans to bypass the local disk). Cached pages become "local block + `FROM_SHARED`": future reads stay local and `sync` skips them. If local write quota is exhausted, caching is skipped while the read itself still succeeds.

Extent queries (`base:allocation`) use the same classification to tell NBD which ranges hold allocated data and which read as zero.

## Follow

`clone` defaults to `--follow false`; passing `--follow true` sets `FOLLOW` in the local header (the daemon-side `follow` toggle defaults to `true`, allowing volumes marked `FOLLOW` to read from their parent). Its purpose is letting multiple clones on the same host read unchanged blocks from the parent file and **share the kernel page cache**. **This assumes the followed parent remains immutable** (no further writes; deleting or reclaiming the parent is allowed). Once the child writes a page, its delta bit is set and that page stays on the child's own copy. If the parent will keep receiving writes after cloning, keep the default `--follow false` (see [constraints.md](constraints.md) for all design assumptions).

Follow is distinct from the shared-baseline path:

| | Follow parent | Shared baseline |
| --- | --- | --- |
| When | Local map has a block, delta bit clear, follow allowed | Local map is a hole (`ABSENT`) |
| Source | Parent file in the same `local-dir` | Shared baseline |
| `FROM_SHARED` bit | Unrelated | May be set after a cache fill |
| Holes | Holes **do not** follow; they continue to shared / zero | — |

Activation requirements (checked at open; on mismatch the child reads its own local copy only):

- Local header has `FOLLOW`, and the daemon / CLI has not disabled follow (`--follow false` or `follow = false`).
- Parent exists in the same `local-dir`, named by `base_name`, with UUID equal to the child's `base_uuid`.
- Matching `block_size`, `chunk_blocks`, `chunk_meta_offset`, and `chunk_meta_bytes`.
- Parent chunk count, virtual size, and file length cover the child.

Resize: parent growth, or child growth that does not exceed the parent, keeps follow active. A child grown past the parent, or mismatched chunk geometry, drops follow.

Read details:

- A coalesced read never crosses a chunk boundary.
- Mapped local block with delta bit 0: try the same chunk-local block in the parent first; fall back to local if the parent cannot serve it.
- Hole (`ABSENT`): does not follow the parent; continues to shared baseline or zeroes.
- Roughly every 4096 follow reads, check whether the parent file still exists (`st_nlink > 0`); if unlinked, detach the parent and read the child's own copy.

When `FOLLOW` is not enabled (`clone` defaults to `--follow false`, or daemon `follow = false`), unchanged pages are never read from the parent. See [volume-format.md](volume-format.md) for field/bitmap encoding and [data-plane.md](data-plane.md) for the I/O path.

## Writes

Full-block writes allocate or overwrite a physical block in the target chunk and set its delta bit. Sub-block writes perform read-modify-write (reading the existing page from local / parent / shared baseline) and write back a full block.

If a write fails, uncommitted map changes are rolled back and the delta bit is not set prematurely, so an incomplete request never publishes nonexistent data.

`write_zeroes` marks the page as explicit zero (`NO_HOLE` preserves existing block allocation). `FAST_ZERO` requires block-aligned ranges and returns `ENOTSUP` otherwise.

`FUA` and `flush` share the same flush path: data writes complete first, then bitmaps and maps persist in the strict order described in [data-plane.md](data-plane.md). Concurrent flushes on the same volume coalesce into one round.

Once a local layer is marked `SYNCED`, device writes are rejected. Clone a new layer to continue writing.

## Local disk pressure fallback

| Key | Default | Meaning |
| --- | --- | --- |
| `shared-fallback-low` | 2048 MiB | At or below this free space, new device writes redirect to the shared baseline and set `FALLBACK` |
| `shared-fallback-high` | 4096 MiB | Free space must recover to this level before writes return to local |

Two watermarks provide hysteresis so writes do not flap at one threshold:

- `high > low`: writes return to local once free space reaches `high`.
- `high = 0`: writes return to local as soon as free space rises above `low`.
- `low = 0` with `high` omitted or `0`: disables fallback. Setting `low = 0` with a positive `high` is rejected.

During fallback, new writes go directly to the target block on the shared baseline, while the local map entry clears back to `ABSENT` and its delta bit clears. On non-remap volumes, entering fallback first merges the loaded local `alloc_bitmap` prefix into shared so shared never allocates a block already claimed locally. On `local-block-remap` volumes, a lazily allocated `SharedAllocTrack` isolates the shared bitmap from `local.alloc` (never merging local bits into shared) and frees the old local `lblk` slot whenever a page moves to shared. Hot-path latency and stability degrade significantly, and concurrent fallback writes from multiple nodes to the same baseline would overwrite each other — this is a single-node disk-emergency escape hatch, not a multi-writer protocol. Monitor local capacity in production to avoid entering fallback.

Default reclaim watermarks sit above the fallback band; see [reclaim-and-fallback.md](reclaim-and-fallback.md).

## Local Block Remap (`local-block-remap`)

In legacy overlay mode (`local-block-remap = false`), overwriting an existing shared block (or caching a shared read with `shared-cache = all`) on a sparse local layer reuses the shared block number `sblk`. Because `sblk` values are typically scattered across the shared baseline, writing them into a sparse local file creates many isolated 4 KiB extents and bypasses `local-prealloc-window`.

`[backend]` `local-block-remap` (**enabled by default `true`**; disable with `local-block-remap = false` or `--local-block-remap=false`) decouples local physical block numbers and `alloc_bitmap` from the shared baseline on **newly prepared sparse local layers** (`prepare` / `attach`):

- **Per-volume persistent feature bit**: Sets `CUBESTOR_L_INCOMPAT_BLOCK_REMAP` (`0x1`) in the local header's `local_incompat_features`, leaving the shared image format unchanged. Runtime (`open` / `sync` / `check`) follows the stored header bit rather than later daemon config changes; re-running `prepare` on an existing valid local file keeps its stored bit. Older binaries safely refuse to open the volume, and `check --fix` refuses to rebuild unknown local incompatible features as fatal.
- **Scope**: Applied by `prepare` / `attach` according to config/CLI; `create` stays off (new empty volumes already allocate sequentially); same-host `clone` inherits the local parent's bit; shared-only `clone` defers to the target host's later `prepare`; the `local` backend rejects both the config key and any image carrying the bit.
- **Independent bitmap & sequential allocation**: Local `alloc_bitmap` starts at zero (`ensure_alloc_blk` never merges `shared.alloc`). Overwrites, new writes, and `shared-cache` copy-ups all allocate sequential `lblk = 1, 2, 3, ...` with `local-prealloc-window`, even when the shared baseline is 100% full. `CUBESTOR_FROM_SHARED` is preserved so clean read caches still skip `sync` and later overwrites clear the bit in place on `local[lblk]`.
- **`WRITE_ZEROES` optimization**: Unmapped shared pages (`local_map == ABSENT`, `shared_map == sblk`) record `CUBESTOR_ZERO` locally without allocating a local block; `sync` discards `shared[sblk]` in place while keeping `sblk`.
- **`sync` translation by logical page** (no extra on-disk mapping table; joins `local_map[page]` and `shared_map[page]`):

| Case | `local_map[page]` | `shared_map[page]` | `sync` action |
| --- | --- | --- | --- |
| Read cache / unchanged `DELTA` | `lblk \| FROM_SHARED` or `delta == 0` | `sblk` | Skip upload (may bridge gaps up to 256 KiB via `(sblk -> lblk)`) |
| Overwrite existing page | `lblk` | `sblk` | Read `local[lblk]` and overwrite `shared[sblk]` in place; leave `shared_map` & `shared.alloc` untouched |
| Brand-new page | `lblk` | `ABSENT` / `ZERO` | Allocate sequential `sblk` from `shared_map`'s live set (sorted by `lblk` for sequential local reads and shared writes), write data + dirty `shared.alloc` pages, then update `shared_map` |
| Explicit zero page | `CUBESTOR_ZERO` | `sblk` / `ABSENT` | Coalesce and `discard` `shared[sblk]` in place (keeping `sblk`), or set `shared_map[page] = CUBESTOR_ZERO` if absent |

Dirty writes are sorted by target `sblk` and coalesced up to 4 MiB. Publishing strictly follows `data → CRC → shared.alloc → shared_map → shared header + fdatasync → local SYNCED`, so retrying after a crash at any stage is idempotent with zero block leaks.

## Prepare, clone, and sync

```
shared baseline → prepare (copy header + prefix)      → writable local layer
local parent    → clone   (copy files + patch header) → writable local layer
dirty local     → sync    (publish changed blocks)    → updated baseline + local SYNCED
```

See [control-plane.md](control-plane.md) for complete single-node and cross-node control-plane workflows.

### prepare

When no local file exists, `prepare` copies the shared global header with `FULL` cleared and the prefix before chunk 0 metadata. It skips chunk maps, bitmaps, and data. The new local header takes each omitted cache field from the shared template. Explicit `inherit` or `0` selects the daemon default for that field on this copy only. Automatic preparation by `attach` copies both fields from the template.

For a valid existing layer, `prepare` checks only the supplied cache options against the stored local fields and fails on a mismatch without rewriting the header. On the `local` backend, `prepare` is a no-op and rejects cache options.

### clone

When the source local layer exists on this host, `clone` copies both files and updates the local target (`uuid`, `base_*`, `FOLLOW`, `DELTA`, `priority`). A shared-only clone copies just the baseline. Both paths derive the [child cache template](../operations/cubestorcli.md#clone) from the parent's global header and any explicit options, ignoring the parent's local overrides. The child template initializes the local copy, whether created now or later.

#### Shared Fast Clone (`shared-fast-clone`)

`[backend] shared-fast-clone` (enabled by default `true`; override with `--shared-fast-clone=false` on `cubestorcli clone`) defers physical shared-baseline copying whenever the child's global cache template is unchanged and the parent is not actively in `FALLBACK` (supporting synced baselines, live unsynced sandboxes, and multi-level snapshot chains; shared-only clones without a local source require a `FULL` baseline):

- **O(1) clone**: `clone` creates a hard link (`link_volume`) in the shared store instead of copying the baseline file, and records `CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE` (`0x2`) in `local_incompat_features` (when a local copy exists). Ephemeral clones that are deleted without publishing never copy shared bytes.
- **Storage-level write guard (`st_nlink > 1 -> EMLINK`) & local incompat protection**: All three shared backends (built-in directory, C ABI `.so`, and gRPC) inspect `fstat().st_nlink` on every writable open (`StableFd::adopt` and `StableFd::reopen`) and reject writable access with `EMLINK` while `st_nlink > 1`. `cubestord` opens shared read-only by default and only upgrades to writable when `CUBESTOR_L_F_FALLBACK` is persisted, so running volumes never hold a speculative `O_RDWR` shared descriptor. Meanwhile `CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE` (`0x2`) is stamped on fast-cloned local images and directory-mode `prepare` (when `shared` has `st_nlink > 1`) so older local binaries refuse unmaterialized local volumes on downgrade or daemon/CLI mismatch; it is cleared atomically once materialization and commit succeed (cross-node `.so`/gRPC `prepare` relies on the storage-level `EMLINK` guard). Read-only opens and `delete` (`flock` on a read-only fd) continue to succeed without materializing.
- **Deferred materialization (`materialize_volume`)**: Any path that must write to the shared volume (`sync`, `shared-fallback`, `resize`, `check --fix`) first breaks the hard link into a private regular file (`st_nlink == 1`). Copy order prefers reflink / server-side zero-copy (`FICLONE`, or `SEEK_DATA`/`SEEK_HOLE`-guided `copy_file_range` to preserve sparse holes on non-reflink filesystems while keeping metadata-only cloning on JuiceFS), falling back to hole-skipping 1 MiB `pread`/`pwrite` only if neither is supported, + `fdatasync` into a unique `.cubestor.materialize.<name>.<pid>.<seq>` staging file (hidden from `list_volumes()` and rejected at volume creation), followed by an atomic `renameat` + directory fsync after re-verifying `(st_dev, st_ino)` and `st_nlink > 1` under an in-process publish mutex (shared with `remove_volume`, without taking a remote `flock` on the shared baseline inode so sibling children never contend on one remote lock). Already-private volumes (`st_nlink <= 1`) take an O(1) idempotent fast path.
- **Capability negotiation & fallback**: `.so` plugins and gRPC servers advertise fast-clone support via `CUBESTOR_SHARED_CAP_FAST_CLONE` (`1 << 2`) in `capabilities()`. Older `.so` plugins, older pre-PR gRPC servers (which return `Unimplemented`, mapped to `ENOTSUP`), or `cubestor-shared-fs-grpc --fast-clone=false` omit this bit so `clone` skips `link_volume` and degrades directly to regular copying; on `--fast-clone=false` servers, `MaterializeVolume` and `EMLINK` remain active so pre-existing hard links still drain cleanly. Runtime hard-link failures with `ENOTSUP`, `ENOSYS`, `EXDEV`, `EPERM`, `EACCES`, or `EMLINK` (FS `LINK_MAX`) also degrade transparently to regular cloning.

**Operational and concurrency boundaries**:

- **Single-writer ownership requirement**: POSIX `renameat(tmp, name)` unconditionally replaces the destination path without compare-and-swap semantics. `materialize_volume` and `remove_volume` serialize their `fstatat` + `renameat`/`unlinkat` critical sections in-process (covering multi-threaded callers and single-endpoint `cubestor-shared-fs-grpc`), and deliberately avoid taking a remote `flock` on the shared baseline inode (which is shared by all hard-linked siblings). Single-host offline operations are serialized by local `flock`; on direct multi-host mounts, always enforce Cubestor's single-writer-per-volume ownership model so two hosts do not concurrently materialize or delete the exact same volume.
- **Non-CoW storage + `shared-fallback` latency**: On shared filesystems without metadata-level cloning (neither `FICLONE` nor server-side `copy_file_range`), entering `shared-fallback` on a large hard-linked volume triggers a full-file copy on the write path (`cubestord` logs fallback materialization latency and warns at `>= 1000 ms`). On such backends, disable fast-clone on the server (`cubestor-shared-fs-grpc --fast-clone=false`) or set `shared-fast-clone = false` if `shared-fallback` is relied upon.
- **Mixed-version upgrades**: Older `cubestord`/`cubestorcli` binaries lack the `st_nlink > 1 -> EMLINK` guard; see [upgrade.md](../operations/upgrade.md#volume-format-compatibility).

### sync

Publishes dirty local blocks to the shared baseline, skipping unchanged `DELTA` blocks and `FROM_SHARED` blocks. Shared allocation bitmaps (and CRC tables when `DATA_VERIFY` is set) persist before shared maps. On success, shared gets `FULL` and local is marked `SYNCED` (no further writes or re-sync without cloning). `mark-shared` updates only map flags. On `local`, `sync` accepts rate limits without copying data.

## Open-time validation

When both local and shared exist, open rejects mismatches in:

- `block_size`, `chunk_blocks`, `chunk_count`
- `chunk_meta_offset`, `chunk_meta_bytes`
- `journal_size`, `local_header_begin`
- chunk 0 `data_begin`

Wrong byte-order mark, version > 1, unrecognized `incompat_features`, or invalid geometry are also rejected.

Each chunk has its own map cache loaded lazily in block-sized pages; allocation bitmaps load by page with `alloc_loaded_pages` tracked contiguously from chunk 0. Chunk 0 metadata is memory-mapped while later chunk metadata is written directly to the file.

## Resize

`cubestorcli resize` grows both local and shared; `cubestorcli local resize` grows the single file. Growth only, block-size aligned, and rejected while the volume is open.

Existing chunk capacities, metadata offsets, and data locations stay unchanged; new capacity beyond current chunks is appended as sparse chunks and the header updates `virtual_size` and `chunk_count`. See [volume-format.md](volume-format.md).
