// Copyright (C) 2026 Tencent. All rights reserved.
// Author: Chengguang Xu <charliecgxu@tencent.com>
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//! On-disk v1 `cubestor` format and layout.
//!
//! Layout in both `local-dir` and `shared-dir`:
//! `[ global header | global info | local header | local info | (chunk meta | chunk data)* ]`
//! Every region starts and ends on a 4096-byte boundary. The prefix before the
//! first chunk meta and every complete chunk-meta region are additionally
//! aligned to `max(64 KiB, block_size)`.
//!
//! One allocation bit per physical block follows the map. The map itself is
//! read a page at a time; the allocation bitmap is the free-space index.

use crate::core::{Error, Result};
use crate::io_util::DIRECT_IO_ALIGN;

pub const CUBESTOR_MAGIC: &[u8; 8] = b"CUBESTOR";
pub const CUBESTOR_MIN_VERSION: u32 = 1;
pub const CUBESTOR_VERSION: u32 = 1;
/// This local image has not been published by `sync` yet.
pub const CUBESTOR_SYNC_UNSYNCED: u32 = 0;
/// `sync` has published this local image. Another sync is refused until a new clone.
pub const CUBESTOR_SYNC_SYNCED: u32 = 1;
pub const CUBESTOR_BLOCK_SIZE: u32 = 4096;
pub const CUBESTOR_MIN_BLOCK_SIZE: u32 = 512;
pub const CUBESTOR_MAX_BLOCK_SIZE: u32 = 1024 * 1024;
pub const CUBESTOR_HEADER_SIZE: usize = 4096;
pub const CUBESTOR_UUID_SIZE: usize = 256;
/// Metadata regions use this fixed on-disk alignment, independent of the host
/// virtual-memory page size.
pub const CUBESTOR_METADATA_ALIGNMENT: u64 = 4096;
/// The metadata mapping ends on this boundary so it can be mapped as one
/// region on hosts with 64 KiB pages.
pub const CUBESTOR_DATA_ALIGNMENT: u64 = 64 * 1024;
/// Unknown bits here may be ignored without changing how data is decoded.
/// The mask is 64 bits so a later feature does not need a version bump just to
/// widen the field. No compatible feature is defined yet.
pub const CUBESTOR_KNOWN_COMPAT_FEATURES: u64 = 0;
/// Unknown bits here refuse the open. No global incompatible feature is defined yet.
pub const CUBESTOR_KNOWN_INCOMPAT_FEATURES: u64 = 0;
/// Local header. Unknown bits may be ignored. No local compatible feature is defined yet.
pub const CUBESTOR_KNOWN_LOCAL_COMPAT_FEATURES: u64 = 0;
/// Local incompatible feature: local physical block numbers and `alloc_bitmap`
/// are decoupled from the shared layer. `sync` maps logical pages back to
/// shared block indices.
pub const CUBESTOR_L_INCOMPAT_BLOCK_REMAP: u64 = 0x1;
/// Local header. Unknown bits refuse the open. v1 always demand-loads the
/// allocation bitmap, so that behavior is not a feature bit.
pub const CUBESTOR_KNOWN_LOCAL_INCOMPAT_FEATURES: u64 = CUBESTOR_L_INCOMPAT_BLOCK_REMAP;

pub const CUBESTOR_ABSENT: u32 = 0x0000_0000;
pub const CUBESTOR_ZERO: u32 = 0xffff_ffff;
pub const CUBESTOR_FROM_SHARED: u32 = 0x8000_0000;
pub const CUBESTOR_INDEX_MASK: u32 = 0x7fff_ffff;
pub const CUBESTOR_MAX_INDEX: u32 = CUBESTOR_INDEX_MASK - 1;

/// Global header flags. This field is independent of the local header flags.
pub const CUBESTOR_G_F_FULL: u64 = 0x1;
/// Journal space is in use. `journal_size` only reserves the bytes. This bit
/// says later writes should pass through the journal. The journal itself is
/// not implemented yet.
pub const CUBESTOR_G_F_JOURNAL: u64 = 0x2;
/// Chunk meta includes a per-virtual-page CRC32C table. Create/import with
/// `--verify` sets this. Runtime `--verify-policy` only controls mismatch action.
pub const CUBESTOR_G_F_DATA_VERIFY: u64 = 0x4;
/// Local header flags. The same bit values may be reused; they are not reserved
/// in the global header.
pub const CUBESTOR_L_F_FOLLOW: u64 = 0x1;
/// Local image cloned from a synced `FULL` baseline. `sync` publishes only
/// blocks whose delta bit was set after that clone.
pub const CUBESTOR_L_F_DELTA: u64 = 0x2;
/// Legacy local header marker for writes redirected to shared by older daemons.
/// Reclaim skips marked volumes until a writable open or `sync` clears it.
pub const CUBESTOR_L_F_FALLBACK: u64 = 0x4;
/// Local header. Local file is eligible for level-2 reclaim when its shared
/// baseline is `FULL` (automatically set on `sync` and overlay `import`, or
/// explicitly set via `prepare` / `set-local-flags`).
pub const CUBESTOR_L_F_RECLAIMABLE: u64 = 0x8;
/// Local header. Volume-level read-only marker: rejects device writes with
/// `EROFS` while keeping `shared -> local` read copy-up caching enabled
/// (automatically set on `sync` and overlay `import`, or explicitly set on
/// `UNSYNCED` volumes via `prepare` / `clone` / `set-local-flags`).
pub const CUBESTOR_L_F_READONLY: u64 = 0x10;
/// Sticky record of a previous device write or writeback failure.
pub const CUBESTOR_L_F_WRITE_ERROR_SEEN: u64 = 0x20;
/// Local flags that callers may explicitly set or clear through CLI policy
/// options (`--readonly`, `--reclaimable`, `set-local-flags`, `clear-local-flags`).
pub const CUBESTOR_USER_LOCAL_FLAG_MASK: u64 = CUBESTOR_L_F_RECLAIMABLE | CUBESTOR_L_F_READONLY;

/// Flags replaced by header updates and live metadata mirroring. Excludes WRITE_ERROR_SEEN.
pub(crate) const CUBESTOR_LOCAL_FLAG_MASK: u64 = CUBESTOR_L_F_FOLLOW
    | CUBESTOR_L_F_DELTA
    | CUBESTOR_L_F_FALLBACK
    | CUBESTOR_L_F_RECLAIMABLE
    | CUBESTOR_L_F_READONLY;

pub const EXTENT_HOLE: u32 = 1 << 0;
pub const EXTENT_ZERO: u32 = 1 << 1;

/// The byte-order marker is deliberately the first field in the header, so it
/// can be inspected before decoding any other multi-byte field. The next four
/// bytes are reserved and written as zero so magic starts on an 8-byte boundary.
/// Fields after `priority` are packed with no reserved hole between them.
pub const CUBESTOR_OFF_ENDIAN: usize = 0;
pub const CUBESTOR_OFF_RESERVED: usize = 4;
pub const CUBESTOR_OFF_MAGIC: usize = 8;
pub const CUBESTOR_OFF_VERSION: usize = 16;
pub const CUBESTOR_OFF_BLOCK_SIZE: usize = 20;
pub const CUBESTOR_OFF_VIRTUAL_SIZE: usize = 24;
pub const CUBESTOR_OFF_CHUNK_BLOCKS: usize = 32;
pub const CUBESTOR_OFF_CHUNK_COUNT: usize = 36;
/// Historical name. The on-disk word is `chunk_blocks`, not a file offset.
pub const CUBESTOR_OFF_DATA_BEGIN: usize = CUBESTOR_OFF_CHUNK_BLOCKS;
/// Historical name. This word is the reserved field before magic, written as 0.
pub const CUBESTOR_OFF_BLOCK_COUNT: usize = CUBESTOR_OFF_RESERVED;
pub const CUBESTOR_ID_HASH_LEN: usize = 16;
/// Global flags. `CUBESTOR_G_F_FULL` and `CUBESTOR_G_F_JOURNAL` are meaningful here.
pub const CUBESTOR_OFF_FLAGS: usize = 40;
pub const CUBESTOR_OFF_HEADER_SIZE: usize = 48;
/// Bytes reserved after the delta bitmap and before `data_begin`.
/// Zero means this volume has no reserved journal space. A non-zero value is a
/// multiple of 4096 and is identical in the local and shared files. The global
/// JOURNAL flag separately says whether the journal is enabled.
pub const CUBESTOR_OFF_JOURNAL_SIZE: usize = 52;
pub const CUBESTOR_OFF_COMPAT_FEATURES: usize = 56;
pub const CUBESTOR_OFF_INCOMPAT_FEATURES: usize = 64;
/// Shared global header. Unix seconds of the last successful publish. `0` means never.
pub const CUBESTOR_OFF_LAST_SYNC_TIME: usize = CUBESTOR_OFF_INCOMPAT_FEATURES + 8;
/// Global header. Volume priority used by local reclaim ordering.
pub const CUBESTOR_OFF_PRIORITY: usize = CUBESTOR_OFF_LAST_SYNC_TIME + 8;
/// Optional global metadata reservation. Zero means absent.
pub const CUBESTOR_OFF_GLOBAL_META_OFFSET: usize = 84;
pub const CUBESTOR_OFF_GLOBAL_META_BYTES: usize = 92;
/// First repeated chunk-meta region.
pub const CUBESTOR_OFF_CHUNK_META_OFFSET: usize = 100;
/// Size of one repeated chunk-meta region, including its alignment padding.
pub const CUBESTOR_OFF_CHUNK_META_BYTES: usize = 108;
/// Actual local-header offset. It is not inferred from the chunk geometry.
pub const CUBESTOR_OFF_LOCAL_HEADER_OFFSET: usize = 116;
/// Kept as a source compatibility alias for callers that use the old name.
pub const CUBESTOR_OFF_LOCAL_HEADER_BEGIN: usize = CUBESTOR_OFF_LOCAL_HEADER_OFFSET;
/// Volume template, copied into a new local header, never consulted by the I/O path.
pub const CUBESTOR_OFF_CACHE_POLICY: usize = CUBESTOR_OFF_LOCAL_HEADER_OFFSET + 8;
pub const CUBESTOR_OFF_WRITEBEHIND_THRESHOLD: usize = CUBESTOR_OFF_CACHE_POLICY + 4;
/// Local header page. Byte order and image identity come from the global header.
/// A page of all zeros means this image has no local header yet.
pub const CUBESTOR_LOCAL_OFF_VERSION: usize = 0;
pub const CUBESTOR_LOCAL_OFF_HEADER_SIZE: usize = 4;
pub const CUBESTOR_LOCAL_OFF_SYNC_STATE: usize = 8;
pub const CUBESTOR_LOCAL_OFF_FLAGS: usize = 12;
pub const CUBESTOR_LOCAL_OFF_ALLOC_LOADED: usize = 20;
pub const CUBESTOR_LOCAL_OFF_COMPAT: usize = 28;
pub const CUBESTOR_LOCAL_OFF_INCOMPAT: usize = 36;
pub const CUBESTOR_LOCAL_OFF_NAME: usize = 44;
pub const CUBESTOR_LOCAL_OFF_BASE_NAME: usize = CUBESTOR_LOCAL_OFF_NAME + CUBESTOR_UUID_SIZE;
pub const CUBESTOR_LOCAL_OFF_UUID: usize = CUBESTOR_LOCAL_OFF_BASE_NAME + CUBESTOR_UUID_SIZE;
pub const CUBESTOR_LOCAL_OFF_BASE_UUID: usize = CUBESTOR_LOCAL_OFF_UUID + CUBESTOR_ID_HASH_LEN;
/// Local header. Unix seconds of the last device write. `0` means never.
pub const CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME: usize =
    CUBESTOR_LOCAL_OFF_BASE_UUID + CUBESTOR_ID_HASH_LEN;
/// Local header. Unix seconds of the last map, bitmap, flag, or sync-state change.
pub const CUBESTOR_LOCAL_OFF_META_WRITE_TIME: usize = CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME + 8;
/// Local header. Unix seconds of the last shared block copied into this local file.
pub const CUBESTOR_LOCAL_OFF_COPYUP_TIME: usize = CUBESTOR_LOCAL_OFF_META_WRITE_TIME + 8;
/// Local header. Unix seconds when this local file was cloned. `0` means it was not cloned.
pub const CUBESTOR_LOCAL_OFF_CLONE_TIME: usize = CUBESTOR_LOCAL_OFF_COPYUP_TIME + 8;
pub const CUBESTOR_LOCAL_OFF_CACHE_POLICY: usize = CUBESTOR_LOCAL_OFF_CLONE_TIME + 8;
pub const CUBESTOR_LOCAL_OFF_WRITEBEHIND_THRESHOLD: usize = CUBESTOR_LOCAL_OFF_CACHE_POLICY + 4;
pub const CUBESTOR_ENDIAN_MARK: u32 = 0x0102_0304;

/// Resolved policy for local data writes. Zero is reserved for inheritance
/// on disk and is never an I/O mode. Reads and metadata remain buffered.
#[repr(u8)]
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum LocalCachePolicy {
    #[default]
    WriteBack = 1,
    WriteBehind = 2,
    WriteAround = 3,
}

impl LocalCachePolicy {
    pub fn from_code(code: u32) -> Option<Self> {
        match code {
            1 => Some(Self::WriteBack),
            2 => Some(Self::WriteBehind),
            3 => Some(Self::WriteAround),
            _ => None,
        }
    }

    pub fn parse(value: &str) -> std::result::Result<Self, String> {
        match value {
            "writeback" => Ok(Self::WriteBack),
            "writebehind" => Ok(Self::WriteBehind),
            "writearound" => Ok(Self::WriteAround),
            _ => Err(format!("invalid local-cache-policy '{value}': expected writeback, writebehind, or writearound")),
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Self::WriteBack => "writeback",
            Self::WriteBehind => "writebehind",
            Self::WriteAround => "writearound",
        }
    }

    pub(super) fn validate_block_size(self, block_size: u32) -> Result<()> {
        if self == Self::WriteAround
            && (block_size < DIRECT_IO_ALIGN as u32
                || !block_size.is_multiple_of(DIRECT_IO_ALIGN as u32))
        {
            return Err(Error::einval(format!(
                "local-cache-policy=writearound requires a 4 KiB-aligned block_size >= {DIRECT_IO_ALIGN} (got {block_size})"
            )));
        }
        Ok(())
    }
}

/// Omitted fields take the volume template. Explicit zero selects the daemon,
/// even if the template has a nonzero value.
#[derive(Clone, Copy, Default, Debug, PartialEq, Eq)]
pub struct LocalCacheOptions {
    pub policy: Option<u32>,
    pub writebehind_threshold: Option<u32>,
}

impl LocalCacheOptions {
    /// Validate the policy that will be stored, not the daemon's current default.
    pub fn validate_block_size(self, block_size: u32, stored_policy: u32) -> Result<()> {
        if let Some(policy) = LocalCachePolicy::from_code(self.policy.unwrap_or(stored_policy)) {
            policy.validate_block_size(block_size)?;
        }
        Ok(())
    }

    pub fn resolve(self, info: &CubestorInfo) -> CacheTemplate {
        CacheTemplate {
            policy: self.policy.unwrap_or(info.global_cache_policy),
            threshold: self
                .writebehind_threshold
                .unwrap_or(info.global_cache_writebehind_threshold),
        }
    }
}

/// Raw preferences, including unknown values. They only become an I/O policy
/// when the daemon opens the local image.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct CacheTemplate {
    pub policy: u32,
    pub threshold: u32,
}

impl CacheTemplate {
    /// Create, import and clone start a new volume with matching headers.
    pub fn initialize_volume(self, info: &mut CubestorInfo) {
        info.global_cache_policy = self.policy;
        info.global_cache_writebehind_threshold = self.threshold;
        self.initialize_local(info);
    }

    /// Prepare may override either field without changing the volume template.
    pub fn initialize_local(self, info: &mut CubestorInfo) {
        info.local_cache_policy = self.policy;
        info.local_cache_writebehind_threshold = self.threshold;
    }

    pub fn bytes(self) -> [u8; 8] {
        let mut bytes = [0; 8];
        store_u32(&mut bytes, self.policy);
        store_u32(&mut bytes[4..], self.threshold);
        bytes
    }

    pub fn patch_global(self, raw: &mut [u8; CUBESTOR_HEADER_SIZE]) {
        raw[CUBESTOR_OFF_CACHE_POLICY..CUBESTOR_OFF_WRITEBEHIND_THRESHOLD + 4]
            .copy_from_slice(&self.bytes());
    }
}

