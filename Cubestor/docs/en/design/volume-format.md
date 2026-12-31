# Volume format (v1)

The overlay local file, shared file, and local-backend image use this layout. The current format and minimum supported version are both 1. The volume is organized in chunks; each chunk carries its own map, bitmaps, and data.

## Image layout

```text
[4096-byte global header]
[4096-byte local header]
[journal reservation, from the header; zero means none]
[gap to max(64 KiB, block_size)]
repeated chunk_count times:
    [chunk metadata | chunk data]
```

A shared file keeps the local-header page empty. Node identity, follow, and sync state live only in the local file.

The logical file length is:

```text
chunk_meta_offset + chunk_count * (chunk_meta_bytes + chunk_blocks * block_size)
```

Create and resize use a sparse truncate. Unwritten chunk metadata and data remain holes.

## Alignment

Two alignments apply.

| Name | Size | Where |
| --- | --- | --- |
| Metadata alignment | 4096 | Start and length of every region |
| Data alignment | `max(64 KiB, block_size)` | The prefix before the first chunk, and every complete chunk-metadata and chunk-data region |

The 64 KiB floor matches hosts that use 64 KiB pages. When `block_size` is larger than 64 KiB, data alignment equals the block size.

| Region | Start | Length |
| --- | --- | --- |
| Global header | 0 | 4096 |
| Local header | The stored offset. New images use 4096 | 4096 |
| Journal | End of the local header | `journal_size`: 0 or a multiple of 4096 |
| Prefix padding | End of the journal | Pads the prefix to data alignment |
| Chunk map | Start of that chunk's metadata | `chunk_blocks * 4`, rounded up to 4096 |
| Allocation bitmap | End of the map region | One bit per physical block, rounded up to 4096 |
| Delta bitmap | End of the allocation region | Same valid bit count as the allocation bitmap, rounded up to 4096 |
| CRC table | End of the delta region (`DATA_VERIFY` only) | One native-endian `u32` CRC32C per virtual block, rounded up to 4096; then the whole chunk metadata pads to data alignment |
| Whole chunk metadata | `chunk_meta_offset + i * stride` | `chunk_meta_bytes`, a multiple of data alignment |
| Chunk data | Immediately after that chunk's metadata | `chunk_blocks * block_size`, a multiple of data alignment |

`stride = chunk_meta_bytes + chunk_blocks * block_size`.

Each chunk's metadata is arranged in this order, and open rejects an image that does not match it:

```text
chunk metadata
├── block map          4 bytes per block, then padded to 4 KiB
├── allocation bitmap  1 bit per physical block, then padded to 4 KiB
├── delta bitmap       the same number of valid bits, then padded to 4 KiB
└── CRC table          optional; 4-byte CRC32C per virtual block, then pad to data alignment
```

Without `DATA_VERIFY`, there is no CRC region: the delta bitmap is followed by padding straight to data alignment. The valid bitmap length is the block count divided by 8 and rounded up. `chunk_blocks` is a multiple of data alignment divided by block size, so the data region is naturally data-aligned. `global_meta_offset` and `global_meta_bytes` are both zero or both multiples of 4096; when non-zero, the span `[global_meta_offset, global_meta_offset + global_meta_bytes]` must fall within `[local_header_begin + 4096 + journal_size, chunk_meta_offset]` (and after any extended local header). Create writes zero and does not store anything in that region.

## Capacity and chunk count

`block_size` is a power of two from 512 through 1 MiB. The default is 4096. `virtual_size` is a positive multiple of `block_size` and no larger than the maximum signed 64-bit integer.

Create chooses capacity before deciding how many chunks to use:

1. Up to 1 GiB, capacity starts at 1 MiB and doubles until it covers the virtual size.
2. Above 1 GiB, capacity rounds up to 1 GiB.
3. The resulting block count rounds up to `data_alignment / block_size`.
4. One chunk holds at most `0x7ffffffe` blocks, rounded down to that same multiple. `0x7fffffff` is reserved and is not allocatable.
5. The volume stays one chunk when the capacity fits. Otherwise it is split into equal chunks.

With 4096-byte blocks, one chunk holds about 8 TiB. Only a volume larger than that receives multiple chunks at create time. Resize keeps `chunk_blocks` and the existing offsets. It raises `chunk_count` only when the new virtual block count exceeds `chunk_blocks * chunk_count`.

Runtime `nentries` and `block_count` both equal `chunk_blocks`. They are the per-chunk capacity, not the virtual block count of the whole volume and not the number of allocated blocks.

## Example

A 4096-byte volume of at most 4 MiB, with no journal, has at most 1024 blocks. Its map fits in one 4096-byte region:

