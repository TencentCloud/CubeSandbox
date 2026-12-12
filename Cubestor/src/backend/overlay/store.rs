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

//! Core `cubestor` volume cache, `RwLock`-parallel page I/O, `follow`
//! optimization, delta bitmap tracking, and crash-consistent flush ordering.

use crate::observe;
use std::collections::HashMap;
use std::ffi::CStr;
use std::io;
use std::os::fd::{AsRawFd, OwnedFd, RawFd};
use std::sync::atomic::{AtomicBool, AtomicU32, AtomicU64, AtomicU8, AtomicUsize, Ordering};
use std::sync::{Arc, Condvar, Mutex, MutexGuard, OnceLock, RwLock};

use crate::core::{Error, Extent, IoFlags, Result, Session, SessionInfo};
use crate::ratelimit::{RequestBudget, RwLimit, StorageRateLimit};

use super::format::{
    alloc_page_count, alloc_page_for_block, bitmap_bytes, chunk_alloc_bitmap_begin,
    chunk_crc_begin, chunk_data_begin, chunk_delta_bitmap_begin, chunk_map_begin, chunk_meta_begin,
    chunk_stride, crc32c, crc32c_zero_page, crc_bytes, cubestor_block, cubestor_is_block,
    decode_u32s, header_load, load_crc32c, map_bytes, name_str, page_count, shared_fallback_active,
    store_crc32c, unix_time, valid_export_name, volume_image_len, CubestorInfo, CUBESTOR_ABSENT,
    CUBESTOR_FROM_SHARED, CUBESTOR_G_F_DATA_VERIFY, CUBESTOR_G_F_FULL, CUBESTOR_G_F_JOURNAL,
    CUBESTOR_HEADER_SIZE, CUBESTOR_ID_HASH_LEN, CUBESTOR_LOCAL_FLAG_MASK,
    CUBESTOR_LOCAL_OFF_ALLOC_LOADED, CUBESTOR_LOCAL_OFF_COPYUP_TIME,
    CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME, CUBESTOR_LOCAL_OFF_FLAGS,
    CUBESTOR_LOCAL_OFF_META_WRITE_TIME, CUBESTOR_LOCAL_OFF_SYNC_STATE, CUBESTOR_L_F_DELTA,
    CUBESTOR_L_F_FALLBACK, CUBESTOR_L_F_FOLLOW, CUBESTOR_OFF_FLAGS, CUBESTOR_SYNC_SYNCED,
    CUBESTOR_SYNC_UNSYNCED, CUBESTOR_UUID_SIZE, CUBESTOR_ZERO, EXTENT_HOLE, EXTENT_ZERO,
};
use super::shared::{
    read_volume_header, volume_read, volume_sync, volume_write, SharedStore, SharedVolume,
};
use crate::io_util::{
    fdatasync_fd, fstat_fd, ftruncate_fd, lock_file_ex, lock_unpoison, openat_fd, pread_block,
    pread_blocks, pread_full, pread_full_direct, punch_hole_or_zero_direct,
    pwrite_blocks_direct, pwrite_full, pwrite_full_direct, read_header, read_header_direct,
    read_unpoison, write_unpoison, DIRECT_IO_ALIGNMENT,
};

const PAGE_LOCKS: usize = 1024;
/// Maximum aligned pages coalesced under one page-lock batch during writes and
/// shared-to-local cache fills (`256 KiB` at 4 KiB blocks; must stay `< PAGE_LOCKS`).
const MAX_BATCH_PAGES: usize = 64;
/// Default process-wide memory cap for cached shared-layer metadata pages
/// (`shared_map` and `shared_crc`). Local metadata is read directly through
/// `MAP_SHARED` mappings and does not count against this budget.
pub const DEFAULT_SHARED_META_CACHE_BYTES: usize = 256 * 1024 * 1024;
/// Load shared metadata misses in contiguous chunks instead of single 4 KiB
/// pages to avoid repeated remote hops on FUSE or gRPC backends.
const SHARED_MAP_CHUNK_BYTES: usize = 256 * 1024;
const SHARED_META_SHARDS: usize = 64;
const META_KIND_SHARED_MAP: u8 = 0;
const META_KIND_SHARED_CRC: u8 = 1;

#[repr(u8)]
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum VerifyPolicy {
    #[default]
    Off = 0,
    Warn = 1,
    Error = 2,
    Abort = 3,
    Fence = 4,
}

