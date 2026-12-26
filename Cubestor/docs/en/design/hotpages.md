# Hotpages Preloading Design

## Motivation and Goals

When restoring a large memory-backed template or snapshot on a cold node (0% local overlay and shared cache coverage), `RestoreVm` only `mmap`s the memory block device (`prefault = false`), causing thousands of mostly serial demand page faults during initial guest wake-up and VSock Agent handshake. When shared-storage read latency (e.g. JuiceFS over object storage) is tens of milliseconds, serial page faults inflate handshake time and can trip reconnect timeouts.

`hotpages` provides storage-native, backend-agnostic hot-range metadata and background preloading directly in Cubestor:

- Preloads only critical hot ranges rather than fetching an entire multi-GiB baseline.
- Preserves the single-file V1 volume model (no sidecar files) across local directories, JuiceFS, and `.so` / gRPC `SharedStore` plugins.
- Offers both **explicit preloading** (before scheduling/creation) and **automatic async preloading on `attach`** (cold-node fallback), backed by one shared worker pool.

## Producer / Consumer Boundary

- **Hotpage identification (Producer) belongs in the upper layer**: accurate hotpage profiling belongs closer to the VMM and guest kernel (e.g. VMM `pagemap` or `userfaultfd` profiling correlated with `Restore -> Handshake -> Ready`), because host block-device page cache hits and kernel readahead distort what `cubestord` observes.
- **Storage and preloading (Store & Consumer) belong in Cubestor**: V1 header storage, CLI management, `sync` / `prepare` / `clone` propagation, and bounded parallel preloading.

## V1 On-Disk Format

Following the same explicit layout discipline as `journal_size` and `DATA_VERIFY`, `hotpages` reserves a fixed region in the V1 header prefix:

```text
[ Global Header (4 KiB) ]
[ Local Header  (4 KiB) ]
[ Journal Reservation (journal_size, 0 or 4 KiB-aligned) ]
[ Hotpages Region (hotpages_size, 0 or 4 KiB-aligned) ]
[ Prefix Padding -> data_alignment (64 KiB) ]
[ Chunk 0 Metadata (chunk_meta_offset) -> Chunk 0 Data ]
[ Chunk 1 ... ]
```

### Global Header Fields and Flags

| Location | Field / Bit | Meaning |
| --- | --- | --- |
| `compat_features` (offset 56) | `0x1` `CUBESTOR_COMPAT_HOTPAGES` | Declares a V1 `hotpages` compatible region; older binaries ignore unknown compat bits and locate all chunks accurately via explicit `chunk_meta_offset` |
| offset 132 (`u32`) | `hotpages_size` | Reserved bytes for `hotpages` (4 KiB-aligned, max 16 MiB, 0 = absent). Starts immediately at `local_header_begin + 4096 + journal_size` |
| `global_flags` (offset 40) | `0x8` `CUBESTOR_G_F_HOTPAGES` | Per-volume preload enable switch; allowed only when `hotpages_size > 0` and `CUBESTOR_COMPAT_HOTPAGES` is set |

Overlay pair validation (`open`, `sync`, `resize`, and `reclaim`) enforces identical `hotpages_size` and `CUBESTOR_COMPAT_HOTPAGES` between local and shared, while intentionally allowing `CUBESTOR_G_F_HOTPAGES` to differ so operators can enable or disable preloading on the shared baseline without breaking already-prepared local copies on other nodes.

### Flat Entry Table (`HotpageEntry`)

The `hotpages` region stores a flat array of 8-byte `HotpageEntry` records directly (no nested sub-header), zero-padded at the tail and terminated on the first entry with `block_count == 0` (an all-zero region is a valid empty table):

| Offset | Type | Field | Meaning |
| --- | --- | --- | --- |
| 0 | `u32` | `start_block` | 0-based logical block index (covers up to 16 TiB at 4 KiB blocks) |
| 4 | `u16` | `block_count` | Contiguous blocks (`1..=65535`, up to 256 MiB per entry; `0` terminates table) |
| 6 | `u8` | `tier` | Priority tier: `0` = critical wake/handshake pages, `1` = app-readiness pages, `2` = warm pages |
| 7 | `u8` | `flags` | Per-entry policy mask: `0` = default copy-up to local; `0x01` `NO_LOCAL_WRITE` = warm shared cache only without writing local XFS; remaining bits reserved |

A 64 KiB region holds **8,192** entries. At write time (`hotpages set` / `import --hotpages-file`), input ranges are aligned to `block_size`, coalesced across adjacent same-`(tier, flags)` spans (preserving access order), and stably sorted by `tier` ascending. Runtime preloading scans `0..N` linearly with zero sorting and O(1) cutoff when `entry.tier > max_tier`.

## Preload Engine (`PreloadPool`)