| Region | Offset | Length |
| --- | --- | --- |
| Global header | 0 | 4096 |
| Local header | 4096 | 4096 |
| Prefix padding | 8192 | 57344, to 64 KiB |
| Chunk 0 map | 65536 | 4096, including padding |
| Chunk 0 allocation bitmap | 69632 | 4096, including padding |
| Chunk 0 delta bitmap | 73728 | 57344, including padding to 64 KiB |
| Chunk 0 data | 131072 | `chunk_blocks * 4096` |

This is the layout **without** `DATA_VERIFY`. `chunk_meta_offset` and `chunk_meta_bytes` are both 65536. With verify enabled, a CRC table follows the 4 KiB-aligned delta bitmap, `chunk_meta_bytes` grows, and data starts later. Chunk 1 metadata starts at `chunk_meta_offset + stride`.

## Global header

Multi-byte fields use the creator's native byte order. The `u32` at offset 0 must be `0x01020304`, or the image is rejected. The next 4 bytes are reserved and written as 0 so magic starts at offset 8, on an 8-byte boundary. Fields after `priority` are packed; there is no reserved hole between them.

| Offset | Type | Field |
| --- | --- | --- |
| 0 | u32 | Byte-order mark `0x01020304` |
| 4 | u32 | Reserved. Written as 0. Present so magic is 8-byte aligned |
| 8 | 8 bytes | Magic `CUBESTOR` |
| 16 | u32 | Version, currently 1 |
| 20 | u32 | `block_size` |
| 24 | u64 | `virtual_size` |
| 32 | u32 | `chunk_blocks` |
| 36 | u32 | `chunk_count` |
| 40 | u64 | Global flags |
| 48 | u32 | `header_size`. New images write 4096. A larger value must be a multiple of 4096. This version reads the first page and leaves the tail unchanged. A smaller or unaligned value is rejected |
| 52 | u32 | `journal_size` |
| 56 | u64 | Compatible features |
| 64 | u64 | Incompatible features |
| 72 | u64 | `last_sync_time`, Unix seconds, 0 means never |
| 80 | u32 | `priority` |
| 84 | u64 | `global_meta_offset` |
| 92 | u64 | `global_meta_bytes` |
| 100 | u64 | `chunk_meta_offset` |
| 108 | u64 | `chunk_meta_bytes` |
| 116 | u64 | `local_header_begin` (at least 4096, multiple of 4096) |
| 124 | u32 | `global_cache_policy`: template policy, 0 `inherit`, 1 `writeback`, 2 `writebehind`, 3 `writearound` |
| 128 | u32 | `global_cache_writebehind_threshold`: template threshold in bytes, 0 to inherit, otherwise 4 KiB–8 MiB in 4 KiB steps |

Both backends use these eight bytes for the v1 cache template. No version bump or feature bit is required. Older writers may clear the template when rewriting the header; see [upgrade and rollback](../operations/upgrade.md).

`create` and `import` write a new template; `clone` derives it from the parent's Global Header, never its Local Header. Each initializes the new local copy, if any, from the resulting template. A shared-only clone stores its template in the shared image even though the local-header page is empty.

`data_begin` is not stored. Chunk 0 data starts at `chunk_meta_offset + chunk_meta_bytes`. Chunk `i` data starts at `chunk_meta_offset + i * stride + chunk_meta_bytes`. `chunk_meta_bytes` must cover the map, both bitmaps, the CRC table when `DATA_VERIFY` is set, and their alignment padding. A larger aligned value is an unrecognized tail: the map, bitmaps, and CRC are still read from the start of the region by fixed offsets, and data begins after the stored length. A smaller value is rejected.

Unknown compatible feature bits are ignored. Unknown incompatible bits reject the image. Both masks are currently zero. Whether an image opens is decided by those bits: a version above 1 with only known incompat bits is read at the current field offsets. Magic, byte order, `header_size`, block size, and a header or metadata span that covers a later region are rejected.

Global flags:

| Bit | Name | Meaning |
| --- | --- | --- |
| `0x1` | `FULL` | Complete shared baseline. A clone may carry `DELTA`; sync then publishes only blocks whose delta bit is set |
| `0x2` | `JOURNAL` | Journal space reserved; write/replay not implemented. Cannot be set when `journal_size` is zero |
| `0x4` | `DATA_VERIFY` | Each chunk meta includes a per-virtual-block CRC32C table. Set by `create` / `import --verify`, which also reserves the table. Runtime `--verify-policy` only chooses what happens on mismatch; it does not change on-disk layout |

A non-zero journal size reserves space and sets `JOURNAL` at create or import.