/// Image metadata. `cubestorcli info` prints every stored field through
/// [`stored_info_lines`]. A new on-disk field belongs in the store/load path
/// and in that list in the same change. `generation` stays in memory only.
#[derive(Debug, Clone)]
pub struct CubestorInfo {
    pub version: u32,
    pub block_size: u32,
    pub virtual_size: u64,
    /// Data start of chunk zero. Kept as a convenient runtime field.
    pub data_begin: u64,
    /// Delta bitmap. Derived from `virtual_size`, not stored in the header.
    pub bitmap_begin: u64,
    /// Allocation bitmap. One bit per physical block, between the map and the
    /// local header. Derived from `virtual_size`, not stored in the header.
    pub alloc_bitmap_begin: u64,
    /// Per-node header. It sits between the allocation bitmap and the delta bitmap.
    pub local_header_begin: u64,
    /// Number of blocks in every chunk. Block numbers in a map are local to
    /// this chunk and range from 1 through `chunk_blocks`.
    pub chunk_blocks: u32,
    pub chunk_count: u32,
    pub chunk_meta_offset: u64,
    pub chunk_meta_bytes: u64,
    pub global_meta_offset: u64,
    pub global_meta_bytes: u64,
    pub block_count: u32,
    pub name: [u8; CUBESTOR_UUID_SIZE],
    pub base_name: [u8; CUBESTOR_UUID_SIZE],
    /// 16-byte volume identity. New volumes store an RFC 9562 UUID version 4.
    /// Older images may contain an opaque 16-byte id and remain comparable as-is.
    pub uuid: [u8; CUBESTOR_ID_HASH_LEN],
    /// Parent identity copied from `uuid` when a follow child is created.
    pub base_uuid: [u8; CUBESTOR_ID_HASH_LEN],
    /// Higher values are kept in preference to lower values when a volume is evicted.
    pub priority: u32,
    /// Flags stored in the global header.
    pub global_flags: u64,
    /// Flags stored in the local header. Zero until that header is applied.
    pub local_flags: u64,
    /// Kept in memory for callers that still pass the struct through. Not stored.
    pub generation: u32,
    pub header_size: u32,
    /// Global header. Unknown bits may be ignored.
    pub compat_features: u64,
    /// Global header. Unknown bits refuse the open.
    pub incompat_features: u64,
    /// Local header. Unknown bits may be ignored. Zero when that header is absent.
    pub local_compat_features: u64,
    /// Local header. Unknown bits refuse the open. Zero when that header is absent.
    pub local_incompat_features: u64,
    /// Global header. Bytes reserved for the journal, stored as a u32.
    /// A multiple of 4096. Zero means there is no reserved journal space.
    /// Local and shared store the same value.
    pub journal_size: u64,
    /// Shared global header. Unix seconds of the last successful publish. `0` means never.
    pub last_sync_time: u64,
    /// Local header. Unix seconds of the last device write. `0` means never.
    pub last_dev_write_time: u64,
    /// Local header. Unix seconds of the last metadata change. `0` means never.
    pub last_meta_write_time: u64,
    /// Local header. Unix seconds of the last shared-to-local copy. `0` means never.
    pub last_copyup_time: u64,
    /// Local header. Unix seconds when clone created this local file. `0` means not cloned.
    pub local_clone_time: u64,
    /// Global header: defaults for new local layers and child volumes.
    pub global_cache_policy: u32,
    pub global_cache_writebehind_threshold: u32,
    /// Raw local preferences: preserve unrecognized values across metadata
    /// updates. Zero inherits the corresponding daemon setting independently.
    pub local_cache_policy: u32,
    pub local_cache_writebehind_threshold: u32,
    /// `CUBESTOR_SYNC_UNSYNCED` or `CUBESTOR_SYNC_SYNCED`. Local header only.
    pub sync_state: u32,
    /// Set when a local header page was present and decoded.
    pub local_header_present: bool,
    /// How many leading allocation-bitmap pages in this local file are authoritative.
    /// v1 local images always use this prefix. Pages at and beyond the count are
    /// not part of the local bitmap yet.
    pub alloc_loaded_pages: u32,
    pub nentries: u32,
}

impl Default for CubestorInfo {
    fn default() -> Self {
        Self {
            version: CUBESTOR_VERSION,
            block_size: CUBESTOR_BLOCK_SIZE,
            virtual_size: 0,
            data_begin: 0,
            bitmap_begin: 0,
            alloc_bitmap_begin: 0,
            local_header_begin: 0,
            chunk_blocks: 0,
            chunk_count: 0,
            chunk_meta_offset: 0,
            chunk_meta_bytes: 0,
            global_meta_offset: 0,
            global_meta_bytes: 0,
            block_count: 0,
            name: [0u8; CUBESTOR_UUID_SIZE],
            base_name: [0u8; CUBESTOR_UUID_SIZE],
            uuid: [0u8; CUBESTOR_ID_HASH_LEN],
            base_uuid: [0u8; CUBESTOR_ID_HASH_LEN],
            priority: 0,
            global_flags: 0,
            local_flags: 0,
            generation: 0,
            header_size: CUBESTOR_HEADER_SIZE as u32,
            compat_features: 0,
            incompat_features: 0,
            local_compat_features: 0,
            local_incompat_features: 0,
            journal_size: 0,
            last_sync_time: 0,
            last_dev_write_time: 0,
            last_meta_write_time: 0,
            last_copyup_time: 0,
            local_clone_time: 0,
            global_cache_policy: 0,
            global_cache_writebehind_threshold: 0,
            local_cache_policy: 0,
            local_cache_writebehind_threshold: 0,
            sync_state: CUBESTOR_SYNC_UNSYNCED,
            local_header_present: false,
            alloc_loaded_pages: 0,
            nentries: 0,
        }
    }
}

impl CubestorInfo {
    pub fn cache_template(&self) -> CacheTemplate {
        LocalCacheOptions::default().resolve(self)
    }

    pub fn new_empty(virtual_size: u64, uuid_s: &str, base_uuid_s: &str) -> Result<Self> {
        Self::with_block_size(virtual_size, uuid_s, base_uuid_s, CUBESTOR_BLOCK_SIZE)
    }

    pub fn with_block_size(
        virtual_size: u64,
        uuid_s: &str,
        base_uuid_s: &str,
        block_size: u32,
    ) -> Result<Self> {
        Self::with_journal(virtual_size, uuid_s, base_uuid_s, block_size, 0)
    }

    pub fn with_journal(
        virtual_size: u64,
        uuid_s: &str,
        base_uuid_s: &str,
        block_size: u32,
        journal_size: u64,
    ) -> Result<Self> {
        Self::with_journal_verify(
            virtual_size,
            uuid_s,
            base_uuid_s,
            block_size,
            journal_size,
            false,
        )
    }

    /// Like [`Self::with_journal`], and when `data_verify` is set reserves the
    /// per-chunk CRC table and sets [`CUBESTOR_G_F_DATA_VERIFY`].
    pub fn with_journal_verify(
        virtual_size: u64,
        uuid_s: &str,
        base_uuid_s: &str,
        block_size: u32,
        journal_size: u64,
        data_verify: bool,
    ) -> Result<Self> {
        if !valid_block_size(block_size) {
            return Err(Error::einval("unsupported block size"));
        }
        let layout = chunked_layout_verify(virtual_size, block_size, journal_size, data_verify)?;
        let mut flags = 0u64;
        if journal_size != 0 {
            flags |= CUBESTOR_G_F_JOURNAL;
        }
        if data_verify {
            flags |= CUBESTOR_G_F_DATA_VERIFY;
        }
        let mut info = Self {
            version: CUBESTOR_VERSION,
            block_size,
            virtual_size,
            data_begin: layout.data_begin,
            bitmap_begin: layout.delta_bitmap_begin,
            alloc_bitmap_begin: layout.alloc_bitmap_begin,
            local_header_begin: layout.local_header_offset,
            chunk_blocks: layout.chunk_blocks,
            chunk_count: layout.chunk_count,
            chunk_meta_offset: layout.chunk_meta_offset,
            chunk_meta_bytes: layout.chunk_meta_bytes,
            global_meta_offset: 0,
            global_meta_bytes: 0,
            block_count: layout.chunk_blocks,
            name: [0u8; CUBESTOR_UUID_SIZE],
            base_name: [0u8; CUBESTOR_UUID_SIZE],
            uuid: [0u8; CUBESTOR_ID_HASH_LEN],
            base_uuid: [0u8; CUBESTOR_ID_HASH_LEN],
            priority: 0,
            global_flags: flags,
            local_flags: 0,
            generation: 0,
            header_size: CUBESTOR_HEADER_SIZE as u32,
            compat_features: 0,
            incompat_features: 0,
            local_compat_features: 0,
            local_incompat_features: 0,
            journal_size,
            last_sync_time: 0,
            last_dev_write_time: 0,
            last_meta_write_time: 0,
            last_copyup_time: 0,
            local_clone_time: 0,
            global_cache_policy: 0,
            global_cache_writebehind_threshold: 0,
            local_cache_policy: 0,
            local_cache_writebehind_threshold: 0,
            sync_state: CUBESTOR_SYNC_UNSYNCED,
            local_header_present: false,
            alloc_loaded_pages: 0,
            nentries: layout.chunk_blocks,
        };
        set_name(&mut info.name, uuid_s);
        set_name(&mut info.base_name, base_uuid_s);
        Ok(info)
    }

    #[inline]
    pub fn data_verify(&self) -> bool {
        (self.global_flags & CUBESTOR_G_F_DATA_VERIFY) != 0
    }

    #[inline]
    pub fn block_remap(&self) -> bool {
        (self.local_incompat_features & CUBESTOR_L_INCOMPAT_BLOCK_REMAP) != 0
    }

    /// Return the header state after a grow-only resize. Existing chunk
    /// geometry and all existing byte offsets remain unchanged.
    pub fn grown_to(&self, virtual_size: u64) -> Result<Self> {
        if virtual_size <= self.virtual_size {
            return Err(Error::einval("resize only supports growth"));
        }
        if virtual_size % u64::from(self.block_size) != 0 {
            return Err(Error::einval(
                "virtual size is not a multiple of the block size",
            ));
        }
        if virtual_size > i64::MAX as u64 {
            return Err(Error::einval("virtual size does not fit in an NBD export"));
        }
        let entries = virtual_size / u64::from(self.block_size);
        let needed_chunks = entries.div_ceil(u64::from(self.chunk_blocks));
        if needed_chunks > u64::from(u32::MAX) {
            return Err(Error::einval("volume requires too many chunks"));
        }
        let mut next = self.clone();
        next.virtual_size = virtual_size;
        next.chunk_count = needed_chunks.max(u64::from(self.chunk_count)) as u32;
        next.block_count = next.chunk_blocks;
        next.nentries = next.chunk_blocks;
        Ok(next)
    }

    #[inline]
    pub fn load(raw: &[u8; CUBESTOR_HEADER_SIZE]) -> Result<Self> {
        header_load(raw)
    }

    #[inline]
    pub fn store(&self, raw: &mut [u8; CUBESTOR_HEADER_SIZE]) {
        header_store(raw, self);
    }

    #[inline]
    pub fn store_local(&self, raw: &mut [u8; CUBESTOR_HEADER_SIZE]) {
        local_header_store(raw, self);
    }

    #[inline]
    pub fn name_str(&self) -> &str {
        name_str(&self.name)
    }

    #[inline]
    pub fn base_name_str(&self) -> &str {
        name_str(&self.base_name)
    }
}

#[inline]
pub const fn cubestor_block(ent: u32) -> u32 {
    ent & CUBESTOR_INDEX_MASK
}

#[inline]
pub const fn cubestor_is_block(ent: u32) -> bool {
    ent != CUBESTOR_ZERO && cubestor_block(ent) != 0
}

#[inline]
pub const fn cubestor_is_cached(ent: u32) -> bool {
    cubestor_is_block(ent) && (ent & CUBESTOR_FROM_SHARED) != 0
}

/// Private staging objects are storage names, never exports.
pub const IMPORT_PREFIX: &str = ".import.";
pub const PREPARE_PREFIX: &str = ".prepare.";

pub fn valid_export_name(name: &str) -> bool {
    !name.starts_with(IMPORT_PREFIX)
        && !name.starts_with(PREPARE_PREFIX)
        && valid_storage_name(name)
}

pub(crate) fn valid_storage_name(name: &str) -> bool {
    if name.is_empty() || name == "." || name == ".." {
        return false;
    }
    if name.contains('/') || name.as_bytes().contains(&0) {
        return false;
    }
    name.len() < CUBESTOR_UUID_SIZE
}

pub fn set_name(dst: &mut [u8; CUBESTOR_UUID_SIZE], src: &str) {
    dst.fill(0);
    let bytes = src.as_bytes();
    let n = bytes.len().min(CUBESTOR_UUID_SIZE - 1);
    dst[..n].copy_from_slice(&bytes[..n]);
}

/// A new RFC 9562 UUID version 4. The result stays 16 bytes, so existing header
/// offsets and byte-wise identity checks do not change.
pub fn new_volume_uuid() -> std::io::Result<[u8; CUBESTOR_ID_HASH_LEN]> {
    let mut uuid = [0u8; CUBESTOR_ID_HASH_LEN];
    let mut file = std::fs::File::open("/dev/urandom")?;
    std::io::Read::read_exact(&mut file, &mut uuid)?;
    uuid[6] = (uuid[6] & 0x0f) | 0x40;
    uuid[8] = (uuid[8] & 0x3f) | 0x80;
    Ok(uuid)
}

pub fn name_str(src: &[u8; CUBESTOR_UUID_SIZE]) -> &str {
    let end = src
        .iter()
        .position(|&b| b == 0)
        .unwrap_or(CUBESTOR_UUID_SIZE);
    std::str::from_utf8(&src[..end]).unwrap_or("")
}

/// A volume block is a power of two. 512 matches a disk sector; 1 MiB is the
/// largest map page this format keeps in one I/O.
#[inline]
pub const fn valid_block_size(block_size: u32) -> bool {
    block_size >= CUBESTOR_MIN_BLOCK_SIZE
        && block_size <= CUBESTOR_MAX_BLOCK_SIZE
        && block_size.is_power_of_two()
}

#[inline]
pub const fn align_block(v: u64, block_size: u32) -> u64 {
    let blk = block_size as u64;
    (v + blk - 1) & !(blk - 1)
}

#[inline]
pub const fn align4096(v: u64) -> u64 {
    (v + CUBESTOR_METADATA_ALIGNMENT - 1) & !(CUBESTOR_METADATA_ALIGNMENT - 1)
}

#[inline]
pub const fn bitmap_bytes(nentries: u32) -> u64 {
    (nentries as u64).div_ceil(8)
}

#[inline]
pub const fn map_bytes(nentries: u32) -> u64 {
    (nentries as u64) * 4
}

/// Bytes in one chunk's data-verify CRC table (`u32` CRC32C per virtual page).
#[inline]
pub const fn crc_bytes(nentries: u32) -> u64 {
    (nentries as u64) * 4
}

/// Castagnoli polynomial for CRC32C.
const CRC32C_POLY: u32 = 0x82f6_3b78;

const CRC32C_TABLE: [u32; 256] = {
    let mut table = [0u32; 256];
    let mut i = 0u32;
    while i < 256 {
        let mut crc = i;
        let mut bit = 0;
        while bit < 8 {
            if (crc & 1) != 0 {
                crc = (crc >> 1) ^ CRC32C_POLY;
            } else {
                crc >>= 1;
            }
            bit += 1;
        }
        table[i as usize] = crc;
        i += 1;
    }
    table
};

/// CRC32C (Castagnoli) over `data`.
#[inline]
pub fn crc32c(data: &[u8]) -> u32 {
    let mut crc = !0u32;
    for &b in data {
        crc = CRC32C_TABLE[((crc ^ u32::from(b)) & 0xff) as usize] ^ (crc >> 8);
    }
    !crc
}

/// CRC32C of a page of zeros with the given block size.
pub fn crc32c_zero_page(block_size: u32) -> u32 {
    let len = block_size as usize;
    // Small blocks use stack; larger ones allocate once.
    if len <= 4096 {
        let zeros = [0u8; 4096];
        crc32c(&zeros[..len])
    } else {
        crc32c(&vec![0u8; len])
    }
}

/// Encode one CRC32C word in host endianness into `dst`.
#[inline]
pub fn store_crc32c(dst: &mut [u8], value: u32) {
    dst[..4].copy_from_slice(&value.to_ne_bytes());
}