impl VerifyPolicy {
    fn from_u8(value: u8) -> Self {
        match value {
            1 => Self::Warn,
            2 => Self::Error,
            3 => Self::Abort,
            4 => Self::Fence,
            _ => Self::Off,
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
struct SharedMetaKey {
    vol_id: u64,
    kind: u8,
    chunk: u32,
    page: u32,
}

impl SharedMetaKey {
    #[inline]
    fn shard_index(&self) -> usize {
        let mut h = self
            .vol_id
            .wrapping_mul(0x9E37_79B9_7F4A_7C15)
            .wrapping_add(((self.chunk as u64) << 32) | (self.page as u64))
            .wrapping_add((self.kind as u64).wrapping_mul(0x517C_C1B7_2722_0A95));
        h ^= h >> 30;
        h = h.wrapping_mul(0xBF58_476D_1CE4_E5B9);
        h ^= h >> 27;
        (h as usize) & (SHARED_META_SHARDS - 1)
    }
}

enum MetaPageData {
    /// Every entry on this page is `0` (`CUBESTOR_ABSENT` for maps, or zero CRC).
    /// Avoids allocating a 4 KiB heap buffer for sparse holes.
    AllZero(usize),
    Dense(Box<[u32]>),
}

struct CachedMetaPage {
    key: SharedMetaKey,
    data: MetaPageData,
    bytes: usize,
    accessed: AtomicBool,
}

#[derive(Default)]
struct MetaShard {
    index: HashMap<SharedMetaKey, usize>,
    entries: Vec<CachedMetaPage>,
    hand: usize,
}

impl MetaShard {
    fn evict_one(&mut self) -> usize {
        if self.entries.is_empty() {
            return 0;
        }
        let len = self.entries.len();
        if self.hand >= len {
            self.hand = 0;
        }
        // Clock scan: at most two passes guarantee an unaccessed victim.
        for _ in 0..(len * 2) {
            let idx = self.hand;
            if self.entries[idx].accessed.swap(false, Ordering::Relaxed) {
                self.hand = if idx + 1 == len { 0 } else { idx + 1 };
                continue;
            }
            let removed = self.entries.swap_remove(idx);
            self.index.remove(&removed.key);
            if idx < self.entries.len() {
                let moved_key = self.entries[idx].key;
                self.index.insert(moved_key, idx);
            }
            if !self.entries.is_empty() && self.hand >= self.entries.len() {
                self.hand = 0;
            }
            return removed.bytes;
        }
        0
    }

    fn remove_volume(&mut self, vol_id: u64) -> usize {
        let mut freed = 0usize;
        let mut i = 0usize;
        while i < self.entries.len() {
            if self.entries[i].key.vol_id == vol_id {
                let removed = self.entries.swap_remove(i);
                self.index.remove(&removed.key);
                freed += removed.bytes;
                if i < self.entries.len() {
                    let moved_key = self.entries[i].key;
                    self.index.insert(moved_key, i);
                }
            } else {
                i += 1;
            }
        }
        if self.entries.is_empty() || self.hand >= self.entries.len() {
            self.hand = 0;
        }
        freed
    }
}

/// Process-wide bounded cache for shared-layer metadata pages (`shared_map`
/// and `shared_crc`). Read hits take only a shard read lock with no allocation.
pub struct SharedMetaCache {
    max_bytes: AtomicUsize,
    used_bytes: AtomicUsize,
    evict_cursor: AtomicUsize,
    next_vol_id: AtomicU64,
    shards: Vec<RwLock<MetaShard>>,
}

impl SharedMetaCache {
    pub fn new(max_bytes: usize) -> Self {
        let shards = (0..SHARED_META_SHARDS)
            .map(|_| RwLock::new(MetaShard::default()))
            .collect();
        Self {
            max_bytes: AtomicUsize::new(max_bytes),
            used_bytes: AtomicUsize::new(0),
            evict_cursor: AtomicUsize::new(0),
            next_vol_id: AtomicU64::new(1),
            shards,
        }
    }

    pub fn max_bytes(&self) -> usize {
        self.max_bytes.load(Ordering::Acquire)
    }

    pub fn set_max_bytes(&self, max_bytes: usize) {
        self.max_bytes.store(max_bytes, Ordering::Release);
        self.evict_to_budget(max_bytes);
    }

    pub fn used_bytes(&self) -> usize {
        self.used_bytes.load(Ordering::Relaxed)
    }

    fn alloc_vol_id(&self) -> u64 {
        self.next_vol_id.fetch_add(1, Ordering::Relaxed)
    }

    #[inline]
    fn get_word(&self, key: SharedMetaKey, slot: usize) -> Option<u32> {
        if self.max_bytes() == 0 {
            return None;
        }
        let shard = read_unpoison(&self.shards[key.shard_index()]);
        let &pos = shard.index.get(&key)?;
        let entry = &shard.entries[pos];
        if !entry.accessed.load(Ordering::Relaxed) {
            entry.accessed.store(true, Ordering::Relaxed);
        }
        match &entry.data {
            MetaPageData::AllZero(len) => (slot < *len).then_some(0),
            MetaPageData::Dense(words) => words.get(slot).copied(),
        }
    }

    #[cfg(test)]
    fn has_page(&self, key: SharedMetaKey) -> bool {
        let shard = read_unpoison(&self.shards[key.shard_index()]);
        shard.index.contains_key(&key)
    }

    fn insert_data(&self, key: SharedMetaKey, data: MetaPageData) {
        let max = self.max_bytes();
        let bytes = match &data {
            MetaPageData::AllZero(_) => std::mem::size_of::<CachedMetaPage>(),
            MetaPageData::Dense(words) => words.len() * std::mem::size_of::<u32>(),
        };
        if max == 0 || bytes == 0 || bytes > max {
            return;
        }
        {
            let mut shard = write_unpoison(&self.shards[key.shard_index()]);
            if let Some(&pos) = shard.index.get(&key) {
                let old_bytes = shard.entries[pos].bytes;
                shard.entries[pos].data = data;
                shard.entries[pos].bytes = bytes;
                shard.entries[pos].accessed.store(true, Ordering::Relaxed);
                if bytes > old_bytes {
                    self.used_bytes
                        .fetch_add(bytes - old_bytes, Ordering::Relaxed);
                } else if old_bytes > bytes {
                    self.used_bytes
                        .fetch_sub(old_bytes - bytes, Ordering::Relaxed);
                }
                return;
            }
            let pos = shard.entries.len();
            shard.entries.push(CachedMetaPage {
                key,
                data,
                bytes,
                accessed: AtomicBool::new(true),
            });
            shard.index.insert(key, pos);
            self.used_bytes.fetch_add(bytes, Ordering::Relaxed);
        }
        if self.used_bytes.load(Ordering::Relaxed) > max {
            self.evict_to_budget(max);
        }
    }

    fn insert_page(&self, key: SharedMetaKey, words: Box<[u32]>) {
        if words.iter().all(|&w| w == 0) {
            self.insert_data(key, MetaPageData::AllZero(words.len()));
        } else {
            self.insert_data(key, MetaPageData::Dense(words));
        }
    }

    fn insert_zero_page(&self, key: SharedMetaKey, entries: usize) {
        self.insert_data(key, MetaPageData::AllZero(entries));
    }

    fn update_word(&self, key: SharedMetaKey, slot: usize, value: u32) {
        let max = self.max_bytes();
        if max == 0 {
            return;
        }
        let mut need_evict = false;
        {
            let mut shard = write_unpoison(&self.shards[key.shard_index()]);
            if let Some(&pos) = shard.index.get(&key) {
                let entry = &mut shard.entries[pos];
                entry.accessed.store(true, Ordering::Relaxed);
                match &mut entry.data {
                    MetaPageData::AllZero(len) => {
                        if value == 0 || slot >= *len {
                            return;
                        }
                        let mut words = vec![0u32; *len].into_boxed_slice();
                        words[slot] = value;
                        let new_bytes = words.len() * std::mem::size_of::<u32>();
                        let old_bytes = entry.bytes;
                        entry.data = MetaPageData::Dense(words);
                        entry.bytes = new_bytes;
                        if new_bytes > old_bytes {
                            self.used_bytes
                                .fetch_add(new_bytes - old_bytes, Ordering::Relaxed);
                            need_evict = self.used_bytes.load(Ordering::Relaxed) > max;
                        }
                    }
                    MetaPageData::Dense(words) => {
                        if let Some(cell) = words.get_mut(slot) {
                            *cell = value;
                        }
                    }
                }
            }
        }
        if need_evict {
            self.evict_to_budget(max);
        }
    }

    fn evict_to_budget(&self, limit: usize) {
        let mut empty_streak = 0usize;
        while self.used_bytes.load(Ordering::Relaxed) > limit {
            let idx = self.evict_cursor.fetch_add(1, Ordering::Relaxed) & (SHARED_META_SHARDS - 1);
            let freed = {
                let mut shard = write_unpoison(&self.shards[idx]);
                shard.evict_one()
            };
            if freed > 0 {
                let _ = self
                    .used_bytes
                    .fetch_update(Ordering::Relaxed, Ordering::Relaxed, |cur| {
                        Some(cur.saturating_sub(freed))
                    });
                empty_streak = 0;
            } else {
                empty_streak += 1;
                if empty_streak >= SHARED_META_SHARDS {
                    break;
                }
            }
        }
    }

    fn remove_volume(&self, vol_id: u64) {
        let mut total_freed = 0usize;
        for shard_lock in &self.shards {
            let mut shard = write_unpoison(shard_lock);
            total_freed += shard.remove_volume(vol_id);
        }
        if total_freed > 0 {
            let _ = self
                .used_bytes
                .fetch_update(Ordering::Relaxed, Ordering::Relaxed, |cur| {
                    Some(cur.saturating_sub(total_freed))
                });
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum PageReadSource {
    Zero,
    SharedZero,
    Local(u32),
    /// Local block that may still be served from the parent when it is unchanged.
    BaseOrLocal(u32),
    Shared(u32),
}

pub struct BaseImage {
    pub fd: OwnedFd,
    pub data_begin: u64,
    pub block_size: u32,
    pub block_count: u32,
    pub virtual_entries: u64,
    pub chunk_blocks: u32,
    pub chunk_count: u32,
    pub chunk_meta_offset: u64,
    pub chunk_meta_bytes: u64,
    pub data_verify: bool,
    meta: Option<LocalMeta>,
    chunk_metas: Vec<OnceLock<Option<LocalMeta>>>,
}

impl BaseImage {
    fn chunk_meta_at(&self, chunk: usize) -> u64 {
        if chunk == 0 {
            self.chunk_meta_offset
        } else {
            chunk_meta_begin(
                self.chunk_meta_offset,
                self.chunk_meta_bytes,
                self.chunk_blocks,
                self.block_size,
                chunk as u32,
            )
        }
    }

    fn read_meta_bytes(&self, off: u64, dst: &mut [u8]) -> io::Result<()> {
        if let Some(meta) = &self.meta {
            if let Ok(rel) = usize::try_from(off) {
                if meta.load_bytes(rel, dst) {
                    return Ok(());
                }
            }
        }
        if off >= self.chunk_meta_offset && !self.chunk_metas.is_empty() {
            let stride = chunk_stride(self.chunk_meta_bytes, self.chunk_blocks, self.block_size);
            if stride > 0 {
                let rel_total = off - self.chunk_meta_offset;
                let chunk = (rel_total / stride) as usize;
                let in_chunk = rel_total % stride;
                if chunk >= 1 && chunk <= self.chunk_metas.len() && in_chunk < self.chunk_meta_bytes
                {
                    let mapped = self.chunk_metas[chunk - 1].get_or_init(|| {
                        let len = usize::try_from(self.chunk_meta_bytes).ok()?;
                        LocalMeta::map_at(
                            self.fd.as_raw_fd(),
                            self.chunk_meta_at(chunk),
                            len,
                            false,
                        )
                        .ok()
                    });
                    if let Some(meta) = mapped {
                        if let Ok(rel) = usize::try_from(in_chunk) {
                            if meta.load_bytes(rel, dst) {
                                return Ok(());
                            }
                        }
                    }
                }
            }
        }
        pread_full(self.fd.as_raw_fd(), dst, off)
    }

    fn map_get(&self, chunk: usize, local: u32) -> io::Result<u32> {
        let off = chunk_map_begin(self.chunk_meta_at(chunk)) + u64::from(local) * 4;
        let mut raw = [0u8; 4];
        self.read_meta_bytes(off, &mut raw)?;
        Ok(u32::from_ne_bytes(raw))
    }

    fn crc_get(&self, chunk: usize, local: u32) -> io::Result<u32> {
        let off = chunk_crc_begin(
            self.chunk_meta_at(chunk),
            self.chunk_blocks,
            self.block_size,
        ) + u64::from(local) * 4;
        let mut raw = [0u8; 4];
        self.read_meta_bytes(off, &mut raw)?;
        Ok(load_crc32c(&raw))
    }
}

struct FlushPlan {
    name: String,
    sync_data: bool,
    had_alloc: bool,
    had_delta: bool,
    had_crc: bool,
    had_alloc_meta: bool,
    had_map: bool,
    had_flags: bool,
    sync_shared: bool,
    alloc_dirty: Vec<u8>,
    delta_dirty: Vec<u8>,
    crc_dirty: Vec<u8>,
    map_dirty: Vec<u8>,
}

fn or_bits(dst: &mut [u8], src: &[u8]) {
    for (dst, src) in dst.iter_mut().zip(src) {
        *dst |= *src;
    }
}

impl FlushPlan {
    fn execute(&self, fd: RawFd) -> Result<()> {
        // All writable metadata (`alloc`, `delta`, `crc`, `map`, and header
        // fields) is mirrored into the `MAP_SHARED` page cache under
        // `RwLock::write` before this plan is extracted. Rewriting a snapshotted
        // copy with `pwrite` outside the lock would clobber concurrent updates;
        // `fdatasync` persists both data blocks and dirty mapped metadata pages.
        fdatasync_fd(fd).map_err(|e| Error::from_io(&format!("fdatasync {}", self.name), e))
    }

    fn restore(self, img: &mut Image) {
        or_bits(&mut img.alloc_dirty, &self.alloc_dirty);
        or_bits(&mut img.delta_dirty, &self.delta_dirty);
        or_bits(&mut img.crc_dirty, &self.crc_dirty);
        or_bits(&mut img.map_dirty, &self.map_dirty);
        img.any_alloc_dirty |= self.had_alloc;
        img.any_delta_dirty |= self.had_delta;
        img.any_crc_dirty |= self.had_crc;
        img.alloc_meta_dirty |= self.had_alloc_meta;
        img.any_map_dirty |= self.had_map || self.had_flags;
        img.flags_dirty |= self.had_flags || self.had_map;
        img.data_dirty |= self.sync_data;
        img.shared_data_dirty |= self.sync_shared;
    }
}

/// Shared mapping of the local metadata region, including the header.
/// Writable mappings push stores into the file page cache immediately and
/// survive process death; read-only mappings avoid heap copies for local and
/// follow-parent metadata. The shared file is never mapped.
struct LocalMeta {
    ptr: *mut u8,
    len: usize,
    writable: bool,
}

// SAFETY: `LocalMeta` wraps a `MAP_SHARED` file mapping whose accesses are
// serialized by the owning `Image` locks; unmapping happens only on `Drop`.
unsafe impl Send for LocalMeta {}
unsafe impl Sync for LocalMeta {}

impl Drop for LocalMeta {
    fn drop(&mut self) {
        if !self.ptr.is_null() && self.len > 0 {
            // SAFETY: `self.ptr` and `self.len` came from a successful `mmap` in
            // `LocalMeta::map_at` and have not been unmapped yet.
            unsafe {
                libc::munmap(self.ptr.cast(), self.len);
            }
        }
    }
}

impl Drop for Image {
    fn drop(&mut self) {
        self.shared_meta_cache.remove_volume(self.vol_id);
        // Unmap MAP_SHARED metadata regions and explicitly release the advisory
        // flock before closing `local_fd`, so a concurrent fork/exec in another
        // thread cannot briefly keep the flock alive on the inherited struct file.
        self.meta.take();
        self.chunk_metas.clear();
        // SAFETY: `self.local_fd` is a valid open file descriptor owned by `self`.
        unsafe {
            let _ = libc::flock(self.local_fd.as_raw_fd(), libc::LOCK_UN);
        }
    }
}

impl LocalMeta {
    fn map(fd: RawFd, len: usize, writable: bool) -> Result<Self> {
        Self::map_at(fd, 0, len, writable)
    }

    fn map_at(fd: RawFd, offset: u64, len: usize, writable: bool) -> Result<Self> {
        if len == 0 {
            return Err(Error::einval("metadata map is empty"));
        }
        let off = libc::off_t::try_from(offset)
            .map_err(|_| Error::einval("metadata offset overflows off_t"))?;
        let prot = if writable {
            libc::PROT_READ | libc::PROT_WRITE
        } else {
            libc::PROT_READ
        };
        // SAFETY: `fd` is an open backing file whose size covers `offset..offset+len`,
        // `len > 0`, and `MAP_FAILED` is checked immediately below.
        let ptr = unsafe { libc::mmap(std::ptr::null_mut(), len, prot, libc::MAP_SHARED, fd, off) };
        if ptr == libc::MAP_FAILED {
            return Err(Error::from_io("mmap metadata", io::Error::last_os_error()));
        }
        Ok(Self {
            ptr: ptr.cast(),
            len,
            writable,
        })
    }

    fn store(&self, off: usize, src: &[u8]) -> bool {
        if !self.writable || src.is_empty() || off.saturating_add(src.len()) > self.len {
            return false;
        }
        // SAFETY: Bounds check above guarantees `off..off+src.len()` is inside
        // the `self.len`-byte writable mapping, and `src` is a distinct Rust slice.
        unsafe {
            std::ptr::copy_nonoverlapping(src.as_ptr(), self.ptr.add(off), src.len());
        }
        true
    }

    fn load_bytes(&self, off: usize, dst: &mut [u8]) -> bool {
        if dst.is_empty() {
            return true;
        }
        if off.saturating_add(dst.len()) > self.len {
            return false;
        }
        // SAFETY: Bounds check above guarantees `off..off+dst.len()` is inside
        // the `self.len`-byte mapping, and `dst` is a distinct Rust slice.
        unsafe {
            std::ptr::copy_nonoverlapping(self.ptr.add(off), dst.as_mut_ptr(), dst.len());
        }
        true
    }

    fn load_u8(&self, off: usize) -> Option<u8> {
        if off >= self.len {
            return None;
        }
        // SAFETY: Bounds check above guarantees `off < self.len`.
        Some(unsafe { *self.ptr.add(off) })
    }

    fn load_u32(&self, off: usize) -> Option<u32> {
        if off.saturating_add(4) > self.len {
            return None;
        }
        let mut raw = [0u8; 4];
        // SAFETY: Bounds check above guarantees `off..off+4` is inside the mapping.
        unsafe {
            std::ptr::copy_nonoverlapping(self.ptr.add(off), raw.as_mut_ptr(), 4);
        }
        Some(u32::from_ne_bytes(raw))
    }

    fn load_u64(&self, off: usize) -> Option<u64> {
        if off.saturating_add(8) > self.len {
            return None;
        }
        let mut raw = [0u8; 8];
        // SAFETY: Bounds check above guarantees `off..off+8` is inside the mapping.
        unsafe {
            std::ptr::copy_nonoverlapping(self.ptr.add(off), raw.as_mut_ptr(), 8);
        }
        Some(u64::from_ne_bytes(raw))
    }
}

pub struct Image {
    pub name: String,
    vol_id: u64,
    pub writable: bool,
    pub local_fd: OwnedFd,
    /// The local file was opened with `O_DIRECT`, so every access has to be
    /// aligned to [`DIRECT_IO_ALIGNMENT`].
    direct: bool,
    /// Shared mapping of the local metadata prefix (headers, journal, and chunk 0).
    meta: Option<LocalMeta>,
    /// Lazily mapped metadata regions for chunks `1..chunk_count`.
    chunk_metas: Vec<OnceLock<Option<LocalMeta>>>,
    pub shared: Option<Box<dyn SharedVolume>>,

    pub virtual_size: u64,
    pub block_size: u32,
    pub virtual_entries: u64,
    pub chunk_blocks: u32,
    pub chunk_count: u32,
    pub data_begin: u64,
    pub chunk_meta_offset: u64,
    pub chunk_meta_bytes: u64,
    pub bitmap_begin: u64,
    pub alloc_bitmap_begin: u64,
    pub local_header_begin: u64,
    pub nentries: u32,
    pub block_count: u32,
    pub generation: u32,
    pub name_id: [u8; CUBESTOR_UUID_SIZE],
    pub base_name_id: [u8; CUBESTOR_UUID_SIZE],
    pub uuid: [u8; CUBESTOR_ID_HASH_LEN],
    pub base_uuid: [u8; CUBESTOR_ID_HASH_LEN],
    pub sync_state: u32,
    pub priority: u32,

    pub map_dirty: Vec<u8>,
    pub map_pages: usize,
    pub any_map_dirty: bool,

    pub alloc: Vec<u8>,
    pub alloc_dirty: Vec<u8>,
    pub alloc_pages: usize,
    pub any_alloc_dirty: bool,
    pub alloc_cursor: Vec<u32>,
    /// Allocation-bitmap pages known to contain no free bit. Cleared when any
    /// bit in the page is cleared or the in-memory bitmap is wiped.
    alloc_page_full: Vec<u8>,
    /// Pages of `alloc` currently filled in memory.
    pub alloc_resident: Vec<u8>,
    /// Durable prefix length. Local pages `[0, alloc_loaded)` are authoritative.
    pub alloc_loaded: u32,
    pub alloc_meta_dirty: bool,

    pub delta_dirty: Vec<u8>,
    pub delta_pages: usize,
    pub any_delta_dirty: bool,

    pub data_verify: bool,
    pub crc_dirty: Vec<u8>,
    pub crc_pages: usize,
    pub any_crc_dirty: bool,
    pub shared_data_verify: bool,
    pub verify_fenced: AtomicBool,

    pub data_dirty: bool,
    pub full: bool,
    pub follow: bool,
    /// Local-only marker for a clone from a synced FULL baseline.
    pub delta: bool,
    pub flags_dirty: bool,
    /// Device writes currently land on the shared file.
    pub shared_fallback: bool,
    /// Shared data or shared map bytes still need `fdatasync`.
    shared_data_dirty: bool,
    /// Copy shared data pages into the local file on read. `off` leaves them
    /// on shared. `all` copies every shared data page that a read touches.
    cache_shared: bool,

    pub base: RwLock<Option<Arc<BaseImage>>>,
    pub base_alive: AtomicBool,
    pub base_reads: AtomicU32,

    shared_meta_cache: Arc<SharedMetaCache>,
    shared_meta_fill_lock: Mutex<()>,
    pub shared_block_count: u32,
    pub shared_data_begin: u64,
    pub shared_name: [u8; CUBESTOR_UUID_SIZE],
    /// Last `unix_time()` second mirrored to both `DEV_WRITE_TIME` and
    /// `META_WRITE_TIME` via `stamp_device_write` (`0` when stale or unset).
    stamped_dev_write_sec: AtomicU64,
    storage: Arc<StorageRateLimit>,
}

impl Image {
    fn has_shared(&self) -> bool {
        self.shared.is_some()
    }

    #[inline]
    fn split_page(&self, page: u64) -> Result<(usize, u32)> {
        if page >= self.virtual_entries {
            return Err(Error::einval(format!(
                "{}: page {page} is outside the virtual volume",
                self.name
            )));
        }
        if self.chunk_count == 1 && page < u64::from(self.chunk_blocks) {
            return Ok((0, page as u32));
        }
        let chunk = page / u64::from(self.chunk_blocks);
        let local = page % u64::from(self.chunk_blocks);
        if chunk >= u64::from(self.chunk_count) {
            return Err(Error::eio(format!(
                "{}: page chunk is out of range",
                self.name
            )));
        }
        Ok((chunk as usize, local as u32))
    }

    #[inline]
    fn chunk_alloc_offset(&self, chunk: usize) -> usize {
        if chunk == 0 {
            0
        } else {
            chunk * bitmap_bytes(self.chunk_blocks) as usize
        }
    }

    #[inline]
    fn chunk_meta_at(&self, chunk: usize) -> u64 {
        if chunk == 0 {
            self.chunk_meta_offset
        } else {
            chunk_meta_begin(
                self.chunk_meta_offset,
                self.chunk_meta_bytes,
                self.chunk_blocks,
                self.block_size,
                chunk as u32,
            )
        }
    }

    #[inline]
    fn data_begin_for_page<P: Into<u64>>(&self, page: P) -> Result<u64> {
        let (chunk, _) = self.split_page(page.into())?;
        if chunk == 0 {
            return Ok(self.data_begin);
        }
        Ok(chunk_data_begin(
            self.chunk_meta_offset,
            self.chunk_meta_bytes,
            self.chunk_blocks,
            self.block_size,
            chunk as u32,
        ))
    }

    #[inline(always)]
    fn charge_local_read(&self, bytes: u64) -> Result<()> {
        self.storage.local.read.charge_request(1, bytes)
    }

    #[inline(always)]
    fn charge_local_write(&self, bytes: u64) -> Result<()> {
        self.storage.local.write.charge_request(1, bytes)
    }

    #[inline(always)]
    fn charge_shared_read(&self, bytes: u64) -> Result<()> {
        self.storage.shared.read.charge_request(1, bytes)
    }

    #[inline(always)]
    fn charge_shared_write(&self, bytes: u64) -> Result<()> {
        self.storage.shared.write.charge_request(1, bytes)
    }

    #[inline]
    fn delta_byte_offset(&self, chunk: usize, local: u32) -> u64 {
        chunk_delta_bitmap_begin(
            self.chunk_meta_at(chunk),
            self.chunk_blocks,
            self.block_size,
        ) + u64::from(local / 8)
    }

    #[inline]
    fn delta_test<P: Into<u64>>(&self, page: P) -> Result<bool> {
        let page = page.into();
        let (chunk, local) = self.split_page(page)?;
        let off = self.delta_byte_offset(chunk, local);
        let byte = self
            .read_local_meta_u8(off)
            .map_err(|e| Error::from_io(&format!("read delta {}", self.name), e))?;
        Ok((byte & (1u8 << (local % 8))) != 0)
    }

    #[inline]
    fn can_overwrite_mapped(&self, ent: u32) -> bool {
        cubestor_is_block(ent)
    }

    #[inline]
    fn delta_set<P: Into<u64>>(&mut self, page: P) -> Result<()> {
        let page = page.into();
        let (chunk, local) = self.split_page(page)?;
        let off = self.delta_byte_offset(chunk, local);
        let mask = 1u8 << (local % 8);
        let cur = self
            .read_local_meta_u8(off)
            .map_err(|e| Error::from_io(&format!("read delta {}", self.name), e))?;
        if (cur & mask) != 0 {
            return Ok(());
        }
        self.mirror_bytes(off, &[cur | mask])?;
        let bitmap_page = (local as usize / 8) / (self.block_size as usize);
        debug_assert!(bitmap_page < self.delta_pages);
        let global_page = chunk * self.delta_pages + bitmap_page;
        self.delta_dirty[global_page / 8] |= 1u8 << (global_page % 8);
        self.any_delta_dirty = true;
        Ok(())
    }

    #[inline]
    fn delta_clear<P: Into<u64>>(&mut self, page: P) -> Result<()> {
        let page = page.into();
        let (chunk, local) = self.split_page(page)?;
        let off = self.delta_byte_offset(chunk, local);
        let mask = 1u8 << (local % 8);
        let cur = self
            .read_local_meta_u8(off)
            .map_err(|e| Error::from_io(&format!("read delta {}", self.name), e))?;
        if (cur & mask) == 0 {
            return Ok(());
        }
        self.mirror_bytes(off, &[cur & !mask])?;
        let bitmap_page = (local as usize / 8) / (self.block_size as usize);
        let global_page = chunk * self.delta_pages + bitmap_page;
        self.delta_dirty[global_page / 8] |= 1u8 << (global_page % 8);
        self.any_delta_dirty = true;
        Ok(())
    }

    #[inline]
    fn mark_map<P: Into<u64>>(&mut self, page: P) {
        let page = page.into();
        let (chunk, local) = self.split_page(page).expect("map page in range");
        let map_page = ((local as usize) * 4) / (self.block_size as usize);
        debug_assert!(map_page < self.map_pages);
        let global_page = chunk * self.map_pages + map_page;
        self.map_dirty[global_page / 8] |= 1u8 << (global_page % 8);
        self.any_map_dirty = true;
    }

    fn crc_set_value(&mut self, page: u64, value: u32) -> Result<()> {
        if !self.data_verify {
            return Ok(());
        }
        let (chunk, local) = self.split_page(page)?;
        let mut raw = [0u8; 4];
        store_crc32c(&mut raw, value);
        let off = chunk_crc_begin(
            self.chunk_meta_at(chunk),
            self.chunk_blocks,
            self.block_size,
        ) + u64::from(local) * 4;
        self.mirror_bytes(off, &raw)?;
        let crc_page = (local as usize * 4) / self.block_size as usize;
        let global_page = chunk * self.crc_pages + crc_page;
        self.crc_dirty[global_page / 8] |= 1u8 << (global_page % 8);
        self.any_crc_dirty = true;
        Ok(())
    }

    fn crc_set_page(&mut self, page: u64, data: &[u8]) -> Result<()> {
        if !self.data_verify {
            return Ok(());
        }
        self.crc_set_value(page, crc32c(data))
    }

    fn crc_set_zero_page(&mut self, page: u64) -> Result<()> {
        if !self.data_verify {
            return Ok(());
        }
        self.crc_set_value(page, crc32c_zero_page(self.block_size))
    }

    fn crc_expected(&self, page: u64) -> Result<u32> {
        let (chunk, local) = self.split_page(page)?;
        let off = chunk_crc_begin(
            self.chunk_meta_at(chunk),
            self.chunk_blocks,
            self.block_size,
        ) + u64::from(local) * 4;
        let mut raw = [0u8; 4];
        self.read_local_meta_bytes(off, &mut raw)
            .map_err(|e| Error::from_io(&format!("read CRC {}", self.name), e))?;
        Ok(load_crc32c(&raw))
    }

    fn verify_crc_value(
        &self,
        page: u64,
        data: &[u8],
        expected: u32,
        policy: VerifyPolicy,
        source: &str,
    ) -> Result<()> {
        if policy == VerifyPolicy::Off {
            return Ok(());
        }
        let actual = crc32c(data);
        if actual == expected {
            return Ok(());
        }
        let message = format!(
            "{}: CRC mismatch on page {page} from {source}: expected {expected:#010x}, got {actual:#010x}",
            self.name
        );
        match policy {
            VerifyPolicy::Off => Ok(()),
            VerifyPolicy::Warn => {
                observe::warn(format_args!("{message}"));
                Ok(())
            }
            VerifyPolicy::Error => Err(Error::eio(message)),
            VerifyPolicy::Abort => {
                observe::error(format_args!("{message}"));
                std::process::abort()
            }
            VerifyPolicy::Fence => {
                self.verify_fenced.store(true, Ordering::Release);
                observe::error(format_args!("{message}; volume fenced"));
                Err(Error::eio(message))
            }
        }
    }

    fn verify_logical_page(&self, page: u64, data: &[u8], policy: VerifyPolicy) -> Result<()> {
        self.verify_logical_page_from(page, data, policy, "local")
    }

    fn verify_logical_page_from(
        &self,
        page: u64,
        data: &[u8],
        policy: VerifyPolicy,
        source: &str,
    ) -> Result<()> {
        if !self.data_verify || policy == VerifyPolicy::Off {
            return Ok(());
        }
        self.verify_crc_value(page, data, self.crc_expected(page)?, policy, source)
    }

    fn verify_shared_page(&self, page: u64, data: &[u8], policy: VerifyPolicy) -> Result<()> {
        if !self.shared_data_verify || policy == VerifyPolicy::Off {
            return Ok(());
        }
        let expected = self.shared_crc_get(page)?;
        self.verify_crc_value(page, data, expected, policy, "shared")
    }

    fn store_shared_crc(&mut self, page: u64, value: u32) -> Result<()> {
        if !self.shared_data_verify {
            return Ok(());
        }
        let (chunk, local) = self.split_page(page)?;
        let mut raw = [0u8; 4];
        store_crc32c(&mut raw, value);
        let off = chunk_crc_begin(
            self.chunk_meta_at(chunk),
            self.chunk_blocks,
            self.block_size,
        ) + u64::from(local) * 4;
        let volume = self.shared.as_deref().expect("shared volume");
        volume_write(volume, off, &raw)
            .map_err(|e| Error::from_io(&format!("write shared CRC {}", self.name), e))?;
        let entries_per_page = (self.block_size as usize) / 4;
        let pi = (local as usize) / entries_per_page;
        let slot = (local as usize) % entries_per_page;
        let key = SharedMetaKey {
            vol_id: self.vol_id,
            kind: META_KIND_SHARED_CRC,
            chunk: chunk as u32,
            page: pi as u32,
        };
        self.shared_meta_cache.update_word(key, slot, value);
        Ok(())
    }

    fn prepare_tracking(&mut self) {
        self.map_pages = page_count(map_bytes(self.nentries), self.block_size);
        self.delta_pages = alloc_page_count(self.nentries, self.block_size);
        self.alloc_pages = alloc_page_count(self.nentries, self.block_size);
        self.crc_pages = if self.data_verify {
            page_count(crc_bytes(self.nentries), self.block_size)
        } else {
            0
        };
        let map_total = self.map_pages * self.chunk_count as usize;
        let delta_total = self.delta_pages * self.chunk_count as usize;
        let alloc_total = self.alloc_pages * self.chunk_count as usize;
        let crc_total = self.crc_pages * self.chunk_count as usize;
        self.map_dirty = vec![0u8; map_total.div_ceil(8)];
        self.delta_dirty = vec![0u8; delta_total.div_ceil(8)];
        self.alloc_dirty = vec![0u8; alloc_total.div_ceil(8)];
        self.crc_dirty = vec![0u8; crc_total.div_ceil(8)];
        self.alloc_page_full = vec![0u8; alloc_total.div_ceil(8)];
    }

    /// Writable metadata is already mirrored into the `MAP_SHARED` file page
    /// cache under `RwLock::write`. Nothing needs to be rewritten or `fdatasync`'d.
    fn publish_metadata_cache(&self) -> Result<()> {
        Ok(())
    }

    fn dirty(&self) -> bool {
        self.data_dirty
            || self.any_map_dirty
            || self.any_delta_dirty
            || self.any_crc_dirty
            || self.any_alloc_dirty
            || self.alloc_meta_dirty
            || self.flags_dirty
            || self.shared_data_dirty
    }

    /// Snapshot dirty tracking flags and clear them. Data writes and `MAP_SHARED`
    /// metadata updates included here have already finished under `RwLock::write`.
    fn extract_flush_plan(&mut self) -> Result<Option<FlushPlan>> {
        if !self.writable || !self.dirty() {
            return Ok(None);
        }
        let name = self.name.clone();
        let sync_data = self.data_dirty || self.any_map_dirty || self.flags_dirty;
        let plan = FlushPlan {
            name,
            sync_data,
            had_alloc: self.any_alloc_dirty,
            had_delta: self.any_delta_dirty,
            had_crc: self.any_crc_dirty,
            had_alloc_meta: self.alloc_meta_dirty,
            had_map: self.any_map_dirty,
            had_flags: self.flags_dirty,
            sync_shared: self.shared_data_dirty,
            alloc_dirty: std::mem::take(&mut self.alloc_dirty),
            delta_dirty: std::mem::take(&mut self.delta_dirty),
            crc_dirty: std::mem::take(&mut self.crc_dirty),
            map_dirty: std::mem::take(&mut self.map_dirty),
        };
        self.alloc_dirty = vec![0u8; plan.alloc_dirty.len()];
        self.delta_dirty = vec![0u8; plan.delta_dirty.len()];
        self.crc_dirty = vec![0u8; plan.crc_dirty.len()];
        self.map_dirty = vec![0u8; plan.map_dirty.len()];
        self.any_alloc_dirty = false;
        self.any_delta_dirty = false;
        self.any_crc_dirty = false;
        self.alloc_meta_dirty = false;
        self.any_map_dirty = false;
        self.flags_dirty = false;
        self.data_dirty = false;
        self.shared_data_dirty = false;
        Ok(Some(plan))
    }

    pub fn flush_locked(&mut self) -> Result<()> {
        if !self.writable {
            return Ok(());
        }
        let Some(plan) = self.extract_flush_plan()? else {
            return Ok(());
        };
        let sync_shared = plan.sync_shared;
        let fd = self.local_fd.as_raw_fd();
        let result = plan.execute(fd);
        if result.is_err() {
            plan.restore(self);
            return result;
        }
        if sync_shared {
            self.fdatasync_shared()?;
        }
        Ok(())
    }

    fn note_alloc_change(&mut self, chunk: usize, blk: u32) -> Result<()> {
        self.touch_alloc(chunk, blk)
    }

    fn read_alloc_pages(&mut self, chunk: usize, start: usize, end: usize) -> Result<()> {
        if start >= end {
            return Ok(());
        }
        let base = self.chunk_alloc_offset(chunk);
        let byte_start = base + start * (self.block_size as usize);
        let byte_end = (base + end * (self.block_size as usize))
            .min(base + bitmap_bytes(self.nentries) as usize);
        if byte_start >= byte_end {
            return Ok(());
        }
        let off = chunk_alloc_bitmap_begin(
            self.chunk_meta_at(chunk),
            self.chunk_blocks,
            self.block_size,
        ) + (start as u64) * (self.block_size as u64);
        // `self.pread_local` borrows `self`, so the bitmap page bounces through
        // a local buffer instead of being read into `self.alloc` directly.
        let mut page = vec![0u8; byte_end - byte_start];
        self.pread_local(&mut page, off)
            .map_err(|e| Error::from_io(&format!("read allocation bitmap {}", self.name), e))?;
        self.alloc[byte_start..byte_end].copy_from_slice(&page);
        Ok(())
    }

    fn merge_shared_alloc_pages(&mut self, chunk: usize, start: usize, end: usize) -> Result<()> {
        if self.shared.is_none() {
            return Ok(());
        }
        if start >= end {
            return Ok(());
        }
        let base = self.chunk_alloc_offset(chunk);
        let byte_start = base + start * (self.block_size as usize);
        let byte_end = (base + end * (self.block_size as usize))
            .min(base + bitmap_bytes(self.nentries) as usize);
        if byte_start >= byte_end {
            return Ok(());
        }
        let mut shared = vec![0u8; byte_end - byte_start];
        let off = chunk_alloc_bitmap_begin(
            self.chunk_meta_at(chunk),
            self.chunk_blocks,
            self.block_size,
        ) + (start as u64) * (self.block_size as u64);
        {
            let volume = self.shared.as_deref().expect("shared volume");
            volume_read(volume, off, &mut shared).map_err(|e| {
                Error::from_io(&format!("read shared allocation bitmap {}", self.name), e)
            })?;
        }
        let mut changed = false;
        for (dst, src) in self.alloc[byte_start..byte_end].iter_mut().zip(shared) {
            let merged = *dst | src;
            changed |= merged != *dst;
            *dst = merged;
        }
        if changed {
            for page in start..end {
                let page = chunk * self.alloc_pages + page;
                self.alloc_dirty[page / 8] |= 1u8 << (page % 8);
            }
            self.any_alloc_dirty = true;
            let off = chunk_alloc_bitmap_begin(
                self.chunk_meta_at(chunk),
                self.chunk_blocks,
                self.block_size,
            ) + (byte_start - base) as u64;
            let bytes = self.alloc[byte_start..byte_end].to_vec();
            self.mirror_bytes(off, &bytes)?;
        }
        Ok(())
    }

    fn ensure_alloc_blk(&mut self, chunk: usize, blk: u32) -> Result<()> {
        if blk == 0 {
            return Ok(());
        }
        let local_page = alloc_page_for_block(blk, self.block_size);
        let page = chunk * self.alloc_pages + local_page;
        if local_page >= self.alloc_pages || page_bit_test(&self.alloc_resident, page) {
            return Ok(());
        }
        if (page as u32) < self.alloc_loaded {
            self.read_alloc_pages(chunk, local_page, local_page + 1)?;
            self.merge_shared_alloc_pages(chunk, local_page, local_page + 1)?;
            page_bit_set(&mut self.alloc_resident, page);
            return Ok(());
        }
        // Pull any unloaded pages from `alloc_loaded` through `page` so a
        // later-chunk allocation keeps `alloc_loaded` a contiguous prefix.
        for earlier in (self.alloc_loaded as usize)..=page {
            if page_bit_test(&self.alloc_resident, earlier) {
                continue;
            }
            let earlier_chunk = earlier / self.alloc_pages;
            let earlier_local = earlier % self.alloc_pages;
            self.read_alloc_pages(earlier_chunk, earlier_local, earlier_local + 1)?;
            self.merge_shared_alloc_pages(earlier_chunk, earlier_local, earlier_local + 1)?;
            page_bit_set(&mut self.alloc_resident, earlier);
        }
        self.advance_alloc_loaded()?;
        Ok(())
    }

    fn advance_alloc_loaded(&mut self) -> Result<()> {
        let total = self.alloc_pages.saturating_mul(self.chunk_count as usize);
        let mut next = self.alloc_loaded as usize;
        while next < total && page_bit_test(&self.alloc_resident, next) {
            next += 1;
        }
        if next > self.alloc_loaded as usize {
            self.alloc_loaded = next as u32;
            self.alloc_meta_dirty = true;
            self.mirror_u32(
                self.local_header_begin + CUBESTOR_LOCAL_OFF_ALLOC_LOADED as u64,
                self.alloc_loaded,
            )?;
        }
        Ok(())
    }

    fn touch_alloc(&mut self, chunk: usize, blk: u32) -> Result<()> {
        if blk == 0 {
            return Ok(());
        }
        let local_page = ((blk as usize - 1) / 8) / (self.block_size as usize);
        let page = chunk * self.alloc_pages + local_page;
        if local_page < self.alloc_pages {
            self.alloc_dirty[page / 8] |= 1u8 << (page % 8);
            self.any_alloc_dirty = true;
            // A locally changed page is resident, but the durable prefix stays a
            // contiguous run from chunk 0. Do not jump over unloaded pages.
            page_bit_set(&mut self.alloc_resident, page);
            self.advance_alloc_loaded()?;
        }
        self.mirror_alloc_blk(chunk, blk)
    }

    fn local_map_get<P: Into<u64>>(&self, page: P) -> Result<u32> {
        let page = page.into();
        let (chunk, local) = self.split_page(page)?;
        let off = chunk_map_begin(self.chunk_meta_at(chunk)) + u64::from(local) * 4;
        self.read_local_meta_u32(off)
            .map_err(|e| Error::from_io(&format!("read map {}", self.name), e))
    }

    fn local_map_set<P: Into<u64>>(&self, page: P, ent: u32) -> Result<()> {
        let page = page.into();
        let (chunk, local) = self.split_page(page)?;
        let off = chunk_map_begin(self.chunk_meta_at(chunk)) + u64::from(local) * 4;
        self.mirror_bytes(off, &ent.to_ne_bytes())
    }

    fn attach_local_meta(&mut self) -> Result<()> {
        let len = usize::try_from(self.data_begin)
            .map_err(|_| Error::einval(format!("{}: metadata region is too large", self.name)))?;
        self.meta = Some(LocalMeta::map(
            self.local_fd.as_raw_fd(),
            len,
            self.writable,
        )?);
        let extra = self.chunk_count.saturating_sub(1) as usize;
        self.chunk_metas = (0..extra).map(|_| OnceLock::new()).collect();
        Ok(())
    }

    /// `pread` on the local file, aligned when it was opened with `O_DIRECT`.
    #[inline]
    fn pread_local(&self, buf: &mut [u8], off: u64) -> io::Result<()> {
        if self.direct {
            pread_full_direct(self.local_fd.as_raw_fd(), buf, off)
        } else {
            pread_full(self.local_fd.as_raw_fd(), buf, off)
        }
    }

    /// `pwrite` on the local file, aligned when it was opened with `O_DIRECT`.
    #[inline]
    fn pwrite_local(&self, buf: &[u8], off: u64) -> io::Result<()> {
        if self.direct {
            pwrite_full_direct(self.local_fd.as_raw_fd(), buf, off)
        } else {
            pwrite_full(self.local_fd.as_raw_fd(), buf, off)
        }
    }

    /// Read one local data block. The offset is `block_size`-aligned, so the
    /// aligned path never bounces.
    #[inline]
    fn pread_local_block(&self, data_begin: u64, blk: u32, buf: &mut [u8]) -> io::Result<()> {
        let off = data_begin + (u64::from(blk) - 1) * u64::from(self.block_size);
        self.pread_local(buf, off)
    }

    /// Read a run of local data blocks.
    #[inline]
    fn pread_local_blocks(
        &self,
        data_begin: u64,
        start_blk: u32,
        buf: &mut [u8],
    ) -> io::Result<()> {
        let off = data_begin + (u64::from(start_blk) - 1) * u64::from(self.block_size);
        self.pread_local(buf, off)
    }

    /// Write one local data block.
    #[inline]
    fn pwrite_local_block(&self, data_begin: u64, blk: u32, buf: &[u8]) -> io::Result<()> {
        let off = data_begin + (u64::from(blk) - 1) * u64::from(self.block_size);
        self.pwrite_local(buf, off)
    }

    fn chunk_meta_mapping(&self, off: u64) -> Option<(&LocalMeta, usize)> {
        if let Some(meta) = &self.meta {
            if let Ok(rel) = usize::try_from(off) {
                if rel < meta.len {
                    return Some((meta, rel));
                }
            }
        }
        if off >= self.chunk_meta_offset && !self.chunk_metas.is_empty() {
            let stride = chunk_stride(self.chunk_meta_bytes, self.chunk_blocks, self.block_size);
            if stride > 0 {
                let rel_total = off - self.chunk_meta_offset;
                let chunk = (rel_total / stride) as usize;
                let in_chunk = rel_total % stride;
                if chunk >= 1 && chunk <= self.chunk_metas.len() && in_chunk < self.chunk_meta_bytes
                {
                    let mapped = self.chunk_metas[chunk - 1].get_or_init(|| {
                        let len = usize::try_from(self.chunk_meta_bytes).ok()?;
                        LocalMeta::map_at(
                            self.local_fd.as_raw_fd(),
                            self.chunk_meta_at(chunk),
                            len,
                            self.writable,
                        )
                        .ok()
                    });
                    if let Some(meta) = mapped {
                        if let Ok(rel) = usize::try_from(in_chunk) {
                            return Some((meta, rel));
                        }
                    }
                }
            }
        }
        None
    }

    fn read_local_meta_bytes(&self, off: u64, dst: &mut [u8]) -> io::Result<()> {
        if dst.is_empty() {
            return Ok(());
        }
        if let Some((meta, rel)) = self.chunk_meta_mapping(off) {
            if meta.load_bytes(rel, dst) {
                return Ok(());
            }
        }
        self.pread_local(dst, off)
    }

    #[inline]
    fn read_local_meta_u32(&self, off: u64) -> io::Result<u32> {
        if let Some((meta, rel)) = self.chunk_meta_mapping(off) {
            if let Some(val) = meta.load_u32(rel) {
                return Ok(val);
            }
        }
        let mut raw = [0u8; 4];
        self.pread_local(&mut raw, off)?;
        Ok(u32::from_ne_bytes(raw))
    }

    #[inline]
    fn read_local_meta_u8(&self, off: u64) -> io::Result<u8> {
        if let Some((meta, rel)) = self.chunk_meta_mapping(off) {
            if let Some(val) = meta.load_u8(rel) {
                return Ok(val);
            }
        }
        let mut raw = [0u8; 1];
        self.pread_local(&mut raw, off)?;
        Ok(raw[0])
    }

    fn mirror_bytes(&self, off: u64, src: &[u8]) -> Result<()> {
        if src.is_empty() {
            return Ok(());
        }
        if let Some((meta, rel)) = self.chunk_meta_mapping(off) {
            if meta.store(rel, src) {
                return Ok(());
            }
        }
        if self.writable {
            self.pwrite_local(src, off)
                .map_err(|e| Error::from_io(&format!("write metadata {}", self.name), e))?;
        }
        Ok(())
    }

    fn mirror_u32(&self, off: u64, value: u32) -> Result<()> {
        self.mirror_bytes(off, &value.to_ne_bytes())
    }

    fn mirror_u64(&self, off: u64, value: u64) -> Result<()> {
        self.mirror_bytes(off, &value.to_ne_bytes())
    }

    /// Diagnostic timestamps live in the mapped local header. Updating one does
    /// not count as another metadata change.
    fn stamp_local_time_at(&self, field: usize, now: u64) {
        if now == 0 {
            return;
        }
        let _ = self.mirror_u64(self.local_header_begin + field as u64, now);
    }

    fn stamp_device_write(&self) {
        let now = unix_time();
        if now == 0 {
            return;
        }
        self.stamp_local_time_at(CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME, now);
        self.stamp_local_time_at(CUBESTOR_LOCAL_OFF_META_WRITE_TIME, now);
        self.stamped_dev_write_sec.store(now, Ordering::Release);
    }

    fn stamp_copyup(&self) {
        let now = unix_time();
        if now == 0 {
            return;
        }
        self.stamp_local_time_at(CUBESTOR_LOCAL_OFF_COPYUP_TIME, now);
        self.stamp_local_time_at(CUBESTOR_LOCAL_OFF_META_WRITE_TIME, now);
    }

    fn stamp_meta(&self) {
        self.stamp_local_time_at(CUBESTOR_LOCAL_OFF_META_WRITE_TIME, unix_time());
    }

    /// Commit a contiguous run of `blks.len()` pages inside `chunk` starting at
    /// `start_local`. Updates in-memory map + delta tracking and mirrors the
    /// contiguous `local_map` slice and `delta_bitmap` byte span into `MAP_SHARED`.
    fn commit_local_run(
        &mut self,
        chunk: usize,
        start_local: u32,
        blks: &[u32],
        map_flags: u32,
        is_copyup: bool,
    ) -> Result<()> {
        if blks.is_empty() {
            return Ok(());
        }
        debug_assert!(blks.len() <= MAX_BATCH_PAGES);
        let meta_at = self.chunk_meta_at(chunk);
        let blk_bytes = self.block_size as usize;
        let map_off = chunk_map_begin(meta_at) + u64::from(start_local) * 4;
        let mut raw_map = [0u8; MAX_BATCH_PAGES * 4];
        let mut map_changed = false;
        let mut first_map_dirty = usize::MAX;
        let mut last_map_dirty = 0usize;

        for (i, &blk) in blks.iter().enumerate() {
            let local = start_local + i as u32;
            let ent = blk | map_flags;
            let prev = self
                .read_local_meta_u32(map_off + (i as u64) * 4)
                .map_err(|e| Error::from_io(&format!("read map {}", self.name), e))?;
            if prev != ent {
                map_changed = true;
                let mp = ((local as usize) * 4) / blk_bytes;
                first_map_dirty = first_map_dirty.min(mp);
                last_map_dirty = last_map_dirty.max(mp);
            }
            raw_map[i * 4..i * 4 + 4].copy_from_slice(&ent.to_ne_bytes());
        }
        if map_changed {
            self.mirror_bytes(map_off, &raw_map[..blks.len() * 4])?;
            for mp in first_map_dirty..=last_map_dirty {
                let global_page = chunk * self.map_pages + mp;
                self.map_dirty[global_page / 8] |= 1u8 << (global_page % 8);
            }
            self.any_map_dirty = true;
        }

        let first_local = start_local as usize;
        let last_local = first_local + blks.len() - 1;
        let first_rel_byte = first_local / 8;
        let last_rel_byte = last_local / 8;
        let byte_span = last_rel_byte - first_rel_byte + 1;
        let delta_begin = chunk_delta_bitmap_begin(meta_at, self.chunk_blocks, self.block_size);
        let mut delta_buf = [0u8; MAX_BATCH_PAGES / 8 + 2];
        self.read_local_meta_bytes(
            delta_begin + first_rel_byte as u64,
            &mut delta_buf[..byte_span],
        )
        .map_err(|e| Error::from_io(&format!("read delta {}", self.name), e))?;
        let mut delta_changed = false;
        for local in first_local..=last_local {
            let rel = local / 8 - first_rel_byte;
            let mask = 1u8 << (local % 8);
            if (delta_buf[rel] & mask) == 0 {
                delta_buf[rel] |= mask;
                delta_changed = true;
                let bp = (local / 8) / blk_bytes;
                let global_page = chunk * self.delta_pages + bp;
                self.delta_dirty[global_page / 8] |= 1u8 << (global_page % 8);
            }
        }
        if delta_changed {
            self.mirror_bytes(delta_begin + first_rel_byte as u64, &delta_buf[..byte_span])?;
            self.any_delta_dirty = true;
        }

        self.data_dirty = true;
        if is_copyup {
            self.stamp_copyup();
        } else {
            self.stamp_device_write();
        }
        Ok(())
    }

    /// `cubestorcli sync` publishes this header through the same `MAP_SHARED`
    /// page cache, so an already-open export sees `SYNCED` without reopening.
    fn live_sync_state(&self) -> u32 {
        let off = self.local_header_begin as usize + CUBESTOR_LOCAL_OFF_SYNC_STATE;
        self.meta
            .as_ref()
            .and_then(|meta| meta.load_u32(off))
            .unwrap_or(self.sync_state)
    }

    /// Overlay device writes stop once the local image has been published.
    /// Shared-to-local cache fills do not enter through this gate, and a file
    /// backend image has no shared layer to publish.
    fn device_writes_closed(&self) -> bool {
        self.verify_fenced.load(Ordering::Acquire)
            || (self.has_shared() && self.live_sync_state() != CUBESTOR_SYNC_UNSYNCED)
    }

    fn device_write_error(&self) -> Error {
        if self.verify_fenced.load(Ordering::Acquire) {
            return Error::eio(format!("{}: volume is verify-fenced", self.name));
        }
        if self.live_sync_state() == CUBESTOR_SYNC_SYNCED {
            Error::erofs(format!(
                "{}: synced volume does not accept device writes",
                self.name
            ))
        } else {
            Error::erofs(format!(
                "{}: sync state {} does not accept device writes",
                self.name,
                self.live_sync_state()
            ))
        }
    }

    fn mirror_alloc_blk(&self, chunk: usize, blk: u32) -> Result<()> {
        if blk == 0 {
            return Ok(());
        }
        let bit = self.chunk_alloc_offset(chunk) * 8 + (blk - 1) as usize;
        let index = bit / 8;
        if index < self.alloc.len() {
            let off = chunk_alloc_bitmap_begin(
                self.chunk_meta_at(chunk),
                self.chunk_blocks,
                self.block_size,
            ) + (index - self.chunk_alloc_offset(chunk)) as u64;
            self.mirror_bytes(off, &[self.alloc[index]])?;
        }
        Ok(())
    }

    fn shared_meta_region_begin(&self, chunk: usize, kind: u8) -> u64 {
        let meta_at = self.chunk_meta_at(chunk);
        match kind {
            META_KIND_SHARED_MAP => chunk_map_begin(meta_at),
            META_KIND_SHARED_CRC => chunk_crc_begin(meta_at, self.chunk_blocks, self.block_size),
            _ => unreachable!("unknown shared metadata kind {kind}"),
        }
    }

    fn decode_shared_meta_words(kind: u8, raw: &[u8], dst: &mut [u32]) {
        match kind {
            META_KIND_SHARED_MAP => decode_u32s(raw, dst),
            META_KIND_SHARED_CRC => {
                for (out, word) in dst.iter_mut().zip(raw.chunks_exact(4)) {
                    *out = load_crc32c(word);
                }
            }
            _ => unreachable!("unknown shared metadata kind {kind}"),
        }
    }

    fn shared_meta_get_u32(&self, chunk: usize, local: u32, kind: u8) -> io::Result<u32> {
        let Some(volume) = self.shared.as_deref() else {
            return Ok(CUBESTOR_ABSENT);
        };
        if local >= self.chunk_blocks {
            return Err(io::Error::from_raw_os_error(libc::EINVAL));
        }
        let block = self.block_size as usize;
        let entries_per_page = block / 4;
        let total_pages = (self.chunk_blocks as usize).div_ceil(entries_per_page);
        let pi = (local as usize) / entries_per_page;
        let slot = (local as usize) % entries_per_page;
        let key = SharedMetaKey {
            vol_id: self.vol_id,
            kind,
            chunk: chunk as u32,
            page: pi as u32,
        };
        if let Some(val) = self.shared_meta_cache.get_word(key, slot) {
            return Ok(val);
        }

        let region_begin = self.shared_meta_region_begin(chunk, kind);
        let max_bytes = self.shared_meta_cache.max_bytes();
        if max_bytes < block {
            // Cache disabled (or smaller than one page): read just the target word.
            let mut raw = [0u8; 4];
            volume_read(volume, region_begin + u64::from(local) * 4, &mut raw)?;
            let mut word = [0u32; 1];
            Self::decode_shared_meta_words(kind, &raw, &mut word);
            return Ok(word[0]);
        }

        let _guard = lock_unpoison(&self.shared_meta_fill_lock);
        if let Some(val) = self.shared_meta_cache.get_word(key, slot) {
            return Ok(val);
        }
        let max_chunk_pages = (SHARED_MAP_CHUNK_BYTES / block)
            .min(max_bytes / block)
            .max(1);
        let first_page = (pi / max_chunk_pages) * max_chunk_pages;
        let end_page = (first_page + max_chunk_pages).min(total_pages);
        let start_entry = first_page * entries_per_page;
        let end_entry = (end_page * entries_per_page).min(self.chunk_blocks as usize);
        let byte_len = (end_entry - start_entry) * 4;
        let mut raw = vec![0u8; byte_len];
        volume_read(volume, region_begin + (start_entry as u64) * 4, &mut raw)?;

        let mut target_val = 0u32;
        for p in first_page..end_page {
            let page_start = p * entries_per_page;
            let n = entries_per_page.min((self.chunk_blocks as usize).saturating_sub(page_start));
            let rel = (page_start - start_entry) * 4;
            let page_raw = if n > 0 { &raw[rel..rel + n * 4] } else { &[] };
            let page_key = SharedMetaKey {
                vol_id: self.vol_id,
                kind,
                chunk: chunk as u32,
                page: p as u32,
            };
            if page_raw.iter().all(|&b| b == 0) {
                if p == pi {
                    target_val = 0;
                }
                self.shared_meta_cache
                    .insert_zero_page(page_key, entries_per_page);
            } else {
                let mut words = vec![0u32; entries_per_page];
                Self::decode_shared_meta_words(kind, page_raw, &mut words[..n]);
                if p == pi {
                    target_val = words[slot];
                }
                self.shared_meta_cache
                    .insert_page(page_key, words.into_boxed_slice());
            }
        }
        Ok(target_val)
    }

    fn shared_map_get<P: Into<u64>>(&self, page: P) -> Result<u32> {
        let page = page.into();
        let (chunk, local) = self.split_page(page)?;
        if self.shared.is_none() {
            return Ok(CUBESTOR_ABSENT);
        }
        self.shared_meta_get_u32(chunk, local, META_KIND_SHARED_MAP)
            .map_err(|e| Error::from_io(&format!("read shared map {}", self.name), e))
    }

    fn shared_crc_get(&self, page: u64) -> Result<u32> {
        let (chunk, local) = self.split_page(page)?;
        self.shared_meta_get_u32(chunk, local, META_KIND_SHARED_CRC)
            .map_err(|e| Error::from_io(&format!("read shared CRC {}", self.name), e))
    }

    fn release_claim<P: Into<u64>>(&mut self, page: P, blk: u32, fresh: bool) {
        let Ok((chunk, _)) = self.split_page(page.into()) else {
            return;
        };
        if fresh {
            let bit = self.chunk_alloc_offset(chunk) * 8 + (blk - 1) as usize;
            if bit / 8 < self.alloc.len() {
                self.alloc[bit / 8] &= !(1u8 << (bit % 8));
            }
            self.clear_alloc_page_full(chunk, blk);
            let _ = self.touch_alloc(chunk, blk);
            if self.alloc_cursor[chunk] > 0 {
                self.alloc_cursor[chunk] = self.alloc_cursor[chunk].min(blk - 1);
            }
        }
    }

    fn clear_alloc_page_full(&mut self, chunk: usize, blk: u32) {
        if blk == 0 {
            return;
        }
        let page = chunk * self.alloc_pages + alloc_page_for_block(blk, self.block_size);
        page_bit_clear(&mut self.alloc_page_full, page);
    }

    /// Claim the next free allocation bit. `shared` persists that byte on the
    /// shared file before the cursor moves; a persist error puts the bit back.
    fn take_free_block(&mut self, chunk: usize, shared: bool) -> Result<Option<u32>> {
        let n = self.block_count;
        if n == 0 {
            return Ok(None);
        }
        let bits_per_page = self.block_size.saturating_mul(8);
        if bits_per_page == 0 {
            return Ok(None);
        }
        let mut checked = 0u64;
        let mut at_page_start = self.alloc_cursor[chunk] % n % bits_per_page == 0;
        while checked < u64::from(n) {
            let bit = self.alloc_cursor[chunk] % n;
            let local_page = (u64::from(bit) / u64::from(bits_per_page)) as usize;
            let page = chunk * self.alloc_pages + local_page;
            // `page` indexes the cross-chunk resident/full bitmap. The free-bit
            // scan itself stays inside this chunk's allocation bitmap.
            let page_first = (local_page as u32).saturating_mul(bits_per_page);
            let page_end = page_first.saturating_add(bits_per_page).min(n);
            if page_end <= bit {
                return Ok(None);
            }
            if page_bit_test(&self.alloc_page_full, page) {
                let skip = u64::from(page_end - bit);
                if skip == 0 {
                    return Ok(None);
                }
                checked = checked.saturating_add(skip);
                self.alloc_cursor[chunk] = page_end % n;
                at_page_start = true;
                continue;
            }
            if shared {
                self.ensure_shared_alloc_page(chunk, local_page)?;
            } else {
                self.ensure_alloc_blk(chunk, bit + 1)?;
            }
            let start = if at_page_start { page_first } else { bit };
            let base = self.chunk_alloc_offset(chunk);
            let alloc = &self.alloc[base..base + bitmap_bytes(self.nentries) as usize];
            if let Some(found_bit) = first_free_bit(alloc, start, page_end) {
                let blk = found_bit + 1;
                let bit = base * 8 + found_bit as usize;
                self.alloc[bit / 8] |= 1u8 << (bit % 8);
                if shared {
                    if let Err(err) = self.persist_shared_alloc_byte(chunk, blk) {
                        self.alloc[bit / 8] &= !(1u8 << (bit % 8));
                        self.clear_alloc_page_full(chunk, blk);
                        return Err(err);
                    }
                } else {
                    self.note_alloc_change(chunk, blk)?;
                }
                self.alloc_cursor[chunk] = blk % n;
                return Ok(Some(blk));
            }
            checked = checked.saturating_add(u64::from(page_end - start));
            if start == page_first {
                page_bit_set(&mut self.alloc_page_full, page);
            }
            self.alloc_cursor[chunk] = page_end % n;
            at_page_start = true;
        }
        Ok(None)
    }

    fn find_free(&mut self, chunk: usize) -> Result<Option<u32>> {
        self.take_free_block(chunk, false)
    }

    fn alloc_block(&mut self, chunk: usize) -> Result<u32> {
        if let Some(blk) = self.find_free(chunk)? {
            return Ok(blk);
        }
        Err(Error::new(
            libc::ENOSPC,
            format!("{}: no free block", self.name),
        ))
    }

    /// Block for a page whose local entry does not already name one.
    /// The boolean reports whether the block was newly allocated.
    fn block_for_unmapped<P: Into<u64>>(&mut self, page: P) -> Result<(u32, bool)> {
        let page = page.into();
        let (chunk, _) = self.split_page(page)?;
        let ent = self.local_map_get(page)?;
        if !self.full && self.has_shared() {
            let sent = self.shared_map_get(page)?;
            if cubestor_is_block(sent) {
                let blk = cubestor_block(sent);
                if blk == 0 || blk > self.block_count {
                    return Err(Error::eio(format!(
                        "{}: shared map entry {blk} is out of range",
                        self.name
                    )));
                }
                if ent == CUBESTOR_ABSENT {
                    self.ensure_alloc_blk(chunk, blk)?;
                    let bit = self.chunk_alloc_offset(chunk) * 8 + (blk - 1) as usize;
                    if (self.alloc[bit / 8] & (1u8 << (bit % 8))) == 0 {
                        self.alloc[bit / 8] |= 1u8 << (bit % 8);
                        self.note_alloc_change(chunk, blk)?;
                    }
                    return Ok((blk, false));
                }
            }
        }
        Ok((self.alloc_block(chunk)?, true))
    }

    fn mirror_local_flags(&self) -> Result<()> {
        let off = self.local_header_begin as usize + CUBESTOR_LOCAL_OFF_FLAGS;
        let mut flags = self
            .meta
            .as_ref()
            .and_then(|meta| meta.load_u64(off))
            .unwrap_or(0);
        flags &= !CUBESTOR_LOCAL_FLAG_MASK;
        if self.follow {
            flags |= CUBESTOR_L_F_FOLLOW;
        }
        if self.delta {
            flags |= CUBESTOR_L_F_DELTA;
        }
        if self.shared_fallback {
            flags |= CUBESTOR_L_F_FALLBACK;
        }
        self.mirror_u64(off as u64, flags)
    }

    fn mirror_global_flags(&self) -> Result<()> {
        let mut flags = self
            .meta
            .as_ref()
            .and_then(|meta| meta.load_u64(CUBESTOR_OFF_FLAGS))
            .unwrap_or(0);
        if self.full {
            flags |= CUBESTOR_G_F_FULL;
        } else {
            flags &= !CUBESTOR_G_F_FULL;
        }
        self.mirror_u64(CUBESTOR_OFF_FLAGS as u64, flags)
    }

    fn fdatasync_shared(&self) -> Result<()> {
        let Some(volume) = self.shared.as_deref() else {
            return Ok(());
        };
        volume_sync(volume)
            .map_err(|e| Error::from_io(&format!("fdatasync shared {}", self.name), e))
    }

    /// OR the local allocation prefix into the shared bitmap. Pages the daemon
    /// has not loaded are read from the local file; resident pages use memory.
    fn publish_alloc_prefix(&mut self) -> Result<()> {
        let pages = self.alloc_loaded as usize;
        if pages == 0 {
            return Ok(());
        }
        if self.shared.is_none() {
            return Err(Error::einval(format!(
                "{}: shared fallback needs a shared file",
                self.name
            )));
        }
        let block = self.block_size as usize;
        let bitmap_len = bitmap_bytes(self.nentries) as usize;
        for page in 0..pages {
            let chunk = page / self.alloc_pages;
            let local_page = page % self.alloc_pages;
            let base = self.chunk_alloc_offset(chunk);
            let start = base + local_page * block;
            let end = (start + block).min(base + bitmap_len);
            if start >= end {
                continue;
            }
            let mut local_bytes = vec![0u8; end - start];
            let off = chunk_alloc_bitmap_begin(
                self.chunk_meta_at(chunk),
                self.chunk_blocks,
                self.block_size,
            ) + (local_page as u64) * (self.block_size as u64);
            if page_bit_test(&self.alloc_resident, page) {
                local_bytes.copy_from_slice(&self.alloc[start..end]);
            } else {
                self.pread_local(&mut local_bytes, off).map_err(|e| {
                    Error::from_io(&format!("read allocation bitmap {}", self.name), e)
                })?;
            }
            let mut shared_bytes = vec![0u8; end - start];
            {
                let volume = self.shared.as_deref().expect("shared volume");
                volume_read(volume, off, &mut shared_bytes).map_err(|e| {
                    Error::from_io(&format!("read shared allocation bitmap {}", self.name), e)
                })?;
            }
            let mut changed = false;
            for (dst, src) in shared_bytes.iter_mut().zip(&local_bytes) {
                let merged = *dst | *src;
                changed |= merged != *dst;
                *dst = merged;
            }
            if changed {
                let volume = self.shared.as_deref().expect("shared volume");
                volume_write(volume, off, &shared_bytes).map_err(|e| {
                    Error::from_io(&format!("write shared allocation bitmap {}", self.name), e)
                })?;
            }
        }
        Ok(())
    }

    fn enter_shared_fallback(&mut self) -> Result<()> {
        self.full = false;
        self.mirror_global_flags()?;
        self.shared_fallback = true;
        self.mirror_local_flags()?;
        let publish = self.alloc_loaded > 0;
        if publish {
            self.publish_alloc_prefix()?;
            self.fdatasync_shared()?;
        }
        if publish {
            self.alloc.fill(0);
            self.alloc_resident.fill(0);
            self.alloc_dirty.fill(0);
            self.alloc_page_full.fill(0);
            self.any_alloc_dirty = false;
            self.alloc_cursor.fill(0);
            self.alloc_loaded = 0;
            self.mirror_u32(
                self.local_header_begin + CUBESTOR_LOCAL_OFF_ALLOC_LOADED as u64,
                0,
            )?;
        }
        Ok(())
    }

    fn exit_shared_fallback(&mut self) -> Result<()> {
        if !self.shared_fallback {
            return Ok(());
        }
        self.shared_fallback = false;
        self.mirror_local_flags()?;
        self.alloc.fill(0);
        self.alloc_resident.fill(0);
        self.alloc_dirty.fill(0);
        self.alloc_page_full.fill(0);
        self.any_alloc_dirty = false;
        self.alloc_cursor.fill(0);
        Ok(())
    }

    fn reconcile_shared_fallback(&mut self, low: u64, high: u64, available: u64) -> Result<()> {
        if !self.has_shared() || self.device_writes_closed() {
            return Ok(());
        }
        if low == 0 {
            if self.shared_fallback {
                self.exit_shared_fallback()?;
            }
            return Ok(());
        }
        let want = shared_fallback_active(self.shared_fallback, available, low, high);
        if want && (!self.shared_fallback || self.alloc_loaded > 0) {
            self.enter_shared_fallback()?;
        } else if !want && self.shared_fallback {
            self.exit_shared_fallback()?;
        }
        Ok(())
    }

    fn resume_shared_fallback(&mut self, low: u64, high: u64, available: u64) -> Result<()> {
        if !self.has_shared() || !self.shared_fallback {
            return Ok(());
        }
        self.full = false;
        if self.writable {
            self.mirror_global_flags()?;
        }
        if !self.writable || self.device_writes_closed() {
            return Ok(());
        }
        if self.alloc_loaded > 0 {
            self.enter_shared_fallback()?;
        }
        self.reconcile_shared_fallback(low, high, available)
    }

    fn ensure_shared_alloc_page(&mut self, chunk: usize, local_page: usize) -> Result<()> {
        let page = chunk * self.alloc_pages + local_page;
        if local_page >= self.alloc_pages || page_bit_test(&self.alloc_resident, page) {
            return Ok(());
        }
        if self.shared.is_none() {
            return Err(Error::einval(format!(
                "{}: shared fallback needs a shared file",
                self.name
            )));
        }
        let base = self.chunk_alloc_offset(chunk);
        let start = base + local_page * (self.block_size as usize);
        let end =
            (start + self.block_size as usize).min(base + bitmap_bytes(self.nentries) as usize);
        if start >= end {
            return Ok(());
        }
        let off = chunk_alloc_bitmap_begin(
            self.chunk_meta_at(chunk),
            self.chunk_blocks,
            self.block_size,
        ) + (local_page * self.block_size as usize) as u64;
        let mut bytes = vec![0u8; end - start];
        {
            let volume = self.shared.as_deref().expect("shared volume");
            volume_read(volume, off, &mut bytes).map_err(|e| {
                Error::from_io(&format!("read shared allocation bitmap {}", self.name), e)
            })?;
        }
        self.alloc[start..end].copy_from_slice(&bytes);
        page_bit_set(&mut self.alloc_resident, page);
        Ok(())
    }

    fn persist_shared_alloc_byte(&self, chunk: usize, blk: u32) -> Result<()> {
        if self.shared.is_none() {
            return Err(Error::einval(format!(
                "{}: shared fallback needs a shared file",
                self.name
            )));
        }
        let index = self.chunk_alloc_offset(chunk) + (blk as usize - 1) / 8;
        if index >= self.alloc.len() {
            return Err(Error::eio(format!(
                "{}: allocation bit {blk} is out of range",
                self.name
            )));
        }
        let byte = self.alloc[index];
        let off = chunk_alloc_bitmap_begin(
            self.chunk_meta_at(chunk),
            self.chunk_blocks,
            self.block_size,
        ) + (index - self.chunk_alloc_offset(chunk)) as u64;
        let volume = self.shared.as_deref().expect("shared volume");
        volume_write(volume, off, &[byte]).map_err(|e| {
            Error::from_io(&format!("write shared allocation bitmap {}", self.name), e)
        })
    }

    fn claim_shared_block(&mut self, chunk: usize) -> Result<u32> {
        self.take_free_block(chunk, true)?
            .ok_or_else(|| Error::new(libc::ENOSPC, format!("{}: no free block", self.name)))
    }

    fn release_shared_claim(&mut self, chunk: usize, blk: u32) -> Result<()> {
        let bit = self.chunk_alloc_offset(chunk) * 8 + (blk - 1) as usize;
        self.alloc[bit / 8] &= !(1u8 << (bit % 8));
        self.clear_alloc_page_full(chunk, blk);
        self.persist_shared_alloc_byte(chunk, blk)?;
        if self.alloc_cursor[chunk] > 0 {
            self.alloc_cursor[chunk] = self.alloc_cursor[chunk].min(blk - 1);
        }
        Ok(())
    }

    fn checked_block(&self, blk: u32) -> Result<u32> {
        if blk == 0 || blk > self.block_count {
            return Err(Error::eio(format!(
                "{}: map entry {blk} is out of range",
                self.name
            )));
        }
        Ok(blk)
    }

    fn fallback_target(
        &mut self,
        chunk: usize,
        local_ent: u32,
        shared_ent: u32,
    ) -> Result<(u32, bool)> {
        if cubestor_is_block(shared_ent) {
            return Ok((self.checked_block(cubestor_block(shared_ent))?, false));
        }
        if cubestor_is_block(local_ent) {
            return Ok((self.checked_block(cubestor_block(local_ent))?, false));
        }
        Ok((self.claim_shared_block(chunk)?, true))
    }

    fn write_page_on_shared<P: Into<u64>>(&mut self, page: P, buf: &[u8]) -> Result<()> {
        self.store_shared_page(page, Some(buf))
    }

    /// Punch the shared block and keep its map index. `NO_HOLE` callers write
    /// zeros through `write_page_on_shared` instead.
    fn discard_page_on_shared<P: Into<u64>>(&mut self, page: P) -> Result<()> {
        self.store_shared_page(page, None)
    }

    fn store_shared_page<P: Into<u64>>(&mut self, page: P, buf: Option<&[u8]>) -> Result<()> {
        let page = page.into();
        if self.verify_fenced.load(Ordering::Acquire) {
            return Err(Error::eio(format!(
                "{}: volume is verify-fenced",
                self.name
            )));
        }
        let (chunk, _) = self.split_page(page)?;
        if self.shared.is_none() {
            return Err(Error::einval(format!(
                "{}: shared fallback needs a shared file",
                self.name
            )));
        }
        let local_ent = self.local_map_get(page)?;
        let shared_ent = self.shared_map_get(page)?;
        let (blk, fresh) = self.fallback_target(chunk, local_ent, shared_ent)?;
        let nbytes = match buf {
            Some(buf) => buf.len() as u64,
            None => u64::from(self.block_size),
        };
        if let Err(err) = self.charge_shared_write(nbytes) {
            if fresh {
                let _ = self.release_shared_claim(chunk, blk);
            }
            return Err(err);
        }
        let stored = match buf {
            Some(data) => {
                let off = self.data_begin_for_page(page)?
                    + (u64::from(blk) - 1) * u64::from(self.block_size);
                let volume = self.shared.as_deref().expect("shared volume");
                volume_write(volume, off, data)
                    .map_err(|e| Error::from_io(&format!("pwrite shared {}", self.name), e))
            }
            None => self.discard_shared_block(page, blk),
        };
        if let Err(err) = stored {
            if fresh {
                let _ = self.release_shared_claim(chunk, blk);
            }
            return Err(err);
        }
        if self.shared_data_verify {
            let crc = buf
                .map(crc32c)
                .unwrap_or_else(|| crc32c_zero_page(self.block_size));
            if let Err(err) = self.store_shared_crc(page, crc) {
                if fresh {
                    let _ = self.release_shared_claim(chunk, blk);
                }
                return Err(err);
            }
        }
        if local_ent != CUBESTOR_ABSENT {
            self.local_map_set(page, CUBESTOR_ABSENT)?;
            self.mark_map(page);
        }
        self.delta_clear(page)?;
        if shared_ent != blk {
            let (chunk, local) = self.split_page(page)?;
            let off = chunk_map_begin(self.chunk_meta_at(chunk)) + local as u64 * 4;
            let bytes = blk.to_ne_bytes();
            {
                let volume = self.shared.as_deref().expect("shared volume");
                volume_write(volume, off, &bytes)
                    .map_err(|e| Error::from_io(&format!("write shared map {}", self.name), e))?;
            }
            let entries_per_page = (self.block_size as usize) / 4;
            let key = SharedMetaKey {
                vol_id: self.vol_id,
                kind: META_KIND_SHARED_MAP,
                chunk: chunk as u32,
                page: ((local as usize) / entries_per_page) as u32,
            };
            self.shared_meta_cache
                .update_word(key, (local as usize) % entries_per_page, blk);
        }
        self.shared_data_dirty = true;
        self.stamp_device_write();
        Ok(())
    }

    fn discard_shared_block<P: Into<u64>>(&self, page: P, blk: u32) -> Result<()> {
        let data_begin = self.data_begin_for_page(page)?;
        let off = data_begin + (u64::from(blk) - 1) * u64::from(self.block_size);
        let len = u64::from(self.block_size);
        let volume = self.shared.as_deref().ok_or_else(|| {
            Error::einval(format!(
                "{}: shared fallback needs a shared file",
                self.name
            ))
        })?;
        if volume.can_punch_hole() {
            return volume
                .zero_range(off, len)
                .map_err(|e| Error::from_io(&format!("discard {}", self.name), e));
        }
        let zeros = vec![0u8; self.block_size as usize];
        volume_write(volume, off, &zeros)
            .map_err(|e| Error::from_io(&format!("discard {}", self.name), e))
    }

    fn zero_fallback_page<P: Into<u64>>(&mut self, page: P, punch: bool) -> Result<()> {
        let page = page.into();
        let local_ent = self.local_map_get(page)?;
        if local_ent == CUBESTOR_ZERO {
            return Ok(());
        }
        let shared_ent = self.shared_map_get(page)?;
        if local_ent == CUBESTOR_ABSENT && !cubestor_is_block(shared_ent) {
            self.local_map_set(page, CUBESTOR_ZERO)?;
            self.mark_map(page);
            self.delta_clear(page)?;
            self.crc_set_zero_page(page)?;
            self.stamp_device_write();
            return Ok(());
        }
        if punch {
            self.discard_page_on_shared(page)
        } else {
            let zeros = vec![0u8; self.block_size as usize];
            self.write_page_on_shared(page, &zeros)
        }
    }

    /// Release the byte range of an allocated block. The map index and
    /// allocation bit stay, so `sync` can still publish that same block.
    fn discard_block(&self, fd: RawFd, data_begin: u64, blk: u32) -> Result<()> {
        let off = data_begin + (u64::from(blk) - 1) * u64::from(self.block_size);
        punch_hole_or_zero_direct(fd, off, u64::from(self.block_size), self.direct)
            .map_err(|e| Error::from_io(&format!("discard {}", self.name), e))
    }

    fn zero_owned_block<P: Into<u64>>(&mut self, page: P, blk: u32, punch: bool) -> Result<()> {
        let page = page.into();
        self.charge_local_write(u64::from(self.block_size))?;
        if punch {
            self.discard_block(
                self.local_fd.as_raw_fd(),
                self.data_begin_for_page(page)?,
                blk,
            )
        } else {
            let zeros = vec![0u8; self.block_size as usize];
            self.pwrite_local_block(self.data_begin_for_page(page)?, blk, &zeros)
                .map_err(|e| Error::from_io(&format!("pwrite zeroes {}", self.name), e))
        }
    }

    fn read_shared_page<P: Into<u64>>(
        &self,
        page: P,
        buf: &mut [u8],
        policy: VerifyPolicy,
    ) -> Result<bool> {
        let page = page.into();
        if self.shared.is_none() {
            return Ok(false);
        }
        let ent = self.shared_map_get(page)?;
        if !cubestor_is_block(ent) {
            return Ok(false);
        }
        let blk = cubestor_block(ent);
        if blk > self.shared_block_count {
            return Err(Error::eio(format!(
                "{}: shared map entry {blk} is out of range",
                self.name
            )));
        }
        self.charge_shared_read(buf.len() as u64)?;
        let off =
            self.data_begin_for_page(page)? + (u64::from(blk) - 1) * u64::from(self.block_size);
        let volume = self.shared.as_deref().expect("shared volume");
        volume_read(volume, off, buf)
            .map_err(|e| Error::from_io(&format!("pread shared {}", self.name), e))?;
        self.verify_shared_page(page, buf, policy)?;
        Ok(true)
    }

    #[inline]
    fn try_read_base(
        &self,
        page: u64,
        expected_blk: u32,
        buf: &mut [u8],
        policy: VerifyPolicy,
    ) -> Result<bool> {
        if !self.base_alive.load(Ordering::Acquire) {
            return Ok(false);
        }
        let n = self
            .base_reads
            .fetch_add(1, Ordering::Relaxed)
            .wrapping_add(1);
        let check_nlink = (n & 4095) == 0;
        let base = {
            let guard = read_unpoison(&self.base);
            guard.as_ref().map(Arc::clone)
        };
        let Some(base) = base else {
            self.base_alive.store(false, Ordering::Release);
            return Ok(false);
        };
        if check_nlink {
            let alive = matches!(fstat_fd(base.fd.as_raw_fd()), Ok(st) if st.st_nlink > 0);
            if !alive {
                self.base_alive.store(false, Ordering::Release);
                *write_unpoison(&self.base) = None;
                return Ok(false);
            }
        }
        if page >= base.virtual_entries {
            return Ok(false);
        }
        let chunk = (page / u64::from(base.chunk_blocks)) as usize;
        let local = (page % u64::from(base.chunk_blocks)) as u32;
        let ent = match base.map_get(chunk, local) {
            Ok(ent) => ent,
            Err(_) => return Ok(false),
        };
        if cubestor_is_block(ent) && cubestor_block(ent) == expected_blk {
            let base_blk = cubestor_block(ent);
            if base_blk <= base.block_count {
                let bytes = self.block_size as u64;
                let begin = chunk_data_begin(
                    base.chunk_meta_offset,
                    base.chunk_meta_bytes,
                    base.chunk_blocks,
                    self.block_size,
                    chunk as u32,
                );
                let expected_crc = if !self.data_verify && base.data_verify {
                    base.crc_get(chunk, local).ok()
                } else {
                    None
                };
                self.charge_local_read(bytes)?;
                if pread_block(base.fd.as_raw_fd(), begin, base_blk, self.block_size, buf).is_ok() {
                    if let Some(expected) = expected_crc {
                        self.verify_crc_value(page, buf, expected, policy, "parent")?;
                    }
                    return Ok(true);
                }
                self.storage.local.read.refund(1, bytes);
                return Ok(false);
            }
        }
        Ok(false)
    }

    #[inline]
    fn try_read_base_run(
        &self,
        start_page: u64,
        expected_start_blk: u32,
        count: u32,
        buf: &mut [u8],
        policy: VerifyPolicy,
    ) -> Result<bool> {
        if !self.base_alive.load(Ordering::Acquire) {
            return Ok(false);
        }
        let prev = self.base_reads.fetch_add(count, Ordering::Relaxed);
        let next = prev.wrapping_add(count);
        let check_nlink = (prev >> 12) != (next >> 12);
        let base = {
            let guard = read_unpoison(&self.base);
            guard.as_ref().map(Arc::clone)
        };
        let Some(base) = base else {
            self.base_alive.store(false, Ordering::Release);
            return Ok(false);
        };
        let start_local = start_page % u64::from(base.chunk_blocks);
        if start_local + u64::from(count) > u64::from(base.chunk_blocks) {
            return Ok(false);
        }
        if check_nlink {
            let alive = matches!(fstat_fd(base.fd.as_raw_fd()), Ok(st) if st.st_nlink > 0);
            if !alive {
                self.base_alive.store(false, Ordering::Release);
                *write_unpoison(&self.base) = None;
                return Ok(false);
            }
        }
        for i in 0..count {
            let expected_blk = expected_start_blk + i;
            let page = start_page + u64::from(i);
            if page >= base.virtual_entries {
                return Ok(false);
            }
            let chunk = (page / u64::from(base.chunk_blocks)) as usize;
            let local = (page % u64::from(base.chunk_blocks)) as u32;
            let ent = match base.map_get(chunk, local) {
                Ok(ent) => ent,
                Err(_) => return Ok(false),
            };
            if !cubestor_is_block(ent)
                || cubestor_block(ent) != expected_blk
                || expected_blk > base.block_count
            {
                return Ok(false);
            }
        }
        let bytes = u64::from(count) * u64::from(self.block_size);
        let chunk = (start_page / u64::from(base.chunk_blocks)) as u32;
        let begin = chunk_data_begin(
            base.chunk_meta_offset,
            base.chunk_meta_bytes,
            base.chunk_blocks,
            self.block_size,
            chunk,
        );
        let block_size = self.block_size;
        self.charge_local_read(bytes)?;
        if pread_blocks(
            base.fd.as_raw_fd(),
            begin,
            expected_start_blk,
            count,
            block_size,
            buf,
        )
        .is_ok()
        {
            if !self.data_verify && base.data_verify {
                for i in 0..count {
                    let page = start_page + u64::from(i);
                    let c = (page / u64::from(base.chunk_blocks)) as usize;
                    let local = (page % u64::from(base.chunk_blocks)) as u32;
                    let Ok(expected) = base.crc_get(c, local) else {
                        return Ok(false);
                    };
                    let start = i as usize * block_size as usize;
                    self.verify_crc_value(
                        page,
                        &buf[start..start + block_size as usize],
                        expected,
                        policy,
                        "parent",
                    )?;
                }
            }
            return Ok(true);
        }
        self.storage.local.read.refund(1, bytes);
        Ok(false)
    }

    #[inline]
    fn resolve_read_source(&self, page: u64, follow_enabled: bool) -> Result<PageReadSource> {
        let ent = self.local_map_get(page)?;
        if ent == CUBESTOR_ZERO {
            return Ok(PageReadSource::Zero);
        }
        if cubestor_is_block(ent) {
            let blk = cubestor_block(ent);
            if blk == 0 || blk > self.block_count {
                return Err(Error::eio(format!(
                    "{}: map entry {blk} is out of range",
                    self.name
                )));
            }
            if follow_enabled
                && self.follow
                && !self.delta_test(page)?
                && self.base_alive.load(Ordering::Acquire)
            {
                return Ok(PageReadSource::BaseOrLocal(blk));
            }
            return Ok(PageReadSource::Local(blk));
        }
        if ent != CUBESTOR_ABSENT {
            return Err(Error::eio(format!(
                "{}: invalid map entry {ent}",
                self.name
            )));
        }
        if self.full || !self.has_shared() {
            return Ok(PageReadSource::Zero);
        }
        let sent = self.shared_map_get(page)?;
        if !cubestor_is_block(sent) {
            return Ok(PageReadSource::SharedZero);
        }
        let sblk = cubestor_block(sent);
        if sblk == 0 || sblk > self.shared_block_count {
            return Err(Error::eio(format!(
                "{}: shared map entry {sblk} is out of range",
                self.name
            )));
        }
        Ok(PageReadSource::Shared(sblk))
    }

    /// Reads an integral number of aligned pages starting at `start_page`, coalescing
    /// contiguous physical blocks per backing store into single `pread` syscalls.
    pub fn read_aligned_pages(
        &self,
        start_page: u64,
        buf: &mut [u8],
        follow_enabled: bool,
        policy: VerifyPolicy,
        mut shared_pages: Option<&mut Vec<u64>>,
    ) -> Result<()> {
        let blk = self.block_size as usize;
        debug_assert_eq!(buf.len() % blk, 0);
        let total_pages = (buf.len() / blk) as u64;
        let mut idx = 0u64;
        let mut pending: Option<PageReadSource> = None;

        while idx < total_pages {
            let first_page = start_page + idx;
            let src = match pending.take() {
                Some(s) => s,
                None => self.resolve_read_source(first_page, follow_enabled)?,
            };
            let mut run = 1u64;
            while idx + run < total_pages {
                if (first_page + run) / u64::from(self.chunk_blocks)
                    != first_page / u64::from(self.chunk_blocks)
                {
                    break;
                }
                let next_src = self.resolve_read_source(first_page + run, follow_enabled)?;
                let contiguous = match (src, next_src) {
                    (PageReadSource::Zero, PageReadSource::Zero)
                    | (PageReadSource::SharedZero, PageReadSource::SharedZero) => true,
                    (PageReadSource::Local(b), PageReadSource::Local(nb))
                    | (PageReadSource::BaseOrLocal(b), PageReadSource::BaseOrLocal(nb))
                    | (PageReadSource::Shared(b), PageReadSource::Shared(nb)) => {
                        b.checked_add(run as u32) == Some(nb)
                    }
                    _ => false,
                };
                if contiguous {
                    run += 1;
                } else {
                    pending = Some(next_src);
                    break;
                }
            }

            let dst = &mut buf[(idx as usize) * blk..((idx + run) as usize) * blk];
            let bytes = run * u64::from(self.block_size);
            let mut from_parent = false;
            match src {
                PageReadSource::Zero | PageReadSource::SharedZero => dst.fill(0),
                PageReadSource::Local(start_blk) => {
                    self.charge_local_read(bytes)?;
                    self.pread_local_blocks(
                        self.data_begin_for_page(first_page)?,
                        start_blk,
                        dst,
                    )
                    .map_err(|e| Error::from_io(&format!("pread {}", self.name), e))?;
                }
                PageReadSource::BaseOrLocal(start_blk) => {
                    if self.try_read_base_run(first_page, start_blk, run as u32, dst, policy)? {
                        from_parent = true;
                    } else {
                        self.charge_local_read(bytes)?;
                        self.pread_local_blocks(
                            self.data_begin_for_page(first_page)?,
                            start_blk,
                            dst,
                        )
                        .map_err(|e| Error::from_io(&format!("pread {}", self.name), e))?;
                    }
                }
                PageReadSource::Shared(start_blk) => {
                    self.charge_shared_read(bytes)?;
                    let off = self.data_begin_for_page(first_page)?
                        + (u64::from(start_blk) - 1) * u64::from(self.block_size);
                    let volume = self
                        .shared
                        .as_deref()
                        .expect("PageReadSource::Shared requires a shared volume");
                    volume_read(volume, off, dst)
                        .map_err(|e| Error::from_io(&format!("pread shared {}", self.name), e))?;
                    if let Some(pages) = shared_pages.as_deref_mut() {
                        for i in 0..run {
                            pages.push(first_page + i);
                        }
                    }
                }
            }
            for i in 0..run {
                let start = i as usize * blk;
                let page_data = &dst[start..start + blk];
                match src {
                    PageReadSource::Shared(_) | PageReadSource::SharedZero => {
                        self.verify_shared_page(first_page + i, page_data, policy)?
                    }
                    PageReadSource::BaseOrLocal(_) if from_parent => {
                        self.verify_logical_page_from(first_page + i, page_data, policy, "parent")?
                    }
                    PageReadSource::Zero
                    | PageReadSource::Local(_)
                    | PageReadSource::BaseOrLocal(_) => {
                        self.verify_logical_page(first_page + i, page_data, policy)?
                    }
                }
            }
            idx += run;
        }
        Ok(())
    }

    /// Fast concurrent read under `RwLock::read()`.
    /// Returns `Ok(false)` ONLY when `ent == CUBESTOR_ABSENT` on a writable, active export
    /// that must populate its local cache under `RwLock::write()`.
    #[inline]
    pub fn try_read_page_shared<P: Into<u64>>(
        &self,
        page: P,
        buf: &mut [u8],
        follow_enabled: bool,
        policy: VerifyPolicy,
    ) -> Result<bool> {
        let page = page.into();
        let ent = self.local_map_get(page)?;
        if ent == CUBESTOR_ZERO {
            buf[..self.block_size as usize].fill(0);
            self.verify_logical_page(page, &buf[..self.block_size as usize], policy)?;
            return Ok(true);
        }
        if cubestor_is_block(ent) {
            let blk = cubestor_block(ent);
            if blk == 0 || blk > self.block_count {
                return Err(Error::eio(format!(
                    "{}: map entry {blk} is out of range",
                    self.name
                )));
            }
            if follow_enabled
                && self.follow
                && !self.delta_test(page)?
                && self.try_read_base(page, blk, buf, policy)?
            {
                self.verify_logical_page_from(page, buf, policy, "parent")?;
                return Ok(true);
            }
            self.charge_local_read(buf.len() as u64)?;
            self.pread_local_block(self.data_begin_for_page(page)?, blk, buf)
                .map_err(|e| Error::from_io(&format!("pread {}", self.name), e))?;
            self.verify_logical_page(page, buf, policy)?;
            return Ok(true);
        }
        if ent != CUBESTOR_ABSENT {
            return Err(Error::eio(format!(
                "{}: invalid map entry {ent}",
                self.name
            )));
        }
        if self.full {
            buf[..self.block_size as usize].fill(0);
            self.verify_logical_page(page, &buf[..self.block_size as usize], policy)?;
            return Ok(true);
        }
        if !self.has_shared() {
            buf[..self.block_size as usize].fill(0);
            self.verify_logical_page(page, &buf[..self.block_size as usize], policy)?;
            return Ok(true);
        }
        // A block device read does not allocate or copy up. The shared layer is
        // authoritative until a write publishes a local block.
        let is_data = self.read_shared_page(page, buf, policy)?;
        if !is_data {
            buf[..self.block_size as usize].fill(0);
            self.verify_shared_page(page, &buf[..self.block_size as usize], policy)?;
        }
        Ok(true)
    }

    /// `true` when this read may copy a shared page into the local file.
    fn shared_cache_active(&self) -> bool {
        self.writable
            && !self.verify_fenced.load(Ordering::Acquire)
            && self.cache_shared
            && !self.shared_fallback
            && !self.full
            && self.has_shared()
    }

    /// Exclusive read path under `RwLock::write()` (used for cache fills and RMW partial writes).
    pub fn read_page_mut<P: Into<u64>>(
        &mut self,
        page: P,
        buf: &mut [u8],
        follow_enabled: bool,
        policy: VerifyPolicy,
    ) -> Result<()> {
        let page = page.into();
        if self.try_read_page_shared(page, buf, follow_enabled, policy)? {
            return Ok(());
        }

        let is_data = self.read_shared_page(page, buf, policy)?;
        if !is_data {
            buf[..self.block_size as usize].fill(0);
            self.verify_shared_page(page, &buf[..self.block_size as usize], policy)?;
            self.local_map_set(page, CUBESTOR_ZERO)?;
            self.mark_map(page);
            self.delta_set(page)?;
            self.crc_set_zero_page(page)?;
            self.stamp_meta();
            return Ok(());
        }

        let (blk, fresh) = self.block_for_unmapped(page)?;
        if let Err(err) = self.charge_local_write(buf.len() as u64) {
            self.release_claim(page, blk, fresh);
            return Err(err);
        }
        if let Err(e) = self.pwrite_local_block(self.data_begin_for_page(page)?, blk, buf) {
            self.release_claim(page, blk, fresh);
            return Err(Error::from_io(&format!("pwrite {}", self.name), e));
        }
        self.local_map_set(page, blk | CUBESTOR_FROM_SHARED)?;
        self.mark_map(page);
        self.delta_set(page)?;
        self.crc_set_page(page, buf)?;
        self.data_dirty = true;
        self.stamp_copyup();
        Ok(())
    }

    pub fn write_full_page<P: Into<u64>>(&mut self, page: P, buf: &[u8]) -> Result<()> {
        let page = page.into();
        debug_assert!(self.writable);
        if self.verify_fenced.load(Ordering::Acquire) {
            return Err(Error::eio(format!(
                "{}: volume is verify-fenced",
                self.name
            )));
        }
        if self.shared_fallback {
            return self.write_page_on_shared(page, buf);
        }
        let ent = self.local_map_get(page)?;
        if self.can_overwrite_mapped(ent) {
            let blk = cubestor_block(ent);
            if blk == 0 || blk > self.block_count {
                return Err(Error::eio(format!(
                    "{}: map entry {blk} is out of range",
                    self.name
                )));
            }
            self.charge_local_write(buf.len() as u64)?;
            self.pwrite_local_block(self.data_begin_for_page(page)?, blk, buf)
                .map_err(|e| Error::from_io(&format!("pwrite {}", self.name), e))?;
            if (ent & CUBESTOR_FROM_SHARED) != 0 {
                self.local_map_set(page, blk)?;
                self.mark_map(page);
            }
            self.delta_set(page)?;
            self.crc_set_page(page, buf)?;
            self.data_dirty = true;
            self.stamp_device_write();
            return Ok(());
        }

        let (blk, fresh) = self.block_for_unmapped(page)?;
        if let Err(err) = self.charge_local_write(buf.len() as u64) {
            self.release_claim(page, blk, fresh);
            return Err(err);
        }
        if let Err(e) = self.pwrite_local_block(self.data_begin_for_page(page)?, blk, buf) {
            self.release_claim(page, blk, fresh);
            return Err(Error::from_io(&format!("pwrite {}", self.name), e));
        }
        self.local_map_set(page, blk)?;
        self.mark_map(page);
        self.delta_set(page)?;
        self.crc_set_page(page, buf)?;
        self.data_dirty = true;
        self.stamp_device_write();
        Ok(())
    }

    pub fn zero_page<P: Into<u64>>(&mut self, page: P, punch: bool) -> Result<()> {
        let page = page.into();
        if self.verify_fenced.load(Ordering::Acquire) {
            return Err(Error::eio(format!(
                "{}: volume is verify-fenced",
                self.name
            )));
        }
        let (chunk, _) = self.split_page(page)?;
        if self.shared_fallback {
            return self.zero_fallback_page(page, punch);
        }
        let ent = self.local_map_get(page)?;
        if cubestor_is_block(ent) {
            let blk = cubestor_block(ent);
            if blk == 0 || blk > self.block_count {
                return Err(Error::eio(format!(
                    "{}: map entry {blk} is out of range",
                    self.name
                )));
            }
            if self.can_overwrite_mapped(ent) {
                self.zero_owned_block(page, blk, punch)?;
                // The block stays allocated. Clearing FROM_SHARED records that
                // this local copy now differs from the shared baseline.
                if (ent & CUBESTOR_FROM_SHARED) != 0 {
                    self.local_map_set(page, blk)?;
                    self.mark_map(page);
                }
                self.delta_set(page)?;
                self.crc_set_zero_page(page)?;
                self.data_dirty = true;
                self.stamp_device_write();
                return Ok(());
            }
        }
        if ent == CUBESTOR_ABSENT {
            if !self.full && self.has_shared() {
                let sent = self.shared_map_get(page)?;
                if cubestor_is_block(sent) {
                    let blk = cubestor_block(sent);
                    if blk == 0 || blk > self.block_count {
                        return Err(Error::eio(format!(
                            "{}: shared map entry {blk} is out of range",
                            self.name
                        )));
                    }
                    // The block is already allocated. Keep its index and discard
                    // the local bytes instead of replacing the mapping with ZERO.
                    self.ensure_alloc_blk(chunk, blk)?;
                    self.zero_owned_block(page, blk, punch)?;
                    let bit = self.chunk_alloc_offset(chunk) * 8 + (blk - 1) as usize;
                    if (self.alloc[bit / 8] & (1u8 << (bit % 8))) == 0 {
                        self.alloc[bit / 8] |= 1u8 << (bit % 8);
                        self.note_alloc_change(chunk, blk)?;
                    }
                    self.local_map_set(page, blk)?;
                    self.mark_map(page);
                    self.delta_set(page)?;
                    self.crc_set_zero_page(page)?;
                    self.data_dirty = true;
                    self.stamp_device_write();
                    return Ok(());
                }
            }
            self.local_map_set(page, CUBESTOR_ZERO)?;
            self.mark_map(page);
            self.delta_set(page)?;
            self.crc_set_zero_page(page)?;
            self.stamp_device_write();
            return Ok(());
        }
        if ent == CUBESTOR_ZERO {
            return Ok(());
        }
        Err(Error::eio(format!(
            "{}: invalid map entry {ent}",
            self.name
        )))
    }

    #[inline]
    pub fn page_kind<P: Into<u64>>(&self, page: P) -> Result<u32> {
        let page = page.into();
        let ent = self.local_map_get(page)?;
        if ent == CUBESTOR_ZERO {
            return Ok(EXTENT_HOLE | EXTENT_ZERO);
        }
        if cubestor_is_block(ent) {
            return Ok(0);
        }
        if ent != CUBESTOR_ABSENT {
            return Err(Error::eio(format!(
                "{}: invalid map entry {ent}",
                self.name
            )));
        }
        if self.full || !self.has_shared() {
            return Ok(EXTENT_HOLE | EXTENT_ZERO);
        }
        let sent = self.shared_map_get(page)?;
        if sent != CUBESTOR_ABSENT && sent != CUBESTOR_ZERO {
            return Ok(0);
        }
        Ok(EXTENT_HOLE | EXTENT_ZERO)
    }

    #[inline]
    pub fn check_range(&self, offset: u64, count: u32) -> Result<()> {
        if count == 0 {
            return Ok(());
        }
        if offset > self.virtual_size || (count as u64) > self.virtual_size - offset {
            return Err(Error::einval(format!(
                "{}: request is out of range",
                self.name
            )));
        }
        Ok(())
    }

    fn open_base(&mut self, local_dirfd: RawFd, follow_enabled: bool) {
        *write_unpoison(&self.base) = None;
        self.base_alive.store(false, Ordering::Release);
        self.base_reads.store(0, Ordering::Relaxed);

        let base_name = name_str(&self.base_name_id);
        if !follow_enabled || !self.follow || base_name.is_empty() {
            return;
        }
        if !valid_export_name(base_name) || base_name == self.name {
            return;
        }
        let Ok(fd) = openat_fd(
            local_dirfd,
            base_name,
            libc::O_RDONLY | libc::O_CLOEXEC | libc::O_NOCTTY,
            0,
        ) else {
            return;
        };
        let Ok(st) = fstat_fd(fd.as_raw_fd()) else {
            return;
        };
        if (st.st_mode & libc::S_IFMT) != libc::S_IFREG || st.st_nlink == 0 {
            return;
        }
        let Ok(base_info) = read_header(fd.as_raw_fd()) else {
            return;
        };
        if name_str(&base_info.name) != base_name
            || base_info.block_size != self.block_size
            || base_info.chunk_blocks != self.chunk_blocks
            || base_info.chunk_count < self.chunk_count
            || base_info.chunk_meta_offset != self.chunk_meta_offset
            || base_info.chunk_meta_bytes != self.chunk_meta_bytes
            || base_info.virtual_size < self.virtual_size
            || base_info.uuid != self.base_uuid
        {
            return;
        }
        let Ok(st) = fstat_fd(fd.as_raw_fd()) else {
            return;
        };
        let required = volume_image_len(
            base_info.chunk_meta_offset,
            base_info.chunk_meta_bytes,
            base_info.chunk_blocks,
            base_info.block_size,
            base_info.chunk_count,
        );
        if st.st_size < required as i64 {
            return;
        }

        let meta = usize::try_from(base_info.data_begin)
            .ok()
            .and_then(|len| LocalMeta::map(fd.as_raw_fd(), len, false).ok());
        let extra = base_info.chunk_count.saturating_sub(1) as usize;
        *write_unpoison(&self.base) = Some(Arc::new(BaseImage {
            fd,
            data_begin: base_info.data_begin,
            block_size: base_info.block_size,
            block_count: base_info.block_count,
            virtual_entries: base_info.virtual_size / u64::from(base_info.block_size),
            chunk_blocks: base_info.chunk_blocks,
            chunk_count: base_info.chunk_count,
            chunk_meta_offset: base_info.chunk_meta_offset,
            chunk_meta_bytes: base_info.chunk_meta_bytes,
            data_verify: base_info.data_verify(),
            meta,
            chunk_metas: (0..extra).map(|_| OnceLock::new()).collect(),
        }));
        self.base_alive.store(true, Ordering::Release);
    }
}

fn ensure_data_len(name: &str, fd: RawFd, info: &CubestorInfo, writable: bool) -> Result<bool> {
    let st = fstat_fd(fd).map_err(|e| Error::from_io(&format!("fstat {name}"), e))?;
    let required = volume_image_len(
        info.chunk_meta_offset,
        info.chunk_meta_bytes,
        info.chunk_blocks,
        info.block_size,
        info.chunk_count,
    );
    if st.st_size < required as i64 {
        return Err(Error::eio(format!("{name}: image layout is past EOF")));
    }
    if writable && st.st_size as u64 > required {
        ftruncate_fd(fd, required).map_err(|e| Error::from_io(&format!("ftruncate {name}"), e))?;
        return Ok(true);
    }
    Ok(false)
}

struct FlushGate {
    running: bool,
    epoch: u64,
}

pub struct ImageEntry {
    pub name: String,
    pub writable: AtomicBool,
    pub inner: RwLock<Image>,
    storage: Arc<StorageRateLimit>,
    ratelimit: RwLimit,
    page_locks: Vec<Mutex<()>>,
    flush_gate: Mutex<FlushGate>,
    flush_cv: Condvar,
}

fn new_entry(name: String, writable: bool, img: Image, ratelimit: RwLimit) -> Arc<ImageEntry> {
    let storage = Arc::clone(&img.storage);
    Arc::new(ImageEntry {
        name,
        writable: AtomicBool::new(writable),
        inner: RwLock::new(img),
        storage,
        ratelimit,
        page_locks: (0..PAGE_LOCKS).map(|_| Mutex::new(())).collect(),
        flush_gate: Mutex::new(FlushGate {
            running: false,
            epoch: 0,
        }),
        flush_cv: Condvar::new(),
    })
}

#[allow(dead_code)]
enum PageGuards<'a> {
    None,
    One(MutexGuard<'a, ()>),
    Many(Vec<MutexGuard<'a, ()>>),
}

fn lock_page(locks: &[Mutex<()>], page: usize) -> MutexGuard<'_, ()> {
    locks[page % locks.len()]
        .lock()
        .unwrap_or_else(|err| err.into_inner())
}

/// Acquire page-stripe locks covering `[start_page, start_page + count)` in
/// strictly ascending stripe index order without duplicates, avoiding AB-BA
/// deadlocks and self-deadlock on wrap-around.
fn lock_page_range(locks: &[Mutex<()>], start_page: u64, count: usize) -> PageGuards<'_> {
    let n = locks.len();
    if count == 0 || n == 0 {
        return PageGuards::None;
    }
    if count == 1 {
        return PageGuards::One(lock_page(locks, (start_page % (n as u64)) as usize));
    }
    if count >= n {
        let mut guards = Vec::with_capacity(n);
        for slot in locks {
            guards.push(slot.lock().unwrap_or_else(|err| err.into_inner()));
        }
        return PageGuards::Many(guards);
    }
    let first = (start_page % (n as u64)) as usize;
    let mut guards = Vec::with_capacity(count);
    if first + count <= n {
        for slot in &locks[first..first + count] {
            guards.push(slot.lock().unwrap_or_else(|err| err.into_inner()));
        }
    } else {
        let wrap = first + count - n;
        for slot in &locks[..wrap] {
            guards.push(slot.lock().unwrap_or_else(|err| err.into_inner()));
        }
        for slot in &locks[first..] {
            guards.push(slot.lock().unwrap_or_else(|err| err.into_inner()));
        }
    }
    PageGuards::Many(guards)
}

struct CachedImage {
    entry: Arc<ImageEntry>,
    refcount: usize,
}

struct Opening {
    name: String,
    done: bool,
    err: Option<Error>,
    waiters: usize,
}

struct ImageCache {
    images: Vec<CachedImage>,
    openings: Vec<Arc<Mutex<Opening>>>,
}

struct AllocTrack {
    alloc: Vec<u8>,
    resident: Vec<u8>,
    loaded: u32,
}

pub struct CubestorState {
    pub local_dir: String,
    pub shared_dir: String,
    /// `true` when `shared_store` is a loaded plugin rather than a directory.
    plugin_shared: bool,
    pub local_dirfd: OwnedFd,
    pub follow_enabled: bool,
    /// `0` disables the escape hatch. The data path never calls `statvfs`.
    pub fallback_low_bytes: u64,
    pub fallback_high_bytes: u64,
    /// Copy every shared data page a read touches into the local file.
    pub cache_shared: bool,
    /// Maximum read size eligible for shared-to-local cache fill. Zero is
    /// unlimited.
    pub cache_shared_max_io_bytes: u64,
    pub verify_policy: AtomicU8,
    /// Open the local overlay file with `O_DIRECT`.
    ///
    /// Buffered writes leave guest data in the host page cache a second time,
    /// so the clone that publishes a volume waits for that backlog and a page
    /// fault on the node queues behind it. Set from `[backend] local_cache`.
    direct_io: AtomicBool,
    /// Bytes available on `local_dir`, sampled by the daemon main thread.
    /// `u64::MAX` means the sample is not available yet.
    local_available: AtomicU64,
    volume_limits: RwLimit,
    storage: Arc<StorageRateLimit>,
    cache: Mutex<ImageCache>,
    open_cond: Condvar,
    shared_meta_cache: Arc<SharedMetaCache>,
    /// Dropped after the image cache so plugin volumes close before `dlclose`.
    shared_store: Option<Arc<dyn SharedStore>>,
}

fn page_bit_test(bits: &[u8], page: usize) -> bool {
    let byte = page / 8;
    byte < bits.len() && (bits[byte] & (1u8 << (page % 8))) != 0
}

fn page_bit_set(bits: &mut [u8], page: usize) {
    let byte = page / 8;
    if byte < bits.len() {
        bits[byte] |= 1u8 << (page % 8);
    }
}

fn page_bit_clear(bits: &mut [u8], page: usize) {
    let byte = page / 8;
    if byte < bits.len() {
        bits[byte] &= !(1u8 << (page % 8));
    }
}

/// First clear bit in `[start, end)`, as a 0-based index. Bitmap bit 0 is the
/// low bit of byte 0 on every endian, so words are decoded little-endian.
fn first_free_bit(bitmap: &[u8], start: u32, end: u32) -> Option<u32> {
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

fn directory_available_bytes(path: &str) -> io::Result<u64> {
    let c_path = std::ffi::CString::new(path)
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "invalid local-dir"))?;
    // SAFETY: `libc::statvfs` is a plain C struct initialized by `statvfs` below.
    let mut stat = unsafe { std::mem::zeroed::<libc::statvfs>() };
    // SAFETY: `c_path` is a valid NUL-terminated path string and `stat` is valid for writes.
    if unsafe { libc::statvfs(c_path.as_ptr(), &mut stat) } != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(stat.f_bavail.saturating_mul(stat.f_frsize))
}

impl CubestorState {
    #[allow(clippy::too_many_arguments)]
    pub fn new(
        local_dir: String,
        shared_dir: String,
        plugin_shared: bool,
        local_dirfd: OwnedFd,
        shared_store: Arc<dyn SharedStore>,
        follow_enabled: bool,
        fallback_low_bytes: u64,
        fallback_high_bytes: u64,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
    ) -> Result<Self> {
        let state = Self {
            local_dir,
            shared_dir,
            plugin_shared,
            local_dirfd,
            shared_store: Some(shared_store),
            follow_enabled,
            fallback_low_bytes,
            fallback_high_bytes,
            cache_shared,
            cache_shared_max_io_bytes,
            verify_policy: AtomicU8::new(VerifyPolicy::Off as u8),
            direct_io: AtomicBool::new(false),
            local_available: AtomicU64::new(u64::MAX),
            volume_limits: RwLimit::unlimited(),
            storage: Arc::new(StorageRateLimit::unlimited()),
            cache: Mutex::new(ImageCache {
                images: Vec::new(),
                openings: Vec::new(),
            }),
            open_cond: Condvar::new(),
            shared_meta_cache: Arc::new(SharedMetaCache::new(DEFAULT_SHARED_META_CACHE_BYTES)),
        };
        state.refresh_local_available();
        Ok(state)
    }

    pub(super) fn uses_shared_plugin(&self) -> bool {
        self.plugin_shared
    }

    pub(super) fn shared_store_arc(&self) -> Arc<dyn SharedStore> {
        Arc::clone(self.shared_store.as_ref().expect("overlay shared store"))
    }

    /// Replace limits before any export is opened. Each volume gets its own
    /// copy of `volume`; local and shared buckets stay process-wide.
    pub fn install_limits(&mut self, volume: RwLimit, storage: StorageRateLimit) {
        if volume.any() || storage.local.any() || storage.shared.any() {
            observe::info(format_args!(
                "ratelimit volume read {} write {} | local read {} write {} | shared read {} write {}",
                volume.read.summary(),
                volume.write.summary(),
                storage.local.read.summary(),
                storage.local.write.summary(),
                storage.shared.read.summary(),
                storage.shared.write.summary(),
            ));
        }
        self.volume_limits = volume;
        self.storage = Arc::new(storage);
    }

    pub fn set_verify_policy(&self, policy: VerifyPolicy) {
        self.verify_policy.store(policy as u8, Ordering::Release);
    }

    pub fn verify_policy(&self) -> VerifyPolicy {
        VerifyPolicy::from_u8(self.verify_policy.load(Ordering::Acquire))
    }

    /// Open the local overlay file with `O_DIRECT`.
    pub fn set_direct_io(&self, enabled: bool) {
        self.direct_io.store(enabled, Ordering::Release);
    }

    pub fn direct_io(&self) -> bool {
        self.direct_io.load(Ordering::Acquire)
    }

    /// Update the process-wide memory cap for cached shared-layer metadata pages.
    pub fn set_shared_meta_cache_bytes(&self, max_bytes: usize) {
        self.shared_meta_cache.set_max_bytes(max_bytes);
    }

    pub fn shared_meta_cache_max_bytes(&self) -> usize {
        self.shared_meta_cache.max_bytes()
    }

    pub fn shared_meta_cache_used_bytes(&self) -> usize {
        self.shared_meta_cache.used_bytes()
    }

    /// One `statvfs` of `local_dir`. The data path only reads `local_available`.
    pub fn refresh_local_available(&self) {
        if self.fallback_low_bytes == 0 {
            return;
        }
        self.refresh_local_available_sample();
    }

    /// Sample local free space regardless of whether shared fallback is
    /// enabled. Reclaim calls this after a pass so fallback sees recovered
    /// space without waiting for the daemon's next maintenance tick.
    pub fn refresh_local_available_sample(&self) -> Option<u64> {
        match directory_available_bytes(&self.local_dir) {
            Ok(bytes) => {
                self.local_available.store(bytes, Ordering::Relaxed);
                Some(bytes)
            }
            Err(err) => {
                observe::warn(format_args!(
                    "statvfs {}: {err}; keeping the previous free-space sample",
                    self.local_dir
                ));
                None
            }
        }
    }

    pub fn open_local(
        local_dir: String,
        local_dirfd: OwnedFd,
        follow_enabled: bool,
    ) -> Result<Self> {
        Ok(Self {
            local_dir,
            shared_dir: String::new(),
            plugin_shared: false,
            local_dirfd,
            shared_store: None,
            follow_enabled,
            fallback_low_bytes: 0,
            fallback_high_bytes: 0,
            cache_shared: false,
            cache_shared_max_io_bytes: 0,
            verify_policy: AtomicU8::new(VerifyPolicy::Off as u8),
            direct_io: AtomicBool::new(false),
            local_available: AtomicU64::new(u64::MAX),
            volume_limits: RwLimit::unlimited(),
            storage: Arc::new(StorageRateLimit::unlimited()),
            cache: Mutex::new(ImageCache {
                images: Vec::new(),
                openings: Vec::new(),
            }),
            open_cond: Condvar::new(),
            shared_meta_cache: Arc::new(SharedMetaCache::new(0)),
        })
    }

    pub fn list_exports(&self) -> Result<Vec<String>> {
        if self.plugin_shared {
            return self
                .shared_store
                .as_ref()
                .expect("plugin shared store")
                .list_volumes();
        }
        let scan = if self.shared_store.is_some() {
            self.shared_dir.as_str()
        } else {
            self.local_dir.as_str()
        };
        let s_cstr =
            std::ffi::CString::new(scan).map_err(|_| Error::einval("invalid image directory"))?;
        // SAFETY: `s_cstr` is a valid NUL-terminated path string.
        let dir = unsafe { libc::opendir(s_cstr.as_ptr()) };
        if dir.is_null() {
            return Err(Error::from_io(
                "opendir shared-dir",
                std::io::Error::last_os_error(),
            ));
        }
        // SAFETY: `dir` is non-null and open for the duration of the loop.
        let dfd = unsafe { libc::dirfd(dir) };
        let mut names = Vec::new();
        loop {
            // SAFETY: Resetting thread-local errno before `readdir` distinguishes EOF from error.
            unsafe { *libc::__errno_location() = 0 };
            // SAFETY: `dir` is exclusively owned by this function until `closedir`.
            let ent = unsafe { libc::readdir(dir) };
            if ent.is_null() {
                // SAFETY: Reading thread-local errno and closing the valid `dir` stream once.
                let err = unsafe { *libc::__errno_location() };
                unsafe { libc::closedir(dir) };
                if err != 0 {
                    return Err(Error::new(err, "readdir shared-dir failed"));
                }
                break;
            }
            // SAFETY: `ent` is non-null and `d_name` is NUL-terminated per POSIX `readdir`.
            let cname = unsafe { CStr::from_ptr((*ent).d_name.as_ptr()) };
            let Ok(name) = cname.to_str() else {
                continue;
            };
            if name.starts_with('.') || !valid_export_name(name) {
                continue;
            }
            // SAFETY: `libc::stat` is a plain C struct initialized by `fstatat` below.
            let mut st: libc::stat = unsafe { std::mem::zeroed() };
            // SAFETY: `dfd` is a valid directory fd and `cname` is a valid C string.
            if unsafe { libc::fstatat(dfd, cname.as_ptr(), &mut st, libc::AT_SYMLINK_NOFOLLOW) } < 0
            {
                continue;
            }
            if (st.st_mode & libc::S_IFMT) != libc::S_IFREG
                || (st.st_size as usize) < CUBESTOR_HEADER_SIZE
            {
                continue;
            }
            if !shared_header_ok(dfd, name) {
                continue;
            }
            if !names.iter().any(|n: &String| n == name) {
                names.push(name.to_string());
            }
        }
        Ok(names)
    }

    pub fn open_session(
        self: &Arc<Self>,
        export_name: &str,
        readonly: bool,
    ) -> Result<ExportSession> {
        if !valid_export_name(export_name) {
            return Err(Error::einval("invalid export name"));
        }
        let img = match self.image_acquire(export_name, !readonly) {
            Ok(img) => img,
            Err(err) => {
                observe::volume_open_failed(export_name, &err);
                return Err(err);
            }
        };
        observe::volume_opened();
        let stats = crate::stats::volume_stats(export_name);
        stats.session_open();
        let img_writable = img.writable.load(Ordering::Acquire);
        let (virtual_size, needs_verify) = {
            let inner = read_unpoison(&img.inner);
            (
                inner.virtual_size,
                inner.data_verify || inner.shared_data_verify,
            )
        };
        Ok(ExportSession {
            state: Arc::clone(self),
            img,
            stats,
            virtual_size,
            writable: !readonly && img_writable,
            limit_read: self.volume_limits.read.is_enabled(),
            limit_write: self.volume_limits.write.is_enabled(),
            needs_verify,
        })
    }

    fn load_alloc_track(info: &CubestorInfo, name: &str) -> Result<AllocTrack> {
        let pages = alloc_page_count(info.chunk_blocks, info.block_size)
            .checked_mul(info.chunk_count as usize)
            .ok_or_else(|| Error::einval(format!("{name}: allocation bitmap is too large")))?;
        if info.alloc_loaded_pages as usize > pages {
            return Err(Error::einval(format!(
                "{name}: loaded allocation page count exceeds the bitmap"
            )));
        }
        Ok(AllocTrack {
            alloc: vec![0u8; bitmap_bytes(info.chunk_blocks) as usize * info.chunk_count as usize],
            resident: vec![0u8; pages.div_ceil(8)],
            loaded: info.alloc_loaded_pages,
        })
    }

    /// Open the local overlay file, honouring `[backend] local_cache`.
    ///
    /// `O_DIRECT` is not supported by every filesystem: a FUSE mount or some
    /// network filesystems reject it with `EINVAL`, and the open is the only
    /// place the kernel reports that (a 4Kn disk, by contrast, accepts the
    /// open and fails per I/O on alignment). Falling back here keeps the
    /// default from making a volume unopenable; the effective mode is returned
    /// so the image can bounce its unaligned metadata.
    fn open_local_file(
        &self,
        ldfd: RawFd,
        name: &str,
        writable: bool,
    ) -> Result<(OwnedFd, bool)> {
        let base = (if writable {
            libc::O_RDWR
        } else {
            libc::O_RDONLY
        }) | libc::O_CLOEXEC
            | libc::O_NOCTTY;
        if writable && self.direct_io() {
            match openat_fd(ldfd, name, base | libc::O_DIRECT, 0) {
                Ok(fd) => return Ok((fd, true)),
                Err(e) if e.raw_os_error() == Some(libc::EINVAL) => {
                    observe::warn(format_args!(
                        "local overlay {name}: O_DIRECT unsupported on {}; falling back to buffered",
                        self.local_dir
                    ));
                }
                Err(e) => return Err(Error::from_io(&format!("open {name}"), e)),
            }
        }
        let fd = openat_fd(ldfd, name, base, 0)
            .map_err(|e| Error::from_io(&format!("open {name}"), e))?;
        Ok((fd, false))
    }

    fn read_local_header(fd: &OwnedFd, direct: bool) -> Result<(CubestorInfo, bool)> {
        let raw = fd.as_raw_fd();
        let info = read_header_direct(raw, direct)?;
        if !direct || info.block_size as usize >= DIRECT_IO_ALIGNMENT {
            return Ok((info, direct));
        }

        // Different logical pages can share a single direct I/O bounce block.
        // Their page locks cannot serialize a read-modify-write of that block.
        // Keep the locked inode and switch modes before publishing the image.
        // SAFETY: fd is live and exclusively owned during image initialization.
        let flags = unsafe { libc::fcntl(raw, libc::F_GETFL) };
        if flags < 0 || unsafe { libc::fcntl(raw, libc::F_SETFL, flags & !libc::O_DIRECT) } < 0 {
            return Err(Error::from_io(
                "disable O_DIRECT",
                io::Error::last_os_error(),
            ));
        }
        observe::warn(format_args!(
            "local image {}: block size {} below {DIRECT_IO_ALIGNMENT}, using buffered I/O",
            name_str(&info.name),
            info.block_size
        ));
        Ok((info, false))
    }

    fn image_open_local(&self, name: &str, writable: bool) -> Result<Arc<ImageEntry>> {
        let ldfd = self.local_dirfd.as_raw_fd();
        let (local_fd, direct) = self.open_local_file(ldfd, name, writable)?;
        let lst = fstat_fd(local_fd.as_raw_fd())
            .map_err(|e| Error::from_io(&format!("fstat {name}"), e))?;
        if (lst.st_mode & libc::S_IFMT) != libc::S_IFREG {
            return Err(Error::einval(format!("{name} is not a regular file")));
        }
        lock_file_ex(local_fd.as_raw_fd())
            .map_err(|e| Error::from_io(&format!("flock {name}"), e))?;

        let (linfo, direct) = Self::read_local_header(&local_fd, direct)?;
        if !linfo.local_header_present {
            return Err(Error::einval(format!("{name}: local header is missing")));
        }
        let effective_writable = writable;
        let track = Self::load_alloc_track(&linfo, name)?;
        let data_dirty = ensure_data_len(name, local_fd.as_raw_fd(), &linfo, effective_writable)?;
        let vol_id = self.shared_meta_cache.alloc_vol_id();

        let mut img = Image {
            name: name.to_string(),
            vol_id,
            writable: effective_writable,
            local_fd,
            direct,
            meta: None,
            chunk_metas: Vec::new(),
            shared: None,
            virtual_size: linfo.virtual_size,
            block_size: linfo.block_size,
            virtual_entries: linfo.virtual_size / u64::from(linfo.block_size),
            chunk_blocks: linfo.chunk_blocks,
            chunk_count: linfo.chunk_count,
            data_begin: linfo.data_begin,
            chunk_meta_offset: linfo.chunk_meta_offset,
            chunk_meta_bytes: linfo.chunk_meta_bytes,
            bitmap_begin: linfo.bitmap_begin,
            alloc_bitmap_begin: linfo.alloc_bitmap_begin,
            local_header_begin: linfo.local_header_begin,
            nentries: linfo.nentries,
            block_count: linfo.block_count,
            generation: linfo.generation,
            name_id: linfo.name,
            base_name_id: linfo.base_name,
            uuid: linfo.uuid,
            base_uuid: linfo.base_uuid,
            sync_state: linfo.sync_state,
            priority: linfo.priority,
            map_dirty: Vec::new(),
            map_pages: 0,
            any_map_dirty: false,
            alloc: track.alloc,
            alloc_dirty: Vec::new(),
            alloc_pages: 0,
            any_alloc_dirty: false,
            alloc_cursor: vec![0; linfo.chunk_count as usize],
            alloc_page_full: Vec::new(),
            alloc_resident: track.resident,
            alloc_loaded: track.loaded,
            alloc_meta_dirty: false,
            delta_dirty: Vec::new(),
            delta_pages: 0,
            any_delta_dirty: false,
            data_verify: (linfo.global_flags & CUBESTOR_G_F_DATA_VERIFY) != 0,
            crc_dirty: Vec::new(),
            crc_pages: 0,
            any_crc_dirty: false,
            shared_data_verify: false,
            verify_fenced: AtomicBool::new(false),
            data_dirty,
            full: (linfo.global_flags & CUBESTOR_G_F_FULL) != 0,
            follow: (linfo.local_flags & CUBESTOR_L_F_FOLLOW) != 0,
            delta: (linfo.local_flags & CUBESTOR_L_F_DELTA) != 0,
            flags_dirty: false,
            shared_fallback: false,
            shared_data_dirty: false,
            cache_shared: false,
            base: RwLock::new(None),
            base_alive: AtomicBool::new(false),
            base_reads: AtomicU32::new(0),
            shared_meta_cache: Arc::clone(&self.shared_meta_cache),
            shared_meta_fill_lock: Mutex::new(()),
            shared_block_count: 0,
            shared_data_begin: 0,
            shared_name: [0u8; CUBESTOR_UUID_SIZE],
            stamped_dev_write_sec: AtomicU64::new(0),
            storage: Arc::clone(&self.storage),
        };
        img.prepare_tracking();
        img.attach_local_meta()?;
        if img.writable && (img.data_dirty || img.any_map_dirty) {
            img.flush_locked()?;
        }
        img.open_base(ldfd, self.follow_enabled);
        let eff_writable = img.writable;
        Ok(new_entry(
            name.to_string(),
            eff_writable,
            img,
            self.volume_limits.fresh(),
        ))
    }

    fn image_open(&self, name: &str, writable: bool) -> Result<Arc<ImageEntry>> {
        if self.shared_store.is_none() {
            return self.image_open_local(name, writable);
        }
        let ldfd = self.local_dirfd.as_raw_fd();
        let (local_fd, direct) = self.open_local_file(ldfd, name, writable)?;
        self.finish_open(name, writable, local_fd, direct)
    }

    fn finish_open(
        &self,
        name: &str,
        writable: bool,
        local_fd: OwnedFd,
        direct: bool,
    ) -> Result<Arc<ImageEntry>> {
        let ldfd = self.local_dirfd.as_raw_fd();
        let store = self.shared_store.as_ref().expect("overlay shared store");

        let lst = fstat_fd(local_fd.as_raw_fd())
            .map_err(|e| Error::from_io(&format!("fstat local {name}"), e))?;
        if (lst.st_mode & libc::S_IFMT) != libc::S_IFREG {
            return Err(Error::einval(format!("local {name} is not a regular file")));
        }
        lock_file_ex(local_fd.as_raw_fd())
            .map_err(|e| Error::from_io(&format!("flock {name}"), e))?;

        let initial_shared_writable = writable && self.fallback_low_bytes != 0;
        let shared = store.open_volume(name, initial_shared_writable)?;
        let sinfo = read_volume_header(shared.as_ref())?;
        let shared_len = shared
            .get_size()
            .map_err(|e| Error::from_io(&format!("fstat shared {name}"), e))?;
        if let Some((dev, ino)) = shared
            .file_id()
            .map_err(|e| Error::from_io(&format!("fstat shared {name}"), e))?
        {
            if lst.st_dev as u64 == dev && lst.st_ino as u64 == ino {
                return Err(Error::einval(format!(
                    "{name}: local and shared files are the same inode"
                )));
            }
        }
        let shared_required = volume_image_len(
            sinfo.chunk_meta_offset,
            sinfo.chunk_meta_bytes,
            sinfo.chunk_blocks,
            sinfo.block_size,
            sinfo.chunk_count,
        );
        if shared_len < shared_required {
            return Err(Error::eio(format!(
                "{name}: shared image layout is past EOF"
            )));
        }
        let sblocks = sinfo.block_count;
        let (linfo, direct) = Self::read_local_header(&local_fd, direct)?;
        if linfo.virtual_size != sinfo.virtual_size {
            return Err(Error::einval(format!(
                "{name}: local and shared virtual sizes differ"
            )));
        }
        if linfo.block_size != sinfo.block_size {
            return Err(Error::einval(format!(
                "{name}: local and shared block sizes differ"
            )));
        }
        if linfo.journal_size != sinfo.journal_size
            || linfo.local_header_begin != sinfo.local_header_begin
            || linfo.chunk_blocks != sinfo.chunk_blocks
            || linfo.chunk_count != sinfo.chunk_count
            || linfo.chunk_meta_offset != sinfo.chunk_meta_offset
            || linfo.chunk_meta_bytes != sinfo.chunk_meta_bytes
        {
            return Err(Error::einval(format!(
                "{name}: local and shared layouts differ"
            )));
        }
        if (linfo.global_flags & CUBESTOR_G_F_JOURNAL)
            != (sinfo.global_flags & CUBESTOR_G_F_JOURNAL)
        {
            return Err(Error::einval(format!(
                "{name}: local and shared journal flags differ"
            )));
        }
        if !linfo.local_header_present {
            return Err(Error::einval(format!("{name}: local header is missing")));
        }
        let effective_writable = writable;
        let track = Self::load_alloc_track(&linfo, name)?;
        let data_dirty = ensure_data_len(name, local_fd.as_raw_fd(), &linfo, effective_writable)?;
        // Shared stays read-only unless this export may write it. When
        // `fallback_low_bytes != 0`, the initial open above already requested
        // writable access so only one shared `open_volume` round trip runs.
        let shared = if writable
            && !initial_shared_writable
            && (linfo.local_flags & CUBESTOR_L_F_FALLBACK) != 0
        {
            drop(shared);
            store.open_volume(name, true)?
        } else {
            shared
        };

        let vol_id = self.shared_meta_cache.alloc_vol_id();
        let mut img = Image {
            name: name.to_string(),
            vol_id,
            writable: effective_writable,
            local_fd,
            direct,
            meta: None,
            chunk_metas: Vec::new(),
            shared: Some(shared),
            virtual_size: linfo.virtual_size,
            block_size: linfo.block_size,
            virtual_entries: linfo.virtual_size / u64::from(linfo.block_size),
            chunk_blocks: linfo.chunk_blocks,
            chunk_count: linfo.chunk_count,
            data_begin: linfo.data_begin,
            chunk_meta_offset: linfo.chunk_meta_offset,
            chunk_meta_bytes: linfo.chunk_meta_bytes,
            bitmap_begin: linfo.bitmap_begin,
            alloc_bitmap_begin: linfo.alloc_bitmap_begin,
            local_header_begin: linfo.local_header_begin,
            nentries: linfo.nentries,
            block_count: linfo.block_count,
            generation: linfo.generation,
            name_id: linfo.name,
            base_name_id: linfo.base_name,
            uuid: linfo.uuid,
            base_uuid: linfo.base_uuid,
            sync_state: linfo.sync_state,
            priority: linfo.priority,
            map_dirty: Vec::new(),
            map_pages: 0,
            any_map_dirty: false,
            alloc: track.alloc,
            alloc_dirty: Vec::new(),
            alloc_pages: 0,
            any_alloc_dirty: false,
            alloc_cursor: vec![0; linfo.chunk_count as usize],
            alloc_page_full: Vec::new(),
            alloc_resident: track.resident,
            alloc_loaded: track.loaded,
            alloc_meta_dirty: false,
            delta_dirty: Vec::new(),
            delta_pages: 0,
            any_delta_dirty: false,
            data_verify: (linfo.global_flags & CUBESTOR_G_F_DATA_VERIFY) != 0,
            crc_dirty: Vec::new(),
            crc_pages: 0,
            any_crc_dirty: false,
            shared_data_verify: (sinfo.global_flags & CUBESTOR_G_F_DATA_VERIFY) != 0,
            verify_fenced: AtomicBool::new(false),
            data_dirty,
            full: (linfo.global_flags & CUBESTOR_G_F_FULL) != 0,
            follow: (linfo.local_flags & CUBESTOR_L_F_FOLLOW) != 0,
            delta: (linfo.local_flags & CUBESTOR_L_F_DELTA) != 0,
            flags_dirty: false,
            shared_fallback: (linfo.local_flags & CUBESTOR_L_F_FALLBACK) != 0,
            shared_data_dirty: false,
            cache_shared: self.cache_shared,
            base: RwLock::new(None),
            base_alive: AtomicBool::new(false),
            base_reads: AtomicU32::new(0),
            shared_meta_cache: Arc::clone(&self.shared_meta_cache),
            shared_meta_fill_lock: Mutex::new(()),
            shared_block_count: sblocks,
            shared_data_begin: sinfo.data_begin,
            shared_name: sinfo.name,
            stamped_dev_write_sec: AtomicU64::new(0),
            storage: Arc::clone(&self.storage),
        };
        img.prepare_tracking();
        img.attach_local_meta()?;
        img.resume_shared_fallback(
            self.fallback_low_bytes,
            self.fallback_high_bytes,
            self.local_available.load(Ordering::Relaxed),
        )?;
        if img.writable && (img.data_dirty || img.any_map_dirty || img.shared_data_dirty) {
            img.flush_locked()?;
        }

        img.open_base(ldfd, self.follow_enabled);
        let eff_writable = img.writable;
        Ok(new_entry(
            name.to_string(),
            eff_writable,
            img,
            self.volume_limits.fresh(),
        ))
    }

    pub fn image_acquire(&self, name: &str, writable: bool) -> Result<Arc<ImageEntry>> {
        loop {
            let slot_opt;
            {
                let mut cache = lock_unpoison(&self.cache);
                if let Some(cached) = cache.images.iter_mut().find(|c| c.entry.name == name) {
                    if writable && !cached.entry.writable.load(Ordering::Acquire) {
                        return Err(Error::erofs(format!(
                            "{name}: export is already open read-only"
                        )));
                    }
                    cached.refcount += 1;
                    return Ok(Arc::clone(&cached.entry));
                }

                if let Some(opening) = cache
                    .openings
                    .iter()
                    .find(|o| lock_unpoison(o).name == name)
                    .cloned()
                {
                    {
                        lock_unpoison(&opening).waiters += 1;
                    }
                    while !lock_unpoison(&opening).done {
                        cache = self
                            .open_cond
                            .wait(cache)
                            .unwrap_or_else(|e| e.into_inner());
                    }
                    let err_opt = {
                        let mut og = lock_unpoison(&opening);
                        og.waiters -= 1;
                        let remove = og.waiters == 0;
                        let err = og.err.clone();
                        drop(og);
                        if remove {
                            cache.openings.retain(|o| !Arc::ptr_eq(o, &opening));
                        }
                        err
                    };
                    if let Some(err) = err_opt {
                        return Err(err);
                    }
                    continue;
                }

                let opening = Arc::new(Mutex::new(Opening {
                    name: name.to_string(),
                    done: false,
                    err: None,
                    waiters: 0,
                }));
                cache.openings.push(Arc::clone(&opening));
                slot_opt = Some(opening);
            }

            let opening = slot_opt.unwrap();
            let opened = self.image_open(name, writable);
            {
                let mut cache = lock_unpoison(&self.cache);
                let mut og = lock_unpoison(&opening);
                og.done = true;
                og.err = opened.as_ref().err().cloned();
                let remove = og.waiters == 0;
                drop(og);
                if let Ok(ref entry) = opened {
                    cache.images.push(CachedImage {
                        entry: Arc::clone(entry),
                        refcount: 1,
                    });
                }
                self.open_cond.notify_all();
                if remove {
                    cache.openings.retain(|o| !Arc::ptr_eq(o, &opening));
                }
            }
            return opened;
        }
    }

    pub fn image_release(&self, entry: &Arc<ImageEntry>) {
        let mut removed = false;
        {
            let mut cache = lock_unpoison(&self.cache);
            if let Some(idx) = cache
                .images
                .iter()
                .position(|c| Arc::ptr_eq(&c.entry, entry))
            {
                debug_assert!(cache.images[idx].refcount > 0);
                cache.images[idx].refcount -= 1;
                if cache.images[idx].refcount == 0 {
                    cache.images.remove(idx);
                    removed = true;
                }
            }
        }
        if !removed {
            return;
        }
        let mut img = write_unpoison(&entry.inner);
        if img.writable {
            let _ = img.flush_locked();
        }
    }

    pub fn flush_all_and_drain(&self) {
        let drained = {
            let mut cache = lock_unpoison(&self.cache);
            std::mem::take(&mut cache.images)
        };
        for c in drained {
            let mut img = write_unpoison(&c.entry.inner);
            if img.writable {
                let _ = img.flush_locked();
            }
        }
    }
}

fn shared_header_ok(dfd: libc::c_int, name: &str) -> bool {
    let Ok(fd) = openat_fd(
        dfd,
        name,
        libc::O_RDONLY | libc::O_CLOEXEC | libc::O_NOCTTY,
        0,
    ) else {
        return false;
    };
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    if pread_full(fd.as_raw_fd(), &mut raw, 0).is_err() {
        return false;
    }
    header_load(&raw).is_ok()
}

#[inline]
fn range_is_page_aligned(offset: u64, count: u32, block_size: u32) -> bool {
    let blk = block_size as u64;
    (offset % blk) == 0 && ((count as u64) % blk) == 0
}

/// Concrete open connection session on one `cubestor` volume (zero vtable overhead).
pub struct ExportSession {
    state: Arc<CubestorState>,
    img: Arc<ImageEntry>,
    stats: Arc<crate::stats::VolumeStats>,
    pub virtual_size: u64,
    pub writable: bool,
    /// Copied from the volume limit so the unlimited path does not touch the bucket.
    limit_read: bool,
    limit_write: bool,
    /// Cached from the opened image so the default non-verify path skips policy atomics.
    needs_verify: bool,
}

impl Drop for ExportSession {
    fn drop(&mut self) {
        self.stats.session_close();
        self.state.image_release(&self.img);
    }
}

impl ExportSession {
    #[inline]
    fn io_verify_policy(&self) -> VerifyPolicy {
        if !self.needs_verify {
            VerifyPolicy::Off
        } else {
            self.state.verify_policy()
        }
    }

    pub fn pread(&self, buf: &mut [u8], offset: u64) -> Result<()> {
        let bytes = buf.len() as u64;
        if self.limit_read {
            self.img.ratelimit.read.reserve(1, bytes)?;
        }
        let _budget = RequestBudget::enter();
        let result = self.pread_inner(buf, offset);
        if self.limit_read {
            if let Err(err) = &result {
                if err.is_throttle() {
                    self.img.ratelimit.read.refund(1, bytes);
                }
            }
        }
        result
    }

    fn pread_inner(&self, buf: &mut [u8], mut offset: u64) -> Result<()> {
        let count_u32 = u32::try_from(buf.len()).map_err(|_| Error::einval("count overflow"))?;
        let follow_enabled = self.state.follow_enabled;
        let verify_policy = self.io_verify_policy();
        let mut edge_pages: Vec<(u64, Vec<u8>)> = Vec::new();
        let mut shared_pages: Vec<u64> = Vec::new();
        let mut aligned_at: Option<(usize, u64)> = None;
        let (blk, chunk_blocks, cache) = {
            let img = read_unpoison(&self.img.inner);
            img.check_range(offset, count_u32)?;
            let blk = img.block_size as usize;
            let chunk_blocks = img.chunk_blocks.max(1);
            let cache = self.writable
                && img.shared_cache_active()
                && (self.state.cache_shared_max_io_bytes == 0
                    || (buf.len() as u64) <= self.state.cache_shared_max_io_bytes);
            let mut pagebuf: Option<Vec<u8>> = None;
            let mut pos = 0usize;
            let mut rem = buf.len();

            let head_off = (offset % (blk as u64)) as usize;
            if rem > 0 && head_off != 0 {
                let n = (blk - head_off).min(rem);
                let page = offset / (blk as u64);
                let scratch = pagebuf.get_or_insert_with(|| vec![0u8; blk]);
                let from_shared = cache
                    && matches!(
                        img.resolve_read_source(page, follow_enabled)?,
                        PageReadSource::Shared(_)
                    );
                if !img.try_read_page_shared(page, scratch, follow_enabled, verify_policy)? {
                    return Err(Error::eio(format!(
                        "{}: page {page} is not readable",
                        img.name
                    )));
                }
                buf[pos..pos + n].copy_from_slice(&scratch[head_off..head_off + n]);
                if from_shared {
                    edge_pages.push((page, scratch.clone()));
                }
                pos += n;
                offset += n as u64;
                rem -= n;
            }

            let full_bytes = (rem / blk) * blk;
            if full_bytes > 0 {
                let start_page = offset / (blk as u64);
                aligned_at = Some((pos, start_page));
                img.read_aligned_pages(
                    start_page,
                    &mut buf[pos..pos + full_bytes],
                    follow_enabled,
                    verify_policy,
                    cache.then_some(&mut shared_pages),
                )?;
                pos += full_bytes;
                offset += full_bytes as u64;
                rem -= full_bytes;
            }

            if rem > 0 {
                let page = offset / (blk as u64);
                let scratch = pagebuf.get_or_insert_with(|| vec![0u8; blk]);
                let from_shared = cache
                    && matches!(
                        img.resolve_read_source(page, follow_enabled)?,
                        PageReadSource::Shared(_)
                    );
                if !img.try_read_page_shared(page, scratch, follow_enabled, verify_policy)? {
                    return Err(Error::eio(format!(
                        "{}: page {page} is not readable",
                        img.name
                    )));
                }
                buf[pos..pos + rem].copy_from_slice(&scratch[..rem]);
                if from_shared {
                    edge_pages.push((page, scratch.clone()));
                }
            }
            (blk, chunk_blocks, cache)
        };
        if cache {
            for (page, bytes) in &edge_pages {
                self.cache_shared_pages(&[*page], bytes, 0, *page, blk, chunk_blocks)?;
            }
            if let Some((buf_off, start_page)) = aligned_at {
                if !shared_pages.is_empty() {
                    self.cache_shared_pages(
                        &shared_pages,
                        buf,
                        buf_off,
                        start_page,
                        blk,
                        chunk_blocks,
                    )?;
                }
            }
        }
        Ok(())
    }

    /// Copy shared data pages into local in coalesced batches. Page-stripe
    /// locks are held across each batch's local `pwrite`, while the volume lock
    /// is held only briefly to claim blocks and commit metadata. A full
    /// local-write budget skips remaining pages and leaves the read successful.
    fn cache_shared_pages(
        &self,
        pages: &[u64],
        buf: &[u8],
        buf_off: usize,
        buf_start_page: u64,
        blk: usize,
        chunk_blocks: u32,
    ) -> Result<()> {
        let cblk = u64::from(chunk_blocks.max(1));
        let mut idx = 0usize;
        while idx < pages.len() {
            let first_page = pages[idx];
            let chunk_end = (first_page / cblk + 1) * cblk;
            let mut count = 1usize;
            while idx + count < pages.len()
                && count < MAX_BATCH_PAGES
                && pages[idx + count] == first_page + count as u64
                && pages[idx + count] < chunk_end
            {
                count += 1;
            }
            let slice_start = buf_off + ((first_page - buf_start_page) as usize) * blk;
            self.cache_shared_run(first_page, count, buf, slice_start, blk)?;
            idx += count;
        }
        Ok(())
    }

    fn cache_shared_run(
        &self,
        first_page: u64,
        count: usize,
        buf: &[u8],
        slice_start: usize,
        blk: usize,
    ) -> Result<()> {
        let _guards = lock_page_range(&self.img.page_locks, first_page, count);
        let mut claims = [(0u32, false); MAX_BATCH_PAGES];
        let mut present = [false; MAX_BATCH_PAGES];
        let mut any_claimed = false;
        let (fd, data_begin, block_size, direct, chunk, start_local) = {
            let mut img = write_unpoison(&self.img.inner);
            if !img.shared_cache_active() {
                return Ok(());
            }
            let (chunk, start_local) = img.split_page(first_page)?;
            let fd = img.local_fd.as_raw_fd();
            let data_begin = img.data_begin_for_page(first_page)?;
            let block_size = img.block_size;
            let direct = img.direct;
            for i in 0..count {
                let page = first_page + i as u64;
                if img.local_map_get(page)? != CUBESTOR_ABSENT {
                    continue;
                }
                match img.block_for_unmapped(page) {
                    Ok(claimed) => {
                        claims[i] = claimed;
                        present[i] = true;
                        any_claimed = true;
                    }
                    Err(err) => {
                        for k in 0..i {
                            if present[k] {
                                img.release_claim(first_page + k as u64, claims[k].0, claims[k].1);
                            }
                        }
                        return Err(err);
                    }
                }
            }
            (fd, data_begin, block_size, direct, chunk, start_local)
        };
        if !any_claimed {
            return Ok(());
        }

        let mut written = [false; MAX_BATCH_PAGES];
        let mut write_err: Option<Error> = None;
        let mut i = 0usize;
        while i < count {
            if !present[i] {
                i += 1;
                continue;
            }
            let start_blk = claims[i].0;
            let mut sub_len = 1usize;
            while i + sub_len < count
                && present[i + sub_len]
                && claims[i + sub_len].0 == start_blk + sub_len as u32
            {
                sub_len += 1;
            }
            let sub_bytes = sub_len * blk;
            let sub_off = slice_start + i * blk;
            if let Err(err) = self
                .img
                .storage
                .local
                .write
                .try_reserve(1, sub_bytes as u64)
            {
                if !err.is_throttle() {
                    write_err = Some(err);
                }
                break;
            }
            if let Err(err) = pwrite_blocks_direct(
                fd,
                data_begin,
                start_blk,
                sub_len as u32,
                block_size,
                &buf[sub_off..sub_off + sub_bytes],
                direct,
            ) {
                write_err = Some(Error::from_io(&format!("pwrite {}", self.img.name), err));
                break;
            }
            for flag in &mut written[i..i + sub_len] {
                *flag = true;
            }
            i += sub_len;
        }

        let mut img = write_unpoison(&self.img.inner);
        for k in 0..count {
            if present[k] && !written[k] {
                img.release_claim(first_page + k as u64, claims[k].0, claims[k].1);
            }
        }
        if let Some(err) = write_err {
            for k in 0..count {
                if written[k] {
                    img.release_claim(first_page + k as u64, claims[k].0, claims[k].1);
                }
            }
            return Err(err);
        }

        let mut all_ready = true;
        for (k, &is_written) in written.iter().enumerate().take(count) {
            if !is_written || img.local_map_get(first_page + k as u64)? != CUBESTOR_ABSENT {
                all_ready = false;
                break;
            }
        }
        if all_ready {
            let mut blks = [0u32; MAX_BATCH_PAGES];
            for k in 0..count {
                blks[k] = claims[k].0;
                let off = slice_start + k * blk;
                img.crc_set_page(first_page + k as u64, &buf[off..off + blk])?;
            }
            img.commit_local_run(
                chunk,
                start_local,
                &blks[..count],
                CUBESTOR_FROM_SHARED,
                true,
            )?;
            return Ok(());
        }

        let mut any_committed = false;
        for k in 0..count {
            if !written[k] {
                continue;
            }
            let page = first_page + k as u64;
            if img.local_map_get(page)? != CUBESTOR_ABSENT {
                img.release_claim(page, claims[k].0, claims[k].1);
                continue;
            }
            img.local_map_set(page, claims[k].0 | CUBESTOR_FROM_SHARED)?;
            img.mark_map(page);
            img.delta_set(page)?;
            let off = slice_start + k * blk;
            img.crc_set_page(page, &buf[off..off + blk])?;
            any_committed = true;
        }
        if any_committed {
            img.data_dirty = true;
            img.stamp_copyup();
        }
        Ok(())
    }

    pub fn pwrite(&self, buf: &[u8], offset: u64) -> Result<()> {
        let bytes = buf.len() as u64;
        if self.limit_write {
            self.img.ratelimit.write.reserve(1, bytes)?;
        }
        let _budget = RequestBudget::enter();
        let result = self.pwrite_inner(buf, offset);
        if self.limit_write {
            if let Err(err) = &result {
                if err.is_throttle() {
                    self.img.ratelimit.write.refund(1, bytes);
                }
            }
        }
        result
    }

    fn pwrite_inner(&self, buf: &[u8], mut offset: u64) -> Result<()> {
        let (blk, chunk_blocks) = {
            let img = read_unpoison(&self.img.inner);
            if !self.writable {
                return Err(Error::erofs(format!("{}: export is read-only", img.name)));
            }
            if img.device_writes_closed() {
                return Err(img.device_write_error());
            }
            let count_u32 =
                u32::try_from(buf.len()).map_err(|_| Error::einval("count overflow"))?;
            img.check_range(offset, count_u32)?;
            (img.block_size as usize, img.chunk_blocks.max(1))
        };
        let mut pagebuf: Option<Vec<u8>> = None;
        let mut pos = 0usize;
        let mut rem = buf.len();

        let head_off = (offset % (blk as u64)) as usize;
        if rem > 0 && (head_off != 0 || rem < blk) {
            let n = (blk - head_off).min(rem);
            let page = offset / (blk as u64);
            let _page = lock_page(&self.img.page_locks, page as usize);
            let scratch = pagebuf.get_or_insert_with(|| vec![0u8; blk]);
            let mut img = write_unpoison(&self.img.inner);
            self.reconcile_image(&mut img)?;
            if img.shared_fallback {
                img.try_read_page_shared(
                    page,
                    scratch,
                    self.state.follow_enabled,
                    self.io_verify_policy(),
                )?;
                scratch[head_off..head_off + n].copy_from_slice(&buf[pos..pos + n]);
                img.write_page_on_shared(page, scratch)?;
            } else {
                img.read_page_mut(
                    page,
                    scratch,
                    self.state.follow_enabled,
                    self.io_verify_policy(),
                )?;
                scratch[head_off..head_off + n].copy_from_slice(&buf[pos..pos + n]);
                img.write_full_page(page, scratch)?;
            }
            pos += n;
            offset += n as u64;
            rem -= n;
        }

        let full_pages = rem / blk;
        if full_pages > 0 {
            let full_bytes = full_pages * blk;
            let start_page = offset / (blk as u64);
            self.write_aligned_pages(start_page, &buf[pos..pos + full_bytes], blk, chunk_blocks)?;
            pos += full_bytes;
            offset += full_bytes as u64;
            rem -= full_bytes;
        }

        if rem > 0 {
            let page = offset / (blk as u64);
            let _page = lock_page(&self.img.page_locks, page as usize);
            let scratch = pagebuf.get_or_insert_with(|| vec![0u8; blk]);
            let mut img = write_unpoison(&self.img.inner);
            self.reconcile_image(&mut img)?;
            if img.shared_fallback {
                img.try_read_page_shared(
                    page,
                    scratch,
                    self.state.follow_enabled,
                    self.io_verify_policy(),
                )?;
                scratch[..rem].copy_from_slice(&buf[pos..pos + rem]);
                img.write_page_on_shared(page, scratch)?;
            } else {
                img.read_page_mut(
                    page,
                    scratch,
                    self.state.follow_enabled,
                    self.io_verify_policy(),
                )?;
                scratch[..rem].copy_from_slice(&buf[pos..pos + rem]);
                img.write_full_page(page, scratch)?;
            }
        }
        Ok(())
    }

    #[inline]
    fn needs_fallback_reconcile(&self, img: &Image) -> bool {
        let low = self.state.fallback_low_bytes;
        if low == 0 {
            return img.shared_fallback;
        }
        let avail = self.state.local_available.load(Ordering::Relaxed);
        let want = shared_fallback_active(
            img.shared_fallback,
            avail,
            low,
            self.state.fallback_high_bytes,
        );
        want != img.shared_fallback || (want && img.alloc_loaded > 0)
    }

    fn reconcile_image(&self, img: &mut Image) -> Result<()> {
        if self.state.fallback_low_bytes == 0 && !img.shared_fallback {
            return Ok(());
        }
        img.reconcile_shared_fallback(
            self.state.fallback_low_bytes,
            self.state.fallback_high_bytes,
            self.state.local_available.load(Ordering::Relaxed),
        )
    }

    fn write_aligned_pages(
        &self,
        mut start_page: u64,
        mut buf: &[u8],
        blk: usize,
        chunk_blocks: u32,
    ) -> Result<()> {
        let cblk = u64::from(chunk_blocks.max(1));
        while !buf.is_empty() {
            let rem_pages = buf.len() / blk;
            let in_chunk_rem = (cblk - (start_page % cblk)) as usize;
            let count = rem_pages.min(MAX_BATCH_PAGES).min(in_chunk_rem);
            let batch_bytes = count * blk;
            self.write_aligned_batch(start_page, &buf[..batch_bytes], count, blk)?;
            start_page += count as u64;
            buf = &buf[batch_bytes..];
        }
        Ok(())
    }

    fn write_aligned_batch(
        &self,
        start_page: u64,
        buf: &[u8],
        count: usize,
        blk: usize,
    ) -> Result<()> {
        let _guards = lock_page_range(&self.img.page_locks, start_page, count);
        let mut blks = [0u32; MAX_BATCH_PAGES];
        let mut meta_needed = false;

        // Fast path under RwLock::read: when fallback state needs no transition
        // and all pages in the batch already own local blocks, coalesce writes
        // without acquiring RwLock::write before I/O.
        let fast_mapped = {
            let img = read_unpoison(&self.img.inner);
            if img.device_writes_closed() {
                return Err(img.device_write_error());
            }
            if self.needs_fallback_reconcile(&img) || img.shared_fallback {
                None
            } else {
                let mut all_mapped = true;
                for (i, slot) in blks.iter_mut().enumerate().take(count) {
                    let page = start_page + i as u64;
                    let ent = img.local_map_get(page)?;
                    if !img.can_overwrite_mapped(ent) {
                        all_mapped = false;
                        break;
                    }
                    let b = cubestor_block(ent);
                    if b == 0 || b > img.block_count {
                        return Err(Error::eio(format!(
                            "{}: map entry {b} is out of range",
                            img.name
                        )));
                    }
                    *slot = b;
                    if (ent & CUBESTOR_FROM_SHARED) != 0 || !img.delta_test(page)? {
                        meta_needed = true;
                    }
                }
                if all_mapped {
                    let (chunk, start_local) = img.split_page(start_page)?;
                    Some((
                        img.local_fd.as_raw_fd(),
                        img.data_begin_for_page(start_page)?,
                        img.block_size,
                        img.direct,
                        chunk,
                        start_local,
                    ))
                } else {
                    None
                }
            }
        };

        if let Some((fd, data_begin, block_size, direct, chunk, start_local)) = fast_mapped {
            self.write_physical_runs(
                fd,
                data_begin,
                block_size,
                direct,
                blk,
                &blks[..count],
                buf,
            )?;
            if !meta_needed {
                let now = unix_time();
                let img = read_unpoison(&self.img.inner);
                if !img.data_verify
                    && img.data_dirty
                    && now != 0
                    && img.stamped_dev_write_sec.load(Ordering::Acquire) == now
                {
                    let mut unchanged = true;
                    for (i, &expected_blk) in blks.iter().enumerate().take(count) {
                        let page = start_page + i as u64;
                        let ent = img.local_map_get(page)?;
                        if !cubestor_is_block(ent)
                            || cubestor_block(ent) != expected_blk
                            || (ent & CUBESTOR_FROM_SHARED) != 0
                            || !img.delta_test(page)?
                        {
                            unchanged = false;
                            break;
                        }
                    }
                    if unchanged {
                        return Ok(());
                    }
                }
            }
            let mut img = write_unpoison(&self.img.inner);
            let mut still_same = true;
            for (i, &expected_blk) in blks.iter().enumerate().take(count) {
                let ent = img.local_map_get(start_page + i as u64)?;
                if !cubestor_is_block(ent) || cubestor_block(ent) != expected_blk {
                    still_same = false;
                    break;
                }
            }
            if still_same {
                for i in 0..count {
                    img.crc_set_page(start_page + i as u64, &buf[i * blk..(i + 1) * blk])?;
                }
                return img.commit_local_run(chunk, start_local, &blks[..count], 0, false);
            }
            for i in 0..count {
                let page = start_page + i as u64;
                let slice = &buf[i * blk..(i + 1) * blk];
                let ent = img.local_map_get(page)?;
                if cubestor_is_block(ent) && cubestor_block(ent) == blks[i] {
                    if (ent & CUBESTOR_FROM_SHARED) != 0 {
                        img.local_map_set(page, blks[i])?;
                        img.mark_map(page);
                    }
                    img.delta_set(page)?;
                    img.crc_set_page(page, slice)?;
                    img.data_dirty = true;
                    img.stamp_device_write();
                } else {
                    img.write_full_page(page, slice)?;
                }
            }
            return Ok(());
        }

        // Allocation or fallback path: claim blocks and capture file geometry
        // inside one RwLock::write scope (no redundant follow-up read lock).
        let mut claims = [(0u32, false); MAX_BATCH_PAGES];
        let (fd, data_begin, block_size, direct, chunk, start_local) = {
            let mut img = write_unpoison(&self.img.inner);
            if img.device_writes_closed() {
                return Err(img.device_write_error());
            }
            if self.needs_fallback_reconcile(&img) {
                self.reconcile_image(&mut img)?;
            }
            if img.shared_fallback {
                for i in 0..count {
                    img.write_page_on_shared(start_page + i as u64, &buf[i * blk..(i + 1) * blk])?;
                }
                return Ok(());
            }
            let (chunk, start_local) = img.split_page(start_page)?;
            let fd = img.local_fd.as_raw_fd();
            let data_begin = img.data_begin_for_page(start_page)?;
            let block_size = img.block_size;
            let direct = img.direct;
            for i in 0..count {
                let page = start_page + i as u64;
                let ent = img.local_map_get(page)?;
                if img.can_overwrite_mapped(ent) {
                    let b = cubestor_block(ent);
                    if b == 0 || b > img.block_count {
                        for (k, &(blk_no, is_new)) in claims.iter().enumerate().take(i) {
                            img.release_claim(start_page + k as u64, blk_no, is_new);
                        }
                        return Err(Error::eio(format!(
                            "{}: map entry {b} is out of range",
                            img.name
                        )));
                    }
                    claims[i] = (b, false);
                } else {
                    match img.block_for_unmapped(page) {
                        Ok(claimed) => claims[i] = claimed,
                        Err(err) => {
                            for (k, &(blk_no, is_new)) in claims.iter().enumerate().take(i) {
                                img.release_claim(start_page + k as u64, blk_no, is_new);
                            }
                            return Err(err);
                        }
                    }
                }
                blks[i] = claims[i].0;
            }
            (fd, data_begin, block_size, direct, chunk, start_local)
        };

        let mut i = 0usize;
        while i < count {
            let start_blk = blks[i];
            let mut sub_len = 1usize;
            while i + sub_len < count && blks[i + sub_len] == start_blk + sub_len as u32 {
                sub_len += 1;
            }
            let sub_bytes = sub_len * blk;
            let sub_off = i * blk;
            if let Err(err) = self
                .img
                .storage
                .local
                .write
                .charge_request(1, sub_bytes as u64)
            {
                let mut img = write_unpoison(&self.img.inner);
                if i > 0 {
                    let _ = img.commit_local_run(chunk, start_local, &blks[..i], 0, false);
                }
                for (k, &(blk_no, is_new)) in claims.iter().enumerate().take(count).skip(i) {
                    img.release_claim(start_page + k as u64, blk_no, is_new);
                }
                return Err(err);
            }
            if let Err(err) = pwrite_blocks_direct(
                fd,
                data_begin,
                start_blk,
                sub_len as u32,
                block_size,
                &buf[sub_off..sub_off + sub_bytes],
                direct,
            ) {
                let mut img = write_unpoison(&self.img.inner);
                if i > 0 {
                    let _ = img.commit_local_run(chunk, start_local, &blks[..i], 0, false);
                }
                for (k, &(blk_no, is_new)) in claims.iter().enumerate().take(count).skip(i) {
                    img.release_claim(start_page + k as u64, blk_no, is_new);
                }
                return Err(Error::from_io(&format!("pwrite {}", img.name), err));
            }
            i += sub_len;
        }

        let mut img = write_unpoison(&self.img.inner);
        for i in 0..count {
            img.crc_set_page(start_page + i as u64, &buf[i * blk..(i + 1) * blk])?;
        }
        img.commit_local_run(chunk, start_local, &blks[..count], 0, false)
    }

    fn write_physical_runs(
        &self,
        fd: RawFd,
        data_begin: u64,
        block_size: u32,
        direct: bool,
        blk: usize,
        blks: &[u32],
        buf: &[u8],
    ) -> Result<()> {
        let mut i = 0usize;
        while i < blks.len() {
            let start_blk = blks[i];
            let mut sub_len = 1usize;
            while i + sub_len < blks.len() && blks[i + sub_len] == start_blk + sub_len as u32 {
                sub_len += 1;
            }
            let sub_bytes = sub_len * blk;
            let sub_off = i * blk;
            self.img
                .storage
                .local
                .write
                .charge_request(1, sub_bytes as u64)?;
            pwrite_blocks_direct(
                fd,
                data_begin,
                start_blk,
                sub_len as u32,
                block_size,
                &buf[sub_off..sub_off + sub_bytes],
                direct,
            )
            .map_err(|e| Error::from_io(&format!("pwrite {}", self.img.name), e))?;
            i += sub_len;
        }
        Ok(())
    }

    pub fn flush_cache(&self) -> Result<()> {
        if self.limit_write {
            self.img.ratelimit.write.reserve(1, 0)?;
        }
        let result = self.flush_cache_inner();
        if self.limit_write {
            if let Err(err) = &result {
                if err.is_throttle() {
                    self.img.ratelimit.write.refund(1, 0);
                }
            }
        }
        result
    }

    fn flush_cache_inner(&self) -> Result<()> {
        loop {
            let mut gate = lock_unpoison(&self.img.flush_gate);
            if gate.running {
                let epoch = gate.epoch;
                while gate.running && gate.epoch == epoch {
                    gate = self
                        .img
                        .flush_cv
                        .wait(gate)
                        .unwrap_or_else(|err| err.into_inner());
                }
                continue;
            }
            gate.running = true;
            drop(gate);
            let result = write_unpoison(&self.img.inner).publish_metadata_cache();
            let mut gate = lock_unpoison(&self.img.flush_gate);
            gate.running = false;
            gate.epoch = gate.epoch.wrapping_add(1);
            self.img.flush_cv.notify_all();
            return result;
        }
    }

    pub fn flush(&self) -> Result<()> {
        if self.limit_write {
            self.img.ratelimit.write.reserve(1, 0)?;
        }
        let result = self.flush_inner();
        if self.limit_write {
            if let Err(err) = &result {
                if err.is_throttle() {
                    self.img.ratelimit.write.refund(1, 0);
                }
            }
        }
        result
    }

    /// Finish a flush that belongs to a write which already landed.
    /// A flush token shortage must not make the frontend retry that write.
    fn flush_after_write(&self) -> Result<()> {
        match self.flush() {
            Ok(()) => Ok(()),
            Err(err) if err.is_throttle() => {
                self.img.ratelimit.write.force_charge(1, 0);
                let result = self.flush_inner();
                if result.is_err() {
                    self.img.ratelimit.write.refund(1, 0);
                }
                result
            }
            Err(err) => Err(err),
        }
    }

    fn flush_inner(&self) -> Result<()> {
        loop {
            let mut gate = lock_unpoison(&self.img.flush_gate);
            if gate.running {
                let epoch = gate.epoch;
                while gate.running && gate.epoch == epoch {
                    gate = self
                        .img
                        .flush_cv
                        .wait(gate)
                        .unwrap_or_else(|err| err.into_inner());
                }
                if !read_unpoison(&self.img.inner).dirty() {
                    return Ok(());
                }
                continue;
            }
            gate.running = true;
            drop(gate);
            let result = self.flush_once();
            let mut gate = lock_unpoison(&self.img.flush_gate);
            gate.running = false;
            gate.epoch = gate.epoch.wrapping_add(1);
            self.img.flush_cv.notify_all();
            return result;
        }
    }

    fn flush_once(&self) -> Result<()> {
        let fd = read_unpoison(&self.img.inner).local_fd.as_raw_fd();
        let plan = {
            let mut img = write_unpoison(&self.img.inner);
            img.extract_flush_plan()?
        };
        let Some(plan) = plan else {
            let name = read_unpoison(&self.img.inner).name.clone();
            fdatasync_fd(fd).map_err(|e| Error::from_io(&format!("fdatasync {name}"), e))?;
            return Ok(());
        };
        let sync_shared = plan.sync_shared;
        if let Err(err) = plan.execute(fd) {
            plan.restore(&mut write_unpoison(&self.img.inner));
            return Err(err);
        }
        if sync_shared {
            if let Err(err) = read_unpoison(&self.img.inner).fdatasync_shared() {
                write_unpoison(&self.img.inner).shared_data_dirty = true;
                return Err(err);
            }
        }
        Ok(())
    }

    pub fn write_zeroes(
        &self,
        count: u32,
        offset: u64,
        fast_zero: bool,
        no_hole: bool,
    ) -> Result<()> {
        if self.limit_write {
            self.img.ratelimit.write.reserve(1, count as u64)?;
        }
        let _budget = RequestBudget::enter();
        let result = self.write_zeroes_inner(count, offset, fast_zero, no_hole);
        if self.limit_write {
            if let Err(err) = &result {
                if err.is_throttle() {
                    self.img.ratelimit.write.refund(1, count as u64);
                }
            }
        }
        result
    }

    fn write_zeroes_inner(
        &self,
        mut count: u32,
        mut offset: u64,
        fast_zero: bool,
        no_hole: bool,
    ) -> Result<()> {
        let block_size = {
            let img = read_unpoison(&self.img.inner);
            if !self.writable {
                return Err(Error::erofs(format!("{}: export is read-only", img.name)));
            }
            if img.device_writes_closed() {
                return Err(img.device_write_error());
            }
            img.check_range(offset, count)?;
            img.block_size
        };
        if fast_zero && !range_is_page_aligned(offset, count, block_size) {
            return Err(Error::enotsup(format!(
                "fast zero requires {block_size}-byte alignment"
            )));
        }
        let blk = block_size as usize;
        let mut pagebuf: Option<Vec<u8>> = None;
        while count > 0 {
            let page_off = (offset % (block_size as u64)) as usize;
            let n = (blk - page_off).min(count as usize);
            let page = offset / (block_size as u64);
            let _page = lock_page(&self.img.page_locks, page as usize);
            let mut img = write_unpoison(&self.img.inner);
            self.reconcile_image(&mut img)?;
            if page_off == 0 && n == blk {
                img.zero_page(page, !no_hole)?;
            } else if img.shared_fallback {
                let scratch = pagebuf.get_or_insert_with(|| vec![0u8; blk]);
                img.try_read_page_shared(
                    page,
                    scratch,
                    self.state.follow_enabled,
                    self.io_verify_policy(),
                )?;
                scratch[page_off..page_off + n].fill(0);
                img.write_page_on_shared(page, scratch)?;
            } else {
                let scratch = pagebuf.get_or_insert_with(|| vec![0u8; blk]);
                img.read_page_mut(
                    page,
                    scratch,
                    self.state.follow_enabled,
                    self.io_verify_policy(),
                )?;
                scratch[page_off..page_off + n].fill(0);
                img.write_full_page(page, scratch)?;
            }
            offset += n as u64;
            count -= n as u32;
        }
        Ok(())
    }

    /// Appends `(length, status_flags)` descriptors directly into `out` under `RwLock::read()`.
    pub fn collect_extents(
        &self,
        mut count: u32,
        mut offset: u64,
        req_one: bool,
        out: &mut Vec<(u32, u32)>,
    ) -> Result<()> {
        let img = read_unpoison(&self.img.inner);
        img.check_range(offset, count)?;
        out.clear();
        let blk = img.block_size as u64;
        let total_pages = img.virtual_size / blk;
        let max_chunk = (!0xffffu32) as u64;

        while count > 0 {
            let page = offset / blk;
            let kind = img.page_kind(page)? & 3;
            let end = offset + (count as u64);
            let mut run = ((page + 1) * blk).min(end);
            let mut next = page.checked_add(1);
            while !req_one && run < end {
                let Some(next_page) = next else {
                    break;
                };
                if next_page >= total_pages || (img.page_kind(next_page)? & 3) != kind {
                    break;
                }
                run = ((next_page + 1) * blk).min(end);
                if run - offset >= max_chunk {
                    run = offset + max_chunk;
                    break;
                }
                next = next_page.checked_add(1);
            }
            let len = (run - offset) as u32;
            out.push((len, kind));
            if req_one {
                break;
            }
            count -= len;
            offset = run;
        }
        Ok(())
    }
}

impl ExportSession {
    fn measured<T>(
        &self,
        op: observe::BackendOp,
        offset: u64,
        len: u64,
        body: impl FnOnce() -> Result<T>,
    ) -> Result<T> {
        let started = observe::metrics_enabled().then(std::time::Instant::now);
        let result = body();
        if result.as_ref().err().is_some_and(|err| err.is_throttle()) {
            return result;
        }
        observe::record_backend(
            &self.stats,
            op,
            offset,
            len,
            started.map(|start| start.elapsed()),
            result.as_ref().map(|_| ()),
        );
        result
    }
}

impl Session for ExportSession {
    fn volume_stats(&self) -> &crate::stats::VolumeStats {
        &self.stats
    }

    fn info(&self) -> SessionInfo {
        let writable = self.writable;
        SessionInfo {
            virtual_size: self.virtual_size,
            min_block: 512,
            preferred_block: read_unpoison(&self.img.inner).block_size,
            max_block: u32::MAX,
            writable,
            can_flush: writable,
            can_fua: writable,
            can_zero: writable,
            can_fast_zero: writable,
            can_extents: true,
            can_multi_conn: true,
        }
    }

    fn pread(&self, buf: &mut [u8], offset: u64, _flags: IoFlags) -> Result<()> {
        let n = buf.len() as u64;
        self.measured(observe::BackendOp::Read, offset, n, || {
            ExportSession::pread(self, buf, offset)
        })
    }

    fn pwrite(&self, buf: &[u8], offset: u64, flags: IoFlags) -> Result<()> {
        let n = buf.len() as u64;
        self.measured(observe::BackendOp::Write, offset, n, || {
            ExportSession::pwrite(self, buf, offset)?;
            if flags.contains(IoFlags::FUA) {
                self.flush_after_write()?;
            }
            Ok(())
        })
    }

    fn flush(&self) -> Result<()> {
        self.measured(observe::BackendOp::Flush, 0, 0, || {
            ExportSession::flush(self)
        })
    }

    fn flush_cache(&self) -> Result<()> {
        self.measured(observe::BackendOp::Flush, 0, 0, || {
            ExportSession::flush_cache(self)
        })
    }

    fn write_zeroes(&self, offset: u64, len: u32, flags: IoFlags) -> Result<()> {
        self.measured(observe::BackendOp::Zero, offset, len as u64, || {
            let fast = flags.contains(IoFlags::FAST_ZERO);
            let no_hole = flags.contains(IoFlags::NO_HOLE);
            ExportSession::write_zeroes(self, len, offset, fast, no_hole)?;
            if flags.contains(IoFlags::FUA) {
                self.flush_after_write()?;
            }
            Ok(())
        })
    }

    fn extents(&self, offset: u64, len: u32, flags: IoFlags, out: &mut Vec<Extent>) -> Result<()> {
        self.measured(observe::BackendOp::Extents, offset, len as u64, || {
            let img = read_unpoison(&self.img.inner);
            img.check_range(offset, len)?;
            out.clear();
            let blk = img.block_size as u64;
            let total_pages = img.virtual_size / blk;
            let max_chunk = (!0xffffu32) as u64;
            let req_one = flags.contains(IoFlags::REQ_ONE);
            let mut rem = len;
            let mut cur = offset;

            while rem > 0 {
                let page = cur / blk;
                let kind = img.page_kind(page)? & 3;
                let end = cur + (rem as u64);
                let mut run = ((page + 1) * blk).min(end);
                let mut next = page.checked_add(1);
                while !req_one && run < end {
                    let Some(next_page) = next else {
                        break;
                    };
                    if next_page >= total_pages || (img.page_kind(next_page)? & 3) != kind {
                        break;
                    }
                    run = ((next_page + 1) * blk).min(end);
                    if run - cur >= max_chunk {
                        run = cur + max_chunk;
                        break;
                    }
                    next = next_page.checked_add(1);
                }
                let chunk = (run - cur) as u32;
                out.push(Extent {
                    length: chunk,
                    flags: kind,
                });
                if req_one {
                    break;
                }
                rem -= chunk;
                cur = run;
            }
            Ok(())
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::backend::overlay::format::{
        alloc_set, chunk_data_bytes, encode_u32s, header_store, local_header_store, set_name,
    };
    use crate::core::Backend;
    use crate::io_util::{pwrite_block, store_map_at};
    use std::fs::{self, OpenOptions};
    use std::path::{Path, PathBuf};
    use std::sync::atomic::{AtomicU64, Ordering as AtomicOrdering};

    static NEXT_TMP: AtomicU64 = AtomicU64::new(1);

    struct TempDir(PathBuf);

    impl TempDir {
        fn new(prefix: &str) -> Self {
            let id = NEXT_TMP.fetch_add(1, AtomicOrdering::Relaxed);
            let dir = std::env::temp_dir().join(format!(
                "cubestor-store-test-{prefix}-{}-{id}",
                std::process::id()
            ));
            let _ = fs::remove_dir_all(&dir);
            fs::create_dir_all(&dir).expect("create temp dir");
            Self(dir)
        }

        fn path(&self) -> &Path {
            &self.0
        }
    }

    impl Drop for TempDir {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.0);
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn write_test_image(
        path: &Path,
        name: &str,
        block_size: u32,
        nentries: u32,
        block_count: u32,
        map: &[u32],
        blocks: &[(u32, u8)],
        alloc_blocks: &[u32],
        flags: u64,
        with_local_header: bool,
    ) {
        let virtual_size = (nentries as u64) * (block_size as u64);
        let mut info =
            CubestorInfo::with_block_size(virtual_size, name, "", block_size).expect("valid info");
        info.global_flags = flags;
        info.block_count = block_count;
        if with_local_header && (!blocks.is_empty() || !alloc_blocks.is_empty()) {
            info.alloc_loaded_pages = 1;
        }
        info.uuid = [0x42; CUBESTOR_ID_HASH_LEN];
        set_name(&mut info.name, name);

        let file = OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(path)
            .expect("create image file");
        let fd = file.as_raw_fd();
        let total_len = volume_image_len(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            info.chunk_count,
        );
        ftruncate_fd(fd, total_len).expect("ftruncate image");

        let mut raw_hdr = [0u8; CUBESTOR_HEADER_SIZE];
        header_store(&mut raw_hdr, &info);
        pwrite_full(fd, &raw_hdr, 0).expect("write global header");

        store_map_at(fd, map, block_size, info.chunk_meta_offset).expect("write map");

        let mut alloc = vec![0u8; (bitmap_bytes(nentries) as usize).max(1)];
        for &blk in alloc_blocks {
            if blk > 0 {
                alloc_set(&mut alloc, blk);
            }
        }
        for &(blk, _) in blocks {
            if blk > 0 {
                alloc_set(&mut alloc, blk);
            }
        }
        let alloc_bytes = bitmap_bytes(nentries) as usize;
        if alloc_bytes > 0 {
            pwrite_full(
                fd,
                &alloc[..alloc_bytes],
                chunk_alloc_bitmap_begin(
                    info.chunk_meta_offset,
                    info.chunk_blocks,
                    info.block_size,
                ),
            )
            .expect("write alloc bitmap");
        }

        if with_local_header {
            let mut local_hdr = [0u8; CUBESTOR_HEADER_SIZE];
            local_header_store(&mut local_hdr, &info);
            pwrite_full(fd, &local_hdr, info.local_header_begin).expect("write local header");
            let delta = vec![0u8; (bitmap_bytes(nentries) as usize).max(1)];
            pwrite_full(
                fd,
                &delta[..alloc_bytes],
                chunk_delta_bitmap_begin(
                    info.chunk_meta_offset,
                    info.chunk_blocks,
                    info.block_size,
                ),
            )
            .expect("write delta");
        }

        for &(blk, fill) in blocks {
            let data = vec![fill; block_size as usize];
            pwrite_block(fd, info.data_begin, blk, block_size, &data).expect("write block");
        }
    }

    #[test]
    fn shared_meta_cache_enforces_budget_evicts_and_cleans_volume() {
        let cache = SharedMetaCache::new(16 * 1024); // 4 pages of 4 KiB
        let vol_a = cache.alloc_vol_id();
        let vol_b = cache.alloc_vol_id();

        for page in 0..8u32 {
            let key = SharedMetaKey {
                vol_id: vol_a,
                kind: META_KIND_SHARED_MAP,
                chunk: 0,
                page,
            };
            let words = vec![page + 10; 1024].into_boxed_slice();
            cache.insert_page(key, words);
            assert!(
                cache.used_bytes() <= 16 * 1024,
                "used {} exceeded cap",
                cache.used_bytes()
            );
        }

        // Insert another volume's pages and verify budget stays bounded.
        for page in 0..4u32 {
            let key = SharedMetaKey {
                vol_id: vol_b,
                kind: META_KIND_SHARED_CRC,
                chunk: 0,
                page,
            };
            let words = vec![page + 100; 1024].into_boxed_slice();
            cache.insert_page(key, words);
            assert!(cache.used_bytes() <= 16 * 1024);
        }

        // Updating an existing page works in place.
        let key_b0 = SharedMetaKey {
            vol_id: vol_b,
            kind: META_KIND_SHARED_CRC,
            chunk: 0,
            page: 0,
        };
        if cache.has_page(key_b0) {
            cache.update_word(key_b0, 3, 0xDEAD_BEEF);
            assert_eq!(cache.get_word(key_b0, 3), Some(0xDEAD_BEEF));
        }

        // Shrinking max_bytes evicts down to the new cap immediately.
        cache.set_max_bytes(8 * 1024);
        assert!(cache.used_bytes() <= 8 * 1024);

        // Removing both volumes frees all tracked bytes.
        cache.remove_volume(vol_a);
        cache.remove_volume(vol_b);
        assert_eq!(cache.used_bytes(), 0);

        // All-zero pages do not allocate a 4 KiB buffer until a non-zero write expands them.
        cache.set_max_bytes(16 * 1024);
        let vol_z = cache.alloc_vol_id();
        let zero_key = SharedMetaKey {
            vol_id: vol_z,
            kind: META_KIND_SHARED_MAP,
            chunk: 0,
            page: 0,
        };
        cache.insert_zero_page(zero_key, 1024);
        let zero_bytes = cache.used_bytes();
        assert!(
            zero_bytes > 0 && zero_bytes < 512,
            "zero page used {zero_bytes}"
        );
        assert_eq!(cache.get_word(zero_key, 0), Some(0));
        assert_eq!(cache.get_word(zero_key, 1023), Some(0));
        // Updating a zero slot with 0 keeps it compressed.
        cache.update_word(zero_key, 5, 0);
        assert_eq!(cache.used_bytes(), zero_bytes);
        // Writing a non-zero word expands the page to Dense (4 KiB).
        cache.update_word(zero_key, 5, 42);
        assert_eq!(cache.used_bytes(), 4096);
        assert_eq!(cache.get_word(zero_key, 5), Some(42));
        assert_eq!(cache.get_word(zero_key, 6), Some(0));
        cache.remove_volume(vol_z);
        assert_eq!(cache.used_bytes(), 0);
    }

    #[test]
    fn overlay_open_loads_shared_map_on_demand_and_coalesces_mixed_reads() {
        let tmp = TempDir::new("coalesce");
        let local_dir = tmp.path().join("local");
        let shared_dir = tmp.path().join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();

        let block_size = 4096u32;
        let nentries = 20u32;

        // Shared image layout:
        // pages 0..4   -> contiguous shared blocks 1, 2, 3, 4
        // pages 4..6   -> non-contiguous shared blocks 8, 6
        // pages 6..8   -> absent (zeros)
        // pages 8..12  -> contiguous shared blocks 9, 10, 11, 12 (will be partially overridden in local)
        // pages 12..14 -> shared blocks 13, 14 (will be zeroed in local)
        // pages 14..20 -> contiguous shared blocks 15..=20
        let mut shared_map = vec![CUBESTOR_ABSENT; nentries as usize];
        let mut shared_blocks = Vec::new();
        for p in 0..4u32 {
            let blk = p + 1;
            shared_map[p as usize] = blk;
            shared_blocks.push((blk, (0x10 + p) as u8));
        }
        shared_map[4] = 8;
        shared_blocks.push((8, 0x24));
        shared_map[5] = 6;
        shared_blocks.push((6, 0x25));
        for p in 8..20u32 {
            let blk = p + 1;
            shared_map[p as usize] = blk;
            shared_blocks.push((blk, (0x30 + p) as u8));
        }

        // Local image overrides:
        // pages 9..11  -> contiguous local blocks 10, 11 (in-place reuse of shared blocks)
        // page 12      -> CUBESTOR_ZERO
        let mut local_map = vec![CUBESTOR_ABSENT; nentries as usize];
        local_map[9] = 10;
        local_map[10] = 11;
        local_map[12] = CUBESTOR_ZERO;
        let local_blocks = vec![(10, 0xA9u8), (11, 0xAAu8)];
        let shared_alloc: Vec<u32> = shared_blocks.iter().map(|(b, _)| *b).collect();

        write_test_image(
            &shared_dir.join("vol"),
            "vol",
            block_size,
            nentries,
            nentries,
            &shared_map,
            &shared_blocks,
            &[],
            0,
            false,
        );
        write_test_image(
            &local_dir.join("vol"),
            "vol",
            block_size,
            nentries,
            nentries,
            &local_map,
            &local_blocks,
            &shared_alloc,
            0,
            true,
        );

        let ldfd = crate::io_util::open_path(
            &local_dir,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .expect("open local dir");
        let shared_store = Arc::new(
            crate::backend::overlay::shared::DirectoryShared::open(&shared_dir)
                .expect("open shared dir"),
        );
        let state = Arc::new(
            CubestorState::new(
                local_dir.to_string_lossy().into_owned(),
                shared_dir.to_string_lossy().into_owned(),
                false,
                ldfd,
                shared_store,
                true,
                0,
                0,
                false,
                0,
            )
            .expect("open state"),
        );
        let session = state.open_session("vol", false).expect("open session");

        // Open must not preload shared_map; cache stays empty until a read misses.
        {
            let img = read_unpoison(&session.img.inner);
            let key = SharedMetaKey {
                vol_id: img.vol_id,
                kind: META_KIND_SHARED_MAP,
                chunk: 0,
                page: 0,
            };
            assert!(!img.shared_meta_cache.has_page(key));
            assert_eq!(state.shared_meta_cache_used_bytes(), 0);
        }

        // Build ground truth for all 20 pages.
        let mut expected = vec![0u8; (nentries as usize) * (block_size as usize)];
        let page_byte = |p: usize| -> u8 {
            match p {
                0..=3 => (0x10 + p) as u8,
                4 => 0x24,
                5 => 0x25,
                6..=7 => 0x00,
                8 => (0x30 + 8) as u8,
                9 => 0xA9,
                10 => 0xAA,
                11 => (0x30 + 11) as u8,
                12 => 0x00,
                13..=19 => (0x30 + p) as u8,
                _ => unreachable!(),
            }
        };
        for p in 0..nentries as usize {
            expected[p * block_size as usize..(p + 1) * block_size as usize].fill(page_byte(p));
        }

        // 1. Full aligned read spanning all source transitions populates shared_map on demand.
        let mut got = vec![0xFFu8; expected.len()];
        session.pread(&mut got, 0).expect("full aligned pread");
        assert_eq!(got, expected);
        {
            let img = read_unpoison(&session.img.inner);
            let key = SharedMetaKey {
                vol_id: img.vol_id,
                kind: META_KIND_SHARED_MAP,
                chunk: 0,
                page: 0,
            };
            assert!(img.shared_meta_cache.has_page(key));
        }

        // 2. Unaligned head + aligned middle + unaligned tail across source boundaries.
        for &(off, len) in &[
            (123usize, 50usize),
            (512, 4096 * 10 + 777),
            (4096 * 3 + 4090, 4096 * 12 + 13),
            (4096 * 19 + 100, 3996),
        ] {
            let mut slice = vec![0xEEu8; len];
            session
                .pread(&mut slice, off as u64)
                .expect("unaligned pread");
            assert_eq!(
                slice,
                expected[off..off + len],
                "mismatch at off={off} len={len}"
            );
        }

        // 3. Mutate a middle page via pwrite and zero another via write_zeroes, then re-read.
        let patch = vec![0x5Au8; block_size as usize];
        session
            .pwrite(&patch, (2 * block_size) as u64)
            .expect("pwrite page 2");
        session
            .write_zeroes(block_size, (16 * block_size) as u64, false, false)
            .expect("zero page 16");
        expected[2 * block_size as usize..3 * block_size as usize].fill(0x5A);
        expected[16 * block_size as usize..17 * block_size as usize].fill(0x00);

        let mut got2 = vec![0xFFu8; expected.len()];
        session
            .pread(&mut got2, 0)
            .expect("full pread after mutation");
        assert_eq!(got2, expected);

        // 4. FULL image should NOT preload shared_map.
        write_test_image(
            &shared_dir.join("fullvol"),
            "fullvol",
            block_size,
            nentries,
            nentries,
            &shared_map,
            &shared_blocks,
            &[],
            CUBESTOR_G_F_FULL,
            false,
        );
        write_test_image(
            &local_dir.join("fullvol"),
            "fullvol",
            block_size,
            nentries,
            nentries,
            &local_map,
            &local_blocks,
            &shared_alloc,
            CUBESTOR_G_F_FULL,
            true,
        );
        let full_session = state.open_session("fullvol", true).expect("open fullvol");
        {
            let img = read_unpoison(&full_session.img.inner);
            let key = SharedMetaKey {
                vol_id: img.vol_id,
                kind: META_KIND_SHARED_MAP,
                chunk: 0,
                page: 0,
            };
            assert!(!img.shared_meta_cache.has_page(key));
        }
        drop(full_session);
        drop(session);
        assert_eq!(state.shared_meta_cache_used_bytes(), 0);
    }

    #[test]
    fn shared_meta_cache_budget_and_zero_mode_serve_multi_volume_reads_and_verify() {
        let tmp = TempDir::new("metacache-budget");
        let local_dir = tmp.path().join("local");
        let shared_dir = tmp.path().join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();

        let block_size = 4096u32;
        let nentries = 32u32;
        for v in 0..6u32 {
            let name = format!("v{v}");
            let mut shared_map = vec![CUBESTOR_ABSENT; nentries as usize];
            let mut shared_blocks = Vec::new();
            for p in 0..nentries {
                let blk = p + 1;
                shared_map[p as usize] = blk;
                shared_blocks.push((blk, ((v * 31 + p) & 0xff) as u8));
            }
            let local_map = vec![CUBESTOR_ABSENT; nentries as usize];
            let shared_alloc: Vec<u32> = shared_blocks.iter().map(|(b, _)| *b).collect();
            write_test_image(
                &shared_dir.join(&name),
                &name,
                block_size,
                nentries,
                nentries,
                &shared_map,
                &shared_blocks,
                &[],
                0,
                false,
            );
            write_test_image(
                &local_dir.join(&name),
                &name,
                block_size,
                nentries,
                nentries,
                &local_map,
                &[],
                &shared_alloc,
                0,
                true,
            );
        }

        let ldfd = crate::io_util::open_path(
            &local_dir,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared_dir).unwrap());
        let state = Arc::new(
            CubestorState::new(
                local_dir.to_string_lossy().into_owned(),
                shared_dir.to_string_lossy().into_owned(),
                false,
                ldfd,
                shared_store,
                true,
                0,
                0,
                false,
                0,
            )
            .unwrap(),
        );
        // Tight global cap: only 2 pages (8 KiB) for all 6 volumes combined.
        state.set_shared_meta_cache_bytes(8 * 1024);

        let sessions: Vec<_> = (0..6u32)
            .map(|v| state.open_session(&format!("v{v}"), false).unwrap())
            .collect();
        assert!(state.shared_meta_cache_used_bytes() <= 8 * 1024);

        // Read every page across all 6 volumes repeatedly, forcing evictions and reloads.
        for _round in 0..2 {
            for (v, session) in sessions.iter().enumerate() {
                for p in 0..nentries {
                    let mut buf = vec![0u8; block_size as usize];
                    session
                        .pread(&mut buf, u64::from(p) * u64::from(block_size))
                        .unwrap();
                    let want = ((v as u32 * 31 + p) & 0xff) as u8;
                    assert!(buf.iter().all(|&b| b == want), "v{v} page {p} mismatch");
                }
                assert!(state.shared_meta_cache_used_bytes() <= 8 * 1024);
            }
        }

        // Disable cache completely (0 bytes) and verify reads still succeed with 0 bytes used.
        state.set_shared_meta_cache_bytes(0);
        assert_eq!(state.shared_meta_cache_used_bytes(), 0);
        for (v, session) in sessions.iter().enumerate() {
            let mut buf = vec![0u8; block_size as usize];
            session.pread(&mut buf, 4 * u64::from(block_size)).unwrap();
            let want = ((v as u32 * 31 + 4) & 0xff) as u8;
            assert!(buf.iter().all(|&b| b == want));
        }
        assert_eq!(state.shared_meta_cache_used_bytes(), 0);

        drop(sessions);
        assert_eq!(state.shared_meta_cache_used_bytes(), 0);
    }

    #[test]
    fn shared_fallback_with_verify_updates_shared_meta_cache_and_reopens_cleanly() {
        let tmp = TempDir::new("fallback-verify-cache");
        let local_dir = tmp.path().join("local");
        let shared_dir = tmp.path().join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();

        let block_size = 4096u32;
        let virtual_size = 16 * u64::from(block_size);
        // Create a valid verified image via local::create, copy to shared, clear FULL on local.
        crate::backend::local::create_with_verify(
            &local_dir,
            "fb",
            virtual_size,
            0,
            block_size,
            true,
        )
        .unwrap();
        fs::copy(local_dir.join("fb"), shared_dir.join("fb")).unwrap();
        {
            // Clear CUBESTOR_G_F_FULL on both so overlay reads/writes go through shared layer,
            // and mark local as UNSYNCED so device writes are accepted.
            for (idx, p) in [local_dir.join("fb"), shared_dir.join("fb")]
                .iter()
                .enumerate()
            {
                let f = OpenOptions::new().read(true).write(true).open(p).unwrap();
                let mut info = read_header(f.as_raw_fd()).unwrap();
                info.global_flags &= !CUBESTOR_G_F_FULL;
                let mut h = [0u8; CUBESTOR_HEADER_SIZE];
                header_store(&mut h, &info);
                pwrite_full(f.as_raw_fd(), &h, 0).unwrap();
                if idx == 0 {
                    info.sync_state = CUBESTOR_SYNC_UNSYNCED;
                    let mut lh = [0u8; CUBESTOR_HEADER_SIZE];
                    local_header_store(&mut lh, &info);
                    pwrite_full(f.as_raw_fd(), &lh, info.local_header_begin).unwrap();
                }
            }
        }

        let open_state = || {
            let ldfd = crate::io_util::open_path(
                &local_dir,
                libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
                0,
            )
            .unwrap();
            let shared_store = Arc::new(
                crate::backend::overlay::shared::DirectoryShared::open(&shared_dir).unwrap(),
            );
            // Force shared fallback by setting fallback_low_bytes = u64::MAX.
            let state = Arc::new(
                CubestorState::new(
                    local_dir.to_string_lossy().into_owned(),
                    shared_dir.to_string_lossy().into_owned(),
                    false,
                    ldfd,
                    shared_store,
                    true,
                    u64::MAX,
                    u64::MAX,
                    false,
                    0,
                )
                .unwrap(),
            );
            state.set_verify_policy(VerifyPolicy::Error);
            state
        };

        let pat_a = vec![0xA3u8; block_size as usize];
        let pat_b = vec![0x5Cu8; block_size as usize];
        {
            let state = open_state();
            let session = state.open_session("fb", false).unwrap();

            // Cold read populates an AllZero page in SharedMetaCache for page 2.
            let mut zero = vec![0xFFu8; block_size as usize];
            session.pread(&mut zero, 2 * u64::from(block_size)).unwrap();
            assert!(zero.iter().all(|&b| b == 0));

            // Write under forced shared_fallback expands AllZero page -> Dense and updates shared_crc.
            session.pwrite(&pat_a, 2 * u64::from(block_size)).unwrap();
            let mut got = vec![0u8; block_size as usize];
            session.pread(&mut got, 2 * u64::from(block_size)).unwrap();
            assert_eq!(got, pat_a);

            // Overwrite same page under shared_fallback and re-verify CRC through cache.
            session.pwrite(&pat_b, 2 * u64::from(block_size)).unwrap();
            session.pread(&mut got, 2 * u64::from(block_size)).unwrap();
            assert_eq!(got, pat_b);

            session.flush().unwrap();
            drop(session);
            assert_eq!(state.shared_meta_cache_used_bytes(), 0);
        }

        // Reopen with a cold cache and verify CRC + bytes directly from disk.
        {
            let state = open_state();
            let session = state.open_session("fb", false).unwrap();
            let mut got = vec![0u8; block_size as usize];
            session.pread(&mut got, 2 * u64::from(block_size)).unwrap();
            assert_eq!(got, pat_b);
            drop(session);
            assert_eq!(state.shared_meta_cache_used_bytes(), 0);
        }
    }

    fn file_header(path: &Path) -> CubestorInfo {
        let file = std::fs::File::open(path).unwrap();
        read_header(file.as_raw_fd()).unwrap()
    }

    fn map_word(path: &Path, page: u64) -> u32 {
        let file = std::fs::File::open(path).unwrap();
        let fd = file.as_raw_fd();
        let info = read_header(fd).unwrap();
        let chunk = (page / u64::from(info.chunk_blocks)) as u32;
        let local = page % u64::from(info.chunk_blocks);
        let off = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        ) + local * 4;
        let mut raw = [0u8; 4];
        pread_full(fd, &mut raw, off).unwrap();
        u32::from_ne_bytes(raw)
    }

    fn poke_mapped_block(path: &Path, page: u64, byte: u8) {
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .open(path)
            .unwrap();
        let fd = file.as_raw_fd();
        let info = read_header(fd).unwrap();
        let chunk = (page / u64::from(info.chunk_blocks)) as u32;
        let local = page % u64::from(info.chunk_blocks);
        let map_off = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        ) + local * 4;
        let mut raw = [0u8; 4];
        pread_full(fd, &mut raw, map_off).unwrap();
        let blk = cubestor_block(u32::from_ne_bytes(raw));
        assert!(blk > 0, "page {page} has no block");
        let data = chunk_data_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        ) + (u64::from(blk) - 1) * u64::from(info.block_size);
        let buf = vec![byte; info.block_size as usize];
        pwrite_full(fd, &buf, data).unwrap();
    }

    fn read_at(session: &dyn crate::core::Session, offset: u64, len: usize) -> Vec<u8> {
        let mut buf = vec![0u8; len];
        session
            .pread(&mut buf, offset, IoFlags::default())
            .unwrap_or_else(|e| panic!("pread {offset}: {}", e.message));
        buf
    }

    fn write_at(session: &dyn crate::core::Session, offset: u64, byte: u8, len: usize) {
        session
            .pwrite(&vec![byte; len], offset, IoFlags::default())
            .unwrap_or_else(|e| panic!("pwrite {offset}: {}", e.message));
        session
            .flush()
            .unwrap_or_else(|e| panic!("flush: {}", e.message));
    }

    #[test]
    fn direct_io_only_for_writable_images_with_independent_blocks() {
        let dir = TempDir::new("direct-policy");
        let ldfd = crate::io_util::open_path(
            dir.path(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let state = Arc::new(
            CubestorState::open_local(dir.path().to_string_lossy().into_owned(), ldfd, false)
                .unwrap(),
        );
        state.set_direct_io(true);
        for (block, readonly) in [
            (512, false),
            (1024, false),
            (2048, false),
            (4096, true),
            (4096, false),
            (8192, false),
        ] {
            let name = format!("vol-{block}-{readonly}");
            crate::backend::local::create(dir.path(), &name, 1024 * 1024, 0, block).unwrap();
            let expected = !readonly
                && block >= 4096
                && match crate::io_util::open_path(
                    &dir.path().join(&name),
                    libc::O_RDWR | libc::O_DIRECT,
                    0,
                ) {
                    Ok(_) => true,
                    Err(e) if e.raw_os_error() == Some(libc::EINVAL) => false,
                    Err(e) => panic!("probe failed: {e}"),
                };
            let session = state.open_session(&name, readonly).unwrap();
            let img = read_unpoison(&session.img.inner);
            let flags = unsafe { libc::fcntl(img.local_fd.as_raw_fd(), libc::F_GETFL) };
            assert!(flags >= 0);
            assert_eq!(flags & libc::O_DIRECT != 0, expected, "{name}");
            assert_eq!(img.direct, expected, "{name}");
        }
    }

    #[test]
    fn second_chunk_io_keeps_chunk_local_block_numbers() {
        let dir = TempDir::new("chunk-io");
        let block = 4096usize;
        crate::backend::local::create(dir.path(), "vol", 1024 * 1024, 0, block as u32).unwrap();
        let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
        let path = dir.path().join("vol");
        let before = file_header(&path);
        assert_eq!(before.chunk_count, 1);
        {
            let session = backend.open("vol", false).unwrap();
            write_at(session.as_ref(), 0, 0x11, block);
        }
        let grown = 1024 * 1024 + 8192;
        drop(backend);
        crate::backend::local::resize(dir.path(), "vol", grown).unwrap();
        let after = file_header(&path);
        assert_eq!(after.chunk_count, 2);
        assert_eq!(after.chunk_blocks, before.chunk_blocks);
        assert_eq!(after.data_begin, before.data_begin);
        assert_eq!(after.chunk_meta_offset, before.chunk_meta_offset);
        let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
        let session = backend.open("vol", false).unwrap();
        assert_eq!(session.info().virtual_size, grown);
        assert_eq!(read_at(session.as_ref(), 0, block), vec![0x11; block]);
        let chunk1 = u64::from(after.chunk_blocks) * block as u64;
        let tail = chunk1 - block as u64;
        write_at(session.as_ref(), tail, 0x33, block);
        write_at(session.as_ref(), chunk1, 0x22, block);
        assert_eq!(read_at(session.as_ref(), 0, block), vec![0x11; block]);
        let mut span = vec![0x33; block];
        span.extend(std::iter::repeat_n(0x22, block));
        assert_eq!(read_at(session.as_ref(), tail, block * 2), span);
        drop(session);
        drop(backend);

        assert_eq!(cubestor_block(map_word(&path, 0)), 1);
        assert_eq!(
            cubestor_block(map_word(&path, u64::from(after.chunk_blocks))),
            1
        );
        let chunk0_data = chunk_data_begin(
            after.chunk_meta_offset,
            after.chunk_meta_bytes,
            after.chunk_blocks,
            after.block_size,
            0,
        );
        let chunk1_data = chunk_data_begin(
            after.chunk_meta_offset,
            after.chunk_meta_bytes,
            after.chunk_blocks,
            after.block_size,
            1,
        );
        assert!(chunk1_data > chunk0_data);
        assert_eq!(
            chunk1_data - chunk0_data,
            after.chunk_meta_bytes + chunk_data_bytes(after.chunk_blocks, after.block_size)
        );
        let file = std::fs::File::open(&path).unwrap();
        let mut left = [0u8; 4];
        let mut right = [0u8; 4];
        pread_full(file.as_raw_fd(), &mut left, chunk0_data).unwrap();
        pread_full(file.as_raw_fd(), &mut right, chunk1_data).unwrap();
        assert_eq!(left, [0x11; 4]);
        assert_eq!(right, [0x22; 4]);
    }

    #[test]
    fn alloc_loaded_stays_a_prefix_when_second_chunk_is_written_first() {
        let dir = TempDir::new("alloc-prefix");
        let block = 4096usize;
        crate::backend::local::create(dir.path(), "vol", 1024 * 1024, 0, block as u32).unwrap();
        crate::backend::local::resize(dir.path(), "vol", 1024 * 1024 + 8192).unwrap();
        let path = dir.path().join("vol");
        let before = file_header(&path);
        assert_eq!(before.chunk_count, 2);
        assert_eq!(before.alloc_loaded_pages, 0);
        let pages_per_chunk = alloc_page_count(before.chunk_blocks, before.block_size) as u32;
        assert!(pages_per_chunk >= 1);

        let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
        let session = backend.open("vol", false).unwrap();
        let chunk1 = u64::from(before.chunk_blocks) * block as u64;
        write_at(session.as_ref(), chunk1, 0xAB, block);
        drop(session);
        drop(backend);

        let after = file_header(&path);
        assert_eq!(after.alloc_loaded_pages, pages_per_chunk + 1);
        assert_eq!(
            cubestor_block(map_word(&path, u64::from(before.chunk_blocks))),
            1
        );
    }

    #[test]
    fn follow_survives_growth_until_child_exceeds_parent() {
        let dir = TempDir::new("follow-grow");
        let block = 4096usize;
        let parent_size = 1024 * 1024u64;
        crate::backend::local::create(dir.path(), "parent", parent_size, 0, block as u32).unwrap();
        let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
        {
            let session = backend.open("parent", false).unwrap();
            write_at(session.as_ref(), 0, 0x11, block);
        }
        drop(backend);
        crate::backend::local::clone(dir.path(), "parent", "child", 0, true).unwrap();
        let parent = dir.path().join("parent");
        let child = dir.path().join("child");
        poke_mapped_block(&parent, 0, 0x22);
        let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
        {
            let session = backend.open("child", true).unwrap();
            assert_eq!(read_at(session.as_ref(), 0, block), vec![0x22; block]);
        }
        drop(backend);

        let grown = parent_size + 8192;
        crate::backend::local::resize(dir.path(), "parent", grown).unwrap();
        let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
        {
            let session = backend.open("child", true).unwrap();
            assert_eq!(read_at(session.as_ref(), 0, block), vec![0x22; block]);
        }
        drop(backend);

        crate::backend::local::resize(dir.path(), "child", grown).unwrap();
        let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
        {
            let parent_session = backend.open("parent", false).unwrap();
            let page = u64::from(file_header(&parent).chunk_blocks) * block as u64;
            write_at(parent_session.as_ref(), page, 0x33, block);
            drop(parent_session);
            let child_session = backend.open("child", false).unwrap();
            assert_eq!(read_at(child_session.as_ref(), 0, block), vec![0x22; block]);
            // A page that is ABSENT in child never follows the parent, even if
            // the parent later wrote to that page after growth.
            assert_eq!(
                read_at(child_session.as_ref(), page, block),
                vec![0u8; block]
            );
            let mut extents = Vec::new();
            child_session
                .extents(page, block as u32, IoFlags::default(), &mut extents)
                .unwrap();
            assert_eq!(extents.len(), 1);
            assert_eq!(extents[0].length, block as u32);
            assert_eq!(extents[0].flags, EXTENT_HOLE | EXTENT_ZERO);
            write_at(child_session.as_ref(), page, 0x44, block);
            assert_eq!(
                read_at(child_session.as_ref(), page, block),
                vec![0x44; block]
            );
            assert_eq!(read_at(child_session.as_ref(), 0, block), vec![0x22; block]);
            assert_eq!(cubestor_block(map_word(&child, 0)), 1);
            assert_eq!(cubestor_block(map_word(&child, page / block as u64)), 1);
        }
        drop(backend);
        let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
        {
            let parent_session = backend.open("parent", true).unwrap();
            let page = u64::from(file_header(&parent).chunk_blocks) * block as u64;
            assert_eq!(
                read_at(parent_session.as_ref(), page, block),
                vec![0x33; block]
            );
        }
        drop(backend);

        crate::backend::local::resize(dir.path(), "child", grown + block as u64).unwrap();
        let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
        {
            let session = backend.open("child", true).unwrap();
            assert_eq!(read_at(session.as_ref(), 0, block), vec![0x11; block]);
            let page = u64::from(file_header(&child).chunk_blocks) * block as u64;
            assert_eq!(read_at(session.as_ref(), page, block), vec![0x44; block]);
        }
    }

    #[test]
    fn follow_refuses_mismatched_chunk_geometry() {
        let dir = TempDir::new("follow-geometry");
        let block = 4096usize;
        crate::backend::local::create(dir.path(), "parent", 1024 * 1024, 0, block as u32).unwrap();
        let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
        {
            let session = backend.open("parent", false).unwrap();
            write_at(session.as_ref(), 0, 0x11, block);
        }
        drop(backend);
        let parent_uuid = file_header(&dir.path().join("parent")).uuid;
        crate::backend::local::clone(dir.path(), "parent", "child", 0, true).unwrap();
        assert_eq!(
            file_header(&dir.path().join("child")).base_uuid,
            parent_uuid
        );
        crate::backend::local::delete(dir.path(), "parent").unwrap();
        crate::backend::local::create(dir.path(), "parent", 2 * 1024 * 1024, 0, block as u32)
            .unwrap();
        let replacement = file_header(&dir.path().join("parent"));
        let child_info = file_header(&dir.path().join("child"));
        assert_ne!(replacement.chunk_blocks, child_info.chunk_blocks);
        assert!(replacement.chunk_count >= child_info.chunk_count);
        assert!(replacement.virtual_size >= child_info.virtual_size);
        let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
        {
            let session = backend.open("parent", false).unwrap();
            write_at(session.as_ref(), 0, 0xEE, block);
        }
        drop(backend);
        let parent_path = dir.path().join("parent");
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&parent_path)
            .unwrap();
        let mut info = read_header(file.as_raw_fd()).unwrap();
        info.uuid = parent_uuid;
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store_local(&mut local);
        pwrite_full(file.as_raw_fd(), &local, info.local_header_begin).unwrap();
        drop(file);

        let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
        let session = backend.open("child", true).unwrap();
        assert_eq!(read_at(session.as_ref(), 0, block), vec![0x11; block]);
    }

    #[test]
    fn resize_rejects_shrink_misaligned_and_busy_files() {
        let dir = TempDir::new("resize-guard");
        crate::backend::local::create(dir.path(), "vol", 1024 * 1024, 0, 4096).unwrap();
        let shrink = crate::backend::local::resize(dir.path(), "vol", 1024 * 1024 - 4096);
        assert_eq!(shrink.unwrap_err().errno, libc::EINVAL);
        let same = crate::backend::local::resize(dir.path(), "vol", 1024 * 1024);
        assert_eq!(same.unwrap_err().errno, libc::EINVAL);
        let misaligned = crate::backend::local::resize(dir.path(), "vol", 1024 * 1024 + 100);
        assert_eq!(misaligned.unwrap_err().errno, libc::EINVAL);
        let backend = crate::backend::local::LocalBackend::open(dir.path(), false).unwrap();
        let session = backend.open("vol", false).unwrap();
        let busy = crate::backend::local::resize(dir.path(), "vol", 2 * 1024 * 1024);
        assert_eq!(busy.unwrap_err().errno, libc::EBUSY);
        drop(session);
        drop(backend);
        crate::backend::local::resize(dir.path(), "vol", 2 * 1024 * 1024).unwrap();
        assert_eq!(file_header(&dir.path().join("vol")).chunk_count, 2);
    }

    #[test]
    fn sparse_large_and_sequential_io_stay_within_budget() {
        let dir = TempDir::new("perf");
        let eight_tib = 8 * 1024 * 1024 * 1024 * 1024;
        let started = std::time::Instant::now();
        crate::backend::local::create(dir.path(), "huge", eight_tib, 0, 4096).unwrap();
        let create_ms = started.elapsed().as_millis();
        eprintln!("sparse 8TiB create: {create_ms} ms");
        assert!(create_ms < 5_000, "sparse create took {create_ms} ms");
        let huge = dir.path().join("huge");
        let meta = std::fs::metadata(&huge).unwrap();
        use std::os::unix::fs::MetadataExt;
        assert!(
            meta.blocks() < 128,
            "sparse image allocated {} blocks",
            meta.blocks()
        );
        let info = file_header(&huge);
        assert!(info.chunk_count >= 2);
        assert_eq!(info.virtual_size, eight_tib);
        assert_eq!(
            meta.len(),
            volume_image_len(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                info.chunk_count,
            )
        );

        let bytes = 16 * 1024 * 1024usize;
        crate::backend::local::create(dir.path(), "seq", bytes as u64, 0, 4096).unwrap();
        let backend = crate::backend::local::LocalBackend::open(dir.path(), false).unwrap();
        let session = backend.open("seq", false).unwrap();
        let mut payload = vec![0u8; bytes];
        for (i, byte) in payload.iter_mut().enumerate() {
            *byte = (i % 251) as u8;
        }
        let started = std::time::Instant::now();
        session.pwrite(&payload, 0, IoFlags::default()).unwrap();
        session.flush().unwrap();
        let write_ms = started.elapsed().as_millis().max(1);
        let started = std::time::Instant::now();
        let mut got = vec![0u8; bytes];
        session.pread(&mut got, 0, IoFlags::default()).unwrap();
        let read_ms = started.elapsed().as_millis().max(1);
        assert_eq!(got, payload);
        let write_mib = (bytes as u128) * 1000 / write_ms / (1024 * 1024);
        let read_mib = (bytes as u128) * 1000 / read_ms / (1024 * 1024);
        eprintln!(
            "sequential {}MiB write: {write_ms} ms ({write_mib} MiB/s)",
            bytes / (1024 * 1024)
        );
        eprintln!(
            "sequential {}MiB read: {read_ms} ms ({read_mib} MiB/s)",
            bytes / (1024 * 1024)
        );

        drop(session);
        drop(backend);
        let grown = bytes as u64 + 4096;
        let started = std::time::Instant::now();
        crate::backend::local::resize(dir.path(), "seq", grown).unwrap();
        let resize_ms = started.elapsed().as_millis();
        eprintln!("resize onto a new chunk: {resize_ms} ms");
        assert!(resize_ms < 2_000, "resize took {resize_ms} ms");
        assert_eq!(file_header(&dir.path().join("seq")).chunk_count, 2);
    }

    #[test]
    fn first_free_bit_scans_little_endian_words() {
        let mut bitmap = vec![0xffu8; 16];
        assert_eq!(first_free_bit(&bitmap, 0, 128), None);
        bitmap[0] = 0xfe;
        assert_eq!(first_free_bit(&bitmap, 0, 128), Some(0));
        bitmap[0] = 0xff;
        bitmap[1] = 0xf7;
        assert_eq!(first_free_bit(&bitmap, 0, 128), Some(11));
        assert_eq!(first_free_bit(&bitmap, 12, 128), None);
        bitmap[9] = 0x7f;
        assert_eq!(first_free_bit(&bitmap, 64, 80), Some(79));
        assert_eq!(first_free_bit(&bitmap, 3, 8), None);
        bitmap[0] = 0xf0;
        assert_eq!(first_free_bit(&bitmap, 1, 8), Some(1));
    }

    #[test]
    fn absent_page_never_follows_parent_and_cached_page_stays_local() {
        let tmp = TempDir::new("follow-absent-and-cache");
        let local_dir = tmp.path().join("local");
        let shared_dir = tmp.path().join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();

        let block_size = 4096u32;
        let nentries = 4u32;
        let parent_uuid = crate::backend::overlay::format::new_volume_uuid().unwrap();
        let child_uuid = crate::backend::overlay::format::new_volume_uuid().unwrap();

        let write_custom = |path: &Path,
                            name: &str,
                            base_name: &str,
                            uuid: [u8; 16],
                            base_uuid: [u8; 16],
                            global_flags: u64,
                            local_flags: u64,
                            map: &[u32],
                            blocks: &[(u32, u8)],
                            with_local: bool| {
            let mut info = CubestorInfo::with_block_size(
                u64::from(nentries) * u64::from(block_size),
                name,
                base_name,
                block_size,
            )
            .unwrap();
            info.uuid = uuid;
            info.base_uuid = base_uuid;
            info.global_flags = global_flags;
            info.local_flags = local_flags;
            info.local_header_present = with_local;
            info.block_count = info.nentries;
            info.alloc_loaded_pages = 1;
            let file_len = volume_image_len(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                info.chunk_count,
            );
            let f = OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(path)
                .unwrap();
            f.set_len(file_len).unwrap();
            let fd = f.as_raw_fd();
            let mut hdr = [0u8; CUBESTOR_HEADER_SIZE];
            info.store(&mut hdr);
            pwrite_full(fd, &hdr, 0).unwrap();
            if with_local {
                let mut lhdr = [0u8; CUBESTOR_HEADER_SIZE];
                local_header_store(&mut lhdr, &info);
                pwrite_full(fd, &lhdr, info.local_header_begin).unwrap();
            }
            let mut full_map = vec![CUBESTOR_ABSENT; info.nentries as usize];
            full_map[..map.len()].copy_from_slice(map);
            let mut raw_map = vec![0u8; full_map.len() * 4];
            encode_u32s(&mut raw_map, &full_map);
            pwrite_full(fd, &raw_map, info.chunk_meta_offset).unwrap();
            let mut alloc = vec![0u8; bitmap_bytes(info.nentries) as usize];
            for &(blk, fill) in blocks {
                alloc_set(&mut alloc, blk);
                let data = vec![fill; block_size as usize];
                pwrite_block(fd, info.data_begin, blk, block_size, &data).unwrap();
            }
            pwrite_full(
                fd,
                &alloc,
                chunk_alloc_bitmap_begin(info.chunk_meta_offset, info.nentries, block_size),
            )
            .unwrap();
        };

        // Parent has blocks on pages 0, 1, 2, 3.
        write_custom(
            &local_dir.join("parent"),
            "parent",
            "",
            parent_uuid,
            [0; 16],
            CUBESTOR_G_F_FULL,
            0,
            &[1, 2, 3, 4],
            &[(1, 0xA0), (2, 0xA1), (3, 0xA2), (4, 0xA3)],
            true,
        );
        // Shared child has data on pages 1 and 3, hole on page 2.
        write_custom(
            &shared_dir.join("child"),
            "child",
            "parent",
            child_uuid,
            parent_uuid,
            CUBESTOR_G_F_FULL,
            0,
            &[1, 2, CUBESTOR_ABSENT, 4],
            &[(1, 0x50), (2, 0x51), (4, 0x53)],
            false,
        );
        // Local child:
        // - page 0: mapped to local blk 1 (0x10), unchanged -> follows parent blk 1 (0xA0)
        // - page 1: ABSENT -> must read shared (0x51), NOT parent (0xA1), and cache with delta=1
        // - page 2: ABSENT -> shared is also ABSENT -> must read zero, NOT parent (0xA2)
        // - page 3: FROM_SHARED blk 4 (0x53), delta=0 (inherited at clone) -> follows parent blk 4 (0xA3)
        write_custom(
            &local_dir.join("child"),
            "child",
            "parent",
            child_uuid,
            parent_uuid,
            0,
            CUBESTOR_L_F_FOLLOW,
            &[
                1,
                CUBESTOR_ABSENT,
                CUBESTOR_ABSENT,
                4 | CUBESTOR_FROM_SHARED,
            ],
            &[(1, 0x10), (4, 0x53)],
            true,
        );

        let ldfd = crate::io_util::open_path(
            &local_dir,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared_dir).unwrap());
        let state = Arc::new(
            CubestorState::new(
                local_dir.to_string_lossy().into_owned(),
                shared_dir.to_string_lossy().into_owned(),
                false,
                ldfd,
                shared_store,
                true,
                0,
                0,
                true,
                256 * 1024,
            )
            .unwrap(),
        );
        let session = state.open_session("child", false).unwrap();

        // Extents: page 0 data, page 1 shared data, page 2 hole|zero (never parent!), page 3 cached data.
        let mut exts = Vec::new();
        session
            .extents(0, block_size * 4, IoFlags::default(), &mut exts)
            .unwrap();
        assert_eq!(
            exts.iter().map(|e| (e.length, e.flags)).collect::<Vec<_>>(),
            vec![
                (block_size * 2, 0),
                (block_size, EXTENT_HOLE | EXTENT_ZERO),
                (block_size, 0),
            ]
        );

        // Aligned read covering all four pages.
        let mut buf = vec![0xEEu8; (block_size * 4) as usize];
        session.pread(&mut buf, 0).unwrap();
        assert_eq!(&buf[0..4096], &vec![0xA0u8; 4096][..]);
        assert_eq!(&buf[4096..8192], &vec![0x51u8; 4096][..]);
        assert_eq!(&buf[8192..12288], &vec![0u8; 4096][..]);
        assert_eq!(&buf[12288..16384], &vec![0xA3u8; 4096][..]);

        // Unaligned reads hit try_read_page_shared directly and must agree.
        for (page, want) in [(0u64, 0xA0u8), (1, 0x51), (2, 0x00), (3, 0xA3)] {
            let mut small = [0xEEu8; 64];
            session
                .pread(&mut small, page * u64::from(block_size) + 17)
                .unwrap();
            assert_eq!(small, [want; 64], "unaligned page {page}");
        }

        // Page 1 was cached from shared by child itself: it must be marked FROM_SHARED
        // AND have delta == 1 so subsequent reads stay on child's cache (0x51), not parent.
        // Page 3 was inherited at clone with delta == 0, so delta remains 0.
        {
            let img = read_unpoison(&session.img.inner);
            let ent1 = img.local_map_get(1u64).unwrap();
            assert_ne!(ent1 & CUBESTOR_FROM_SHARED, 0);
            assert!(img.delta_test(1u64).unwrap());
            assert!(!img.delta_test(3u64).unwrap());
        }

        // Remove parent: page 0 and page 3 fall back to child's own local copies (0x10 and 0x53).
        fs::remove_file(local_dir.join("parent")).unwrap();
        drop(session);
        let session2 = state.open_session("child", true).unwrap();
        let mut p0 = vec![0u8; block_size as usize];
        session2.pread(&mut p0, 0).unwrap();
        assert_eq!(p0, vec![0x10u8; block_size as usize]);
        let mut p1 = vec![0u8; block_size as usize];
        session2.pread(&mut p1, u64::from(block_size)).unwrap();
        assert_eq!(p1, vec![0x51u8; block_size as usize]);
        let mut p3 = vec![0u8; block_size as usize];
        session2.pread(&mut p3, 3 * u64::from(block_size)).unwrap();
        assert_eq!(p3, vec![0x53u8; block_size as usize]);
    }

    #[test]
    fn later_chunk_meta_is_lazily_mmapped_and_persists_without_flush() {
        let dir = TempDir::new("lazy-chunk-mmap");
        let block = 4096usize;
        crate::backend::local::create(dir.path(), "vol", 1024 * 1024, 0, block as u32).unwrap();
        crate::backend::local::resize(dir.path(), "vol", 3 * 1024 * 1024).unwrap();
        let path = dir.path().join("vol");
        let hdr = file_header(&path);
        assert_eq!(hdr.chunk_count, 3);

        let dirfd = crate::io_util::open_path(
            dir.path(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let state = Arc::new(
            CubestorState::open_local(dir.path().to_string_lossy().into_owned(), dirfd, false)
                .unwrap(),
        );
        let session = state.open_session("vol", false).unwrap();

        // Before touching chunks 1 and 2, neither chunk_metas slot is mapped.
        {
            let img = read_unpoison(&session.img.inner);
            assert_eq!(img.chunk_metas.len(), 2);
            assert!(img.chunk_metas[0].get().is_none());
            assert!(img.chunk_metas[1].get().is_none());
        }

        // Write to chunk 1 without calling flush(): chunk 1's metadata must be
        // lazily mmapped into MAP_SHARED page cache while chunk 2 stays unmapped.
        let chunk1_off = u64::from(hdr.chunk_blocks) * block as u64;
        ExportSession::pwrite(&session, &vec![0x7Au8; block], chunk1_off).unwrap();
        {
            let img = read_unpoison(&session.img.inner);
            assert!(matches!(img.chunk_metas[0].get(), Some(Some(_))));
            assert!(img.chunk_metas[1].get().is_none());
        }

        // Even before flush(), the on-disk/page-cache map word for chunk 1 is live via MAP_SHARED.
        assert_eq!(
            cubestor_block(map_word(&path, u64::from(hdr.chunk_blocks))),
            1
        );
    }

    #[test]
    fn extents_covers_full_request_past_max_chunk() {
        let tmp = TempDir::new("extents-max-chunk");
        let local_dir = tmp.path().join("local");
        let shared_dir = tmp.path().join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();

        // 5 GiB sparse volume with 64 KiB blocks keeps metadata tiny while
        // exceeding the 0xFFFF_0000 max single-extent chunk boundary.
        let block_size = 65536u32;
        let virtual_size = 5u64 * 1024 * 1024 * 1024;
        let mut info = CubestorInfo::with_block_size(virtual_size, "big", "", block_size).unwrap();
        info.uuid = [0x77; CUBESTOR_ID_HASH_LEN];
        set_name(&mut info.name, "big");
        let total_len = volume_image_len(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            info.chunk_count,
        );
        for (dir, with_local) in [(&shared_dir, false), (&local_dir, true)] {
            let path = dir.join("big");
            let file = OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&path)
                .unwrap();
            let fd = file.as_raw_fd();
            ftruncate_fd(fd, total_len).unwrap();
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            header_store(&mut raw, &info);
            pwrite_full(fd, &raw, 0).unwrap();
            if with_local {
                let mut local_info = info.clone();
                local_info.local_header_present = true;
                let mut raw_local = [0u8; CUBESTOR_HEADER_SIZE];
                local_header_store(&mut raw_local, &local_info);
                pwrite_full(fd, &raw_local, info.local_header_begin).unwrap();
            }
        }

        let ldfd = crate::io_util::open_path(
            &local_dir,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared_dir).unwrap());
        let state = Arc::new(
            CubestorState::new(
                local_dir.to_string_lossy().into_owned(),
                shared_dir.to_string_lossy().into_owned(),
                false,
                ldfd,
                shared_store,
                false,
                0,
                0,
                false,
                0,
            )
            .unwrap(),
        );
        let session = state.open_session("big", false).unwrap();
        let max_chunk = !0xffffu32;

        let mut raw_extents = Vec::new();
        session
            .collect_extents(u32::MAX, 0, false, &mut raw_extents)
            .unwrap();
        assert_eq!(
            raw_extents,
            vec![
                (max_chunk, EXTENT_HOLE | EXTENT_ZERO),
                (u32::MAX - max_chunk, EXTENT_HOLE | EXTENT_ZERO),
            ]
        );

        let mut trait_extents = Vec::new();
        Session::extents(
            &session,
            0,
            u32::MAX,
            IoFlags::default(),
            &mut trait_extents,
        )
        .unwrap();
        let got: Vec<(u32, u32)> = trait_extents.iter().map(|e| (e.length, e.flags)).collect();
        assert_eq!(
            got,
            vec![
                (max_chunk, EXTENT_HOLE | EXTENT_ZERO),
                (u32::MAX - max_chunk, EXTENT_HOLE | EXTENT_ZERO),
            ]
        );

        // REQ_ONE stops after one page descriptor.
        Session::extents(
            &session,
            0,
            u32::MAX,
            IoFlags(IoFlags::REQ_ONE),
            &mut trait_extents,
        )
        .unwrap();
        assert_eq!(trait_extents.len(), 1);
        assert_eq!(trait_extents[0].length, block_size);
    }

    #[test]
    fn batched_write_and_shared_cache_mirror_to_mmap_without_flush_and_stripes_do_not_deadlock() {
        // 1. Concurrent wraparound stripe locking (`PAGE_LOCKS`) never deadlocks.
        let locks = std::sync::Arc::new(
            (0..PAGE_LOCKS)
                .map(|_| Mutex::new(()))
                .collect::<Vec<Mutex<()>>>(),
        );
        let mut threads = Vec::new();
        for t in 0..8usize {
            let locks = std::sync::Arc::clone(&locks);
            threads.push(std::thread::spawn(move || {
                for iter in 0..200u64 {
                    let start = (PAGE_LOCKS as u64 - 8) + ((t as u64 + iter) % 16);
                    let _g = lock_page_range(&locks, start, 32);
                }
            }));
        }
        for th in threads {
            th.join().unwrap();
        }

        // 2. Batched pwrite + coalesced shared-cache fill mirror metadata to MAP_SHARED
        //    immediately so an un-flushed image on disk already carries map + delta + alloc.
        let dir = TempDir::new("batch-mmap");
        let local_dir = dir.path().join("local");
        let shared_dir = dir.path().join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();
        let block = 4096usize;
        let nentries = 96u32;
        let mut shared_map = vec![CUBESTOR_ABSENT; nentries as usize];
        let mut shared_blocks = Vec::new();
        for p in 0..16u32 {
            shared_map[p as usize] = p + 1;
            shared_blocks.push((p + 1, (0x40 + p) as u8));
        }
        write_test_image(
            &shared_dir.join("vol"),
            "vol",
            block as u32,
            nentries,
            16,
            &shared_map,
            &shared_blocks,
            &[],
            CUBESTOR_G_F_FULL,
            false,
        );
        let local_map = vec![CUBESTOR_ABSENT; nentries as usize];
        write_test_image(
            &local_dir.join("vol"),
            "vol",
            block as u32,
            nentries,
            0,
            &local_map,
            &[],
            &[],
            0,
            true,
        );
        let local_path = local_dir.join("vol");

        let ldfd = crate::io_util::open_path(
            &local_dir,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared_dir).unwrap());
        let state = Arc::new(
            CubestorState::new(
                local_dir.to_string_lossy().into_owned(),
                shared_dir.to_string_lossy().into_owned(),
                false,
                ldfd,
                shared_store,
                false,
                0,
                0,
                true,
                256 * 1024,
            )
            .unwrap(),
        );
        let session = state.open_session("vol", false).unwrap();

        // Cold read of 16 shared pages triggers coalesced `cache_shared_pages`.
        let mut cold = vec![0u8; 16 * block];
        session.pread(&mut cold, 0).unwrap();
        for p in 0..16 {
            assert_eq!(
                &cold[p * block..(p + 1) * block],
                &vec![(0x40 + p) as u8; block][..]
            );
        }

        // Multi-batch aligned write (80 pages > MAX_BATCH_PAGES=64) overlapping cached
        // pages 8..16 and unmapped pages 16..88, WITHOUT calling flush().
        let mut wbuf = vec![0u8; 80 * block];
        for p in 0..80 {
            wbuf[p * block..(p + 1) * block].fill((0x80 + (p % 64)) as u8);
        }
        session.pwrite(&wbuf, (8 * block) as u64).unwrap();
        // Overwrite already-private pages 10..20 (fast mapped path with zero RwLock::write).
        let ow = vec![0xeeu8; 10 * block];
        session.pwrite(&ow, (10 * block) as u64).unwrap();

        // Inspect on-disk local file directly via pread BEFORE flush or close:
        // MAP_SHARED must already expose cached pages 0..8 and written pages 8..88.
        for p in 0..8u64 {
            let w = map_word(&local_path, p);
            assert!(
                crate::backend::overlay::cubestor_is_cached(w),
                "page {p} should be cached in mmap: {w:#x}"
            );
        }
        for p in 8..88u64 {
            let w = map_word(&local_path, p);
            assert!(
                cubestor_is_block(w) && (w & CUBESTOR_FROM_SHARED) == 0,
                "page {p} should be private in mmap without flush: {w:#x}"
            );
        }
        let disk_hdr = file_header(&local_path);
        assert!(disk_hdr.alloc_loaded_pages > 0);
        assert!(disk_hdr.last_dev_write_time > 0);
    }

    #[test]
    fn local_meta_fallback_propagates_read_and_write_errors() {
        let dir = TempDir::new("meta-fallback-err");
        crate::backend::local::create(dir.path(), "vol", 1024 * 1024, 0, 4096).unwrap();
        let backend = crate::backend::local::LocalBackend::open(dir.path(), false).unwrap();
        let ldfd = crate::io_util::open_path(
            dir.path(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        drop(backend);
        let state = Arc::new(
            CubestorState::open_local(dir.path().to_string_lossy().into_owned(), ldfd, false)
                .unwrap(),
        );
        let session = state.open_session("vol", false).unwrap();
        {
            let mut img = write_unpoison(&session.img.inner);
            // Set page 1's delta bit first while mmap is active.
            img.delta_set(1u64).unwrap();
            assert!(img.delta_test(1u64).unwrap());

            // Simulate mmap unavailable (as when a lazy chunk mmap fails) and
            // replace local_fd with an O_PATH descriptor whose pread/pwrite fail with EBADF.
            img.meta = None;
            img.chunk_metas.clear();
            let poisoned = crate::io_util::open_path(
                &dir.path().join("vol"),
                libc::O_PATH | libc::O_CLOEXEC,
                0,
            )
            .unwrap();
            let real_fd = std::mem::replace(&mut img.local_fd, poisoned);

            assert!(img.mirror_bytes(img.bitmap_begin, &[0xFF]).is_err());
            assert!(img.local_map_set(0u64, 1).is_err());
            assert!(img.delta_test(1u64).is_err());
            assert!(img.delta_set(2u64).is_err());
            assert!(img.delta_clear(1u64).is_err());

            // Restore real fd and verify sibling delta bit on page 1 was NOT clobbered.
            img.local_fd = real_fd;
            img.attach_local_meta().unwrap();
            assert!(img.delta_test(1u64).unwrap());
            assert!(!img.delta_test(2u64).unwrap());
        }
    }
}