Updates of an existing image change known fields in place. Flag bits are read and only the known bits change. Resize patches `virtual_size` and `chunk_count`. The page is not rewritten from scratch, and a `header_size` larger than 4096 is left as stored. Only a new image zeroes the whole header page before writing the known fields.

When both layers are open (and during `sync`, `resize`, and `reclaim`), `version`, `header_size`, `virtual_size`, `block_size`, `chunk_blocks`, `chunk_count`, `chunk_meta_offset`, `chunk_meta_bytes`, `journal_size`, `local_header_begin`, `global_meta_offset`, `global_meta_bytes`, known `compat_features`, `incompat_features`, `JOURNAL`, `DATA_VERIFY`, and chunk 0 `data_begin` must match. `FULL`, unknown `compat_features`, and unknown `global_flags` bits are ignored for forward compatibility.

## Local header

Shared images leave this page as an all-zero hole. Byte order and image identity come from the global header. A page of all zeros means no local header yet; any non-zero byte means the fields below apply. Offsets are within the local-header page.

| Offset | Type | Field |
| --- | --- | --- |
| 0 | u32 | Version. Below 1 is rejected. Above 1, with only known incompat bits, known fields are read and the stored version is kept on update |
| 4 | u32 | Header size. New images write 4096. A larger multiple of 4096 is read as the first page only. That length plus `journal_size` must end at or before `chunk_meta_offset`. An update keeps the larger value |
| 8 | u32 | Sync state: 0 unpublished, 1 published. Any other value is kept. That volume is not published and does not accept device writes |
| 12 | u64 | Local flags |
| 20 | u32 | `alloc_loaded_pages` |
| 28 | u64 | Local compatible features |
| 36 | u64 | Local incompatible features |
| 44 | 256 bytes | Name |
| 300 | 256 bytes | Parent name |
| 556 | 16 bytes | UUID. New volumes use an RFC 9562 UUID version 4 |
| 572 | 16 bytes | Parent UUID, copied when a follow child is created |
| 588 | u64 | Last device write time |
| 596 | u64 | Last metadata write time |
| 604 | u64 | Last copy-up time |
| 612 | u64 | Clone time, 0 if this file was not cloned |
| 620 | u32 | `local_cache_policy`: 0 `inherit`, 1 `writeback`, 2 `writebehind`, 3 `writearound` |
| 624 | u32 | `local_cache_writebehind_threshold`: bytes, 0 to inherit, otherwise 4 KiB–8 MiB in 4 KiB steps |

These offsets and encodings are unchanged. The fields store raw overrides for this local copy. At open, zero, an unknown policy, or an invalid threshold falls back independently to the daemon default without rewriting the field or consulting the Global Header. `sync` does not promote these values into the shared template.

`load_image_bytes` requires the input to include the complete 4096-byte page at `local_header_begin`, even for shared images. Only a full zero page denotes an absent Local Header. Call `header_load` to decode just the Global Header.

When `check --fix` can safely rebuild a Local Header, it preserves both raw values from a valid local layout, including explicit zeroes. If the page is missing (all zeroes) or its layout is unusable, the rebuild uses the template. A short read or I/O error is not a missing header; repair stops.

`alloc_loaded_pages` is a contiguous prefix of allocation-bitmap pages starting at chunk 0. One page is `block_size` bytes. The maximum is the per-chunk page count multiplied by `chunk_count`.

Local flags:

- `FOLLOW` (`0x1`): an unchanged page may be read from the local parent.
- `DELTA` (`0x2`): cloned from a `FULL` baseline. Sync publishes only delta blocks set after the clone.
- `FALLBACK` (`0x4`): legacy flag. Reads follow existing local and shared mappings. A writable open clears the flag without migrating data; reclaim skips the volume while the flag is set.
- `RECLAIMABLE` (`0x8`): local layer holds no unpublished private writes and is eligible for level-2 reclaim when its shared baseline is `FULL` (requires `READONLY`; writable volumes cannot carry `RECLAIMABLE`; automatically set together with `READONLY` on `sync` and overlay `import`, and explicitly controllable via `prepare` / `set-local-flags` and `clear-local-flags`; normal `check --fix` preserves valid `READONLY | RECLAIMABLE` flags and clears `RECLAIMABLE` only when inconsistent, such as without `READONLY` or on a local-backend image, while `shared-cache` read copy-ups preserve it).
- `READONLY` (`0x10`): volume-level read-only policy marker that advertises the export read-only to frontends, rejects device writes (`EROFS`) and `resize`, while keeping `shared -> local` `shared-cache` read copy-up active (automatically set on `sync` and overlay `import`, and explicitly controllable on `UNSYNCED` volumes via `prepare` / `clone` / `set-local-flags` and `clear-local-flags`).