/// Decode one CRC32C word from host endianness.
#[inline]
pub fn load_crc32c(src: &[u8]) -> u32 {
    let mut raw = [0u8; 4];
    raw.copy_from_slice(&src[..4]);
    u32::from_ne_bytes(raw)
}

/// How many `block_size` chunks cover `bytes`. A short tail still counts as one chunk.
#[inline]
pub const fn page_count(bytes: u64, block_size: u32) -> usize {
    if bytes == 0 || block_size == 0 {
        0
    } else {
        bytes.div_ceil(block_size as u64) as usize
    }
}

/// Metadata begins immediately after the fixed-size header.
#[inline]
pub const fn metadata_begin(_block_size: u32) -> u64 {
    CUBESTOR_HEADER_SIZE as u64
}

#[inline]
pub const fn data_alignment(block_size: u32) -> u64 {
    if block_size as u64 > CUBESTOR_DATA_ALIGNMENT {
        block_size as u64
    } else {
        CUBESTOR_DATA_ALIGNMENT
    }
}

#[inline]
pub const fn chunk_data_bytes(chunk_blocks: u32, block_size: u32) -> u64 {
    chunk_blocks as u64 * block_size as u64
}

#[inline]
pub const fn chunk_stride(chunk_meta_bytes: u64, chunk_blocks: u32, block_size: u32) -> u64 {
    chunk_meta_bytes + chunk_data_bytes(chunk_blocks, block_size)
}

#[inline]
pub const fn chunk_meta_begin(
    chunk_meta_offset: u64,
    chunk_meta_bytes: u64,
    chunk_blocks: u32,
    block_size: u32,
    chunk: u32,
) -> u64 {
    chunk_meta_offset + chunk as u64 * chunk_stride(chunk_meta_bytes, chunk_blocks, block_size)
}

#[inline]
pub const fn chunk_data_begin(
    chunk_meta_offset: u64,
    chunk_meta_bytes: u64,
    chunk_blocks: u32,
    block_size: u32,
    chunk: u32,
) -> u64 {
    chunk_meta_begin(
        chunk_meta_offset,
        chunk_meta_bytes,
        chunk_blocks,
        block_size,
        chunk,
    ) + chunk_meta_bytes
}

#[inline]
pub const fn volume_image_len(
    chunk_meta_offset: u64,
    chunk_meta_bytes: u64,
    chunk_blocks: u32,
    block_size: u32,
    chunk_count: u32,
) -> u64 {
    chunk_meta_offset
        + chunk_count as u64 * chunk_stride(chunk_meta_bytes, chunk_blocks, block_size)
}

#[inline]
pub const fn chunk_map_begin(chunk_meta_at: u64) -> u64 {
    chunk_meta_at
}

#[inline]
pub const fn chunk_alloc_bitmap_begin(chunk_meta_at: u64, nentries: u32, _block_size: u32) -> u64 {
    align4096(chunk_meta_at + map_bytes(nentries))
}

#[inline]
pub const fn chunk_delta_bitmap_begin(chunk_meta_at: u64, nentries: u32, block_size: u32) -> u64 {
    align4096(
        chunk_alloc_bitmap_begin(chunk_meta_at, nentries, block_size) + bitmap_bytes(nentries),
    )
}

/// Start of the optional per-page CRC table inside one chunk meta region.
/// Present only when `CUBESTOR_G_F_DATA_VERIFY` is set.
#[inline]
pub const fn chunk_crc_begin(chunk_meta_at: u64, nentries: u32, block_size: u32) -> u64 {
    align4096(
        chunk_delta_bitmap_begin(chunk_meta_at, nentries, block_size) + bitmap_bytes(nentries),
    )
}

#[derive(Debug, Clone, Copy)]
pub struct ChunkLayout {
    pub virtual_entries: u64,
    pub chunk_blocks: u32,
    pub chunk_count: u32,
    pub chunk_meta_offset: u64,
    pub chunk_meta_bytes: u64,
    pub local_header_offset: u64,
    pub data_begin: u64,
    pub delta_bitmap_begin: u64,
    pub alloc_bitmap_begin: u64,
    pub crc_begin: u64,
    pub data_verify: bool,
}

fn round_up_multiple(value: u64, multiple: u64) -> Result<u64> {
    if multiple == 0 {
        return Err(Error::einval("invalid zero alignment"));
    }
    value
        .checked_add(multiple - 1)
        .map(|v| v / multiple * multiple)
        .ok_or_else(|| Error::einval("volume layout overflows"))
}

/// Compute the repeated layout. A volume normally has one chunk. Volumes whose
/// capacity cannot fit in the 31-bit per-chunk map use equally sized chunks.
/// When `data_verify` is set, each chunk meta ends with a CRC32C table indexed
/// by virtual page within that chunk.
pub fn chunked_layout(
    virtual_size: u64,
    block_size: u32,
    journal_size: u64,
) -> Result<ChunkLayout> {
    chunked_layout_verify(virtual_size, block_size, journal_size, false)
}

/// Same as [`chunked_layout`], optionally reserving the data-verify CRC table.
pub fn chunked_layout_verify(
    virtual_size: u64,
    block_size: u32,
    journal_size: u64,
    data_verify: bool,
) -> Result<ChunkLayout> {
    if !valid_block_size(block_size) {
        return Err(Error::einval("unsupported block size"));
    }
    if virtual_size == 0
        || virtual_size % u64::from(block_size) != 0
        || virtual_size > i64::MAX as u64
    {
        return Err(Error::einval("invalid virtual size"));
    }
    let blk = block_size as u64;
    if virtual_size == 0 || virtual_size % blk != 0 {
        return Err(Error::einval(
            "virtual size is not a positive multiple of the block size",
        ));
    }
    if virtual_size > i64::MAX as u64 {
        return Err(Error::einval("virtual size does not fit in an NBD export"));
    }
    if journal_size > u32::MAX as u64 || journal_size % CUBESTOR_METADATA_ALIGNMENT != 0 {
        return Err(Error::einval("journal size must be a multiple of 4096"));
    }

    let virtual_entries = virtual_size / blk;
    let alignment = data_alignment(block_size);
    let blocks_per_alignment = alignment / blk;
    let max_chunk_blocks =
        (CUBESTOR_MAX_INDEX as u64 / blocks_per_alignment) * blocks_per_alignment;
    if max_chunk_blocks == 0 {
        return Err(Error::einval("block size cannot represent a chunk"));
    }

    // Keep the normal adaptive capacity policy, then split only when the
    // resulting capacity cannot fit in one map.
    let capacity_bytes = if virtual_size <= 1024 * 1024 * 1024 {
        let mut capacity = 1024 * 1024;
        while capacity < virtual_size {
            capacity = capacity
                .checked_mul(2)
                .ok_or_else(|| Error::einval("volume capacity overflows"))?;
        }
        capacity
    } else {
        round_up_multiple(virtual_size, 1024 * 1024 * 1024)?
    };
    let capacity_entries = round_up_multiple(capacity_bytes / blk, blocks_per_alignment)?;
    let chunk_count = capacity_entries.div_ceil(max_chunk_blocks);
    let chunk_count = chunk_count.max(1);
    let chunk_blocks =
        round_up_multiple(capacity_entries.div_ceil(chunk_count), blocks_per_alignment)?;
    if chunk_blocks == 0 || chunk_blocks > max_chunk_blocks || chunk_count > u32::MAX as u64 {
        return Err(Error::einval("volume requires too many chunks"));
    }
    let chunk_blocks = chunk_blocks as u32;
    let chunk_count = chunk_count as u32;

    let local_header_offset = CUBESTOR_HEADER_SIZE as u64;
    let local_info_end = round_up_multiple(
        local_header_offset
            .checked_add(CUBESTOR_HEADER_SIZE as u64)
            .and_then(|v| v.checked_add(journal_size))
            .ok_or_else(|| Error::einval("volume layout overflows"))?,
        alignment,
    )?;
    let chunk_meta_offset = local_info_end;
    let map_end = chunk_meta_offset + map_bytes(chunk_blocks);
    let alloc_begin = align4096(map_end);
    let delta_begin = chunk_delta_bitmap_begin(chunk_meta_offset, chunk_blocks, block_size);
    let delta_end = align4096(delta_begin + bitmap_bytes(chunk_blocks));
    let crc_begin = if data_verify {
        chunk_crc_begin(chunk_meta_offset, chunk_blocks, block_size)
    } else {
        delta_end
    };
    let meta_tail = if data_verify {
        align4096(crc_begin + crc_bytes(chunk_blocks))
    } else {
        delta_end
    };
    let chunk_meta_bytes = round_up_multiple(meta_tail - chunk_meta_offset, alignment)?;
    let data_begin = chunk_meta_offset + chunk_meta_bytes;

    if chunk_meta_offset % alignment != 0
        || chunk_meta_bytes % alignment != 0
        || chunk_data_bytes(chunk_blocks, block_size) % alignment != 0
        || data_begin % alignment != 0
        || alloc_begin % CUBESTOR_METADATA_ALIGNMENT != 0
        || delta_begin % CUBESTOR_METADATA_ALIGNMENT != 0
        || (data_verify && crc_begin % CUBESTOR_METADATA_ALIGNMENT != 0)
    {
        return Err(Error::einval("chunk layout alignment is invalid"));
    }

    Ok(ChunkLayout {
        virtual_entries,
        chunk_blocks,
        chunk_count,
        chunk_meta_offset,
        chunk_meta_bytes,
        local_header_offset,
        data_begin,
        delta_bitmap_begin: delta_begin,
        alloc_bitmap_begin: alloc_begin,
        crc_begin,
        data_verify,
    })
}

/// Allocation bitmap. Bit `blk - 1` is set when physical block `blk` is reserved.
#[inline]
pub const fn alloc_bitmap_begin(nentries: u32, block_size: u32) -> u64 {
    align4096(metadata_begin(block_size) + map_bytes(nentries))
}

/// Local header. One 4096-byte page between the allocation bitmap and the delta bitmap.
#[inline]
pub const fn local_header_begin(nentries: u32, block_size: u32) -> u64 {
    align4096(alloc_bitmap_begin(nentries, block_size) + bitmap_bytes(nentries))
}

/// Delta bitmap immediately after the local header page.
#[inline]
pub const fn bitmap_begin_at(local_header_at: u64) -> u64 {
    local_header_at + CUBESTOR_HEADER_SIZE as u64
}

/// Delta bitmap. It follows the local header of an image with no global extension.
#[inline]
pub const fn bitmap_begin(nentries: u32, block_size: u32) -> u64 {
    bitmap_begin_at(local_header_begin(nentries, block_size))
}

/// First byte after the delta bitmap, before the data-start alignment gap.
#[inline]
pub const fn metadata_end(nentries: u32, block_size: u32) -> u64 {
    bitmap_begin(nentries, block_size) + bitmap_bytes(nentries)
}

#[inline]
pub const fn alloc_page_count(nentries: u32, block_size: u32) -> usize {
    page_count(bitmap_bytes(nentries), block_size)
}

/// Pages of one chunk's allocation bitmap covered by the durable prefix.
/// The stored prefix counts pages across chunks, starting at chunk zero.
#[inline]
pub fn alloc_prefix_pages(loaded: usize, chunk: usize, pages_per_chunk: usize) -> usize {
    if pages_per_chunk == 0 {
        return 0;
    }
    loaded
        .saturating_sub(chunk.saturating_mul(pages_per_chunk))
        .min(pages_per_chunk)
}

#[inline]
pub fn alloc_page_for_block(blk: u32, block_size: u32) -> usize {
    ((blk as usize - 1) / 8) / (block_size as usize)
}

#[inline]
pub fn alloc_test(bitmap: &[u8], blk: u32) -> bool {
    if blk == 0 {
        return false;
    }
    let bit = (blk - 1) as usize;
    let byte = bit / 8;
    byte < bitmap.len() && (bitmap[byte] & (1u8 << (bit % 8))) != 0
}

#[inline]
pub fn alloc_set(bitmap: &mut [u8], blk: u32) {
    if blk == 0 {
        return;
    }
    let bit = (blk - 1) as usize;
    let byte = bit / 8;
    if byte < bitmap.len() {
        bitmap[byte] |= 1u8 << (bit % 8);
    }
}

#[inline]
pub fn alloc_clear(bitmap: &mut [u8], blk: u32) {
    if blk == 0 {
        return;
    }
    let bit = (blk - 1) as usize;
    let byte = bit / 8;
    if byte < bitmap.len() {
        bitmap[byte] &= !(1u8 << (bit % 8));
    }
}

/// First clear bit in `[start, end)`, as a 0-based index. Bitmap bit 0 is the
/// low bit of byte 0 on every endian, so words are decoded little-endian.
pub fn first_free_bit(bitmap: &[u8], start: u32, end: u32) -> Option<u32> {
    let mut bit = start;
    while bit < end {
        if bit % 64 == 0 {
            let next = bit.saturating_add(64);
            if next <= end {
                let byte = (bit as usize) / 8;
                if byte + 8 <= bitmap.len() {
                    let word = u64::from_le_bytes(bitmap[byte..byte + 8].try_into().unwrap());
                    if word != u64::MAX {
                        return Some(bit + (!word).trailing_zeros());
                    }
                    bit = next;
                    continue;
                }
            }
        }
        if bit % 8 == 0 {
            let next = bit.saturating_add(8);
            if next <= end {
                let byte = (bit as usize) / 8;
                if byte < bitmap.len() {
                    let value = bitmap[byte];
                    if value == 0xff {
                        bit = next;
                        continue;
                    }
                    return Some(bit + (!value).trailing_zeros());
                }
            }
        }
        let byte = (bit as usize) / 8;
        let free = byte >= bitmap.len() || (bitmap[byte] & (1u8 << (bit % 8))) == 0;
        if free {
            return Some(bit);
        }
        bit += 1;
    }
    None
}

pub fn parse_size(s: &str) -> Result<u64> {
    let s = s.trim();
    if s.is_empty() {
        return Err(Error::einval("empty size"));
    }
    let (num_str, mul) = match s.as_bytes().last().copied() {
        Some(b'k' | b'K') => (&s[..s.len() - 1], 1024u64),
        Some(b'm' | b'M') => (&s[..s.len() - 1], 1024u64 * 1024),
        Some(b'g' | b'G') => (&s[..s.len() - 1], 1024u64 * 1024 * 1024),
        Some(b't' | b'T') => (&s[..s.len() - 1], 1024u64 * 1024 * 1024 * 1024),
        Some(b'b' | b'B') => (&s[..s.len() - 1], 1u64),
        _ => (s, 1u64),
    };
    let n: u64 = num_str
        .parse()
        .map_err(|_| Error::einval(format!("invalid size '{s}'")))?;
    n.checked_mul(mul)
        .ok_or_else(|| Error::einval("size overflow"))
}

pub fn layout(virtual_size: u64, block_size: u32) -> Result<(u32, u64)> {
    layout_with_journal(virtual_size, block_size, 0)
}

/// Smallest data offset for a local header at `local_header_at`.
/// The journal, when present, sits after that header's delta bitmap.
pub fn minimum_data_begin(
    nentries: u32,
    block_size: u32,
    journal_size: u64,
    local_header_at: u64,
) -> Result<u64> {
    if journal_size > u32::MAX as u64 {
        return Err(Error::einval("journal size does not fit in 4 bytes"));
    }
    if journal_size % CUBESTOR_METADATA_ALIGNMENT != 0 {
        return Err(Error::einval("journal size must be a multiple of 4096"));
    }
    let delta_end = bitmap_begin_at(local_header_at) + bitmap_bytes(nentries);
    let journal_end = align4096(delta_end)
        .checked_add(journal_size)
        .ok_or_else(|| Error::einval("journal size overflows the metadata layout"))?;
    let data_alignment = data_alignment(block_size);
    let data_begin = (journal_end + data_alignment - 1) & !(data_alignment - 1);
    if data_begin < journal_end {
        return Err(Error::einval("block map is too large"));
    }
    Ok(data_begin)
}

/// `journal_size` is reserved after the delta bitmap and before `data_begin`.
/// Zero keeps the no-journal layout. A non-zero value must be a multiple of 4096.
pub fn layout_with_journal(
    virtual_size: u64,
    block_size: u32,
    journal_size: u64,
) -> Result<(u32, u64)> {
    let layout = chunked_layout(virtual_size, block_size, journal_size)?;
    if layout.chunk_count != 1 {
        return Err(Error::einval(
            "volume requires multiple chunks; use chunked_layout",
        ));
    }
    Ok((layout.chunk_blocks, layout.data_begin))
}