`OverlayBackend` owns a fixed, bounded, lazily-started worker pool (`cubestor-preload-*`, default 4 workers, configurable 1–64), shared across NBD, NVMe, ublk, and control-socket requests:

1. **Chunked execution**: splits entries into bounded chunks (up to 256 blocks = 1 MiB) pulled round-robin across active jobs using per-worker reusable scratch buffers.
2. **Out-of-lock shared reads**: `Image.shared` uses `Arc<dyn SharedVolume>`; `preload_chunk` only upgrades `Weak<ImageEntry>` briefly for planning and local copy-up, **dropping both `self.img.inner` and `Arc<ImageEntry>` before blocking remote `volume_read` calls**.
3. **Skip & verify**: skips pages already present in `local_map` as well as unmapped/zero shared blocks; when `DATA_VERIFY` is set, verifies CRC32C before committing blocks locally with `CUBESTOR_FROM_SHARED`.

## Entry Points and Edge-Case Handling

### Entry 1: Automatic Async Preload on `attach` (`hotpages-preload-auto`)

When `hotpages-preload-auto = true` and `open_session` opens a volume with `shared` present, local not `FULL`, `CUBESTOR_G_F_HOTPAGES` set, and **`!img.follow`**, the daemon atomically deduplicates via `preload_state` and submits a background job without blocking `attach`.

- **`FOLLOW` children are skipped automatically**: `clone --follow true` inherits the parent's layout and `hotpages` entries, but `hotpages-preload-auto` automatically skips volumes carrying `FOLLOW` so per-sandbox clones do not duplicate copy-ups or defeat parent page-cache sharing.

### Entry 2: Explicit Preload (Control Socket / CLI)

Unix control socket commands:

- `PRELOAD <name> [max_tier=<N>] [wait=1]`: reuses an already-open volume or opens a temporary internal session (without attaching any `/dev/nvme*` or `/dev/nbd*` block device), preloads, and closes cleanly on completion.
- `PRELOAD_STATUS <name>`: reports `state` (`idle`/`running`/`done`/`cancelled`/`failed`), `total_blocks`, `done_blocks`, `loaded_blocks`, `skipped_blocks`, and `elapsed_ms`.
- `PRELOAD_CANCEL <name>`: cancels immediately and drops any temporary preload session lock.

### Interaction with `detach`, `delete`, and `reclaim`

- **`detach`**: `image_release` sets `closing` and `cancel`, waits only for µs-level in-flight local writes, and immediately closes `local_fd` / releases `flock` without waiting for slow in-flight remote reads.
- **`delete`**: when `cubestorcli delete` encounters a busy local `flock` and a Unix control socket is configured, it automatically sends `PRELOAD_CANCEL` and retries acquiring the lock; pure-preload sessions yield immediately, while genuinely attached frontends still fail safely with `is in use`.
- **`reclaim` and watermarks**: preloading stops early if local free space reaches `fallback_low_bytes`, and `reclaim` cancels active preload jobs when under the watermark so preloading never triggers `shared_fallback`.

## Lifecycle Propagation

- `create` / `import`: `--hotpages-size SIZE` (`import` also supports `--hotpages-file`);
- `hotpages set` / `clear` / `show`: populate, update, clear, or inspect entries at any time (updating both local and shared on already-`FULL` volumes);
- `sync`: publishes the local `hotpages` region and `CUBESTOR_G_F_HOTPAGES` to shared;
- `prepare`: copies the `hotpages` region from shared into the local prefix;
- `clone`: inherits `hotpages_size` and entries verbatim without changing on-disk layout.

## Benchmark Reference

Measured in `--release` via `cargo run --release --example bench_hotpages` (64 MiB overlay volume, 200 scattered 64 KiB hot ranges = 12.5 MiB, simulated 15 ms / 40 ms shared read RTT, 8 preload workers, 600 ms `RestoreVm` head start for `attach-auto`):

| Mode | Shared RTT | Guest Concurrency | Pre-create Preload | Guest Read Total | Mean Read | p99 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `baseline` | 15 ms | 1q | 0 ms | 3,041 ms | 15.20 ms | 15.19 ms |
| `attach-auto` | 15 ms | 1q | 0 ms | 2 ms | 0.01 ms | 0.02 ms |
| `explicit-preload` | 15 ms | 1q | 465 ms | 2 ms | 0.01 ms | 0.02 ms |
| `baseline` | 40 ms | 1q | 0 ms | 8,068 ms | 40.34 ms | 40.21 ms |
| `attach-auto` | 40 ms | 1q | 0 ms | 927 ms | 4.64 ms | 40.37 ms |
| `explicit-preload` | 40 ms | 1q | 1,161 ms | 2 ms | 0.01 ms | 0.02 ms |

Hot-volume local 4K random read isolation (4 threads): `2,700,599 IOPS` (p99 `2.21 us`) idle vs. `2,256,999 IOPS` (p99 `2.48 us`) during active 4-thread cold-volume preloading.