- `WRITE_ERROR_SEEN` (`0x20`, previously `WRITE_ERROR`): a device write or writeback failed and the local data may be incomplete. The daemon attempts to persist the bit immediately. Successful retries, reattachment and policy changes do not clear it. It blocks managed device light flush, clone, sync and `export --format cubestor`. It does not change reclaim eligibility or block ordinary I/O, detach, raw export or explicit deletion. The rename does not change the on-disk format.

Local incompatible features (`local incompat_features`):
- `BLOCK_REMAP` (`0x1`): local physical block numbers and `alloc_bitmap` are independent of the shared baseline; `sync` translates dirty local blocks back to shared by logical page. This bit exists only in the local header (the shared image format is unchanged, so nodes with remap on/off can share one baseline); older binaries without `0x1` support safely refuse to open, `sync`, or `check --fix` remap local files.

Unknown local compatible bits are ignored. Unknown local incompatible bits reject the image (and `check --fix` refuses to rebuild it). An update of an existing local header preserves unknown flag bits. A published local layer cannot be synced again until a new clone is made.

## Data verify (CRC)

When `DATA_VERIFY` is set, each chunk stores a CRC table after the delta bitmap: one native-endian `u32` CRC32C (Castagnoli) per virtual block in that chunk, indexed like the block map. Writes and explicit zeroes update the matching entry; reads may check it under the runtime verify policy.

Verify costs extra metadata space and CRC work on the I/O path, so **throughput drops**. Leave it off by default; use it mainly when diagnosing corruption. Runtime `--verify-policy` (`off` by default; `off` / `warn` / `error` / `abort` / `fence`) only chooses what happens on mismatch; it does not add or remove the on-disk table.

Volumes without `DATA_VERIFY` omit the table and use the shorter layout. Verify is chosen at create/import time; an existing image cannot gain or lose the CRC region later. Overlay requires matching `chunk_meta_bytes` (and related geometry) between local and shared, so both sides must both enable or both omit verify. When the shared baseline has verify enabled, sync also writes shared CRC entries.

## Map entries

Each chunk has its own map. Virtual page `P` is in chunk `P / chunk_blocks`, at local index `P % chunk_blocks`. Each entry is one native-endian `u32`.

- `0` is a hole and reads as zero.
- `0xffffffff` is an explicit zero.
- Bit 31 set means the block was filled from shared. The low 31 bits are the chunk-local physical block. This is a clean cache entry, not a follow parent.
- Any other nonzero value points at a physical block in this chunk of the current file.

Physical block numbers start at 1 and stop at `chunk_blocks`. Two chunks may both use block 1; their file offsets differ by a whole number of strides. `0x7fffffff` is reserved. The allocation bitmap only grows. Sync uses it to keep two nodes from choosing the same shared block. Physical blocks are not reused.

The delta bitmap has one bit per virtual block in that chunk. A set bit marks a local change that sync must publish. Follow does not read the parent for that page.

One follow read does not cross a chunk boundary. The parent must match `block_size`, `chunk_blocks`, `chunk_meta_offset`, and `chunk_meta_bytes`. Its UUID must equal the child's `base_uuid`, and its chunk count, virtual size, and file length must cover the child. Parent growth, and child growth that does not pass the parent, keep follow attached. A child larger than its parent, or a different chunk geometry, is read from the child's own copy.

## Resize

`cubestorcli resize` and `cubestorcli local resize` only grow a volume. The new size must be a multiple of the block size. An open volume returns `EBUSY`. Shrink and a size that is not larger return `EINVAL`.

Resize keeps `chunk_blocks`, `chunk_meta_offset`, `chunk_meta_bytes`, and existing data positions. It updates `virtual_size` and, when the new range needs more capacity, `chunk_count`. Added chunks are sparse holes appended after the current image. They do not move existing metadata or data. Only those two header fields are patched.

Overlay resize first checks that local and shared geometry match, then extends both files. The shared global header is rewritten. The local file patches `virtual_size` and `chunk_count`.

## Header updates

`create` and `import` may zero a header page and write the known fields. `prepare`, `clone`, `sync`, `mark-shared`, `resize`, `check --fix`, and the daemon's flag updates patch known fields only.

When creating a local layer, `prepare` copies the shared global header, clears `FULL`, resets `last_sync_time`, and copies the prefix before the first chunk metadata. It does not copy chunk maps, allocation bitmaps, or data. Each omitted cache option copies the corresponding template field to the Local Header. Explicit options, including `inherit` and `0`, change only this new Local Header.