#[inline]
pub fn store_u32(dst: &mut [u8], value: u32) {
    dst[..4].copy_from_slice(&value.to_ne_bytes());
}

#[inline]
pub fn load_u32(src: &[u8]) -> u32 {
    u32::from_ne_bytes([src[0], src[1], src[2], src[3]])
}

#[inline]
pub fn store_u64(dst: &mut [u8], value: u64) {
    dst[..8].copy_from_slice(&value.to_ne_bytes());
}

#[inline]
pub fn load_u64(src: &[u8]) -> u64 {
    u64::from_ne_bytes([
        src[0], src[1], src[2], src[3], src[4], src[5], src[6], src[7],
    ])
}

/// Current Unix time in seconds. `0` means the clock is unavailable.
pub fn unix_time() -> u64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|elapsed| elapsed.as_secs())
        .unwrap_or(0)
}

/// Keys printed by `cubestorcli info` for one image header.
/// Map statistics are derived from the block map and are not part of this list.
pub const STORED_INFO_KEYS: &[&str] = &[
    "version",
    "header_size",
    "virtual_size",
    "block_size",
    "nentries",
    "chunk_blocks",
    "chunk_count",
    "block_count",
    "data_begin",
    "chunk_meta_offset",
    "chunk_meta_bytes",
    "bitmap_begin",
    "alloc_bitmap_begin",
    "local_header_begin",
    "global_flags",
    "compat_features",
    "incompat_features",
    "last_sync_time",
    "global_cache_policy",
    "global_cache_writebehind_threshold",
    "local_header",
    "flags",
    "local_flags",
    "sync_state",
    "name",
    "base_name",
    "uuid",
    "base_uuid",
    "priority",
    "alloc_loaded_pages",
    "journal_size",
    "local_compat_features",
    "local_incompat_features",
    "last_dev_write_time",
    "last_meta_write_time",
    "last_copyup_time",
    "local_clone_time",
    "local_cache_policy",
    "local_cache_writebehind_threshold",
];

/// Shared images leave the local-header page as a hole. Any non-zero byte means
/// a local header was written.
#[inline]
pub fn local_header_written(raw: &[u8; CUBESTOR_HEADER_SIZE]) -> bool {
    raw.iter().any(|&byte| byte != 0)
}

/// Reserved length of one header. This version reads the first 4096 bytes.
/// A larger multiple of 4096 is an unrecognized tail and stays on disk.
#[inline]
pub fn header_span_supported(header_size: u32) -> bool {
    header_size >= CUBESTOR_HEADER_SIZE as u32 && header_size % CUBESTOR_HEADER_SIZE as u32 == 0
}

fn named_flags(bits: u64, names: &[(&str, u64)]) -> String {
    let mut text = String::new();
    let mut known = 0u64;
    for (name, bit) in names {
        known |= *bit;
        if bits & *bit != 0 {
            if !text.is_empty() {
                text.push(' ');
            }
            text.push_str(name);
        }
    }
    let unknown = bits & !known;
    if unknown != 0 {
        if !text.is_empty() {
            text.push(' ');
        }
        text.push_str(&format!("0x{unknown:x}"));
    }
    if text.is_empty() {
        "0".to_string()
    } else {
        text
    }
}

fn format_uuid(id: &[u8; CUBESTOR_ID_HASH_LEN]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = String::with_capacity(36);
    for (index, byte) in id.iter().enumerate() {
        if index == 4 || index == 6 || index == 8 || index == 10 {
            out.push('-');
        }
        out.push(HEX[(byte >> 4) as usize] as char);
        out.push(HEX[(byte & 0xf) as usize] as char);
    }
    out
}

/// Display a stored policy without resolving inheritance or unknown values.
pub fn cache_policy_name(code: u32) -> String {
    match code {
        0 => "inherit".to_string(),
        code => LocalCachePolicy::from_code(code)
            .map(|p| p.as_str().to_string())
            .unwrap_or_else(|| format!("unknown({code})")),
    }
}

const LOCAL_FLAG_NAMES: &[(&str, u64)] = &[
    ("follow", CUBESTOR_L_F_FOLLOW),
    ("delta", CUBESTOR_L_F_DELTA),
    ("fallback", CUBESTOR_L_F_FALLBACK),
    ("reclaimable", CUBESTOR_L_F_RECLAIMABLE),
    ("readonly", CUBESTOR_L_F_READONLY),
    ("write_error_seen", CUBESTOR_L_F_WRITE_ERROR_SEEN),
];

/// Format local-header flags as space-separated names plus hex for any unknown bits.
pub fn format_local_flags(bits: u64) -> String {
    named_flags(bits, LOCAL_FLAG_NAMES)
}

/// One image's stored metadata, in [`STORED_INFO_KEYS`] order.
pub fn stored_info_lines(info: &CubestorInfo) -> Vec<(&'static str, String)> {
    let global_names: &[(&str, u64)] = &[
        ("full", CUBESTOR_G_F_FULL),
        ("journal", CUBESTOR_G_F_JOURNAL),
        ("data-verify", CUBESTOR_G_F_DATA_VERIFY),
    ];
    let local_incompat_names: &[(&str, u64)] = &[("block-remap", CUBESTOR_L_INCOMPAT_BLOCK_REMAP)];
    let global_flags = named_flags(info.global_flags, global_names);
    let local_flags = format_local_flags(info.local_flags);
    let local_incompat_features = named_flags(info.local_incompat_features, local_incompat_names);
    // Global and local flags reuse the same bit numbers, so they cannot be ORed.
    let flags = [global_flags.as_str(), local_flags.as_str()]
        .into_iter()
        .filter(|text| *text != "0")
        .collect::<Vec<_>>()
        .join(" ");
    let flags = if flags.is_empty() {
        "0".to_string()
    } else {
        flags
    };
    let lines = vec![
        ("version", info.version.to_string()),
        ("header_size", info.header_size.to_string()),
        ("virtual_size", info.virtual_size.to_string()),
        ("block_size", info.block_size.to_string()),
        ("nentries", info.nentries.to_string()),
        ("chunk_blocks", info.chunk_blocks.to_string()),
        ("chunk_count", info.chunk_count.to_string()),
        ("block_count", info.block_count.to_string()),
        ("data_begin", info.data_begin.to_string()),
        ("chunk_meta_offset", info.chunk_meta_offset.to_string()),
        ("chunk_meta_bytes", info.chunk_meta_bytes.to_string()),
        ("bitmap_begin", info.bitmap_begin.to_string()),
        ("alloc_bitmap_begin", info.alloc_bitmap_begin.to_string()),
        ("local_header_begin", info.local_header_begin.to_string()),
        ("global_flags", global_flags),
        ("compat_features", info.compat_features.to_string()),
        ("incompat_features", info.incompat_features.to_string()),
        ("last_sync_time", format_unix_time(info.last_sync_time)),
        (
            "global_cache_policy",
            cache_policy_name(info.global_cache_policy),
        ),
        (
            "global_cache_writebehind_threshold",
            info.global_cache_writebehind_threshold.to_string(),
        ),
        (
            "local_header",
            if info.local_header_present {
                "present"
            } else {
                "absent"
            }
            .to_string(),
        ),
        ("flags", flags),
        ("local_flags", local_flags),
        (
            "sync_state",
            if info.sync_state == CUBESTOR_SYNC_SYNCED {
                "synced".to_string()
            } else if info.sync_state == CUBESTOR_SYNC_UNSYNCED {
                "unsynced".to_string()
            } else {
                info.sync_state.to_string()
            },
        ),
        ("name", info.name_str().to_string()),
        ("base_name", info.base_name_str().to_string()),
        ("uuid", format_uuid(&info.uuid)),
        ("base_uuid", format_uuid(&info.base_uuid)),
        ("priority", info.priority.to_string()),
        ("alloc_loaded_pages", info.alloc_loaded_pages.to_string()),
        ("journal_size", info.journal_size.to_string()),
        (
            "local_compat_features",
            info.local_compat_features.to_string(),
        ),
        ("local_incompat_features", local_incompat_features),
        (
            "last_dev_write_time",
            format_unix_time(info.last_dev_write_time),
        ),
        (
            "last_meta_write_time",
            format_unix_time(info.last_meta_write_time),
        ),
        ("last_copyup_time", format_unix_time(info.last_copyup_time)),
        ("local_clone_time", format_unix_time(info.local_clone_time)),
        (
            "local_cache_policy",
            cache_policy_name(info.local_cache_policy),
        ),
        (
            "local_cache_writebehind_threshold",
            info.local_cache_writebehind_threshold.to_string(),
        ),
    ];
    debug_assert_eq!(
        lines.iter().map(|(key, _)| *key).collect::<Vec<_>>(),
        STORED_INFO_KEYS
    );
    lines
}

/// `0` is `never`. Every other value is a UTC date and time.
pub fn format_unix_time(secs: u64) -> String {
    if secs == 0 {
        return "never".to_string();
    }
    let days = (secs / 86_400) as i64;
    let tod = secs % 86_400;
    let (year, month, day) = civil_from_days(days);
    format!(
        "{year:04}-{month:02}-{day:02} {:02}:{:02}:{:02} UTC",
        tod / 3600,
        (tod % 3600) / 60,
        tod % 60
    )
}

/// Howard Hinnant's civil-from-days conversion. `days` is days since 1970-01-01.
fn civil_from_days(z: i64) -> (i32, u32, u32) {
    let z = z + 719_468;
    let era = if z >= 0 { z } else { z - 146_096 } / 146_097;
    let doe = (z - era * 146_097) as u64;
    let yoe = (doe - doe / 1460 + doe / 36524 - doe / 146096) / 365;
    let year = yoe as i64 + era * 400;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let day = doy - (153 * mp + 2) / 5 + 1;
    let month = if mp < 10 { mp + 3 } else { mp - 9 };
    let year = if month <= 2 { year + 1 } else { year };
    (year as i32, month as u32, day as u32)
}

pub fn encode_u32s(dst: &mut [u8], values: &[u32]) {
    for (i, value) in values.iter().enumerate() {
        store_u32(&mut dst[i * 4..], *value);
    }
}

pub fn decode_u32s(src: &[u8], out: &mut [u32]) {
    for (i, slot) in out.iter_mut().enumerate() {
        let b = i * 4;
        *slot = load_u32(&src[b..]);
    }
}

fn check_native_endian(raw: &[u8]) -> Result<()> {
    let stamp = &raw[CUBESTOR_OFF_ENDIAN..CUBESTOR_OFF_ENDIAN + 4];
    if stamp == CUBESTOR_ENDIAN_MARK.to_ne_bytes() {
        Ok(())
    } else {
        Err(
            Error::eio("cubestor image byte order does not match this host")
                .with_code(crate::ErrorCode::VolumeCorrupt),
        )
    }
}

pub fn header_store(raw: &mut [u8; CUBESTOR_HEADER_SIZE], info: &CubestorInfo) {
    // A field added here also goes into `stored_info_lines`.
    raw.fill(0);
    raw[CUBESTOR_OFF_ENDIAN..CUBESTOR_OFF_ENDIAN + 4]
        .copy_from_slice(&CUBESTOR_ENDIAN_MARK.to_ne_bytes());
    raw[CUBESTOR_OFF_MAGIC..CUBESTOR_OFF_MAGIC + 8].copy_from_slice(CUBESTOR_MAGIC);
    store_u32(&mut raw[CUBESTOR_OFF_VERSION..], info.version);
    store_u32(&mut raw[CUBESTOR_OFF_BLOCK_SIZE..], info.block_size);
    store_u64(&mut raw[CUBESTOR_OFF_VIRTUAL_SIZE..], info.virtual_size);
    store_u32(&mut raw[CUBESTOR_OFF_CHUNK_BLOCKS..], info.chunk_blocks);
    store_u32(&mut raw[CUBESTOR_OFF_CHUNK_COUNT..], info.chunk_count);
    store_u32(&mut raw[CUBESTOR_OFF_RESERVED..], 0);
    store_u64(&mut raw[CUBESTOR_OFF_FLAGS..], info.global_flags);
    store_u32(&mut raw[CUBESTOR_OFF_HEADER_SIZE..], info.header_size);
    store_u32(
        &mut raw[CUBESTOR_OFF_JOURNAL_SIZE..],
        info.journal_size as u32,
    );
    store_u64(
        &mut raw[CUBESTOR_OFF_COMPAT_FEATURES..],
        info.compat_features,
    );
    store_u64(
        &mut raw[CUBESTOR_OFF_INCOMPAT_FEATURES..],
        info.incompat_features & CUBESTOR_KNOWN_INCOMPAT_FEATURES,
    );
    store_u64(&mut raw[CUBESTOR_OFF_LAST_SYNC_TIME..], info.last_sync_time);
    store_u32(&mut raw[CUBESTOR_OFF_PRIORITY..], info.priority);
    store_u64(
        &mut raw[CUBESTOR_OFF_GLOBAL_META_OFFSET..],
        info.global_meta_offset,
    );
    store_u64(
        &mut raw[CUBESTOR_OFF_GLOBAL_META_BYTES..],
        info.global_meta_bytes,
    );
    store_u64(
        &mut raw[CUBESTOR_OFF_CHUNK_META_OFFSET..],
        info.chunk_meta_offset,
    );
    store_u64(
        &mut raw[CUBESTOR_OFF_CHUNK_META_BYTES..],
        info.chunk_meta_bytes,
    );
    store_u64(
        &mut raw[CUBESTOR_OFF_LOCAL_HEADER_OFFSET..],
        info.local_header_begin,
    );
    info.cache_template().patch_global(raw);
}

/// Change one global flag bit and leave every other bit in that word alone.
pub fn set_global_flag(raw: &mut [u8], bit: u64, enabled: bool) {
    let mut flags = load_u64(&raw[CUBESTOR_OFF_FLAGS..]);
    if enabled {
        flags |= bit;
    } else {
        flags &= !bit;
    }
    store_u64(&mut raw[CUBESTOR_OFF_FLAGS..], flags);
}

/// Write one host-endian field without touching the rest of the page.
pub fn patch_u32(raw: &mut [u8], off: usize, value: u32) {
    store_u32(&mut raw[off..], value);
}

/// Write one host-endian 64-bit field without touching the rest of the page.
pub fn patch_u64(raw: &mut [u8], off: usize, value: u64) {
    store_u64(&mut raw[off..], value);
}

fn store_cache_preferences(raw: &mut [u8; CUBESTOR_HEADER_SIZE], info: &CubestorInfo) {
    store_u32(
        &mut raw[CUBESTOR_LOCAL_OFF_CACHE_POLICY..],
        info.local_cache_policy,
    );
    store_u32(
        &mut raw[CUBESTOR_LOCAL_OFF_WRITEBEHIND_THRESHOLD..],
        info.local_cache_writebehind_threshold,
    );
}

pub fn local_header_store(raw: &mut [u8; CUBESTOR_HEADER_SIZE], info: &CubestorInfo) {
    // A field added here also goes into `stored_info_lines`.
    raw.fill(0);
    store_u32(&mut raw[CUBESTOR_LOCAL_OFF_VERSION..], info.version);
    store_u32(
        &mut raw[CUBESTOR_LOCAL_OFF_HEADER_SIZE..],
        CUBESTOR_HEADER_SIZE as u32,
    );
    store_u32(&mut raw[CUBESTOR_LOCAL_OFF_SYNC_STATE..], info.sync_state);
    store_u64(&mut raw[CUBESTOR_LOCAL_OFF_FLAGS..], info.local_flags);
    store_u32(
        &mut raw[CUBESTOR_LOCAL_OFF_ALLOC_LOADED..],
        info.alloc_loaded_pages,
    );
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_COMPAT..],
        info.local_compat_features,
    );
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_INCOMPAT..],
        info.local_incompat_features & CUBESTOR_KNOWN_LOCAL_INCOMPAT_FEATURES,
    );
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME..],
        info.last_dev_write_time,
    );
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_META_WRITE_TIME..],
        info.last_meta_write_time,
    );
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_COPYUP_TIME..],
        info.last_copyup_time,
    );
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_CLONE_TIME..],
        info.local_clone_time,
    );
    store_cache_preferences(raw, info);
    raw[CUBESTOR_LOCAL_OFF_NAME..CUBESTOR_LOCAL_OFF_NAME + CUBESTOR_UUID_SIZE]
        .copy_from_slice(&info.name);
    raw[CUBESTOR_LOCAL_OFF_BASE_NAME..CUBESTOR_LOCAL_OFF_BASE_NAME + CUBESTOR_UUID_SIZE]
        .copy_from_slice(&info.base_name);
    raw[CUBESTOR_LOCAL_OFF_UUID..CUBESTOR_LOCAL_OFF_UUID + CUBESTOR_ID_HASH_LEN]
        .copy_from_slice(&info.uuid);
    raw[CUBESTOR_LOCAL_OFF_BASE_UUID..CUBESTOR_LOCAL_OFF_BASE_UUID + CUBESTOR_ID_HASH_LEN]
        .copy_from_slice(&info.base_uuid);
}

/// Rewrite the known local-header fields and keep every other byte.
pub fn local_header_update(raw: &mut [u8; CUBESTOR_HEADER_SIZE], info: &CubestorInfo) {
    let existing_version = load_u32(&raw[CUBESTOR_LOCAL_OFF_VERSION..]);
    let version = if existing_version >= CUBESTOR_MIN_VERSION {
        existing_version
    } else {
        info.version
    };
    store_u32(&mut raw[CUBESTOR_LOCAL_OFF_VERSION..], version);
    // A larger on-disk span is a tail this version does not define. Keep it.
    // A zero page, or any other unsupported value, is a new header of 4096.
    let existing = load_u32(&raw[CUBESTOR_LOCAL_OFF_HEADER_SIZE..]);
    let header_size = if header_span_supported(existing) {
        existing
    } else {
        CUBESTOR_HEADER_SIZE as u32
    };
    store_u32(&mut raw[CUBESTOR_LOCAL_OFF_HEADER_SIZE..], header_size);
    store_u32(&mut raw[CUBESTOR_LOCAL_OFF_SYNC_STATE..], info.sync_state);
    let flags = load_u64(&raw[CUBESTOR_LOCAL_OFF_FLAGS..]);
    // A stale snapshot may set WRITE_ERROR_SEEN but must never clear it.
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_FLAGS..],
        (flags & !CUBESTOR_LOCAL_FLAG_MASK)
            | (info.local_flags & (CUBESTOR_LOCAL_FLAG_MASK | CUBESTOR_L_F_WRITE_ERROR_SEEN)),
    );
    store_u32(
        &mut raw[CUBESTOR_LOCAL_OFF_ALLOC_LOADED..],
        info.alloc_loaded_pages,
    );
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_COMPAT..],
        info.local_compat_features,
    );
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_INCOMPAT..],
        info.local_incompat_features & CUBESTOR_KNOWN_LOCAL_INCOMPAT_FEATURES,
    );
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME..],
        info.last_dev_write_time,
    );
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_META_WRITE_TIME..],
        info.last_meta_write_time,
    );
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_COPYUP_TIME..],
        info.last_copyup_time,
    );
    store_u64(
        &mut raw[CUBESTOR_LOCAL_OFF_CLONE_TIME..],
        info.local_clone_time,
    );
    store_cache_preferences(raw, info);
    raw[CUBESTOR_LOCAL_OFF_NAME..CUBESTOR_LOCAL_OFF_NAME + CUBESTOR_UUID_SIZE]
        .copy_from_slice(&info.name);
    raw[CUBESTOR_LOCAL_OFF_BASE_NAME..CUBESTOR_LOCAL_OFF_BASE_NAME + CUBESTOR_UUID_SIZE]
        .copy_from_slice(&info.base_name);
    raw[CUBESTOR_LOCAL_OFF_UUID..CUBESTOR_LOCAL_OFF_UUID + CUBESTOR_ID_HASH_LEN]
        .copy_from_slice(&info.uuid);
    raw[CUBESTOR_LOCAL_OFF_BASE_UUID..CUBESTOR_LOCAL_OFF_BASE_UUID + CUBESTOR_ID_HASH_LEN]
        .copy_from_slice(&info.base_uuid);
}

fn corrupt_error(msg: impl Into<String>) -> Error {
    Error::eio(msg).with_code(crate::ErrorCode::VolumeCorrupt)
}

/// Multi-byte fields use the host byte order. Bytes this version does not
/// define stay unchanged and are not interpreted.
pub fn header_load(raw: &[u8; CUBESTOR_HEADER_SIZE]) -> Result<CubestorInfo> {
    check_native_endian(raw)?;
    if &raw[CUBESTOR_OFF_MAGIC..CUBESTOR_OFF_MAGIC + 8] != CUBESTOR_MAGIC {
        return Err(corrupt_error("not a cubestor image"));
    }
    let header_size = load_u32(&raw[CUBESTOR_OFF_HEADER_SIZE..]);
    if !header_span_supported(header_size) {
        return Err(Error::enotsup("unsupported cubestor header size"));
    }

    let version = load_u32(&raw[CUBESTOR_OFF_VERSION..]);
    let block_size = load_u32(&raw[CUBESTOR_OFF_BLOCK_SIZE..]);
    let virtual_size = load_u64(&raw[CUBESTOR_OFF_VIRTUAL_SIZE..]);
    let chunk_blocks = load_u32(&raw[CUBESTOR_OFF_CHUNK_BLOCKS..]);
    let chunk_count = load_u32(&raw[CUBESTOR_OFF_CHUNK_COUNT..]);
    let global_flags = load_u64(&raw[CUBESTOR_OFF_FLAGS..]);
    let compat_features = load_u64(&raw[CUBESTOR_OFF_COMPAT_FEATURES..]);
    let incompat_features = load_u64(&raw[CUBESTOR_OFF_INCOMPAT_FEATURES..]);

    // Older than the fields this program can read. A higher version stays
    // readable when every incompat bit is one this program knows.
    if version < CUBESTOR_MIN_VERSION {
        return Err(Error::enotsup("unsupported cubestor version"));
    }
    if incompat_features & !CUBESTOR_KNOWN_INCOMPAT_FEATURES != 0 {
        return Err(Error::enotsup("unsupported cubestor incompatible feature"));
    }
    if !valid_block_size(block_size) {
        return Err(corrupt_error("unsupported block size"));
    }
    let journal_size = load_u32(&raw[CUBESTOR_OFF_JOURNAL_SIZE..]) as u64;
    if journal_size == 0 && (global_flags & CUBESTOR_G_F_JOURNAL) != 0 {
        return Err(corrupt_error(
            "journal flag is set without reserved journal space",
        ));
    }
    let chunk_meta_offset = load_u64(&raw[CUBESTOR_OFF_CHUNK_META_OFFSET..]);
    let chunk_meta_bytes = load_u64(&raw[CUBESTOR_OFF_CHUNK_META_BYTES..]);
    let local_header_at = load_u64(&raw[CUBESTOR_OFF_LOCAL_HEADER_OFFSET..]);
    let global_meta_offset = load_u64(&raw[CUBESTOR_OFF_GLOBAL_META_OFFSET..]);
    let global_meta_bytes = load_u64(&raw[CUBESTOR_OFF_GLOBAL_META_BYTES..]);
    if (global_meta_offset == 0) != (global_meta_bytes == 0)
        || global_meta_offset % CUBESTOR_METADATA_ALIGNMENT != 0
        || global_meta_bytes % CUBESTOR_METADATA_ALIGNMENT != 0
    {
        return Err(corrupt_error("invalid global metadata alignment"));
    }
    if chunk_blocks == 0
        || chunk_blocks > CUBESTOR_MAX_INDEX
        || chunk_count == 0
        || local_header_at < CUBESTOR_HEADER_SIZE as u64
        || local_header_at % CUBESTOR_METADATA_ALIGNMENT != 0
        || chunk_meta_offset % data_alignment(block_size) != 0
        || chunk_meta_bytes % data_alignment(block_size) != 0
    {
        return Err(corrupt_error("invalid chunk layout"));
    }
    let local_prefix_end = local_header_at
        .checked_add(CUBESTOR_HEADER_SIZE as u64)
        .and_then(|v| v.checked_add(journal_size))
        .ok_or_else(|| corrupt_error("local metadata overflows"))?;
    if global_meta_bytes > 0 {
        let global_meta_end = global_meta_offset
            .checked_add(global_meta_bytes)
            .ok_or_else(|| corrupt_error("global metadata range overflows"))?;
        if global_meta_offset < local_prefix_end {
            return Err(corrupt_error("global metadata overlaps header or journal"));
        }
        if global_meta_end > chunk_meta_offset {
            return Err(corrupt_error(
                "global metadata extends past the chunk metadata",
            ));
        }
    }
    let virtual_entries = virtual_size / u64::from(block_size);
    let capacity = u64::from(chunk_blocks)
        .checked_mul(u64::from(chunk_count))
        .ok_or_else(|| corrupt_error("chunk capacity overflows"))?;
    if virtual_entries > capacity {
        return Err(corrupt_error("virtual size exceeds chunk capacity"));
    }
    let alignment = data_alignment(block_size);
    let alloc_end = align4096(
        chunk_meta_offset
            .checked_add(map_bytes(chunk_blocks))
            .ok_or_else(|| corrupt_error("chunk metadata overflows"))?,
    );
    let delta_begin = alloc_end
        .checked_add(bitmap_bytes(chunk_blocks))
        .map(align4096)
        .ok_or_else(|| corrupt_error("chunk metadata overflows"))?;
    let delta_end = delta_begin
        .checked_add(bitmap_bytes(chunk_blocks))
        .map(align4096)
        .ok_or_else(|| corrupt_error("chunk metadata overflows"))?;
    let meta_tail = if (global_flags & CUBESTOR_G_F_DATA_VERIFY) != 0 {
        let crc_begin = chunk_crc_begin(chunk_meta_offset, chunk_blocks, block_size);
        if crc_begin != delta_end {
            return Err(corrupt_error("chunk CRC region is misaligned"));
        }
        crc_begin
            .checked_add(crc_bytes(chunk_blocks))
            .map(align4096)
            .ok_or_else(|| corrupt_error("chunk metadata overflows"))?
    } else {
        delta_end
    };
    let min_chunk_meta =
        round_up_multiple(meta_tail, alignment).map_err(|e| corrupt_error(e.message))?;
    // This version needs 4096 bytes for the local header it knows how to read.
    // A larger on-disk header still has to leave the chunk meta at or after
    // that prefix. Extra bytes inside `chunk_meta_bytes` are the same kind of
    // tail: map and bitmaps stay at the start, and data follows the stored size.
    let expected_local_info_end =
        round_up_multiple(local_prefix_end, alignment).map_err(|e| corrupt_error(e.message))?;
    let required_chunk_meta = min_chunk_meta
        .checked_sub(chunk_meta_offset)
        .ok_or_else(|| corrupt_error("chunk offsets do not match the stored layout"))?;
    if chunk_meta_offset < expected_local_info_end
        || chunk_meta_bytes < required_chunk_meta
        || chunk_data_bytes(chunk_blocks, block_size) % alignment != 0
    {
        return Err(corrupt_error(
            "chunk offsets do not match the stored layout",
        ));
    }
    let nentries = chunk_blocks;
    let data_begin = chunk_data_begin(
        chunk_meta_offset,
        chunk_meta_bytes,
        chunk_blocks,
        block_size,
        0,
    );
    let bitmap_begin = chunk_delta_bitmap_begin(chunk_meta_offset, chunk_blocks, block_size);
    let alloc_begin = chunk_alloc_bitmap_begin(chunk_meta_offset, chunk_blocks, block_size);

    Ok(CubestorInfo {
        version,
        block_size,
        virtual_size,
        data_begin,
        bitmap_begin,
        alloc_bitmap_begin: alloc_begin,
        local_header_begin: local_header_at,
        chunk_blocks,
        chunk_count,
        chunk_meta_offset,
        chunk_meta_bytes,
        global_meta_offset,
        global_meta_bytes,
        block_count: chunk_blocks,
        name: [0u8; CUBESTOR_UUID_SIZE],
        base_name: [0u8; CUBESTOR_UUID_SIZE],
        uuid: [0u8; CUBESTOR_ID_HASH_LEN],
        base_uuid: [0u8; CUBESTOR_ID_HASH_LEN],
        priority: load_u32(&raw[CUBESTOR_OFF_PRIORITY..]),
        global_flags,
        local_flags: 0,
        generation: 0,
        header_size,
        compat_features,
        incompat_features,
        local_compat_features: 0,
        local_incompat_features: 0,
        journal_size,
        last_sync_time: load_u64(&raw[CUBESTOR_OFF_LAST_SYNC_TIME..]),
        last_dev_write_time: 0,
        last_meta_write_time: 0,
        last_copyup_time: 0,
        local_clone_time: 0,
        global_cache_policy: load_u32(&raw[CUBESTOR_OFF_CACHE_POLICY..]),
        global_cache_writebehind_threshold: load_u32(&raw[CUBESTOR_OFF_WRITEBEHIND_THRESHOLD..]),
        local_cache_policy: 0,
        local_cache_writebehind_threshold: 0,
        sync_state: CUBESTOR_SYNC_UNSYNCED,
        local_header_present: false,
        alloc_loaded_pages: 0,
        nentries,
    })
}

pub(crate) fn validate_local_header_layout(
    info: &CubestorInfo,
    raw: &[u8; CUBESTOR_HEADER_SIZE],
) -> Result<()> {
    if !local_header_written(raw) {
        return Err(corrupt_error("not a cubestor local header"));
    }
    let header_size = load_u32(&raw[CUBESTOR_LOCAL_OFF_HEADER_SIZE..]);
    if !header_span_supported(header_size) {
        return Err(Error::enotsup("unsupported cubestor local header size"));
    }
    let local_end = info
        .local_header_begin
        .checked_add(u64::from(header_size))
        .and_then(|end| end.checked_add(info.journal_size))
        .ok_or_else(|| corrupt_error("local header extends past the chunk metadata"))?;
    if local_end > info.chunk_meta_offset {
        return Err(corrupt_error(
            "local header extends past the chunk metadata",
        ));
    }
    if info.global_meta_bytes > 0 && local_end > info.global_meta_offset {
        return Err(corrupt_error(
            "local header extends past the global metadata",
        ));
    }
    let version = load_u32(&raw[CUBESTOR_LOCAL_OFF_VERSION..]);
    if version < CUBESTOR_MIN_VERSION {
        return Err(Error::enotsup("unsupported cubestor local header version"));
    }
    Ok(())
}

/// Preserve raw preferences, including codes unknown to this binary.
pub(crate) fn load_cache_preferences(info: &mut CubestorInfo, raw: &[u8; CUBESTOR_HEADER_SIZE]) {
    info.local_cache_policy = load_u32(&raw[CUBESTOR_LOCAL_OFF_CACHE_POLICY..]);
    info.local_cache_writebehind_threshold =
        load_u32(&raw[CUBESTOR_LOCAL_OFF_WRITEBEHIND_THRESHOLD..]);
}

pub fn apply_local_header(info: &mut CubestorInfo, raw: &[u8; CUBESTOR_HEADER_SIZE]) -> Result<()> {
    validate_local_header_layout(info, raw)?;
    let local_compat = load_u64(&raw[CUBESTOR_LOCAL_OFF_COMPAT..]);
    let local_incompat = load_u64(&raw[CUBESTOR_LOCAL_OFF_INCOMPAT..]);
    if local_incompat & !CUBESTOR_KNOWN_LOCAL_INCOMPAT_FEATURES != 0 {
        return Err(Error::enotsup(
            "unsupported cubestor local incompatible feature",
        ));
    }
    let sync_state = load_u32(&raw[CUBESTOR_LOCAL_OFF_SYNC_STATE..]);
    let local_flags = load_u64(&raw[CUBESTOR_LOCAL_OFF_FLAGS..]);
    let alloc_loaded_pages = load_u32(&raw[CUBESTOR_LOCAL_OFF_ALLOC_LOADED..]);
    let alloc_pages = alloc_page_count(info.nentries, info.block_size)
        .saturating_mul(info.chunk_count.max(1) as usize);
    if alloc_loaded_pages as usize > alloc_pages {
        return Err(corrupt_error(
            "loaded allocation page count exceeds the bitmap",
        ));
    }
    let mut name = [0u8; CUBESTOR_UUID_SIZE];
    let mut base_name = [0u8; CUBESTOR_UUID_SIZE];
    let mut uuid = [0u8; CUBESTOR_ID_HASH_LEN];
    let mut base_uuid = [0u8; CUBESTOR_ID_HASH_LEN];
    name.copy_from_slice(
        &raw[CUBESTOR_LOCAL_OFF_NAME..CUBESTOR_LOCAL_OFF_NAME + CUBESTOR_UUID_SIZE],
    );
    base_name.copy_from_slice(
        &raw[CUBESTOR_LOCAL_OFF_BASE_NAME..CUBESTOR_LOCAL_OFF_BASE_NAME + CUBESTOR_UUID_SIZE],
    );
    uuid.copy_from_slice(
        &raw[CUBESTOR_LOCAL_OFF_UUID..CUBESTOR_LOCAL_OFF_UUID + CUBESTOR_ID_HASH_LEN],
    );
    base_uuid.copy_from_slice(
        &raw[CUBESTOR_LOCAL_OFF_BASE_UUID..CUBESTOR_LOCAL_OFF_BASE_UUID + CUBESTOR_ID_HASH_LEN],
    );
    name[CUBESTOR_UUID_SIZE - 1] = 0;
    base_name[CUBESTOR_UUID_SIZE - 1] = 0;
    info.name = name;
    info.base_name = base_name;
    info.uuid = uuid;
    info.base_uuid = base_uuid;
    info.local_flags = local_flags;
    info.local_compat_features = local_compat;
    info.local_incompat_features = local_incompat;
    info.last_dev_write_time = load_u64(&raw[CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME..]);
    info.last_meta_write_time = load_u64(&raw[CUBESTOR_LOCAL_OFF_META_WRITE_TIME..]);
    info.last_copyup_time = load_u64(&raw[CUBESTOR_LOCAL_OFF_COPYUP_TIME..]);
    info.local_clone_time = load_u64(&raw[CUBESTOR_LOCAL_OFF_CLONE_TIME..]);
    load_cache_preferences(info, raw);
    info.alloc_loaded_pages = alloc_loaded_pages;
    info.sync_state = sync_state;
    info.local_header_present = true;
    Ok(())
}

fn overlay_pair_mismatch_inner(
    local: &CubestorInfo,
    shared: &CubestorInfo,
    check_size: bool,
) -> Option<&'static str> {
    let checks = [
        ("version", local.version == shared.version),
        ("header_size", local.header_size == shared.header_size),
        ("block_size", local.block_size == shared.block_size),
        (
            "virtual_size",
            !check_size || local.virtual_size == shared.virtual_size,
        ),
        ("chunk_blocks", local.chunk_blocks == shared.chunk_blocks),
        (
            "chunk_count",
            !check_size || local.chunk_count == shared.chunk_count,
        ),
        (
            "chunk_meta_offset",
            local.chunk_meta_offset == shared.chunk_meta_offset,
        ),
        (
            "chunk_meta_bytes",
            local.chunk_meta_bytes == shared.chunk_meta_bytes,
        ),
        (
            "local_header_begin",
            local.local_header_begin == shared.local_header_begin,
        ),
        ("journal_size", local.journal_size == shared.journal_size),
        (
            "journal_enabled",
            (local.global_flags & CUBESTOR_G_F_JOURNAL)
                == (shared.global_flags & CUBESTOR_G_F_JOURNAL),
        ),
        ("data_verify", local.data_verify() == shared.data_verify()),
        (
            "compat_features",
            (local.compat_features & CUBESTOR_KNOWN_COMPAT_FEATURES)
                == (shared.compat_features & CUBESTOR_KNOWN_COMPAT_FEATURES),
        ),
        (
            "incompat_features",
            local.incompat_features == shared.incompat_features,
        ),
        (
            "global_meta_offset",
            local.global_meta_offset == shared.global_meta_offset,
        ),
        (
            "global_meta_bytes",
            local.global_meta_bytes == shared.global_meta_bytes,
        ),
        // Derived geometry fields checked after canonical on-disk fields so
        // real header mismatches report the canonical field name while still
        // catching hand-constructed `CubestorInfo` structs.
        ("data_begin", local.data_begin == shared.data_begin),
        ("bitmap_begin", local.bitmap_begin == shared.bitmap_begin),
        (
            "alloc_bitmap_begin",
            local.alloc_bitmap_begin == shared.alloc_bitmap_begin,
        ),
        ("block_count", local.block_count == shared.block_count),
        ("entry_count", local.nentries == shared.nentries),
    ];
    for (field, matches) in checks {
        if !matches {
            return Some(field);
        }
    }
    None
}

/// Return the first structural or known-feature metadata field that differs
/// between a local overlay image and its shared baseline, or `None` when the
/// pair matches.
///
/// `CUBESTOR_G_F_FULL`, unknown `compat_features`, and unknown `global_flags`
/// bits are ignored here so a prepared local layer remains usable alongside a
/// shared baseline carrying forward-compatible metadata written by a newer
/// binary.
pub fn overlay_pair_mismatch(local: &CubestorInfo, shared: &CubestorInfo) -> Option<&'static str> {
    overlay_pair_mismatch_inner(local, shared, true)
}

/// Like [`overlay_pair_mismatch`], but ignores `virtual_size` and `chunk_count`
/// so offline resize can distinguish an interrupted resize from structural or
/// feature metadata corruption.
pub fn overlay_pair_structural_mismatch(
    local: &CubestorInfo,
    shared: &CubestorInfo,
) -> Option<&'static str> {
    overlay_pair_mismatch_inner(local, shared, false)
}

/// Decode both header pages. Only a complete zero page denotes a shared image.
pub fn load_image_bytes(file: &[u8]) -> Result<CubestorInfo> {
    if file.len() < CUBESTOR_HEADER_SIZE {
        return Err(corrupt_error(
            "cubestor image is shorter than the global header",
        ));
    }
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    raw.copy_from_slice(&file[..CUBESTOR_HEADER_SIZE]);
    let mut info = header_load(&raw)?;
    let local = usize::try_from(info.local_header_begin)
        .ok()
        .and_then(|off| file.get(off..))
        .and_then(|tail| tail.first_chunk::<CUBESTOR_HEADER_SIZE>())
        .ok_or_else(|| corrupt_error("read local header: short image"))?;
    if local_header_written(local) {
        apply_local_header(&mut info, local)?;
    }
    Ok(info)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn crc32c_zero_page_is_stable_and_nonzero() {
        let a = crc32c_zero_page(4096);
        let b = crc32c(&[0u8; 4096]);
        assert_eq!(a, b);
        assert_ne!(a, 0);
    }

    #[test]
    fn data_verify_extends_chunk_meta_with_crc_table() {
        let size = 1024u64 * CUBESTOR_BLOCK_SIZE as u64;
        let plain = CubestorInfo::with_journal(size, "vol", "", CUBESTOR_BLOCK_SIZE, 0).unwrap();
        let verify =
            CubestorInfo::with_journal_verify(size, "vol", "", CUBESTOR_BLOCK_SIZE, 0, true)
                .unwrap();
        assert!(!plain.data_verify());
        assert!(verify.data_verify());
        // Small volumes may keep the same chunk_meta_bytes when CRC fits in the
        // existing data-alignment padding after the delta bitmap.
        let crc_begin = chunk_crc_begin(
            verify.chunk_meta_offset,
            verify.chunk_blocks,
            verify.block_size,
        );
        assert!(crc_begin >= plain.bitmap_begin);
        assert!(
            crc_begin + crc_bytes(verify.chunk_blocks)
                <= verify.chunk_meta_offset + verify.chunk_meta_bytes
        );
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        verify.store(&mut raw);
        let loaded = header_load(&raw).unwrap();
        assert!(loaded.data_verify());
        assert_eq!(loaded.chunk_meta_bytes, verify.chunk_meta_bytes);

        // A larger capacity that cannot hide CRC in the old padding must grow.
        let big = 8u64 * 1024 * 1024 * 1024;
        let plain_big = CubestorInfo::with_journal(big, "big", "", CUBESTOR_BLOCK_SIZE, 0).unwrap();
        let verify_big =
            CubestorInfo::with_journal_verify(big, "big", "", CUBESTOR_BLOCK_SIZE, 0, true)
                .unwrap();
        assert!(verify_big.chunk_meta_bytes > plain_big.chunk_meta_bytes);
    }

    #[test]
    fn layout_inserts_alloc_bitmap_before_the_delta_bitmap() {
        let nentries = 1024u32;
        let info =
            CubestorInfo::new_empty((nentries as u64) * CUBESTOR_BLOCK_SIZE as u64, "vol", "")
                .unwrap();
        assert_eq!(info.alloc_bitmap_begin, 69632);
        assert_eq!(info.local_header_begin, 4096);
        assert_eq!(info.bitmap_begin, 73728);
        assert_eq!(info.chunk_meta_offset, 65536);
        assert_eq!(info.chunk_meta_bytes, 65536);
        assert_eq!(info.data_begin, 131072);
        assert!(info.alloc_bitmap_begin > CUBESTOR_HEADER_SIZE as u64);
        assert!(info.bitmap_begin > info.alloc_bitmap_begin);
        assert!(info.data_begin > info.bitmap_begin);
        assert_eq!(info.alloc_bitmap_begin % CUBESTOR_METADATA_ALIGNMENT, 0);
        assert_eq!(info.local_header_begin % CUBESTOR_METADATA_ALIGNMENT, 0);
        assert_eq!(info.bitmap_begin % CUBESTOR_METADATA_ALIGNMENT, 0);
        assert_eq!(info.data_begin % CUBESTOR_DATA_ALIGNMENT, 0);
    }

    #[test]
    fn layout_uses_the_volume_block_size() {
        let info = CubestorInfo::with_block_size(16384, "vol", "", 8192).unwrap();
        assert_eq!(info.block_size, 8192);
        assert_eq!(info.nentries, 128);
        assert_eq!(info.alloc_bitmap_begin, 69632);
        assert_eq!(info.local_header_begin, 4096);
        assert_eq!(info.bitmap_begin, 73728);
        assert_eq!(info.data_begin, 131072);
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        let loaded = header_load(&raw).unwrap();
        assert_eq!(loaded.block_size, 8192);
        assert_eq!(loaded.data_begin, info.data_begin);
    }

    #[test]
    fn layout_uses_block_size_when_larger_than_data_alignment() {
        let info = CubestorInfo::with_block_size(2 * 1024 * 1024, "vol", "", 1024 * 1024).unwrap();
        assert_eq!(info.data_begin % (1024 * 1024), 0);
        assert_eq!(info.data_begin % CUBESTOR_DATA_ALIGNMENT, 0);
    }

    #[test]
    fn layout_uses_128k_data_alignment() {
        let info = CubestorInfo::with_block_size(4 * 1024 * 1024, "vol", "", 128 * 1024).unwrap();
        let alignment = 128 * 1024;
        assert_eq!(data_alignment(info.block_size), alignment);
        assert_eq!(info.chunk_meta_offset % alignment, 0);
        assert_eq!(info.chunk_meta_bytes % alignment, 0);
        assert_eq!(info.data_begin % alignment, 0);
    }

    #[test]
    fn layout_rejects_unrepresentable_virtual_size() {
        let size = (CUBESTOR_MAX_INDEX as u64 + 1) * CUBESTOR_BLOCK_SIZE as u64;
        let info = CubestorInfo::new_empty(size, "vol", "").unwrap();
        assert!(info.chunk_count > 1);
        assert!(info.chunk_blocks <= CUBESTOR_MAX_INDEX);
    }

    #[test]
    fn multi_chunk_geometry_keeps_all_regions_aligned() {
        let size = (CUBESTOR_MAX_INDEX as u64 + 1) * CUBESTOR_BLOCK_SIZE as u64;
        let info = CubestorInfo::new_empty(size, "vol", "").unwrap();
        let alignment = data_alignment(info.block_size);
        assert!(info.chunk_count > 1);
        assert_eq!(info.chunk_meta_offset % alignment, 0);
        assert_eq!(info.chunk_meta_bytes % alignment, 0);
        for chunk in 0..info.chunk_count {
            let meta = chunk_meta_begin(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                chunk,
            );
            let data = chunk_data_begin(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                chunk,
            );
            assert_eq!(meta % CUBESTOR_METADATA_ALIGNMENT, 0);
            assert_eq!(data % alignment, 0);
            assert_eq!(
                chunk_data_bytes(info.chunk_blocks, info.block_size) % alignment,
                0
            );
        }
    }

    #[test]
    fn grown_layout_preserves_existing_chunk_offsets() {
        let old = CubestorInfo::new_empty(1024 * 1024, "vol", "").unwrap();
        assert_eq!(old.chunk_count, 1);
        let next = old.grown_to(old.virtual_size + 1024 * 1024).unwrap();
        assert_eq!(next.chunk_count, 2);
        assert_eq!(next.chunk_meta_offset, old.chunk_meta_offset);
        assert_eq!(next.chunk_meta_bytes, old.chunk_meta_bytes);
        assert_eq!(next.chunk_blocks, old.chunk_blocks);
        assert_eq!(next.data_begin, old.data_begin);
        assert!(next.virtual_size > old.virtual_size);
        let chunk1 = chunk_meta_begin(
            next.chunk_meta_offset,
            next.chunk_meta_bytes,
            next.chunk_blocks,
            next.block_size,
            1,
        );
        assert_eq!(
            chunk1,
            old.chunk_meta_offset
                + old.chunk_meta_bytes
                + chunk_data_bytes(old.chunk_blocks, old.block_size)
        );
        assert_eq!(chunk1 % data_alignment(old.block_size), 0);
    }

    #[test]
    fn grown_to_stays_in_one_chunk_until_capacity_is_exceeded() {
        let old = CubestorInfo::new_empty(512 * 1024, "vol", "").unwrap();
        assert_eq!(old.chunk_count, 1);
        let same = old.grown_to(768 * 1024).unwrap();
        assert_eq!(same.chunk_count, 1);
        assert_eq!(same.chunk_blocks, old.chunk_blocks);
        assert_eq!(same.data_begin, old.data_begin);
        let split = old.grown_to(1024 * 1024 + 4096).unwrap();
        assert_eq!(split.chunk_count, 2);
        assert_eq!(split.chunk_blocks, old.chunk_blocks);
        assert_eq!(split.chunk_meta_offset, old.chunk_meta_offset);
    }

    #[test]
    fn grown_to_rejects_shrink_and_misaligned_size() {
        let info = CubestorInfo::new_empty(1024 * 1024, "vol", "").unwrap();
        assert!(info.grown_to(info.virtual_size).is_err());
        assert!(info.grown_to(info.virtual_size - 4096).is_err());
        assert!(info.grown_to(info.virtual_size + 100).is_err());
        assert!(info.grown_to(info.virtual_size + 4096).is_ok());
    }

    #[test]
    fn every_region_start_and_span_is_4k_aligned() {
        fn assert_span(start: u64, end: u64) {
            assert!(end >= start);
            assert_eq!(start % CUBESTOR_METADATA_ALIGNMENT, 0, "start {start}");
            assert_eq!(
                (end - start) % CUBESTOR_METADATA_ALIGNMENT,
                0,
                "span {start}..{end}"
            );
        }

        let mut cases = vec![
            (512 * 1024, 512u32),
            (1024 * 1024, 4096),
            (8 * 1024 * 1024, 8192),
            (8 * 1024 * 1024, 128 * 1024),
            (16 * 1024 * 1024, 1024 * 1024),
            (8 * 1024 * 1024 * 1024 * 1024, 4096),
        ];
        cases.push((
            (CUBESTOR_MAX_INDEX as u64 + 1) * CUBESTOR_BLOCK_SIZE as u64,
            CUBESTOR_BLOCK_SIZE,
        ));
        for (virtual_size, block_size) in cases {
            let info = CubestorInfo::with_block_size(virtual_size, "vol", "", block_size).unwrap();
            let alignment = data_alignment(block_size);
            assert_eq!(info.chunk_meta_offset % alignment, 0);
            assert_eq!(info.chunk_meta_bytes % alignment, 0);
            assert_span(0, CUBESTOR_HEADER_SIZE as u64);
            assert_span(
                info.local_header_begin,
                info.local_header_begin + CUBESTOR_HEADER_SIZE as u64,
            );
            let chunks = info.chunk_count.min(2);
            for chunk in 0..chunks {
                let meta = chunk_meta_begin(
                    info.chunk_meta_offset,
                    info.chunk_meta_bytes,
                    info.chunk_blocks,
                    info.block_size,
                    chunk,
                );
                let alloc = chunk_alloc_bitmap_begin(meta, info.chunk_blocks, info.block_size);
                let delta = chunk_delta_bitmap_begin(meta, info.chunk_blocks, info.block_size);
                let delta_end = align4096(delta + bitmap_bytes(info.chunk_blocks));
                let data = chunk_data_begin(
                    info.chunk_meta_offset,
                    info.chunk_meta_bytes,
                    info.chunk_blocks,
                    info.block_size,
                    chunk,
                );
                assert_span(meta, alloc);
                assert_span(alloc, delta);
                assert_span(delta, delta_end);
                assert_eq!(data, meta + info.chunk_meta_bytes);
                assert_eq!(data % alignment, 0);
                assert_eq!(
                    chunk_data_bytes(info.chunk_blocks, info.block_size) % alignment,
                    0
                );
                assert_span(
                    data,
                    data + chunk_data_bytes(info.chunk_blocks, info.block_size),
                );
            }
        }
    }

    #[test]
    fn id_hash_roundtrips_in_the_header() {
        let mut info = CubestorInfo::new_empty(CUBESTOR_BLOCK_SIZE as u64, "vol", "base").unwrap();
        info.uuid = [1u8, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16];
        info.base_uuid = [16u8, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1];
        info.priority = 7;
        info.compat_features = 0x1;
        info.local_compat_features = 0x4;
        info.alloc_loaded_pages = 1;
        assert_ne!(info.uuid, [0u8; CUBESTOR_ID_HASH_LEN]);
        assert_ne!(info.uuid, info.base_uuid);
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        info.store_local(&mut local);
        let mut loaded = header_load(&raw).unwrap();
        apply_local_header(&mut loaded, &local).unwrap();
        assert_eq!(loaded.uuid, info.uuid);
        assert_eq!(loaded.base_uuid, info.base_uuid);
        assert_eq!(loaded.priority, 7);
        assert_eq!(load_u32(&local[CUBESTOR_LOCAL_OFF_ALLOC_LOADED..]), 1);
        assert_eq!(loaded.alloc_loaded_pages, 1);
        assert_eq!(loaded.compat_features, 0x1);
        assert_eq!(loaded.incompat_features, 0);
        assert_eq!(loaded.local_compat_features, 0x4);
        assert_eq!(loaded.local_incompat_features, 0);
        assert_eq!(loaded.name_str(), "vol");
        assert_eq!(loaded.base_name_str(), "base");
        assert_eq!(
            format_uuid(&loaded.uuid),
            "01020304-0506-0708-090a-0b0c0d0e0f10"
        );
    }

    #[test]
    fn new_volume_uuid_sets_version_and_variant() {
        let uuid = new_volume_uuid().unwrap();
        assert_ne!(uuid, [0u8; CUBESTOR_ID_HASH_LEN]);
        assert_eq!(uuid[6] & 0xf0, 0x40);
        assert_eq!(uuid[8] & 0xc0, 0x80);
        let text = format_uuid(&uuid);
        assert_eq!(text.len(), 36);
        assert_eq!(text.as_bytes()[14], b'4');
        assert!(matches!(text.as_bytes()[19], b'8' | b'9' | b'a' | b'b'));
    }

    #[test]
    fn byte_order_mark_must_match_the_host() {
        let info = CubestorInfo::new_empty(CUBESTOR_BLOCK_SIZE as u64, "vol", "").unwrap();
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        assert_eq!(
            &raw[CUBESTOR_OFF_ENDIAN..CUBESTOR_OFF_ENDIAN + 4],
            &CUBESTOR_ENDIAN_MARK.to_ne_bytes()
        );
        let loaded = header_load(&raw).unwrap();
        assert_eq!(loaded.virtual_size, info.virtual_size);
        raw[CUBESTOR_OFF_ENDIAN] ^= 0xff;
        assert!(header_load(&raw).is_err());
    }

    #[test]
    fn map_words_use_host_byte_order() {
        let values = [1u32, 0x8000_0001, CUBESTOR_ZERO];
        let mut raw = [0u8; 12];
        encode_u32s(&mut raw, &values);
        assert_eq!(&raw[..4], &1u32.to_ne_bytes());
        let mut out = [0u32; 3];
        decode_u32s(&raw, &mut out);
        assert_eq!(out, values);
    }

    #[test]
    fn unknown_incompatible_feature_is_rejected() {
        let info = CubestorInfo::new_empty(CUBESTOR_BLOCK_SIZE as u64, "vol", "").unwrap();
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        store_u64(&mut raw[CUBESTOR_OFF_INCOMPAT_FEATURES..], 1u64 << 40);
        assert!(header_load(&raw).is_err());

        info.store(&mut raw);
        let mut loaded = header_load(&raw).unwrap();
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store_local(&mut local);
        store_u64(&mut local[CUBESTOR_LOCAL_OFF_COMPAT..], 1u64 << 41);
        assert!(apply_local_header(&mut loaded, &local).is_ok());
        assert_eq!(loaded.compat_features, 0);
        assert_eq!(loaded.local_compat_features, 1u64 << 41);

        store_u64(
            &mut local[CUBESTOR_LOCAL_OFF_INCOMPAT..],
            CUBESTOR_L_INCOMPAT_BLOCK_REMAP,
        );
        assert!(apply_local_header(&mut loaded, &local).is_ok());
        assert!(loaded.block_remap());
        assert_eq!(
            loaded.local_incompat_features,
            CUBESTOR_L_INCOMPAT_BLOCK_REMAP
        );
        let mut updated = [0u8; CUBESTOR_HEADER_SIZE];
        loaded.store_local(&mut updated);
        let mut reloaded = header_load(&raw).unwrap();
        apply_local_header(&mut reloaded, &updated).unwrap();
        assert!(reloaded.block_remap());

        store_u64(&mut local[CUBESTOR_LOCAL_OFF_INCOMPAT..], 1u64 << 42);
        assert!(apply_local_header(&mut loaded, &local).is_err());
        assert_eq!(loaded.incompat_features, 0);
    }

    #[test]
    fn journal_reservation_moves_data_begin_and_stays_aligned() {
        let block = CUBESTOR_BLOCK_SIZE;
        let virtual_size = 1024 * block as u64;
        let (_, plain) = layout_with_journal(virtual_size, block, 0).unwrap();
        let (_, inside_gap) = layout_with_journal(virtual_size, block, 4096).unwrap();
        assert_eq!(inside_gap, plain);
        assert_eq!(plain % CUBESTOR_DATA_ALIGNMENT, 0);

        let journal = 64 * 1024;
        let info = CubestorInfo::with_journal(virtual_size, "vol", "", block, journal).unwrap();
        let (_, reserved) = layout_with_journal(virtual_size, block, journal).unwrap();
        assert!(reserved > plain);
        assert_eq!(info.data_begin, reserved);
        assert_eq!(info.data_begin % CUBESTOR_DATA_ALIGNMENT, 0);
        assert_eq!(info.journal_size, journal);
        assert_eq!(info.global_flags, CUBESTOR_G_F_JOURNAL);
        assert_eq!(info.local_flags, 0);
        assert!(layout_with_journal(virtual_size, block, 1000).is_err());
        assert!(layout_with_journal(virtual_size, block, 1 << 32).is_err());

        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        info.store_local(&mut local);
        assert_eq!(CUBESTOR_OFF_JOURNAL_SIZE, CUBESTOR_OFF_HEADER_SIZE + 4);
        assert_eq!(CUBESTOR_OFF_COMPAT_FEATURES, CUBESTOR_OFF_JOURNAL_SIZE + 4);
        assert_eq!(CUBESTOR_OFF_MAGIC % 8, 0);
        assert_eq!(CUBESTOR_OFF_RESERVED + 4, CUBESTOR_OFF_MAGIC);
        assert_eq!(CUBESTOR_OFF_FLAGS, 40);
        assert_eq!(CUBESTOR_OFF_PRIORITY + 4, CUBESTOR_OFF_GLOBAL_META_OFFSET);
        assert_eq!(CUBESTOR_LOCAL_OFF_VERSION, 0);
        assert_eq!(CUBESTOR_LOCAL_OFF_HEADER_SIZE, 4);
        assert_eq!(
            CUBESTOR_OFF_LOCAL_HEADER_BEGIN,
            CUBESTOR_OFF_GLOBAL_META_OFFSET + 32
        );
        assert_eq!(CUBESTOR_OFF_LOCAL_HEADER_BEGIN, 116);
        assert_eq!(load_u32(&raw[CUBESTOR_OFF_JOURNAL_SIZE..]), journal as u32);
        let mut loaded = header_load(&raw).unwrap();
        assert_eq!(loaded.data_begin, reserved);
        assert_eq!(loaded.journal_size, journal);
        assert_eq!(
            loaded.global_flags & CUBESTOR_G_F_JOURNAL,
            CUBESTOR_G_F_JOURNAL
        );
        store_u32(&mut raw[CUBESTOR_OFF_JOURNAL_SIZE..], 0);
        assert!(header_load(&raw).is_err());
        info.store(&mut raw);
        apply_local_header(&mut loaded, &local).unwrap();
        assert_eq!(loaded.journal_size, journal);
        assert_eq!(loaded.local_flags, 0);

        store_u32(&mut raw[CUBESTOR_OFF_JOURNAL_SIZE..], (journal * 2) as u32);
        assert!(header_load(&raw).is_err());

        assert_eq!(loaded.chunk_meta_offset, info.chunk_meta_offset);
        assert_eq!(loaded.chunk_meta_bytes, info.chunk_meta_bytes);
    }

    #[test]
    fn stored_local_header_begin_moves_the_local_page_and_keeps_old_images() {
        let info = CubestorInfo::new_empty(1024 * CUBESTOR_BLOCK_SIZE as u64, "vol", "").unwrap();
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        let formula = info.local_header_begin;
        assert_eq!(load_u64(&raw[CUBESTOR_OFF_LOCAL_HEADER_BEGIN..]), formula);
        let loaded = header_load(&raw).unwrap();
        assert_eq!(loaded.local_header_begin, formula);
        assert_eq!(loaded.chunk_meta_offset, info.chunk_meta_offset);
        assert_eq!(loaded.chunk_meta_bytes, info.chunk_meta_bytes);

        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store_local(&mut local);
        local[700] = 0xab;
        store_u64(
            &mut local[CUBESTOR_LOCAL_OFF_FLAGS..],
            CUBESTOR_L_F_FOLLOW | (1u64 << 40),
        );
        let mut updated = info.clone();
        updated.local_flags = CUBESTOR_L_F_DELTA;
        updated.sync_state = CUBESTOR_SYNC_SYNCED;
        local_header_update(&mut local, &updated);
        assert_eq!(local[700], 0xab);
        assert_eq!(
            load_u64(&local[CUBESTOR_LOCAL_OFF_FLAGS..]),
            CUBESTOR_L_F_DELTA | (1u64 << 40)
        );
        assert_eq!(
            load_u32(&local[CUBESTOR_LOCAL_OFF_SYNC_STATE..]),
            CUBESTOR_SYNC_SYNCED
        );
    }

    #[test]
    fn local_header_update_latches_internal_write_error_and_preserves_unknown_flags() {
        assert_eq!(CUBESTOR_L_F_WRITE_ERROR_SEEN, 0x20);
        assert_eq!(
            CUBESTOR_USER_LOCAL_FLAG_MASK & CUBESTOR_L_F_WRITE_ERROR_SEEN,
            0
        );
        let mut info = CubestorInfo::new_empty(4096, "vol", "").unwrap();
        let unknown = 1u64 << 40;
        info.local_flags = unknown | CUBESTOR_L_F_FOLLOW;
        let mut raw = [0; CUBESTOR_HEADER_SIZE];
        info.store_local(&mut raw);

        info.local_flags = CUBESTOR_L_F_WRITE_ERROR_SEEN;
        local_header_update(&mut raw, &info);
        assert_eq!(
            load_u64(&raw[CUBESTOR_LOCAL_OFF_FLAGS..]),
            unknown | CUBESTOR_L_F_WRITE_ERROR_SEEN
        );
        info.local_flags = CUBESTOR_L_F_READONLY;
        local_header_update(&mut raw, &info);
        apply_local_header(&mut info, &raw).unwrap();
        assert_eq!(
            info.local_flags,
            unknown | CUBESTOR_L_F_WRITE_ERROR_SEEN | CUBESTOR_L_F_READONLY
        );
    }

    #[test]
    fn larger_header_span_is_read_and_left_intact() {
        let info = CubestorInfo::new_empty(1024 * CUBESTOR_BLOCK_SIZE as u64, "vol", "").unwrap();
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        raw[200] = 0x5a;
        store_u32(&mut raw[CUBESTOR_OFF_HEADER_SIZE..], 8192);
        let loaded = header_load(&raw).unwrap();
        assert_eq!(loaded.header_size, 8192);
        assert_eq!(loaded.virtual_size, info.virtual_size);
        assert_eq!(loaded.local_header_begin, info.local_header_begin);
        assert_eq!(raw[200], 0x5a);

        store_u32(&mut raw[CUBESTOR_OFF_HEADER_SIZE..], 2048);
        assert!(header_load(&raw).is_err());
        store_u32(&mut raw[CUBESTOR_OFF_HEADER_SIZE..], 8192 + 4);
        assert!(header_load(&raw).is_err());

        store_u32(&mut raw[CUBESTOR_OFF_HEADER_SIZE..], 4096);
        let mut loaded = header_load(&raw).unwrap();
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store_local(&mut local);
        local[700] = 0xab;
        store_u32(&mut local[CUBESTOR_LOCAL_OFF_HEADER_SIZE..], 8192);
        apply_local_header(&mut loaded, &local).unwrap();
        let mut updated = info.clone();
        updated.sync_state = CUBESTOR_SYNC_SYNCED;
        local_header_update(&mut local, &updated);
        assert_eq!(load_u32(&local[CUBESTOR_LOCAL_OFF_HEADER_SIZE..]), 8192);
        assert_eq!(local[700], 0xab);
        assert_eq!(
            load_u32(&local[CUBESTOR_LOCAL_OFF_SYNC_STATE..]),
            CUBESTOR_SYNC_SYNCED
        );

        store_u32(&mut local[CUBESTOR_LOCAL_OFF_HEADER_SIZE..], 100);
        assert!(apply_local_header(&mut loaded, &local).is_err());
        store_u32(
            &mut local[CUBESTOR_LOCAL_OFF_HEADER_SIZE..],
            (info.chunk_meta_offset as u32).saturating_add(4096),
        );
        assert!(apply_local_header(&mut loaded, &local).is_err());
    }

    #[test]
    fn larger_chunk_meta_reservation_still_opens() {
        let info = CubestorInfo::new_empty(1024 * CUBESTOR_BLOCK_SIZE as u64, "vol", "").unwrap();
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        let extra = data_alignment(info.block_size);
        store_u64(
            &mut raw[CUBESTOR_OFF_CHUNK_META_BYTES..],
            info.chunk_meta_bytes + extra,
        );
        let loaded = header_load(&raw).unwrap();
        assert_eq!(loaded.chunk_meta_bytes, info.chunk_meta_bytes + extra);
        assert_eq!(loaded.data_begin, info.data_begin + extra);

        store_u64(&mut raw[CUBESTOR_OFF_CHUNK_META_BYTES..], 0);
        assert!(header_load(&raw).is_err());
    }

    #[test]
    fn newer_version_and_unknown_sync_state_stay_readable() {
        let info = CubestorInfo::new_empty(1024 * CUBESTOR_BLOCK_SIZE as u64, "vol", "").unwrap();
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        store_u32(&mut raw[CUBESTOR_OFF_VERSION..], 0);
        assert!(header_load(&raw).is_err());
        store_u32(&mut raw[CUBESTOR_OFF_VERSION..], 2);
        let mut loaded = header_load(&raw).unwrap();
        assert_eq!(loaded.version, 2);
        assert_eq!(loaded.virtual_size, info.virtual_size);

        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store_local(&mut local);
        store_u32(&mut local[CUBESTOR_LOCAL_OFF_VERSION..], 3);
        store_u32(&mut local[CUBESTOR_LOCAL_OFF_SYNC_STATE..], 7);
        apply_local_header(&mut loaded, &local).unwrap();
        assert_eq!(loaded.sync_state, 7);
        let mut updated = info.clone();
        updated.sync_state = 7;
        local_header_update(&mut local, &updated);
        assert_eq!(load_u32(&local[CUBESTOR_LOCAL_OFF_VERSION..]), 3);
        assert_eq!(load_u32(&local[CUBESTOR_LOCAL_OFF_SYNC_STATE..]), 7);
    }

    #[test]
    fn writearound_requires_whole_direct_io_blocks() {
        let cache = LocalCacheOptions {
            policy: Some(LocalCachePolicy::WriteAround as u32),
            ..Default::default()
        };
        for block_size in [0, 512, 2048, 6144] {
            assert_eq!(
                cache.validate_block_size(block_size, 0).unwrap_err().errno,
                libc::EINVAL
            );
        }
        for block_size in [4096, 8192] {
            cache.validate_block_size(block_size, 0).unwrap();
        }
    }

    #[test]
    fn global_cache_template_uses_reserved_words_and_does_not_imply_a_local_header() {
        let mut info = CubestorInfo::new_empty(4096, "vol", "").unwrap();
        let mut legacy = [0; CUBESTOR_HEADER_SIZE];
        info.store(&mut legacy);
        assert_eq!(&legacy[124..132], &[0; 8]);
        let old = header_load(&legacy).unwrap();
        assert_eq!(old.global_cache_policy, 0);
        assert_eq!(old.global_cache_writebehind_threshold, 0);
        for (policy, threshold) in [(2, 4096), (0x102, u32::MAX)] {
            let template = CacheTemplate { policy, threshold };
            template.initialize_volume(&mut info);
            let mut global = [0; CUBESTOR_HEADER_SIZE];
            info.store(&mut global);
            assert_eq!(load_u32(&global[124..]), policy);
            assert_eq!(load_u32(&global[128..]), threshold);
            assert_eq!(&global[..124], &legacy[..124]);
            assert_eq!(&global[132..], &legacy[132..]);
            let mut loaded = header_load(&global).unwrap();
            assert_eq!(loaded.cache_template(), template);
            assert!(!loaded.local_header_present);
            assert_eq!(loaded.local_cache_policy, 0);
            assert_eq!(loaded.local_cache_writebehind_threshold, 0);
            LocalCacheOptions::default()
                .resolve(&loaded)
                .initialize_local(&mut loaded);
            assert_eq!(loaded.local_cache_policy, policy);
            assert_eq!(loaded.local_cache_writebehind_threshold, threshold);
        }
    }

    #[test]
    fn local_cache_fields_preserve_unknown_values_without_changing_the_template() {
        let mut info = CubestorInfo::new_empty(4096, "vol", "").unwrap();
        info.global_cache_policy = 2;
        info.global_cache_writebehind_threshold = 65536;
        let mut global = [0; CUBESTOR_HEADER_SIZE];
        let mut local = [0; CUBESTOR_HEADER_SIZE];
        info.store(&mut global);
        info.store_local(&mut local);
        let legacy = local;
        assert_eq!(&legacy[620..628], &[0; 8]);
        let mut loaded = header_load(&global).unwrap();
        for (policy, threshold) in [(1, 0), (2, 8192), (3, 4096), (0x102, u32::MAX)] {
            info.local_cache_policy = policy;
            info.local_cache_writebehind_threshold = threshold;
            info.store_local(&mut local);
            assert_eq!(&local[..620], &legacy[..620]);
            assert_eq!(load_u32(&local[620..]), policy);
            assert_eq!(load_u32(&local[624..]), threshold);
            assert_eq!(&local[628..], &legacy[628..]);
            let mut unchanged = [0; CUBESTOR_HEADER_SIZE];
            info.store(&mut unchanged);
            assert_eq!(unchanged, global);
            apply_local_header(&mut loaded, &local).unwrap();
            assert_eq!(loaded.cache_template(), info.cache_template());
            assert_eq!(loaded.local_cache_policy, policy);
            assert_eq!(loaded.local_cache_writebehind_threshold, threshold);
            let mut updated = legacy;
            local_header_update(&mut updated, &loaded);
            assert_eq!(updated, local);
        }
        apply_local_header(&mut loaded, &legacy).unwrap();
        assert_eq!(loaded.local_cache_policy, 0);
        assert_eq!(loaded.local_cache_writebehind_threshold, 0);
    }

    #[test]
    fn volume_times_round_trip_and_format_as_utc() {
        assert_eq!(format_unix_time(0), "never");
        assert_eq!(format_unix_time(86_400), "1970-01-02 00:00:00 UTC");

        let mut info = CubestorInfo::new_empty(CUBESTOR_BLOCK_SIZE as u64, "vol", "").unwrap();
        info.last_sync_time = 86_400;
        info.last_dev_write_time = 86_401;
        info.last_meta_write_time = 86_402;
        info.last_copyup_time = 86_403;
        info.local_clone_time = 86_404;
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        info.store_local(&mut local);
        let mut loaded = header_load(&raw).unwrap();
        assert_eq!(loaded.last_sync_time, 86_400);
        assert_eq!(loaded.last_dev_write_time, 0);
        apply_local_header(&mut loaded, &local).unwrap();
        assert_eq!(loaded.last_dev_write_time, 86_401);
        assert_eq!(loaded.last_meta_write_time, 86_402);
        assert_eq!(loaded.last_copyup_time, 86_403);
        assert_eq!(loaded.local_clone_time, 86_404);
        assert_eq!(loaded.local_flags & CUBESTOR_L_F_FALLBACK, 0);
        info.global_flags |= CUBESTOR_G_F_FULL;
        info.local_flags |= CUBESTOR_L_F_FALLBACK;
        info.store(&mut raw);
        info.store_local(&mut local);
        loaded = header_load(&raw).unwrap();
        assert_eq!(loaded.global_flags & CUBESTOR_G_F_FULL, CUBESTOR_G_F_FULL);
        assert_eq!(loaded.local_flags & CUBESTOR_L_F_FALLBACK, 0);
        apply_local_header(&mut loaded, &local).unwrap();
        assert_eq!(
            loaded.local_flags & CUBESTOR_L_F_FALLBACK,
            CUBESTOR_L_F_FALLBACK
        );
        assert_eq!(
            format_unix_time(loaded.local_clone_time),
            "1970-01-02 00:00:04 UTC"
        );
    }

    #[test]
    fn stored_info_lines_cover_header_fields() {
        let mut info =
            CubestorInfo::with_journal(8192, "vol", "base", CUBESTOR_BLOCK_SIZE, 8192).unwrap();
        info.global_flags = CUBESTOR_G_F_FULL;
        info.local_flags = CUBESTOR_L_F_FOLLOW
            | CUBESTOR_L_F_DELTA
            | CUBESTOR_L_F_FALLBACK
            | CUBESTOR_L_F_RECLAIMABLE
            | CUBESTOR_L_F_READONLY
            | CUBESTOR_L_F_WRITE_ERROR_SEEN;
        info.local_header_present = true;
        info.sync_state = CUBESTOR_SYNC_SYNCED;
        info.priority = 7;
        info.alloc_loaded_pages = 3;
        info.compat_features = 4;
        info.local_compat_features = 5;
        info.local_incompat_features = CUBESTOR_L_INCOMPAT_BLOCK_REMAP;
        info.last_sync_time = 86_400;
        let lines = stored_info_lines(&info);
        let keys: Vec<_> = lines.iter().map(|(key, _)| *key).collect();
        assert_eq!(keys, STORED_INFO_KEYS);
        let value = |key| {
            lines
                .iter()
                .find(|(name, _)| *name == key)
                .unwrap()
                .1
                .as_str()
        };
        assert_eq!(value("global_flags"), "full");
        assert_eq!(
            value("local_flags"),
            "follow delta fallback reclaimable readonly write_error_seen"
        );
        assert_eq!(
            value("flags"),
            "full follow delta fallback reclaimable readonly write_error_seen"
        );
        assert_eq!(value("local_header"), "present");
        assert_eq!(value("sync_state"), "synced");
        assert_eq!(value("journal_size"), "8192");
        assert_eq!(value("alloc_loaded_pages"), "3");
        assert_eq!(value("name"), "vol");
        assert_eq!(value("base_name"), "base");
        assert_eq!(value("compat_features"), "4");
        assert_eq!(value("local_compat_features"), "5");
        assert_eq!(value("local_incompat_features"), "block-remap");
        assert_eq!(value("last_sync_time"), "1970-01-02 00:00:00 UTC");

        info.local_header_present = false;
        info.global_flags = 0;
        info.local_flags = 0;
        info.local_incompat_features = 0;
        info.sync_state = CUBESTOR_SYNC_UNSYNCED;
        info.last_sync_time = 0;
        let lines = stored_info_lines(&info);
        let value = |key| {
            lines
                .iter()
                .find(|(name, _)| *name == key)
                .unwrap()
                .1
                .as_str()
        };
        assert_eq!(value("local_header"), "absent");
        assert_eq!(value("flags"), "0");
        assert_eq!(value("global_flags"), "0");
        assert_eq!(value("local_flags"), "0");
        assert_eq!(value("local_incompat_features"), "0");
        assert_eq!(value("sync_state"), "unsynced");
        assert_eq!(value("last_sync_time"), "never");
    }

    #[test]
    fn unknown_global_and_local_flags_round_trip_and_display_in_info() {
        let mut info = CubestorInfo::new_empty(CUBESTOR_BLOCK_SIZE as u64, "vol", "").unwrap();
        let unknown_global = 1u64 << 40;
        let unknown_local = 1u64 << 41;
        info.global_flags = CUBESTOR_G_F_FULL | unknown_global;
        info.local_flags = CUBESTOR_L_F_DELTA | unknown_local;

        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        info.store_local(&mut local);

        let mut loaded = header_load(&raw).unwrap();
        assert_eq!(loaded.global_flags, CUBESTOR_G_F_FULL | unknown_global);
        apply_local_header(&mut loaded, &local).unwrap();
        assert_eq!(loaded.local_flags, CUBESTOR_L_F_DELTA | unknown_local);

        // Re-storing must keep unknown bits intact instead of masking them off.
        let mut raw2 = [0u8; CUBESTOR_HEADER_SIZE];
        let mut local2 = [0u8; CUBESTOR_HEADER_SIZE];
        loaded.store(&mut raw2);
        loaded.store_local(&mut local2);
        assert_eq!(
            load_u64(&raw2[CUBESTOR_OFF_FLAGS..]),
            CUBESTOR_G_F_FULL | unknown_global
        );
        assert_eq!(
            load_u64(&local2[CUBESTOR_LOCAL_OFF_FLAGS..]),
            CUBESTOR_L_F_DELTA | unknown_local
        );

        let lines = stored_info_lines(&loaded);
        let value = |key| {
            lines
                .iter()
                .find(|(name, _)| *name == key)
                .unwrap()
                .1
                .as_str()
        };
        assert_eq!(value("global_flags"), "full 0x10000000000");
        assert_eq!(value("local_flags"), "delta 0x20000000000");
        assert_eq!(value("flags"), "full 0x10000000000 delta 0x20000000000");
    }

    #[test]
    fn global_meta_bounds_and_local_header_offset_are_validated() {
        let info = CubestorInfo::new_empty(1024 * CUBESTOR_BLOCK_SIZE as u64, "vol", "").unwrap();
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);

        // local_header_begin == 0 overlaps global header and must be rejected.
        store_u64(&mut raw[CUBESTOR_OFF_LOCAL_HEADER_OFFSET..], 0);
        assert!(header_load(&raw).is_err());

        // Valid global_meta inside [8192, chunk_meta_offset (65536)).
        info.store(&mut raw);
        store_u64(&mut raw[CUBESTOR_OFF_GLOBAL_META_OFFSET..], 8192);
        store_u64(&mut raw[CUBESTOR_OFF_GLOBAL_META_BYTES..], 16384);
        let mut loaded = header_load(&raw).unwrap();
        assert_eq!(loaded.global_meta_offset, 8192);
        assert_eq!(loaded.global_meta_bytes, 16384);

        // Local header with larger header_size overlapping global_meta must be rejected.
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store_local(&mut local);
        apply_local_header(&mut loaded, &local).unwrap();
        store_u32(&mut local[CUBESTOR_LOCAL_OFF_HEADER_SIZE..], 8192);
        assert!(apply_local_header(&mut loaded, &local).is_err());

        // Overlapping local header (offset 4096).
        info.store(&mut raw);
        store_u64(&mut raw[CUBESTOR_OFF_GLOBAL_META_OFFSET..], 4096);
        store_u64(&mut raw[CUBESTOR_OFF_GLOBAL_META_BYTES..], 4096);
        assert!(header_load(&raw).is_err());

        // Extending past chunk_meta_offset.
        info.store(&mut raw);
        store_u64(&mut raw[CUBESTOR_OFF_GLOBAL_META_OFFSET..], 8192);
        store_u64(
            &mut raw[CUBESTOR_OFF_GLOBAL_META_BYTES..],
            info.chunk_meta_offset - 8192 + 4096,
        );
        assert!(header_load(&raw).is_err());

        // u64 overflow in global_meta_offset + global_meta_bytes.
        info.store(&mut raw);
        store_u64(&mut raw[CUBESTOR_OFF_GLOBAL_META_OFFSET..], u64::MAX - 4095);
        store_u64(&mut raw[CUBESTOR_OFF_GLOBAL_META_BYTES..], 8192);
        assert!(header_load(&raw).is_err());

        // Overlapping reserved journal space.
        let jinfo =
            CubestorInfo::with_journal(1024 * CUBESTOR_BLOCK_SIZE as u64, "vol", "", 4096, 8192)
                .unwrap();
        jinfo.store(&mut raw);
        store_u64(&mut raw[CUBESTOR_OFF_GLOBAL_META_OFFSET..], 8192);
        store_u64(&mut raw[CUBESTOR_OFF_GLOBAL_META_BYTES..], 4096);
        assert!(header_load(&raw).is_err());
        store_u64(&mut raw[CUBESTOR_OFF_GLOBAL_META_OFFSET..], 16384);
        store_u64(&mut raw[CUBESTOR_OFF_GLOBAL_META_BYTES..], 4096);
        assert!(header_load(&raw).is_ok());
    }

    #[test]
    fn overlay_pair_mismatch_catches_all_layout_and_feature_differences() {
        let base =
            CubestorInfo::with_journal_verify(1024 * 4096, "vol", "", 4096, 0, false).unwrap();
        let mut shared = base.clone();
        shared.global_flags |= CUBESTOR_G_F_FULL;
        // FULL is the only global flag allowed to differ between local and shared.
        assert_eq!(overlay_pair_mismatch(&base, &shared), None);

        // Small 4 MiB volume: DATA_VERIFY fits inside the same 64 KiB chunk_meta_bytes,
        // so layout offsets alone would not catch the mismatch without checking data_verify.
        let verify_base =
            CubestorInfo::with_journal_verify(1024 * 4096, "vol", "", 4096, 0, true).unwrap();
        assert_eq!(verify_base.chunk_meta_bytes, base.chunk_meta_bytes);
        assert_eq!(
            overlay_pair_mismatch(&base, &verify_base),
            Some("data_verify")
        );

        // Unknown compat_features and unknown global_flags bits are ignored for
        // forward compatibility with newer peers.
        let mut compat_diff = shared.clone();
        compat_diff.compat_features = 1u64 << 40;
        assert_eq!(overlay_pair_mismatch(&base, &compat_diff), None);

        let mut flag_diff = shared.clone();
        flag_diff.global_flags |= 1u64 << 40;
        assert_eq!(overlay_pair_mismatch(&base, &flag_diff), None);

        let mut incompat_diff = shared.clone();
        incompat_diff.incompat_features = 0x1;
        assert_eq!(
            overlay_pair_mismatch(&base, &incompat_diff),
            Some("incompat_features")
        );

        let mut gm_off_diff = shared.clone();
        gm_off_diff.global_meta_offset = 8192;
        gm_off_diff.global_meta_bytes = 4096;
        assert_eq!(
            overlay_pair_mismatch(&base, &gm_off_diff),
            Some("global_meta_offset")
        );

        let mut gm_len_diff = gm_off_diff.clone();
        gm_len_diff.global_meta_bytes = 8192;
        assert_eq!(
            overlay_pair_mismatch(&gm_off_diff, &gm_len_diff),
            Some("global_meta_bytes")
        );
    }

    #[test]
    fn overlay_pair_structural_mismatch_ignores_size_fields_only() {
        let base =
            CubestorInfo::with_journal_verify(1024 * 4096, "vol", "", 4096, 0, true).unwrap();
        let mut grown = base.grown_to(3 * 1024 * 4096).unwrap();
        grown.global_flags |= CUBESTOR_G_F_FULL;

        assert_eq!(overlay_pair_mismatch(&base, &grown), Some("virtual_size"));
        assert_eq!(overlay_pair_structural_mismatch(&base, &grown), None);

        let mut chunk_only = base.clone();
        chunk_only.chunk_count += 1;
        assert_eq!(
            overlay_pair_mismatch(&base, &chunk_only),
            Some("chunk_count")
        );
        assert_eq!(overlay_pair_structural_mismatch(&base, &chunk_only), None);

        let mut verify_diff = grown.clone();
        verify_diff.global_flags &= !CUBESTOR_G_F_DATA_VERIFY;
        assert_eq!(
            overlay_pair_structural_mismatch(&base, &verify_diff),
            Some("data_verify")
        );

        let mut incompat_diff = grown.clone();
        incompat_diff.incompat_features = 0x1;
        assert_eq!(
            overlay_pair_structural_mismatch(&base, &incompat_diff),
            Some("incompat_features")
        );
    }
}
