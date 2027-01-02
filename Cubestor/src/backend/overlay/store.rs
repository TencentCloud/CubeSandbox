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
use std::sync::{Arc, Condvar, Mutex, OnceLock, RwLock, RwLockReadGuard, RwLockWriteGuard};

use crate::core::{Error, Extent, IoFlags, ReadCache, Result, Session, SessionInfo, WriteCheck};
use crate::ratelimit::{NoDeferGuard, RequestBudget, RwLimit, StorageRateLimit};

use super::emergency::Emergency;
use super::format::{
    alloc_page_count, alloc_page_for_block, bitmap_bytes, chunk_alloc_bitmap_begin,
    chunk_crc_begin, chunk_data_begin, chunk_delta_bitmap_begin, chunk_map_begin, chunk_meta_begin,
    chunk_stride, crc32c, crc32c_zero_page, crc_bytes, cubestor_block, cubestor_is_block,
    decode_u32s, first_free_bit, header_load, load_crc32c, map_bytes, name_str,
    overlay_pair_mismatch, page_count, store_crc32c, unix_time, valid_export_name,
    volume_image_len, CubestorInfo, LocalCachePolicy, CUBESTOR_ABSENT, CUBESTOR_FROM_SHARED,
    CUBESTOR_G_F_DATA_VERIFY, CUBESTOR_G_F_FULL, CUBESTOR_HEADER_SIZE, CUBESTOR_ID_HASH_LEN,
    CUBESTOR_LOCAL_FLAG_MASK, CUBESTOR_LOCAL_OFF_ALLOC_LOADED, CUBESTOR_LOCAL_OFF_COPYUP_TIME,
    CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME, CUBESTOR_LOCAL_OFF_FLAGS,
    CUBESTOR_LOCAL_OFF_META_WRITE_TIME, CUBESTOR_LOCAL_OFF_SYNC_STATE, CUBESTOR_L_F_DELTA,
    CUBESTOR_L_F_FALLBACK, CUBESTOR_L_F_FOLLOW, CUBESTOR_L_F_READONLY, CUBESTOR_L_F_RECLAIMABLE,
    CUBESTOR_L_F_WRITE_ERROR_SEEN, CUBESTOR_OFF_FLAGS, CUBESTOR_SYNC_SYNCED,
    CUBESTOR_SYNC_UNSYNCED, CUBESTOR_UUID_SIZE, CUBESTOR_ZERO, EXTENT_HOLE, EXTENT_ZERO,
};
use super::shared::{volume_read, SharedStore, SharedVolume};
use super::write_error::WriteError;
use super::writebehind;
use crate::io_util::{
    fadvise_random, fallocate_keep_size, fdatasync_fd, fstat_fd, ftruncate_fd, lock_file_ex,
    lock_unpoison, openat_fd, pread_block, pread_blocks, pread_full, probe_range_extents,
    punch_hole_best_effort, pwrite_full, pwrite_full_counted, pwrite_full_direct_counted,
    pwrite_zero_blocks_direct_counted, read_header, read_unpoison, try_punch_hole, write_unpoison,
};

const PAGE_LOCKS: usize = 1024;
/// Maximum aligned pages coalesced under one page-lock batch during writes and
/// shared-to-local cache fills (`1 MiB` at 4 KiB blocks; must stay `< PAGE_LOCKS`).
const MAX_BATCH_PAGES: usize = 256;
const FENCE_VERIFY: u8 = 1 << 0;
const FENCE_META: u8 = 1 << 1;

#[cfg(test)]
#[derive(Clone, Copy)]
struct DataWriteFault {
    at: u64,
    write_off: usize,
    write_len: usize,
    reported: usize,
    errno: i32,
}

#[cfg(test)]
thread_local! {
    // Queue of `(offset, prefix, errno)` metadata failures for fault-injection tests.
    static FAIL_MIRROR_QUEUE: std::cell::RefCell<std::collections::VecDeque<(u64, usize, i32)>> =
        const { std::cell::RefCell::new(std::collections::VecDeque::new()) };
    // Fail one local data write or zero-fill starting at `fault.at`.
    static FAIL_DATA_WRITE: std::cell::Cell<Option<DataWriteFault>> =
        const { std::cell::Cell::new(None) };
    // Fail one `try_punch_hole` starting at `offset`, after punching `prefix_len` bytes.
    static FAIL_PUNCH_HOLE: std::cell::Cell<Option<(u64, u64)>> =
        const { std::cell::Cell::new(None) };
}

#[cfg(test)]
fn inject_mirror_fault(off: u64, prefix: usize) {
    inject_mirror_fault_errno(off, prefix, libc::ENOSPC);
}

#[cfg(test)]
fn inject_mirror_fault_errno(off: u64, prefix: usize, errno: i32) {
    FAIL_MIRROR_QUEUE.with(|q| q.borrow_mut().push_back((off, prefix, errno)));
}
/// Default sliding preallocation window (`fallocate(FALLOC_FL_KEEP_SIZE)`) for
/// newly allocated sequential blocks in local writable images. `0` disables
/// preallocation.
pub const DEFAULT_LOCAL_PREALLOC_WINDOW_BYTES: u64 = 8 * 1024 * 1024;
/// Minimum contiguous sequential fresh allocation (`256 KiB`) before data
/// preallocation engages. Short-lived sessions stay below this threshold
/// and avoid both `fallocate` and close-time `PUNCH_HOLE` overhead.
const PREALLOC_RAMP_START_BYTES: u64 = 256 * 1024;
/// Initial preallocation window (`2 MiB`) once `PREALLOC_RAMP_START_BYTES` of
/// sequential allocation is observed; once `2 MiB` of sequential allocation has
/// been reached, the window steps straight to the configured `local-prealloc-window`.
const PREALLOC_RAMP_INITIAL_WINDOW_BYTES: u64 = 2 * 1024 * 1024;
/// Maximum forward physical-block gap still treated as a sequential frontier
/// advance in `plan_prealloc_for_alloc` (so non-remap overlays skipping small
/// islands of shared-reserved blocks do not keep resetting the ramp-up run).
const PREALLOC_SEQ_MAX_GAP_BLOCKS: u32 = 8;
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
                        LocalMeta::map_at(self.fd.as_raw_fd(), self.chunk_meta_at(chunk), len).ok()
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
        // Buffered metadata writes already reached the page cache under the
        // image lock. Rewriting snapshots here would clobber concurrent writes.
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
    }
}

/// Read-only view of local metadata. MAP_SHARED observes buffered writes
/// by both the daemon and cubestorcli without a userspace cache or remapping.
struct LocalMeta {
    ptr: *mut u8,
    len: usize,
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
        // Unmap MAP_SHARED metadata regions, close the optional O_DIRECT write
        // descriptor, and explicitly release the advisory flock before closing
        // `local_fd`, so a concurrent fork/exec in another thread cannot briefly
        // keep the flock alive on the inherited struct file.
        self.meta.take();
        self.chunk_metas.clear();
        self.local_write_fd.take();
        // SAFETY: `self.local_fd` is a valid open file descriptor owned by `self`.
        unsafe {
            let _ = libc::flock(self.local_fd.as_raw_fd(), libc::LOCK_UN);
        }
    }
}

impl LocalMeta {
    fn map(fd: RawFd, len: usize) -> Result<Self> {
        Self::map_at(fd, 0, len)
    }

    fn map_at(fd: RawFd, offset: u64, len: usize) -> Result<Self> {
        if len == 0 {
            return Err(Error::einval("metadata map is empty"));
        }
        let off = libc::off_t::try_from(offset)
            .map_err(|_| Error::einval("metadata offset overflows off_t"))?;
        // SAFETY: `fd` is an open backing file whose size covers `offset..offset+len`,
        // `len > 0`, and `MAP_FAILED` is checked immediately below.
        let ptr = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                len,
                libc::PROT_READ,
                libc::MAP_SHARED,
                fd,
                off,
            )
        };
        if ptr == libc::MAP_FAILED {
            return Err(Error::from_io("mmap metadata", io::Error::last_os_error()));
        }
        Ok(Self {
            ptr: ptr.cast(),
            len,
        })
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

/// One planned `fallocate(FALLOC_FL_KEEP_SIZE)` range on a chunk's sequential
/// allocation frontier.
#[derive(Clone, Copy, Debug)]
struct PlannedPrealloc {
    chunk: usize,
    start_blk: u32,
    end_blk: u32,
    off: u64,
    len: u64,
}

/// Resolved once at open. ImageEntry shares this with Image so the fast
/// path can issue I/O without reacquiring the image lock under page locks.
struct LocalDataIo {
    block_size: u32,
    policy: LocalCachePolicy,
    writebehind: writebehind::Tracker,
    // Check the pinned inode without waiting for the image lock during I/O.
    local_fd: Arc<OwnedFd>,
    write_error: Arc<WriteError>,
}

impl LocalDataIo {
    #[cfg(test)]
    fn maybe_inject_write_fault(
        &self,
        fd: RawFd,
        data_begin: u64,
        off: u64,
        buf: &[u8],
    ) -> Option<std::result::Result<(), (usize, io::Error)>> {
        let fault = FAIL_DATA_WRITE.get().filter(|f| f.at == off)?;
        FAIL_DATA_WRITE.set(None);
        let start = fault.write_off.min(buf.len());
        let end = start.saturating_add(fault.write_len).min(buf.len());
        if end > start {
            if self.policy == LocalCachePolicy::WriteAround {
                pwrite_full_direct_counted(fd, &buf[start..end], off + start as u64).unwrap();
            } else {
                pwrite_full(fd, &buf[start..end], off + start as u64).unwrap();
                self.writebehind
                    .record(data_begin, off + start as u64, (end - start) as u64);
            }
        }
        Some(Err((
            fault.reported.min(buf.len()),
            io::Error::from_raw_os_error(fault.errno),
        )))
    }

    #[inline]
    fn write_counted(
        &self,
        fd: RawFd,
        data_begin: u64,
        blk: u32,
        buf: &[u8],
    ) -> std::result::Result<(), (usize, io::Error)> {
        debug_assert!(blk >= 1);
        debug_assert!(buf.len().is_multiple_of(self.block_size as usize));
        let _local = crate::perf::enter_stage(crate::perf::Stage::Local);
        let off = data_begin + u64::from(blk - 1) * u64::from(self.block_size);
        #[cfg(test)]
        if let Some(res) = self.maybe_inject_write_fault(fd, data_begin, off, buf) {
            return res;
        }
        if self.policy == LocalCachePolicy::WriteAround {
            return pwrite_full_direct_counted(fd, buf, off);
        }
        match pwrite_full_counted(fd, buf, off) {
            Ok(()) => {
                self.writebehind.record(data_begin, off, buf.len() as u64);
                Ok(())
            }
            Err((written, err)) => {
                if written > 0 {
                    self.writebehind.record(data_begin, off, written as u64);
                }
                Err((written, err))
            }
        }
    }

    #[inline]
    fn write(&self, fd: RawFd, data_begin: u64, blk: u32, buf: &[u8]) -> io::Result<()> {
        self.write_counted(fd, data_begin, blk, buf)
            .map_err(|(_, err)| err)
    }

    fn zero_counted(
        &self,
        fd: RawFd,
        data_begin: u64,
        blk: u32,
        count: u32,
        zeros: &mut Vec<u8>,
    ) -> std::result::Result<(), (usize, io::Error)> {
        if self.policy == LocalCachePolicy::WriteAround {
            let _local = crate::perf::enter_stage(crate::perf::Stage::Local);
            #[cfg(test)]
            {
                let off = data_begin + u64::from(blk - 1) * u64::from(self.block_size);
                if FAIL_DATA_WRITE.get().is_some_and(|f| f.at == off) {
                    let bytes = count as usize * self.block_size as usize;
                    if zeros.len() < bytes {
                        zeros.resize(bytes, 0);
                    }
                    if let Some(res) =
                        self.maybe_inject_write_fault(fd, data_begin, off, &zeros[..bytes])
                    {
                        return res;
                    }
                }
            }
            return pwrite_zero_blocks_direct_counted(fd, data_begin, blk, count, self.block_size);
        }
        let bytes = count as usize * self.block_size as usize;
        if zeros.len() < bytes {
            zeros.resize(bytes, 0);
        }
        self.write_counted(fd, data_begin, blk, &zeros[..bytes])
    }
}

struct DataWriteError {
    completed: usize,
    uncertain: std::ops::Range<usize>,
    err: Error,
}

pub struct Image {
    pub name: String,
    vol_id: u64,
    pub writable: bool,
    pub local_fd: Arc<OwnedFd>,
    /// Dedicated `O_WRONLY | O_DIRECT` descriptor for local data-region writes
    /// when `cache_policy == LocalCachePolicy::WriteAround` on writable opens.
    local_write_fd: Option<OwnedFd>,
    data_io: Arc<LocalDataIo>,
    /// Shared mapping of the local metadata prefix (headers, journal, and chunk 0).
    meta: Option<LocalMeta>,
    /// Lazily mapped metadata regions for chunks `1..chunk_count`.
    chunk_metas: Vec<OnceLock<Option<LocalMeta>>>,
    pub shared: Option<Arc<dyn SharedVolume>>,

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
    /// Per-chunk 1-based inclusive high-water mark already covered by
    /// `fallocate(FALLOC_FL_KEEP_SIZE)` on the sequential allocation frontier.
    prealloc_end: Vec<u32>,
    /// Per-chunk 1-based last freshly allocated block for sequential-run
    /// detection (used to ramp preallocation smoothly instead of firing an
    /// 8 MiB `fallocate` on the first 4 KiB write).
    prealloc_seq_last: Vec<u32>,
    /// Per-chunk consecutive freshly allocated block count in the current
    /// sequential allocation run.
    prealloc_seq_run: Vec<u32>,
    /// When `true` (scoped to a single `write_aligned_batch`/`copyup_batch`
    /// write lock), `touch_alloc` coalesces `alloc_bitmap` metadata mirroring
    /// into `deferred_alloc_range` instead of issuing per-block `mirror_bytes`.
    defer_alloc_mirror: bool,
    deferred_alloc_range: Option<(usize, usize, usize)>,
    /// Preallocated `(chunk, start_blk, end_blk)` windows (1-based inclusive)
    /// whose unused tail blocks are reclaimed via `FALLOC_FL_PUNCH_HOLE` on
    /// close or drain.
    prealloc_windows: Vec<(usize, u32, u32)>,
    /// Shared with `ImageEntry`: set when the underlying filesystem rejects
    /// `fallocate(FALLOC_FL_KEEP_SIZE)` with `EOPNOTSUPP`/`ENOSYS`/`EINVAL`.
    prealloc_disabled: Arc<AtomicBool>,
    /// Shared with `ImageEntry`: incremented whenever `reclaim_unused_prealloc`
    /// runs so lock-free `fallocate` calls detect concurrent reclamation.
    prealloc_epoch: Arc<AtomicU64>,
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
    /// Bitmask of `FENCE_VERIFY` (CRC mismatch under `VerifyPolicy::Fence`)
    /// and `FENCE_META` (unrecoverable in-place metadata repair failure, which
    /// also blocks reads and extent queries).
    fence_flags: Arc<AtomicU8>,

    pub data_dirty: bool,
    /// Set once this open image has committed a device write, independent of
    /// whether the header timestamp mirror succeeded.
    dev_written: bool,
    pub full: bool,
    pub follow: bool,
    /// Local-only marker for a clone from a synced FULL baseline.
    pub delta: bool,
    /// Local-only marker indicating level-2 local reclaim eligibility.
    pub reclaimable: bool,
    /// Local-only read-only policy marker: rejects device writes while keeping
    /// shared-cache read copy-ups active.
    pub readonly: bool,
    /// Local incompatible feature: local physical block numbers and
    /// `alloc_bitmap` are decoupled from the shared layer.
    pub block_remap: bool,
    pub flags_dirty: bool,
    /// Copy shared data pages into the local file on read. `off` leaves them
    /// on shared. `all` copies every shared data page that a read touches.
    cache_shared: bool,

    pub base: RwLock<Option<Arc<BaseImage>>>,
    pub base_alive: AtomicBool,
    pub base_reads: AtomicU32,

    shared_meta_cache: Arc<SharedMetaCache>,
    shared_meta_fill_lock: Arc<Mutex<()>>,
    shared_mount_gen: Arc<AtomicU64>,
    pub shared_block_count: u32,
    pub shared_data_begin: u64,
    pub shared_name: [u8; CUBESTOR_UUID_SIZE],
    /// Last `unix_time()` second mirrored to both `DEV_WRITE_TIME` and
    /// `META_WRITE_TIME` via `stamp_device_write` (`0` when stale or unset).
    stamped_dev_write_sec: AtomicU64,
    storage: Arc<StorageRateLimit>,
}

fn verify_crc_value_with(
    name: &str,
    fence_flags: &AtomicU8,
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
        "{name}: CRC mismatch on page {page} from {source}: expected {expected:#010x}, got {actual:#010x}",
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
            fence_flags.fetch_or(FENCE_VERIFY, Ordering::AcqRel);
            observe::error(format_args!("{message}; volume fenced"));
            Err(Error::eio(message))
        }
    }
}

/// Lock-free handle for reading shared baseline data, metadata, and allocation
/// bitmaps without holding `ImageEntry::inner`.
///
/// Never acquires `ImageEntry::inner`, so locking `shared_meta_fill_lock` or
/// waiting inside `volume_read` cannot block local-only I/O or deadlock with
/// volume locks.
#[derive(Clone)]
struct SharedReader {
    vol_id: u64,
    name: String,
    volume: Arc<dyn SharedVolume>,
    block_size: u32,
    chunk_blocks: u32,
    chunk_count: u32,
    chunk_meta_offset: u64,
    chunk_meta_bytes: u64,
    data_begin: u64,
    nentries: u32,
    shared_block_count: u32,
    virtual_entries: u64,
    data_verify: bool,
    fence_flags: Arc<AtomicU8>,
    shared_meta_cache: Arc<SharedMetaCache>,
    shared_meta_fill_lock: Arc<Mutex<()>>,
    shared_mount_gen: Arc<AtomicU64>,
    storage: Arc<StorageRateLimit>,
}

impl SharedReader {
    fn from_image(img: &Image) -> Option<Self> {
        let volume = Arc::clone(img.shared.as_ref()?);
        Some(Self {
            vol_id: img.vol_id,
            name: img.name.clone(),
            volume,
            block_size: img.block_size,
            chunk_blocks: img.chunk_blocks,
            chunk_count: img.chunk_count,
            chunk_meta_offset: img.chunk_meta_offset,
            chunk_meta_bytes: img.chunk_meta_bytes,
            data_begin: img.data_begin,
            nentries: img.nentries,
            shared_block_count: img.shared_block_count,
            virtual_entries: img.virtual_entries,
            data_verify: img.data_verify,
            fence_flags: Arc::clone(&img.fence_flags),
            shared_meta_cache: Arc::clone(&img.shared_meta_cache),
            shared_meta_fill_lock: Arc::clone(&img.shared_meta_fill_lock),
            shared_mount_gen: Arc::clone(&img.shared_mount_gen),
            storage: Arc::clone(&img.storage),
        })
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
        let chunk = (page / u64::from(self.chunk_blocks)) as usize;
        if chunk >= self.chunk_count as usize {
            return Err(Error::einval(format!(
                "{}: page {page} exceeds chunk count",
                self.name
            )));
        }
        Ok((chunk, (page % u64::from(self.chunk_blocks)) as u32))
    }

    #[inline]
    fn data_begin_for_page(&self, page: u64) -> Result<u64> {
        let (chunk, _) = self.split_page(page)?;
        if chunk == 0 {
            Ok(self.data_begin)
        } else {
            Ok(chunk_data_begin(
                self.chunk_meta_offset,
                self.chunk_meta_bytes,
                self.chunk_blocks,
                self.block_size,
                chunk as u32,
            ))
        }
    }

    #[inline]
    fn meta_region_begin(&self, chunk: usize, kind: u8) -> u64 {
        let meta = self.chunk_meta_at(chunk);
        match kind {
            META_KIND_SHARED_MAP => meta,
            META_KIND_SHARED_CRC => chunk_crc_begin(meta, self.chunk_blocks, self.block_size),
            _ => unreachable!("unknown shared metadata kind {kind}"),
        }
    }

    #[inline]
    fn sync_mount_gen(&self) {
        let gen = self.volume.mount_generation();
        if self.shared_mount_gen.load(Ordering::Acquire) != gen {
            let _guard = lock_unpoison(&self.shared_meta_fill_lock);
            if self.shared_mount_gen.load(Ordering::Acquire) != gen {
                self.shared_meta_cache.remove_volume(self.vol_id);
                self.shared_mount_gen.store(gen, Ordering::Release);
            }
        }
    }

    /// Must be called WITHOUT holding `ImageEntry::inner`.
    fn meta_get_u32(&self, chunk: usize, local: u32, kind: u8) -> io::Result<u32> {
        if local >= self.chunk_blocks {
            return Err(io::Error::from_raw_os_error(libc::EINVAL));
        }
        self.sync_mount_gen();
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

        let region_begin = self.meta_region_begin(chunk, kind);
        let max_bytes = self.shared_meta_cache.max_bytes();
        if max_bytes < block {
            let mut raw = [0u8; 4];
            volume_read(
                self.volume.as_ref(),
                region_begin + u64::from(local) * 4,
                &mut raw,
            )?;
            self.sync_mount_gen();
            let mut word = [0u32; 1];
            Image::decode_shared_meta_words(kind, &raw, &mut word);
            return Ok(word[0]);
        }

        let _guard = lock_unpoison(&self.shared_meta_fill_lock);
        let gen_before = self.volume.mount_generation();
        if self.shared_mount_gen.load(Ordering::Acquire) != gen_before {
            self.shared_meta_cache.remove_volume(self.vol_id);
            self.shared_mount_gen.store(gen_before, Ordering::Release);
        }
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
        volume_read(
            self.volume.as_ref(),
            region_begin + (start_entry as u64) * 4,
            &mut raw,
        )?;
        let gen_after = self.volume.mount_generation();
        if self.shared_mount_gen.load(Ordering::Acquire) != gen_after {
            self.shared_meta_cache.remove_volume(self.vol_id);
            self.shared_mount_gen.store(gen_after, Ordering::Release);
        }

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
                Image::decode_shared_meta_words(kind, page_raw, &mut words[..n]);
                if p == pi {
                    target_val = words[slot];
                }
                self.shared_meta_cache
                    .insert_page(page_key, words.into_boxed_slice());
            }
        }
        Ok(target_val)
    }

    fn map_get(&self, page: u64) -> Result<u32> {
        let (chunk, local) = self.split_page(page)?;
        self.meta_get_u32(chunk, local, META_KIND_SHARED_MAP)
            .map_err(|e| Error::from_io(&format!("read shared map {}", self.name), e))
    }

    fn crc_get(&self, page: u64) -> Result<u32> {
        let (chunk, local) = self.split_page(page)?;
        self.meta_get_u32(chunk, local, META_KIND_SHARED_CRC)
            .map_err(|e| Error::from_io(&format!("read shared CRC {}", self.name), e))
    }

    fn classify_map_entry(&self, sent: u32) -> Result<PageReadSource> {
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

    fn read_data(&self, first_page: u64, start_blk: u32, dst: &mut [u8]) -> Result<()> {
        let off = self.data_begin_for_page(first_page)?
            + (u64::from(start_blk) - 1) * u64::from(self.block_size);
        let bytes = dst.len() as u64;
        self.storage.shared.read.charge_request(1, bytes)?;
        if let Err(e) = volume_read(self.volume.as_ref(), off, dst) {
            let err = Error::from_io(&format!("pread shared {}", self.name), e);
            if err.is_throttle() {
                self.storage.shared.read.refund(1, bytes);
            }
            return Err(err);
        }
        self.sync_mount_gen();
        Ok(())
    }

    fn verify_page_crc(&self, page: u64, data: &[u8], policy: VerifyPolicy) -> Result<()> {
        if !self.data_verify || policy == VerifyPolicy::Off {
            return Ok(());
        }
        let expected = self.crc_get(page)?;
        verify_crc_value_with(
            &self.name,
            &self.fence_flags,
            page,
            data,
            expected,
            policy,
            "shared",
        )
    }

    fn read_alloc_page(&self, chunk: usize, local_page: usize) -> Result<Vec<u8>> {
        let bitmap_len = bitmap_bytes(self.nentries) as usize;
        let byte_start = local_page * (self.block_size as usize);
        let byte_end = ((local_page + 1) * (self.block_size as usize)).min(bitmap_len);
        if byte_start >= byte_end {
            return Ok(Vec::new());
        }
        let mut shared = vec![0u8; byte_end - byte_start];
        let off = chunk_alloc_bitmap_begin(
            self.chunk_meta_at(chunk),
            self.chunk_blocks,
            self.block_size,
        ) + (local_page as u64) * (self.block_size as u64);
        volume_read(self.volume.as_ref(), off, &mut shared).map_err(|e| {
            Error::from_io(&format!("read shared allocation bitmap {}", self.name), e)
        })?;
        self.sync_mount_gen();
        Ok(shared)
    }
}

impl Image {
    #[inline]
    fn data_write_fd(&self) -> RawFd {
        self.local_write_fd
            .as_ref()
            .map_or_else(|| self.local_fd.as_raw_fd(), AsRawFd::as_raw_fd)
    }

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
    fn chunk_data_begin(&self, chunk: usize) -> u64 {
        if chunk == 0 {
            self.data_begin
        } else {
            chunk_data_begin(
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
        Ok(self.chunk_data_begin(chunk))
    }

    fn record_prealloc_window(&mut self, chunk: usize, start_blk: u32, end_blk: u32) {
        if let Some(last) = self.prealloc_windows.last_mut() {
            if last.0 == chunk
                && start_blk <= last.2.saturating_add(1)
                && end_blk.saturating_add(1) >= last.1
            {
                last.1 = last.1.min(start_blk);
                last.2 = last.2.max(end_blk);
                return;
            }
        }
        self.prealloc_windows.push((chunk, start_blk, end_blk));
    }

    /// Adaptive wrapper over `plan_prealloc` used by live write/copyup paths.
    ///
    /// Delays preallocation until at least `PREALLOC_RAMP_START_BYTES`
    /// (`256 KiB`) of sequential blocks (tolerating small forward gaps up to
    /// `PREALLOC_SEQ_MAX_GAP_BLOCKS`) have been allocated in `chunk`, then
    /// steps from `PREALLOC_RAMP_INITIAL_WINDOW_BYTES` (`2 MiB`) straight to
    /// `max_window_bytes` once the run reaches `2 MiB`. Short-lived /
    /// small-write sandboxes therefore pay zero `fallocate` and zero
    /// close-time `PUNCH_HOLE` overhead while sustained sequential writes
    /// still converge quickly to the full window.
    fn plan_prealloc_for_alloc(
        &mut self,
        chunk: usize,
        blk: u32,
        max_window_bytes: u64,
    ) -> Option<PlannedPrealloc> {
        if max_window_bytes == 0
            || !self.writable
            || self.is_fenced()
            || chunk >= self.prealloc_end.len()
        {
            return None;
        }
        let prev = self.prealloc_seq_last[chunk];
        if prev != 0 && blk > prev && blk - prev <= PREALLOC_SEQ_MAX_GAP_BLOCKS {
            self.prealloc_seq_run[chunk] = self.prealloc_seq_run[chunk].saturating_add(1);
        } else {
            self.prealloc_seq_run[chunk] = 1;
        }
        self.prealloc_seq_last[chunk] = blk;

        let bs = u64::from(self.block_size);
        let threshold_bytes = PREALLOC_RAMP_START_BYTES.min(max_window_bytes);
        let run_bytes = u64::from(self.prealloc_seq_run[chunk]).saturating_mul(bs);
        if run_bytes < threshold_bytes {
            return None;
        }
        let eff_window = if run_bytes < PREALLOC_RAMP_INITIAL_WINDOW_BYTES {
            PREALLOC_RAMP_INITIAL_WINDOW_BYTES.min(max_window_bytes)
        } else {
            max_window_bytes
        };
        self.plan_prealloc(chunk, blk, eff_window)
    }

    /// Reserve a contiguous `fallocate(FALLOC_FL_KEEP_SIZE)` window starting at
    /// `blk` (1-based) when sequential allocation advances past this chunk's
    /// preallocated high-water mark.
    ///
    /// Capping the window at the end of `blk`'s allocation-bitmap page (e.g.,
    /// 128 MiB at 4 KiB blocks) guarantees every block in the window already
    /// has a resident bitmap page in memory, so `reclaim_unused_prealloc` can
    /// safely skip allocated blocks without loading extra metadata on close.
    fn plan_prealloc(
        &mut self,
        chunk: usize,
        blk: u32,
        window_bytes: u64,
    ) -> Option<PlannedPrealloc> {
        if window_bytes == 0
            || !self.writable
            || self.is_fenced()
            || chunk >= self.prealloc_end.len()
        {
            return None;
        }
        let bs = u64::from(self.block_size);
        let window_blks = u32::try_from(window_bytes / bs).unwrap_or(u32::MAX);
        if window_blks <= 1 || blk == 0 || blk > self.block_count || blk <= self.prealloc_end[chunk]
        {
            return None;
        }
        let bits_per_page = u64::from(self.block_size).saturating_mul(8);
        let local_page = alloc_page_for_block(blk, self.block_size) as u64;
        let page_last_blk = local_page
            .saturating_add(1)
            .saturating_mul(bits_per_page)
            .min(u64::from(self.block_count)) as u32;
        let max_end_blk = blk
            .saturating_sub(1)
            .saturating_add(window_blks)
            .min(page_last_blk)
            .min(self.block_count);
        if max_end_blk <= blk {
            return None;
        }
        // Stop before the first already-allocated bit inside this resident
        // bitmap page (e.g., shared-reserved blocks on a fragmented non-remap
        // overlay) so we never speculatively fallocate ranges that
        // `reclaim_unused_prealloc` would skip.
        let alloc_base = self.chunk_alloc_offset(chunk);
        let mut end_blk = max_end_blk;
        for cand in (blk + 1)..=max_end_blk {
            let bit = alloc_base * 8 + (cand - 1) as usize;
            if (self.alloc[bit / 8] & (1u8 << (bit % 8))) != 0 {
                end_blk = cand - 1;
                break;
            }
        }
        if end_blk <= blk {
            return None;
        }
        self.prealloc_end[chunk] = end_blk;
        self.record_prealloc_window(chunk, blk, end_blk);
        let off = self.chunk_data_begin(chunk) + u64::from(blk - 1) * bs;
        let len = u64::from(end_blk - blk + 1) * bs;
        Some(PlannedPrealloc {
            chunk,
            start_blk: blk,
            end_blk,
            off,
            len,
        })
    }

    /// Roll back planned preallocation windows whose `fallocate` syscall failed
    /// (for example due to transient `ENOSPC`), so subsequent allocations can
    /// retry preallocation and close-time reclamation skips unreserved ranges.
    fn rollback_prealloc_windows(&mut self, failed: &[PlannedPrealloc]) {
        if failed.is_empty() || self.prealloc_windows.is_empty() {
            return;
        }
        for f in failed {
            let mut updated = Vec::with_capacity(self.prealloc_windows.len());
            for &(chunk, start, end) in &self.prealloc_windows {
                if chunk != f.chunk || end < f.start_blk || start > f.end_blk {
                    updated.push((chunk, start, end));
                    continue;
                }
                if start < f.start_blk {
                    updated.push((chunk, start, f.start_blk - 1));
                }
                if end > f.end_blk {
                    updated.push((chunk, f.end_blk + 1, end));
                }
            }
            self.prealloc_windows = updated;
            if f.chunk < self.prealloc_end.len() {
                self.prealloc_end[f.chunk] = self
                    .prealloc_windows
                    .iter()
                    .filter(|&&(c, _, _)| c == f.chunk)
                    .map(|&(_, _, end)| end)
                    .max()
                    .unwrap_or(0);
                // Reset sequential ramp tracking so a transient ENOSPC/EDQUOT
                // backs off for at least another `PREALLOC_RAMP_START_BYTES`
                // instead of retrying `fallocate` on every 4 KiB allocation.
                self.prealloc_seq_last[f.chunk] = 0;
                self.prealloc_seq_run[f.chunk] = 0;
            }
        }
    }

    /// Punch out unallocated trailing extents inside previously preallocated
    /// windows. Inspects the resident allocation bitmap so blocks claimed by
    /// concurrent writes or shared copy-ups are never touched.
    ///
    /// Runs even after `CUBESTOR_SYNC_SYNCED` (live sync), because only
    /// unallocated blocks (`alloc` bit == 0) are punched; only fenced
    /// or non-writable images skip reclamation.
    pub(crate) fn reclaim_unused_prealloc(&mut self) {
        self.prealloc_epoch.fetch_add(1, Ordering::AcqRel);
        if !self.writable || self.is_fenced() || self.prealloc_windows.is_empty() {
            self.prealloc_windows.clear();
            self.prealloc_end.fill(0);
            self.prealloc_seq_last.fill(0);
            self.prealloc_seq_run.fill(0);
            return;
        }
        let windows = std::mem::take(&mut self.prealloc_windows);
        self.prealloc_end.fill(0);
        self.prealloc_seq_last.fill(0);
        self.prealloc_seq_run.fill(0);
        let fd = self.local_fd.as_raw_fd();
        let bs = u64::from(self.block_size);
        for (chunk, start_blk, end_blk) in windows {
            debug_assert!(
                chunk < self.chunk_count as usize && start_blk > 0 && start_blk <= end_blk
            );
            let end_blk = end_blk.min(self.block_count);
            let data_begin = self.chunk_data_begin(chunk);
            let alloc_base = self.chunk_alloc_offset(chunk);
            let mut run_start: Option<u32> = None;
            for blk in start_blk..=end_blk {
                let local_page = alloc_page_for_block(blk, self.block_size);
                debug_assert!(local_page < self.alloc_pages);
                let global_page = chunk * self.alloc_pages + local_page;
                let allocated = if !page_bit_test(&self.alloc_resident, global_page) {
                    // Defensive: never punch a block whose bitmap page is not resident.
                    true
                } else {
                    let bit = alloc_base * 8 + (blk - 1) as usize;
                    (self.alloc[bit / 8] & (1u8 << (bit % 8))) != 0
                };
                if !allocated {
                    if run_start.is_none() {
                        run_start = Some(blk);
                    }
                } else if let Some(s) = run_start.take() {
                    let off = data_begin + u64::from(s - 1) * bs;
                    let len = u64::from(blk - s) * bs;
                    punch_hole_best_effort(fd, off, len);
                }
            }
            if let Some(s) = run_start {
                let off = data_begin + u64::from(s - 1) * bs;
                let len = u64::from(end_blk - s + 1) * bs;
                punch_hole_best_effort(fd, off, len);
            }
        }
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
        verify_crc_value_with(
            &self.name,
            &self.fence_flags,
            page,
            data,
            expected,
            policy,
            source,
        )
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

    fn has_dirty_buffers(&self) -> bool {
        self.data_dirty
            || self.any_map_dirty
            || self.any_delta_dirty
            || self.any_crc_dirty
            || self.any_alloc_dirty
            || self.alloc_meta_dirty
            || self.flags_dirty
    }

    fn pending_device_write_stamp(&self) -> bool {
        self.dev_written
            && (self.reclaimable || self.stamped_dev_write_sec.load(Ordering::Acquire) == 0)
    }

    fn dirty(&self) -> bool {
        self.has_dirty_buffers() || self.pending_device_write_stamp()
    }

    /// Snapshot dirty tracking flags and clear them. The corresponding data
    /// and buffered metadata writes have already finished.
    fn extract_flush_plan(&mut self) -> Result<Option<FlushPlan>> {
        if !self.writable {
            return Ok(None);
        }
        if self.pending_device_write_stamp() {
            self.stamp_device_write_checked()?;
        }
        if !self.has_dirty_buffers() {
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
        Ok(Some(plan))
    }

    pub fn flush_locked(&mut self) -> Result<()> {
        if !self.writable {
            return Ok(());
        }
        let fd = self.local_fd.as_raw_fd();
        self.data_io.write_error.persist(&self.local_fd, &self.name);
        let generation = self.data_io.writebehind.snapshot_gen();
        let Some(plan) = self.extract_flush_plan()? else {
            return Ok(());
        };
        if let Err(err) = plan.execute(fd) {
            self.data_io
                .write_error
                .record(&self.local_fd, &self.name, &err);
            plan.restore(self);
            return Err(err);
        }
        self.data_io.writebehind.clear_if_unchanged(generation);
        Ok(())
    }

    fn read_alloc_pages(
        &mut self,
        fd: RawFd,
        chunk: usize,
        start: usize,
        end: usize,
    ) -> Result<()> {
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
        pread_full(fd, &mut self.alloc[byte_start..byte_end], off)
            .map_err(|e| Error::from_io(&format!("read allocation bitmap {}", self.name), e))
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

    /// Returns the first `(chunk, local_page)` allocation bitmap page that must
    /// be loaded from shared storage (non-remap mode) before `blk` in `chunk`
    /// can be ensured without holding `ImageEntry::inner` across shared I/O.
    fn next_unloaded_shared_alloc_page(&self, chunk: usize, blk: u32) -> Option<(usize, usize)> {
        if blk == 0 || self.block_remap || !self.has_shared() {
            return None;
        }
        let local_page = alloc_page_for_block(blk, self.block_size);
        let page = chunk * self.alloc_pages + local_page;
        if local_page >= self.alloc_pages || page_bit_test(&self.alloc_resident, page) {
            return None;
        }
        if (page as u32) < self.alloc_loaded {
            return Some((chunk, local_page));
        }
        for earlier in (self.alloc_loaded as usize)..=page {
            if !page_bit_test(&self.alloc_resident, earlier) {
                return Some((earlier / self.alloc_pages, earlier % self.alloc_pages));
            }
        }
        None
    }

    /// Merge one shared allocation bitmap page that was already fetched outside
    /// `ImageEntry::inner`, read its local counterpart, and mark it resident.
    fn apply_loaded_shared_alloc_page(
        &mut self,
        chunk: usize,
        local_page: usize,
        shared_bytes: &[u8],
    ) -> Result<()> {
        if local_page >= self.alloc_pages {
            return Ok(());
        }
        let page = chunk * self.alloc_pages + local_page;
        if page_bit_test(&self.alloc_resident, page) {
            return Ok(());
        }
        let fd = self.local_fd.as_raw_fd();
        self.read_alloc_pages(fd, chunk, local_page, local_page + 1)?;
        let base = self.chunk_alloc_offset(chunk);
        let byte_start = base + local_page * (self.block_size as usize);
        let byte_end = (base + (local_page + 1) * (self.block_size as usize))
            .min(base + bitmap_bytes(self.nentries) as usize);
        if byte_start < byte_end {
            let mut changed = false;
            for (dst, &src) in self.alloc[byte_start..byte_end]
                .iter_mut()
                .zip(shared_bytes.iter())
            {
                let merged = *dst | src;
                changed |= merged != *dst;
                *dst = merged;
            }
            if changed {
                self.alloc_dirty[page / 8] |= 1u8 << (page % 8);
                self.any_alloc_dirty = true;
                let off = chunk_alloc_bitmap_begin(
                    self.chunk_meta_at(chunk),
                    self.chunk_blocks,
                    self.block_size,
                ) + (byte_start - base) as u64;
                let bytes = self.alloc[byte_start..byte_end].to_vec();
                self.mirror_bytes(off, &bytes)?;
            }
        }
        page_bit_set(&mut self.alloc_resident, page);
        self.advance_alloc_loaded()?;
        Ok(())
    }

    fn ensure_alloc_blk(&mut self, chunk: usize, blk: u32) -> Result<()> {
        if blk == 0 {
            return Ok(());
        }
        let local_page = alloc_page_for_block(blk, self.block_size);
        let page = chunk * self.alloc_pages + local_page;
        if local_page >= self.alloc_pages {
            return Ok(());
        }
        if page_bit_test(&self.alloc_resident, page) {
            if (page as u32) >= self.alloc_loaded {
                self.advance_alloc_loaded()?;
            }
            return Ok(());
        }
        let fd = self.local_fd.as_raw_fd();
        if (page as u32) < self.alloc_loaded {
            self.read_alloc_pages(fd, chunk, local_page, local_page + 1)?;
            if !self.block_remap {
                self.merge_shared_alloc_pages(chunk, local_page, local_page + 1)?;
            }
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
            self.read_alloc_pages(fd, earlier_chunk, earlier_local, earlier_local + 1)?;
            if !self.block_remap {
                self.merge_shared_alloc_pages(earlier_chunk, earlier_local, earlier_local + 1)?;
            }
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
            let next_loaded = next as u32;
            self.mirror_u32(
                self.local_header_begin + CUBESTOR_LOCAL_OFF_ALLOC_LOADED as u64,
                next_loaded,
            )?;
            self.alloc_loaded = next_loaded;
            self.alloc_meta_dirty = true;
        }
        Ok(())
    }

    fn mark_allocated(&mut self, chunk: usize, blk: u32) -> Result<()> {
        let byte = self.chunk_alloc_offset(chunk) + (blk as usize - 1) / 8;
        let mask = 1u8 << ((blk - 1) % 8);
        let old = self.alloc[byte];
        if old & mask != 0 {
            return Ok(());
        }
        self.alloc[byte] = old | mask;
        // Until this succeeds the caller has no claim to release. This also
        // covers a deferred batch failing to flush its previous span.
        if let Err(err) = self.touch_alloc(chunk, blk) {
            self.alloc[byte] = old;
            return Err(err);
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
        if self.defer_alloc_mirror {
            let rel_byte = (blk as usize - 1) / 8;
            if let Some((cur_chunk, first, last)) = self.deferred_alloc_range {
                if cur_chunk == chunk
                    && rel_byte + 64 >= first
                    && rel_byte <= last.saturating_add(64)
                {
                    self.deferred_alloc_range =
                        Some((cur_chunk, first.min(rel_byte), last.max(rel_byte)));
                    return Ok(());
                }
                self.deferred_alloc_range = None;
                self.mirror_alloc_span(cur_chunk, first, last)?;
                self.deferred_alloc_range = Some((chunk, rel_byte, rel_byte));
                return Ok(());
            }
            self.deferred_alloc_range = Some((chunk, rel_byte, rel_byte));
            return Ok(());
        }
        self.mirror_alloc_blk(chunk, blk)
    }

    fn begin_alloc_mirror_batch(&mut self) {
        debug_assert!(!self.defer_alloc_mirror);
        self.defer_alloc_mirror = true;
        self.deferred_alloc_range = None;
    }

    fn finish_alloc_mirror_batch(&mut self) -> Result<()> {
        self.defer_alloc_mirror = false;
        if let Some((chunk, first, last)) = self.deferred_alloc_range.take() {
            self.mirror_alloc_span(chunk, first, last)?;
        }
        Ok(())
    }

    fn local_map_get<P: Into<u64>>(&self, page: P) -> Result<u32> {
        let page = page.into();
        let (chunk, local) = self.split_page(page)?;
        let off = chunk_map_begin(self.chunk_meta_at(chunk)) + u64::from(local) * 4;
        self.read_local_meta_u32(off)
            .map_err(|e| Error::from_io(&format!("read map {}", self.name), e))
    }

    fn local_map_set<P: Into<u64>>(&mut self, page: P, ent: u32) -> Result<()> {
        let page = page.into();
        let (chunk, local) = self.split_page(page)?;
        let off = chunk_map_begin(self.chunk_meta_at(chunk)) + u64::from(local) * 4;
        self.mirror_bytes(off, &ent.to_ne_bytes())
    }

    fn attach_local_meta(&mut self) -> Result<()> {
        let len = usize::try_from(self.data_begin)
            .map_err(|_| Error::einval(format!("{}: metadata region is too large", self.name)))?;
        self.meta = Some(LocalMeta::map(self.local_fd.as_raw_fd(), len)?);
        let extra = self.chunk_count.saturating_sub(1) as usize;
        self.chunk_metas = (0..extra).map(|_| OnceLock::new()).collect();
        Ok(())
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
                        LocalMeta::map_at(self.local_fd.as_raw_fd(), self.chunk_meta_at(chunk), len)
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
        pread_full(self.local_fd.as_raw_fd(), dst, off)
    }

    #[inline]
    fn read_local_meta_u32(&self, off: u64) -> io::Result<u32> {
        if let Some((meta, rel)) = self.chunk_meta_mapping(off) {
            if let Some(val) = meta.load_u32(rel) {
                return Ok(val);
            }
        }
        let mut raw = [0u8; 4];
        pread_full(self.local_fd.as_raw_fd(), &mut raw, off)?;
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
        pread_full(self.local_fd.as_raw_fd(), &mut raw, off)?;
        Ok(raw[0])
    }

    /// Use the buffered descriptor even for direct data I/O. A write fault
    /// on a sparse or reflinked MAP_SHARED page can kill the daemon with
    /// SIGBUS on ENOSPC. pwrite returns the error to the request instead.
    fn mirror_bytes(&self, off: u64, src: &[u8]) -> Result<()> {
        if !self.writable || src.is_empty() {
            return Ok(());
        }
        #[cfg(test)]
        {
            let queued = FAIL_MIRROR_QUEUE.with(|q| {
                let mut q = q.borrow_mut();
                let pos = q.iter().position(|&(at, _, _)| at == off)?;
                q.remove(pos)
            });
            if let Some((_, prefix, errno)) = queued {
                let prefix = prefix.min(src.len());
                if prefix > 0 {
                    pwrite_full(self.local_fd.as_raw_fd(), &src[..prefix], off).unwrap();
                }
                return Err(Error::new(errno, "injected metadata failure"));
            }
        }
        pwrite_full(self.local_fd.as_raw_fd(), src, off)
            .map_err(|e| Error::from_io(&format!("write metadata {}", self.name), e))
    }

    fn mirror_u32(&mut self, off: u64, value: u32) -> Result<()> {
        self.mirror_bytes(off, &value.to_ne_bytes())
    }

    fn mirror_u64(&mut self, off: u64, value: u64) -> Result<()> {
        self.mirror_bytes(off, &value.to_ne_bytes())
    }

    /// Header timestamps have second resolution. Only skip a write when the
    /// mapped header already contains this value, so a failed stamp is retried.
    fn stamp_local_time_at(&mut self, field: usize, now: u64) -> Result<()> {
        if now == 0 {
            return Ok(());
        }
        let off = self.local_header_begin as usize + field;
        if self.meta.as_ref().and_then(|m| m.load_u64(off)) == Some(now) {
            return Ok(());
        }
        self.mirror_u64(off as u64, now)?;
        self.flags_dirty = true;
        Ok(())
    }

    fn stamp_device_write_checked(&mut self) -> Result<()> {
        self.dev_written = true;
        let mut reclaim_err = None;
        if self.reclaimable {
            self.reclaimable = false;
            match self.mirror_local_flags() {
                Ok(()) => self.flags_dirty = true,
                Err(err) => {
                    self.reclaimable = true;
                    reclaim_err = Some(err);
                }
            }
        }
        let now = unix_time();
        if now == 0 {
            return match reclaim_err {
                Some(err) => Err(err),
                None => Ok(()),
            };
        }
        let dev_err = self
            .stamp_local_time_at(CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME, now)
            .err();
        let meta_err = self
            .stamp_local_time_at(CUBESTOR_LOCAL_OFF_META_WRITE_TIME, now)
            .err();
        if reclaim_err.is_none() && dev_err.is_none() && meta_err.is_none() {
            self.stamped_dev_write_sec.store(now, Ordering::Release);
        }
        if let Some(err) = reclaim_err.or(dev_err) {
            return Err(err);
        }
        Ok(())
    }

    fn stamp_device_write(&mut self) {
        let _ = self.stamp_device_write_checked();
    }

    fn stamp_copyup(&mut self) {
        let now = unix_time();
        if now == 0 {
            return;
        }
        let _ = self.stamp_local_time_at(CUBESTOR_LOCAL_OFF_COPYUP_TIME, now);
        let _ = self.stamp_local_time_at(CUBESTOR_LOCAL_OFF_META_WRITE_TIME, now);
    }

    fn delta_set_run(&mut self, chunk: usize, start_local: u32, count: usize) -> Result<()> {
        debug_assert!((1..=MAX_BATCH_PAGES).contains(&count));
        let meta_at = self.chunk_meta_at(chunk);
        let blk_bytes = self.block_size as usize;
        let first_local = start_local as usize;
        let last_local = first_local + count - 1;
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
            self.any_delta_dirty = true;
            self.mirror_bytes(delta_begin + first_rel_byte as u64, &delta_buf[..byte_span])?;
        }
        Ok(())
    }

    fn mirror_map_run(&mut self, first: u64, entries: &[u32]) -> Result<()> {
        let (chunk, local) = self.split_page(first)?;
        let off = chunk_map_begin(self.chunk_meta_at(chunk)) + u64::from(local) * 4;
        let mut raw = [0u8; MAX_BATCH_PAGES * 4];
        for (i, &ent) in entries.iter().enumerate() {
            self.mark_map(first + i as u64);
            raw[i * 4..i * 4 + 4].copy_from_slice(&ent.to_ne_bytes());
        }
        self.mirror_bytes(off, &raw[..entries.len() * 4])
    }

    // Existing mappings already expose the physical bytes. Make sync include
    // them before the first write, even if the write later fails part-way.
    fn prepare_overwrite_run(&mut self, first: u64, entries: &mut [u32]) -> Result<()> {
        if entries.len() == 1 {
            self.delta_set(first)?;
        } else {
            let (chunk, local) = self.split_page(first)?;
            self.delta_set_run(chunk, local, entries.len())?;
        }
        if entries.iter().any(|ent| ent & CUBESTOR_FROM_SHARED != 0) {
            for ent in entries.iter_mut() {
                *ent = cubestor_block(*ent);
            }
            self.mirror_map_run(first, entries)?;
        }
        Ok(())
    }

    #[inline]
    fn is_fenced(&self) -> bool {
        self.fence_flags.load(Ordering::Acquire) != 0
    }

    #[inline]
    fn is_meta_fenced(&self) -> bool {
        (self.fence_flags.load(Ordering::Acquire) & FENCE_META) != 0
    }

    #[inline]
    fn check_reads_allowed(&self) -> Result<()> {
        if self.is_meta_fenced() {
            return Err(Error::eio(format!(
                "{}: volume is metadata-fenced",
                self.name
            )));
        }
        Ok(())
    }

    fn fence_metadata_error(&self, page: u64, err: Error) {
        self.fence_flags
            .fetch_or(FENCE_META | FENCE_VERIFY, Ordering::AcqRel);
        observe::error(format_args!(
            "{}: cannot recover metadata on page {page}: {err}; volume fenced",
            self.name
        ));
    }

    // Data is already visible for an overwrite. Retry a failed CRC update,
    // but report the original error even when the retry repairs the slot.
    fn finish_overwrite_crc(&mut self, page: u64, data: Option<&[u8]>) -> Result<()> {
        if !self.data_verify {
            return Ok(());
        }
        let value = data.map_or_else(|| crc32c_zero_page(self.block_size), crc32c);
        if let Err(err) = self.crc_set_value(page, value) {
            if let Err(retry) = self.crc_set_value(page, value) {
                self.fence_metadata_error(page, retry);
            }
            return Err(err);
        }
        Ok(())
    }

    // An in-place overwrite or hole punch failed while touching an already-mapped
    // block whose contents may now be partially modified. Re-read the block and
    // reconcile its stored CRC so later verified reads do not see a stale CRC.
    fn reconcile_overwrite_crc(&mut self, page: u64, blk: u32, data_begin: u64) {
        debug_assert!(self.data_verify);
        let mut scratch = vec![0u8; self.block_size as usize];
        if let Err(err) = pread_block(
            self.local_fd.as_raw_fd(),
            data_begin,
            blk,
            self.block_size,
            &mut scratch,
        ) {
            self.fence_metadata_error(
                page,
                Error::from_io(&format!("re-read overwritten block {}", self.name), err),
            );
            return;
        }
        let actual = crc32c(&scratch);
        if self.crc_expected(page).ok() == Some(actual) {
            return;
        }
        if self.crc_set_value(page, actual).is_err() {
            if let Err(retry) = self.crc_set_value(page, actual) {
                self.fence_metadata_error(page, retry);
            }
        }
    }

    // Only ABSENT/ZERO entries come here, under the page stripes and image
    // write lock. A new mapping is the last step: sync must never see a
    // newly owned block without delta, or a reader see it without its CRC.
    fn publish_new_run(
        &mut self,
        start_page: u64,
        entries: &[u32],
        data: Option<&[u8]>,
    ) -> Result<()> {
        let (chunk, local) = self.split_page(start_page)?;
        let bs = self.block_size as usize;
        let mut old_map = [0u32; MAX_BATCH_PAGES];
        for (i, old) in old_map[..entries.len()].iter_mut().enumerate() {
            let page = start_page + i as u64;
            *old = self.local_map_get(page)?;
            if !matches!(*old, CUBESTOR_ABSENT | CUBESTOR_ZERO) {
                return Err(Error::eio(format!(
                    "{}: unexpected mapping on page {page}",
                    self.name
                )));
            }
        }
        let mut old_crc = [0u32; MAX_BATCH_PAGES];
        let mut staged = 0;
        let result = (|| {
            if self.data_verify {
                for (i, saved) in old_crc[..entries.len()].iter_mut().enumerate() {
                    let page = start_page + i as u64;
                    *saved = self.crc_expected(page)?;
                    staged += 1;
                    match data {
                        Some(buf) => self.crc_set_page(page, &buf[i * bs..(i + 1) * bs])?,
                        None => self.crc_set_zero_page(page)?,
                    }
                }
            }
            self.delta_set_run(chunk, local, entries.len())?;
            self.mirror_map_run(start_page, entries)
        })();
        if let Err(err) = result {
            // pwrite_full can fail after a short write. Keep complete entries,
            // repair a torn word, and restore CRCs for the unpublished suffix.
            for (i, &ent) in entries.iter().enumerate() {
                let page = start_page + i as u64;
                match self.local_map_get(page) {
                    Ok(current) if current == ent => continue,
                    Ok(current) if current == old_map[i] => {}
                    _ => {
                        if let Err(repair) = self.local_map_set(page, old_map[i]) {
                            self.fence_metadata_error(page, repair);
                            continue;
                        }
                    }
                }
                if i < staged && self.crc_expected(page).ok() != Some(old_crc[i]) {
                    if let Err(repair) = self.crc_set_value(page, old_crc[i]) {
                        self.fence_metadata_error(page, repair);
                    }
                }
            }
            return Err(err);
        }
        Ok(())
    }

    // Zero slots skip pages already mapped before this batch. Coalesce each
    // contiguous span of new mappings and the corresponding delta bytes.
    fn publish_pending(&mut self, first: u64, entries: &[u32], data: &[u8]) -> Result<()> {
        let bs = self.block_size as usize;
        let mut i = 0;
        while i < entries.len() {
            if entries[i] == 0 {
                i += 1;
                continue;
            }
            let start = i;
            while i < entries.len() && entries[i] != 0 {
                i += 1;
            }
            self.publish_new_run(
                first + start as u64,
                &entries[start..i],
                Some(&data[start * bs..i * bs]),
            )?;
        }
        Ok(())
    }

    fn release_unpublished(&mut self, first: u64, claims: &[(u32, bool)]) {
        for (i, &(blk, fresh)) in claims.iter().enumerate() {
            let page = first + i as u64;
            // Never recycle a block if publication succeeded or is uncertain.
            if fresh
                && matches!(
                    self.local_map_get(page),
                    Ok(CUBESTOR_ABSENT | CUBESTOR_ZERO)
                )
            {
                self.release_claim(page, blk, true);
            }
        }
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
        self.is_fenced()
            || self.readonly
            || (self.has_shared() && self.live_sync_state() != CUBESTOR_SYNC_UNSYNCED)
    }

    fn device_write_error(&self) -> Error {
        let flags = self.fence_flags.load(Ordering::Acquire);
        if (flags & FENCE_META) != 0 {
            return Error::eio(format!("{}: volume is metadata-fenced", self.name));
        }
        if (flags & FENCE_VERIFY) != 0 {
            return Error::eio(format!("{}: volume is verify-fenced", self.name));
        }
        if self.has_shared() {
            let state = self.live_sync_state();
            if state == CUBESTOR_SYNC_SYNCED {
                return Error::erofs(format!(
                    "{}: synced volume does not accept device writes",
                    self.name
                ));
            }
            if state != CUBESTOR_SYNC_UNSYNCED {
                return Error::erofs(format!(
                    "{}: sync state {} does not accept device writes",
                    self.name, state
                ));
            }
        }
        if self.readonly {
            return Error::erofs(format!(
                "{}: readonly volume does not accept device writes",
                self.name
            ));
        }
        Error::erofs(format!(
            "{}: sync state {} does not accept device writes",
            self.name,
            self.live_sync_state()
        ))
    }

    fn mirror_alloc_blk(&mut self, chunk: usize, blk: u32) -> Result<()> {
        if blk == 0 {
            return Ok(());
        }
        let rel_byte = (blk as usize - 1) / 8;
        self.mirror_alloc_span(chunk, rel_byte, rel_byte)
    }

    fn mirror_alloc_span(&mut self, chunk: usize, first_rel: usize, last_rel: usize) -> Result<()> {
        let base = self.chunk_alloc_offset(chunk);
        let start = base + first_rel;
        let end = (base + last_rel + 1).min(self.alloc.len());
        if start >= end {
            return Ok(());
        }
        let off = chunk_alloc_bitmap_begin(
            self.chunk_meta_at(chunk),
            self.chunk_blocks,
            self.block_size,
        ) + first_rel as u64;
        let len = end - start;
        if len <= 64 {
            let mut tmp = [0u8; 64];
            tmp[..len].copy_from_slice(&self.alloc[start..end]);
            self.mirror_bytes(off, &tmp[..len])
        } else {
            let tmp = self.alloc[start..end].to_vec();
            self.mirror_bytes(off, &tmp)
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

    #[inline]
    fn shared_reader(&self) -> Option<SharedReader> {
        SharedReader::from_image(self)
    }

    /// Non-blocking cache lookup safe while holding `ImageEntry::inner`.
    /// Never takes `shared_meta_fill_lock` or performs shared I/O.
    #[inline]
    fn try_cached_shared_meta_u32(&self, chunk: usize, local: u32, kind: u8) -> Option<u32> {
        let volume = self.shared.as_deref()?;
        if local >= self.chunk_blocks {
            return None;
        }
        if self.shared_mount_gen.load(Ordering::Acquire) != volume.mount_generation() {
            return None;
        }
        let entries_per_page = (self.block_size as usize) / 4;
        let key = SharedMetaKey {
            vol_id: self.vol_id,
            kind,
            chunk: chunk as u32,
            page: ((local as usize) / entries_per_page) as u32,
        };
        self.shared_meta_cache
            .get_word(key, (local as usize) % entries_per_page)
    }

    fn classify_shared_map_entry(&self, sent: u32) -> Result<PageReadSource> {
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

    /// Like `find_free`, but returns `NeedSharedAlloc` instead of performing
    /// shared I/O while `ImageEntry::inner` is write-locked.
    fn try_find_free_loaded(&mut self, chunk: usize) -> Result<AllocClaim> {
        let n = self.block_count;
        if n == 0 {
            return Ok(AllocClaim::Exhausted);
        }
        let bits_per_page = self.block_size.saturating_mul(8);
        if bits_per_page == 0 {
            return Ok(AllocClaim::Exhausted);
        }
        let mut checked = 0u64;
        let mut at_page_start = self.alloc_cursor[chunk] % n % bits_per_page == 0;
        while checked < u64::from(n) {
            let bit = self.alloc_cursor[chunk] % n;
            let local_page = (u64::from(bit) / u64::from(bits_per_page)) as usize;
            let page = chunk * self.alloc_pages + local_page;
            let page_first = (local_page as u32).saturating_mul(bits_per_page);
            let page_end = page_first.saturating_add(bits_per_page).min(n);
            if page_end <= bit {
                return Ok(AllocClaim::Exhausted);
            }
            if page_bit_test(&self.alloc_page_full, page) {
                checked = checked.saturating_add(u64::from(page_end - bit));
                self.alloc_cursor[chunk] = page_end % n;
                at_page_start = true;
                continue;
            }
            if let Some((need_c, need_lp)) = self.next_unloaded_shared_alloc_page(chunk, bit + 1) {
                return Ok(AllocClaim::NeedSharedAlloc(need_c, need_lp));
            }
            self.ensure_alloc_blk(chunk, bit + 1)?;
            let start = if at_page_start { page_first } else { bit };
            let base = self.chunk_alloc_offset(chunk);
            let bitmap_len = bitmap_bytes(self.nentries) as usize;
            let found = first_free_bit(&self.alloc[base..base + bitmap_len], start, page_end);
            if let Some(found_bit) = found {
                let blk = found_bit + 1;
                self.mark_allocated(chunk, blk)?;
                self.alloc_cursor[chunk] = blk % n;
                return Ok(AllocClaim::Claimed(blk, true));
            }
            checked = checked.saturating_add(u64::from(page_end - start));
            if start == page_first {
                page_bit_set(&mut self.alloc_page_full, page);
            }
            self.alloc_cursor[chunk] = page_end % n;
            at_page_start = true;
        }
        Ok(AllocClaim::Exhausted)
    }

    /// Like `try_block_for_unmapped`, using a shared map entry pre-fetched
    /// outside `ImageEntry::inner` and never calling `volume_read` under lock.
    fn try_block_for_unmapped_loaded(
        &mut self,
        page: u64,
        prefetched_shared_ent: Option<u32>,
    ) -> Result<AllocClaim> {
        let (chunk, _) = self.split_page(page)?;
        let ent = self.local_map_get(page)?;
        if !self.block_remap && !self.full && self.has_shared() {
            if let Some(sent) = prefetched_shared_ent {
                if cubestor_is_block(sent) {
                    let blk = cubestor_block(sent);
                    if blk == 0 || blk > self.block_count {
                        return Err(Error::eio(format!(
                            "{}: shared map entry {blk} is out of range",
                            self.name
                        )));
                    }
                    if ent == CUBESTOR_ABSENT {
                        if let Some((need_c, need_lp)) =
                            self.next_unloaded_shared_alloc_page(chunk, blk)
                        {
                            return Ok(AllocClaim::NeedSharedAlloc(need_c, need_lp));
                        }
                        self.ensure_alloc_blk(chunk, blk)?;
                        self.mark_allocated(chunk, blk)?;
                        return Ok(AllocClaim::Claimed(blk, false));
                    }
                }
            }
        }
        self.try_find_free_loaded(chunk)
    }

    fn mirror_local_flags(&mut self) -> Result<()> {
        let _guard = lock_unpoison(&self.data_io.write_error.persisted);
        let _lock = super::LocalFlagsLock::acquire(&self.local_fd, self.local_header_begin)?;
        let off = self.local_header_begin as usize + CUBESTOR_LOCAL_OFF_FLAGS;
        let mut raw = [0; 8];
        pread_full(self.local_fd.as_raw_fd(), &mut raw, off as u64)
            .map_err(|e| Error::from_io(&format!("read flags {}", self.name), e))?;
        let prev_flags = u64::from_ne_bytes(raw);
        let mut flags = prev_flags & !CUBESTOR_LOCAL_FLAG_MASK;
        if self.data_io.write_error.active() {
            flags |= CUBESTOR_L_F_WRITE_ERROR_SEEN;
        }
        if self.follow {
            flags |= CUBESTOR_L_F_FOLLOW;
        }
        if self.delta {
            flags |= CUBESTOR_L_F_DELTA;
        }
        if self.reclaimable
            || (self.live_sync_state() == CUBESTOR_SYNC_SYNCED
                && (prev_flags & CUBESTOR_L_F_RECLAIMABLE) != 0)
        {
            flags |= CUBESTOR_L_F_RECLAIMABLE;
        }
        if self.readonly
            || (self.live_sync_state() == CUBESTOR_SYNC_SYNCED
                && (prev_flags & CUBESTOR_L_F_READONLY) != 0)
        {
            flags |= CUBESTOR_L_F_READONLY;
        }
        self.mirror_bytes(off as u64, &flags.to_ne_bytes())
    }

    fn mirror_global_flags(&mut self) -> Result<()> {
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

    #[inline]
    fn snapshot_local_read(
        &self,
        first_page: u64,
        count: u32,
        policy: VerifyPolicy,
    ) -> Result<LocalReadSnapshot> {
        let data_begin = self.data_begin_for_page(first_page)?;
        let expected_crcs = if self.data_verify && policy != VerifyPolicy::Off {
            let expected = if count == 1 {
                ExpectedCrcs::Single(self.crc_expected(first_page)?)
            } else {
                let mut crcs = Vec::with_capacity(count as usize);
                for i in 0..count {
                    crcs.push(self.crc_expected(first_page + u64::from(i))?);
                }
                ExpectedCrcs::Many(crcs)
            };
            Some(expected)
        } else {
            None
        };
        Ok(LocalReadSnapshot {
            local_fd: self.local_fd.as_raw_fd(),
            data_begin,
            block_size: self.block_size,
            data_verify: self.data_verify,
            expected_crcs,
        })
    }

    #[inline]
    fn snapshot_base_read(&self, count: u32) -> BaseReadSnapshot {
        if !self.base_alive.load(Ordering::Acquire) {
            return BaseReadSnapshot {
                base: None,
                check_nlink: false,
            };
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
            return BaseReadSnapshot {
                base: None,
                check_nlink: false,
            };
        };
        BaseReadSnapshot {
            base: Some(base),
            check_nlink,
        }
    }

    #[inline]
    fn resolve_read_source_cached(
        &self,
        page: u64,
        follow_enabled: bool,
    ) -> Result<Option<PageReadSource>> {
        let ent = self.local_map_get(page)?;
        if ent == CUBESTOR_ZERO {
            return Ok(Some(PageReadSource::Zero));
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
                return Ok(Some(PageReadSource::BaseOrLocal(blk)));
            }
            return Ok(Some(PageReadSource::Local(blk)));
        }
        if ent != CUBESTOR_ABSENT {
            return Err(Error::eio(format!(
                "{}: invalid map entry {ent}",
                self.name
            )));
        }
        if self.full || !self.has_shared() {
            return Ok(Some(PageReadSource::Zero));
        }
        let (chunk, local) = self.split_page(page)?;
        let Some(sent) = self.try_cached_shared_meta_u32(chunk, local, META_KIND_SHARED_MAP) else {
            return Ok(None);
        };
        Ok(Some(self.classify_shared_map_entry(sent)?))
    }
}

enum AllocClaim {
    Claimed(u32, bool),
    Exhausted,
    NeedSharedAlloc(usize, usize),
}

/// Shared head/tail boundary computation and unlocked shared-baseline prefetch
/// for unaligned `pwrite_inner` and `write_zeroes_inner`.
struct UnalignedEdges {
    block_size: u32,
    blk: usize,
    chunk_blocks: u32,
    head_off: usize,
    has_head: bool,
    head_page: u64,
    tail_page: u64,
    head_sr: Option<SharedReader>,
    tail_sr: Option<SharedReader>,
    head_buf: Option<Vec<u8>>,
    tail_buf: Option<Vec<u8>>,
    head_prefetched: bool,
    tail_prefetched: bool,
}

impl UnalignedEdges {
    fn prepare(img: &Image, offset: u64, rem: usize, prefetch_shared: bool) -> Result<Self> {
        let block_size = img.block_size;
        let blk = block_size as usize;
        let chunk_blocks = img.chunk_blocks.max(1);
        let head_off = (offset % u64::from(block_size)) as usize;
        let has_head = rem > 0 && (head_off != 0 || rem < blk);
        let head_page = offset / u64::from(block_size);
        let end_off = offset + rem as u64;
        let tail_rem = (end_off % u64::from(block_size)) as usize;
        let tail_page = end_off / u64::from(block_size);
        let has_tail = rem > 0 && tail_rem > 0 && (!has_head || tail_page != head_page);
        let needs_shared = prefetch_shared && !img.full && img.has_shared();
        let head_sr =
            if has_head && needs_shared && img.local_map_get(head_page)? == CUBESTOR_ABSENT {
                img.shared_reader()
            } else {
                None
            };
        let tail_sr =
            if has_tail && needs_shared && img.local_map_get(tail_page)? == CUBESTOR_ABSENT {
                img.shared_reader()
            } else {
                None
            };
        Ok(Self {
            block_size,
            blk,
            chunk_blocks,
            head_off,
            has_head,
            head_page,
            tail_page,
            head_sr,
            tail_sr,
            head_buf: None,
            tail_buf: None,
            head_prefetched: false,
            tail_prefetched: false,
        })
    }

    /// Prefetch any absent shared baseline pages before mutating local state
    /// or entering `NoDeferGuard`, so a shared outage defers cleanly without
    /// partial local writes or holding `page_locks`.
    fn prefetch(&mut self, verify_policy: VerifyPolicy) -> Result<()> {
        if let Some(sr) = self.head_sr.take() {
            let scratch = self.head_buf.get_or_insert_with(|| vec![0u8; self.blk]);
            ExportSession::read_shared_baseline_into(&sr, self.head_page, scratch, verify_policy)?;
            self.head_prefetched = true;
        }
        if let Some(sr) = self.tail_sr.take() {
            let scratch = self.tail_buf.get_or_insert_with(|| vec![0u8; self.blk]);
            ExportSession::read_shared_baseline_into(&sr, self.tail_page, scratch, verify_policy)?;
            self.tail_prefetched = true;
        }
        Ok(())
    }

    fn head_scratch(&mut self) -> (&mut [u8], bool) {
        let blk = self.blk;
        let scratch = self.head_buf.get_or_insert_with(|| vec![0u8; blk]);
        (scratch.as_mut_slice(), self.head_prefetched)
    }

    fn tail_scratch(&mut self) -> (&mut [u8], bool) {
        let blk = self.blk;
        let prefetched = self.tail_prefetched;
        let scratch = if self.tail_buf.is_some() {
            self.tail_buf.as_deref_mut().unwrap()
        } else if self.head_buf.is_some() {
            self.head_buf.as_deref_mut().unwrap()
        } else {
            self.tail_buf.insert(vec![0u8; blk]).as_mut_slice()
        };
        (scratch, prefetched)
    }
}

enum ExpectedCrcs {
    Single(u32),
    Many(Vec<u32>),
}

impl ExpectedCrcs {
    #[inline]
    fn get(&self, idx: usize) -> u32 {
        match self {
            Self::Single(v) => *v,
            Self::Many(v) => v[idx],
        }
    }
}

struct LocalReadSnapshot {
    local_fd: RawFd,
    data_begin: u64,
    block_size: u32,
    data_verify: bool,
    expected_crcs: Option<ExpectedCrcs>,
}

struct BaseReadSnapshot {
    base: Option<Arc<BaseImage>>,
    check_nlink: bool,
}

impl ExportSession {
    fn deactivate_base(&self, base: &Arc<BaseImage>) {
        // Caller holds any active `page_guards` and does not hold `inner`,
        // preserving the `page_locks -> inner -> base` lock order.
        let img = read_unpoison(&self.img.inner);
        let mut guard = write_unpoison(&img.base);
        if guard.as_ref().is_some_and(|cur| Arc::ptr_eq(cur, base)) {
            img.base_alive.store(false, Ordering::Release);
            *guard = None;
        }
    }

    #[inline]
    fn verify_local_snapshot(
        &self,
        snap: &LocalReadSnapshot,
        first_page: u64,
        count: u32,
        dst: &[u8],
        policy: VerifyPolicy,
        source: &str,
    ) -> Result<()> {
        if let Some(expected_crcs) = &snap.expected_crcs {
            let blk = snap.block_size as usize;
            for i in 0..count {
                let start = i as usize * blk;
                verify_crc_value_with(
                    &self.img.name,
                    &self.img.fence_flags,
                    first_page + u64::from(i),
                    &dst[start..start + blk],
                    expected_crcs.get(i as usize),
                    policy,
                    source,
                )?;
            }
        }
        Ok(())
    }

    #[inline]
    fn read_local_unlocked(
        &self,
        snap: &LocalReadSnapshot,
        first_page: u64,
        start_blk: u32,
        count: u32,
        dst: &mut [u8],
        policy: VerifyPolicy,
    ) -> Result<()> {
        let bytes = u64::from(count) * u64::from(snap.block_size);
        self.img.storage.local.read.charge_request(1, bytes)?;
        let res = if count == 1 {
            pread_block(
                snap.local_fd,
                snap.data_begin,
                start_blk,
                snap.block_size,
                dst,
            )
        } else {
            pread_blocks(
                snap.local_fd,
                snap.data_begin,
                start_blk,
                count,
                snap.block_size,
                dst,
            )
        };
        res.map_err(|e| Error::from_io(&format!("pread {}", self.img.name), e))?;
        self.verify_local_snapshot(snap, first_page, count, dst, policy, "local")
    }

    #[allow(clippy::too_many_arguments)]
    #[inline]
    fn try_read_base_unlocked(
        &self,
        base_snap: BaseReadSnapshot,
        start_page: u64,
        expected_start_blk: u32,
        count: u32,
        block_size: u32,
        data_verify: bool,
        dst: &mut [u8],
        policy: VerifyPolicy,
    ) -> Result<bool> {
        let Some(base) = base_snap.base else {
            return Ok(false);
        };
        let start_local = start_page % u64::from(base.chunk_blocks);
        if start_local + u64::from(count) > u64::from(base.chunk_blocks) {
            return Ok(false);
        }
        if base_snap.check_nlink {
            let alive = matches!(fstat_fd(base.fd.as_raw_fd()), Ok(st) if st.st_nlink > 0);
            if !alive {
                self.deactivate_base(&base);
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
        let bytes = u64::from(count) * u64::from(block_size);
        let chunk = (start_page / u64::from(base.chunk_blocks)) as u32;
        let begin = chunk_data_begin(
            base.chunk_meta_offset,
            base.chunk_meta_bytes,
            base.chunk_blocks,
            block_size,
            chunk,
        );
        self.img.storage.local.read.charge_request(1, bytes)?;
        let res = if count == 1 {
            pread_block(
                base.fd.as_raw_fd(),
                begin,
                expected_start_blk,
                block_size,
                dst,
            )
        } else {
            pread_blocks(
                base.fd.as_raw_fd(),
                begin,
                expected_start_blk,
                count,
                block_size,
                dst,
            )
        };
        if res.is_ok() {
            if !data_verify && base.data_verify && policy != VerifyPolicy::Off {
                let blk = block_size as usize;
                for i in 0..count {
                    let page = start_page + u64::from(i);
                    let c = (page / u64::from(base.chunk_blocks)) as usize;
                    let local = (page % u64::from(base.chunk_blocks)) as u32;
                    let Ok(expected) = base.crc_get(c, local) else {
                        return Ok(false);
                    };
                    let start = i as usize * blk;
                    verify_crc_value_with(
                        &self.img.name,
                        &self.img.fence_flags,
                        page,
                        &dst[start..start + blk],
                        expected,
                        policy,
                        "parent",
                    )?;
                }
            }
            return Ok(true);
        }
        self.img.storage.local.read.refund(1, bytes);
        Ok(false)
    }

    #[allow(clippy::too_many_arguments)]
    #[inline]
    fn read_base_or_local_unlocked(
        &self,
        snap: &LocalReadSnapshot,
        base_snap: BaseReadSnapshot,
        first_page: u64,
        start_blk: u32,
        count: u32,
        dst: &mut [u8],
        policy: VerifyPolicy,
    ) -> Result<()> {
        let from_parent = self.try_read_base_unlocked(
            base_snap,
            first_page,
            start_blk,
            count,
            snap.block_size,
            snap.data_verify,
            dst,
            policy,
        )?;
        if from_parent {
            self.verify_local_snapshot(snap, first_page, count, dst, policy, "parent")
        } else {
            self.read_local_unlocked(snap, first_page, start_blk, count, dst, policy)
        }
    }

    /// Resolve `page` without ever holding `ImageEntry::inner` across shared I/O.
    fn resolve_read_source_unlocked<'a>(
        &'a self,
        mut img: RwLockReadGuard<'a, Image>,
        mut page_guards: Option<(
            &mut PageGuards<RwLockReadGuard<'a, ()>>,
            u64,
            u64,
            VerifyPolicy,
        )>,
        page: u64,
        follow_enabled: bool,
    ) -> Result<(RwLockReadGuard<'a, Image>, PageReadSource)> {
        loop {
            if let Some(src) = img.resolve_read_source_cached(page, follow_enabled)? {
                return Ok((img, src));
            }
            let sr = img
                .shared_reader()
                .expect("shared reader required on cache miss");
            drop(img);
            if let Some((guards, ..)) = page_guards.as_mut() {
                **guards = PageGuards::None;
            }
            let sent = sr.map_get(page)?;
            if let Some((guards, reacquire_off, lock_end, policy)) = page_guards.as_mut() {
                if *reacquire_off < *lock_end {
                    **guards = self.lock_read_pages(
                        *reacquire_off,
                        (*lock_end - *reacquire_off) as usize,
                        *policy,
                    );
                }
            }
            img = read_unpoison(&self.img.inner);
            img.check_reads_allowed()?;
            // Re-check local mapping after reacquiring the lock in case a
            // concurrent writer published a local block while unlocked.
            let ent = img.local_map_get(page)?;
            if ent == CUBESTOR_ABSENT && !img.full && img.has_shared() {
                return Ok((img, sr.classify_map_entry(sent)?));
            }
        }
    }

    /// Read one logical page without copying it into local cache, releasing
    /// `ImageEntry::inner` before any local, parent, or shared rate-limiting,
    /// data I/O, or CRC verification (and releasing caller-supplied
    /// `page_guards` before shared I/O).
    /// Returns `true` when the page came from a shared data block.
    fn read_single_page<'a>(
        &'a self,
        page: u64,
        buf: &mut [u8],
        follow_enabled: bool,
        policy: VerifyPolicy,
        mut page_guards: Option<(&mut PageGuards<RwLockReadGuard<'a, ()>>, u64, VerifyPolicy)>,
    ) -> Result<bool> {
        let img = read_unpoison(&self.img.inner);
        img.check_reads_allowed()?;
        let blk = img.block_size as usize;
        let page_off = page * blk as u64;
        let (img, src) = self.resolve_read_source_unlocked(
            img,
            page_guards
                .as_mut()
                .map(|(g, lock_end, pol)| (&mut **g, page_off, *lock_end, *pol)),
            page,
            follow_enabled,
        )?;
        match src {
            PageReadSource::Zero => {
                buf[..blk].fill(0);
                img.verify_logical_page(page, &buf[..blk], policy)?;
                Ok(false)
            }
            PageReadSource::Local(b) => {
                let snap = img.snapshot_local_read(page, 1, policy)?;
                drop(img);
                self.read_local_unlocked(&snap, page, b, 1, &mut buf[..blk], policy)?;
                Ok(false)
            }
            PageReadSource::BaseOrLocal(b) => {
                let snap = img.snapshot_local_read(page, 1, policy)?;
                let base_snap = img.snapshot_base_read(1);
                drop(img);
                self.read_base_or_local_unlocked(
                    &snap,
                    base_snap,
                    page,
                    b,
                    1,
                    &mut buf[..blk],
                    policy,
                )?;
                Ok(false)
            }
            PageReadSource::SharedZero => {
                let sr = img.shared_reader();
                drop(img);
                if let Some((guards, ..)) = page_guards.as_mut() {
                    **guards = PageGuards::None;
                }
                buf[..blk].fill(0);
                if let Some(sr) = sr {
                    sr.verify_page_crc(page, &buf[..blk], policy)?;
                }
                if let Some((guards, lock_end, pol)) = page_guards.as_mut() {
                    let next_off = (page + 1) * blk as u64;
                    if next_off < *lock_end {
                        **guards =
                            self.lock_read_pages(next_off, (*lock_end - next_off) as usize, *pol);
                    }
                }
                Ok(false)
            }
            PageReadSource::Shared(sblk) => {
                let sr = img
                    .shared_reader()
                    .expect("PageReadSource::Shared requires SharedReader");
                drop(img);
                if let Some((guards, ..)) = page_guards.as_mut() {
                    **guards = PageGuards::None;
                }
                sr.read_data(page, sblk, &mut buf[..blk])?;
                sr.verify_page_crc(page, &buf[..blk], policy)?;
                if let Some((guards, lock_end, pol)) = page_guards.as_mut() {
                    let next_off = (page + 1) * blk as u64;
                    if next_off < *lock_end {
                        **guards =
                            self.lock_read_pages(next_off, (*lock_end - next_off) as usize, *pol);
                    }
                }
                Ok(true)
            }
        }
    }

    /// Reads an integral number of aligned pages starting at `start_page`, coalescing
    /// contiguous physical blocks per backing store into single `pread` syscalls.
    #[allow(clippy::too_many_arguments)]
    fn read_aligned_pages<'a>(
        &'a self,
        img: RwLockReadGuard<'a, Image>,
        page_guards: &mut PageGuards<RwLockReadGuard<'a, ()>>,
        lock_end: u64,
        start_page: u64,
        buf: &mut [u8],
        policy: VerifyPolicy,
        mut shared_pages: Option<&mut Vec<u64>>,
    ) -> Result<()> {
        let follow_enabled = self.state.follow_enabled;
        let blk = img.block_size as usize;
        debug_assert_eq!(buf.len() % blk, 0);
        let total_pages = (buf.len() / blk) as u64;
        let mut idx = 0u64;
        let mut pending: Option<PageReadSource> = None;
        let mut img = Some(img);

        while idx < total_pages {
            let mut guard = match img.take() {
                Some(g) => g,
                None => {
                    let g = read_unpoison(&self.img.inner);
                    g.check_reads_allowed()?;
                    // A concurrent local write may have changed the next run's mapping.
                    pending = None;
                    g
                }
            };
            let first_page = start_page + idx;
            let src = match pending.take() {
                Some(s) => s,
                None => {
                    let (reacquired, s) = self.resolve_read_source_unlocked(
                        guard,
                        Some((page_guards, first_page * blk as u64, lock_end, policy)),
                        first_page,
                        follow_enabled,
                    )?;
                    guard = reacquired;
                    s
                }
            };
            let mut run = 1u64;
            while idx + run < total_pages {
                if (first_page + run) / u64::from(guard.chunk_blocks)
                    != first_page / u64::from(guard.chunk_blocks)
                {
                    break;
                }
                let Some(next_src) =
                    guard.resolve_read_source_cached(first_page + run, follow_enabled)?
                else {
                    // Cache miss on the next page's shared map: finish the current
                    // run first and resolve that page unlocked on the next iteration.
                    break;
                };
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
            match src {
                PageReadSource::Zero => {
                    dst.fill(0);
                    for i in 0..run {
                        let start = i as usize * blk;
                        guard.verify_logical_page(
                            first_page + i,
                            &dst[start..start + blk],
                            policy,
                        )?;
                    }
                    img = Some(guard);
                }
                PageReadSource::SharedZero => {
                    dst.fill(0);
                    if guard.data_verify && policy != VerifyPolicy::Off {
                        let mut all_cached = true;
                        for i in 0..run {
                            let (c, l) = guard.split_page(first_page + i)?;
                            if let Some(expected) =
                                guard.try_cached_shared_meta_u32(c, l, META_KIND_SHARED_CRC)
                            {
                                let start = i as usize * blk;
                                guard.verify_crc_value(
                                    first_page + i,
                                    &dst[start..start + blk],
                                    expected,
                                    policy,
                                    "shared",
                                )?;
                            } else {
                                all_cached = false;
                                break;
                            }
                        }
                        if all_cached {
                            img = Some(guard);
                        } else {
                            let sr = guard
                                .shared_reader()
                                .expect("PageReadSource::SharedZero requires SharedReader");
                            drop(guard);
                            *page_guards = PageGuards::None;
                            for i in 0..run {
                                let start = i as usize * blk;
                                sr.verify_page_crc(
                                    first_page + i,
                                    &dst[start..start + blk],
                                    policy,
                                )?;
                            }
                            let next_off = (first_page + run) * blk as u64;
                            if next_off < lock_end {
                                *page_guards = self.lock_read_pages(
                                    next_off,
                                    (lock_end - next_off) as usize,
                                    policy,
                                );
                            }
                        }
                    } else {
                        img = Some(guard);
                    }
                }
                PageReadSource::Local(start_blk) => {
                    let snap = guard.snapshot_local_read(first_page, run as u32, policy)?;
                    drop(guard);
                    self.read_local_unlocked(
                        &snap, first_page, start_blk, run as u32, dst, policy,
                    )?;
                }
                PageReadSource::BaseOrLocal(start_blk) => {
                    let snap = guard.snapshot_local_read(first_page, run as u32, policy)?;
                    let base_snap = guard.snapshot_base_read(run as u32);
                    drop(guard);
                    self.read_base_or_local_unlocked(
                        &snap, base_snap, first_page, start_blk, run as u32, dst, policy,
                    )?;
                }
                PageReadSource::Shared(start_blk) => {
                    let sr = guard
                        .shared_reader()
                        .expect("PageReadSource::Shared requires SharedReader");
                    // Release both locks across shared throttling, data read,
                    // and shared CRC fetch/verification.
                    drop(guard);
                    *page_guards = PageGuards::None;
                    sr.read_data(first_page, start_blk, dst)?;
                    for i in 0..run {
                        let start = i as usize * blk;
                        sr.verify_page_crc(first_page + i, &dst[start..start + blk], policy)?;
                    }
                    let next_off = (first_page + run) * blk as u64;
                    if next_off < lock_end {
                        *page_guards =
                            self.lock_read_pages(next_off, (lock_end - next_off) as usize, policy);
                    }
                    if let Some(pages) = shared_pages.as_deref_mut() {
                        for i in 0..run {
                            pages.push(first_page + i);
                        }
                    }
                }
            }
            idx += run;
        }
        Ok(())
    }

    fn preload_shared_alloc_page(&self, chunk: usize, local_page: usize) -> Result<()> {
        let sr = {
            let img = read_unpoison(&self.img.inner);
            img.shared_reader()
        };
        let Some(sr) = sr else {
            return Ok(());
        };
        let shared_bytes = sr.read_alloc_page(chunk, local_page)?;
        let mut img = write_unpoison(&self.img.inner);
        if !img.block_remap && img.has_shared() {
            img.apply_loaded_shared_alloc_page(chunk, local_page, &shared_bytes)?;
        }
        Ok(())
    }

    fn preload_shared_alloc_up_to(&self, chunk: usize, blk: u32) -> Result<()> {
        if blk == 0 {
            return Ok(());
        }
        loop {
            let next = {
                let img = read_unpoison(&self.img.inner);
                img.next_unloaded_shared_alloc_page(chunk, blk)
            };
            let Some((c, lp)) = next else {
                return Ok(());
            };
            self.preload_shared_alloc_page(c, lp)?;
        }
    }

    /// Pre-fetch shared map words (and corresponding shared allocation bitmap
    /// pages) for `CUBESTOR_ABSENT` pages in a non-remap overlay batch without
    /// holding `ImageEntry::inner` across shared I/O.
    fn fetch_shared_maps_for_batch(
        &self,
        start_page: u64,
        count: usize,
    ) -> Result<[Option<u32>; MAX_BATCH_PAGES]> {
        let mut maps = [None; MAX_BATCH_PAGES];
        let mut missing = [false; MAX_BATCH_PAGES];
        let mut any_missing = false;
        let mut reuse_blks: Vec<(usize, u32)> = Vec::new();
        let (sr, shared_block_count) = {
            let img = read_unpoison(&self.img.inner);
            if img.block_remap || img.full || !img.has_shared() {
                return Ok(maps);
            }
            for i in 0..count {
                let page = start_page + i as u64;
                if img.local_map_get(page)? != CUBESTOR_ABSENT {
                    continue;
                }
                let (chunk, local) = img.split_page(page)?;
                if let Some(sent) =
                    img.try_cached_shared_meta_u32(chunk, local, META_KIND_SHARED_MAP)
                {
                    maps[i] = Some(sent);
                    if cubestor_is_block(sent) {
                        reuse_blks.push((chunk, cubestor_block(sent)));
                    }
                } else {
                    missing[i] = true;
                    any_missing = true;
                }
            }
            (
                if any_missing {
                    img.shared_reader()
                } else {
                    None
                },
                img.shared_block_count,
            )
        };
        if let Some(sr) = sr {
            for i in 0..count {
                if !missing[i] {
                    continue;
                }
                let page = start_page + i as u64;
                let (chunk, _) = sr.split_page(page)?;
                let sent = sr.map_get(page)?;
                maps[i] = Some(sent);
                if cubestor_is_block(sent) {
                    reuse_blks.push((chunk, cubestor_block(sent)));
                }
            }
        }
        for (chunk, blk) in reuse_blks {
            if blk > 0 && blk <= shared_block_count {
                self.preload_shared_alloc_up_to(chunk, blk)?;
            }
        }
        Ok(maps)
    }

    fn page_kind_unlocked<'a>(
        &'a self,
        mut img: RwLockReadGuard<'a, Image>,
        page: u64,
    ) -> Result<(RwLockReadGuard<'a, Image>, u32)> {
        loop {
            let ent = img.local_map_get(page)?;
            if ent == CUBESTOR_ZERO {
                return Ok((img, EXTENT_HOLE | EXTENT_ZERO));
            }
            if cubestor_is_block(ent) {
                return Ok((img, 0));
            }
            if ent != CUBESTOR_ABSENT {
                return Err(Error::eio(format!("{}: invalid map entry {ent}", img.name)));
            }
            if img.full || !img.has_shared() {
                return Ok((img, EXTENT_HOLE | EXTENT_ZERO));
            }
            let (chunk, local) = img.split_page(page)?;
            if let Some(sent) = img.try_cached_shared_meta_u32(chunk, local, META_KIND_SHARED_MAP) {
                let kind = if sent != CUBESTOR_ABSENT && sent != CUBESTOR_ZERO {
                    0
                } else {
                    EXTENT_HOLE | EXTENT_ZERO
                };
                return Ok((img, kind));
            }
            let Some(sr) = img.shared_reader() else {
                return Ok((img, EXTENT_HOLE | EXTENT_ZERO));
            };
            drop(img);
            let sent = sr.map_get(page)?;
            img = read_unpoison(&self.img.inner);
            img.check_reads_allowed()?;
            let recheck = img.local_map_get(page)?;
            if recheck == CUBESTOR_ABSENT && !img.full && img.has_shared() {
                let kind = if sent != CUBESTOR_ABSENT && sent != CUBESTOR_ZERO {
                    0
                } else {
                    EXTENT_HOLE | EXTENT_ZERO
                };
                return Ok((img, kind));
            }
        }
    }
}

impl Image {
    /// `true` when this read may copy a shared page into the local file.
    fn shared_cache_active(&self) -> bool {
        self.writable && !self.is_fenced() && self.cache_shared && !self.full && self.has_shared()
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
            .and_then(|len| LocalMeta::map(fd.as_raw_fd(), len).ok());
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
    #[cfg(test)]
    on_wait: Option<std::sync::mpsc::Sender<()>>,
}

pub struct ImageEntry {
    pub name: String,
    pub writable: AtomicBool,
    pub inner: RwLock<Image>,
    data_io: Arc<LocalDataIo>,
    storage: Arc<StorageRateLimit>,
    fence_flags: Arc<AtomicU8>,
    ratelimit: RwLimit,
    page_locks: Vec<RwLock<()>>,
    flush_gate: Mutex<FlushGate>,
    flush_cv: Condvar,
    /// Set if the underlying filesystem rejects `fallocate(FALLOC_FL_KEEP_SIZE)`.
    prealloc_disabled: Arc<AtomicBool>,
    /// Incremented whenever `reclaim_unused_prealloc` runs on `inner`.
    prealloc_epoch: Arc<AtomicU64>,
}

fn new_entry(name: String, writable: bool, img: Image, ratelimit: RwLimit) -> Arc<ImageEntry> {
    let data_io = Arc::clone(&img.data_io);
    let storage = Arc::clone(&img.storage);
    let fence_flags = Arc::clone(&img.fence_flags);
    let prealloc_disabled = Arc::clone(&img.prealloc_disabled);
    let prealloc_epoch = Arc::clone(&img.prealloc_epoch);
    Arc::new(ImageEntry {
        name,
        writable: AtomicBool::new(writable),
        inner: RwLock::new(img),
        data_io,
        storage,
        fence_flags,
        ratelimit,
        page_locks: (0..PAGE_LOCKS).map(|_| RwLock::new(())).collect(),
        flush_gate: Mutex::new(FlushGate {
            running: false,
            epoch: 0,
            #[cfg(test)]
            on_wait: None,
        }),
        flush_cv: Condvar::new(),
        prealloc_disabled,
        prealloc_epoch,
    })
}

#[allow(dead_code)]
enum PageGuards<G> {
    None,
    One(G),
    Many(Vec<G>),
}

fn lock_page(locks: &[RwLock<()>], page: usize) -> RwLockWriteGuard<'_, ()> {
    write_unpoison(&locks[page % locks.len()])
}

/// Acquire page-stripe locks covering `[start_page, start_page + count)`
/// in strictly ascending stripe index order without duplicates, avoiding AB-BA
/// deadlocks and self-deadlock on wrap-around.
fn lock_page_range<'a, G>(
    locks: &'a [RwLock<()>],
    start_page: u64,
    count: usize,
    mut acquire: impl FnMut(&'a RwLock<()>) -> G,
) -> PageGuards<G> {
    let n = locks.len();
    if count == 0 || n == 0 {
        return PageGuards::None;
    }
    let _lock = crate::perf::enter_exclusive_stage(crate::perf::Stage::Lock);
    let first = (start_page % n as u64) as usize;
    if count == 1 {
        return PageGuards::One(acquire(&locks[first]));
    }
    if count >= n {
        return PageGuards::Many(locks.iter().map(acquire).collect());
    }
    let end = first + count;
    let mut guards = Vec::with_capacity(count);
    if end > n {
        guards.extend(locks[..end - n].iter().map(&mut acquire));
    }
    guards.extend(locks[first..end.min(n)].iter().map(acquire));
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
    shutting_down: bool,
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
    /// Copy every shared data page a read touches into the local file.
    pub cache_shared: bool,
    /// Shared by all exports of a level-2 overlay. Never gates local hits.
    pub(super) cache_fill_paused: OnceLock<Arc<AtomicBool>>,
    pub(super) emergency: Emergency,
    /// Maximum read size eligible for shared-to-local cache fill. Zero is
    /// unlimited.
    pub cache_shared_max_io_bytes: u64,
    pub verify_policy: AtomicU8,
    /// Host page-cache policy for local image data-region writes.
    pub local_cache_policy: AtomicU8,
    // Only configuration and writable writebehind opens take this lock.
    writebehind_pool: Mutex<writebehind::Pool>,
    /// Sliding `fallocate(FALLOC_FL_KEEP_SIZE)` window in bytes for sequential
    /// local block allocation (`0` disables preallocation).
    pub local_prealloc_window_bytes: AtomicU64,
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

impl CubestorState {
    #[allow(clippy::too_many_arguments)]
    pub fn new(
        local_dir: String,
        shared_dir: String,
        plugin_shared: bool,
        local_dirfd: OwnedFd,
        shared_store: Arc<dyn SharedStore>,
        follow_enabled: bool,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
    ) -> Result<Self> {
        Ok(Self {
            local_dir,
            shared_dir,
            plugin_shared,
            local_dirfd,
            shared_store: Some(shared_store),
            follow_enabled,
            cache_shared,
            cache_fill_paused: OnceLock::new(),
            emergency: Emergency::default(),
            cache_shared_max_io_bytes,
            verify_policy: AtomicU8::new(VerifyPolicy::Off as u8),
            local_cache_policy: AtomicU8::new(LocalCachePolicy::WriteBack as u8),
            writebehind_pool: Mutex::new(writebehind::Pool::new(Default::default())),
            local_prealloc_window_bytes: AtomicU64::new(DEFAULT_LOCAL_PREALLOC_WINDOW_BYTES),
            volume_limits: RwLimit::unlimited(),
            storage: Arc::new(StorageRateLimit::unlimited()),
            cache: Mutex::new(ImageCache {
                images: Vec::new(),
                openings: Vec::new(),
                shutting_down: false,
            }),
            open_cond: Condvar::new(),
            shared_meta_cache: Arc::new(SharedMetaCache::new(DEFAULT_SHARED_META_CACHE_BYTES)),
        })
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

    pub fn set_local_cache_policy(&self, policy: LocalCachePolicy) {
        self.local_cache_policy
            .store(policy as u8, Ordering::Release);
    }

    pub fn local_cache_policy(&self) -> LocalCachePolicy {
        LocalCachePolicy::from_code(self.local_cache_policy.load(Ordering::Acquire).into())
            .unwrap_or_default()
    }

    // Resolve only once per image, before opening O_DIRECT or registering a
    // worker. Never write the resolved defaults back to the local header.
    fn image_cache_policy(&self, info: &CubestorInfo) -> LocalCachePolicy {
        LocalCachePolicy::from_code(info.local_cache_policy).unwrap_or_else(|| {
            if info.local_cache_policy != 0 {
                crate::observe::warn(format_args!(
                    "{}: unknown local cache policy {}, using daemon default",
                    info.name_str(),
                    info.local_cache_policy
                ));
            }
            self.local_cache_policy()
        })
    }

    /// Configure once at startup, before any volume can acquire a worker.
    pub(crate) fn configure_local_cache(
        &self,
        policy: LocalCachePolicy,
        config: writebehind::WriteBehindConfig,
    ) -> Result<()> {
        lock_unpoison(&self.writebehind_pool)
            .configure(config)
            .map_err(|e| Error::from_io("configure active writebehind pool", e))?;
        self.set_local_cache_policy(policy);
        Ok(())
    }

    fn local_data_io(
        &self,
        info: &CubestorInfo,
        id: u64,
        fd: &Arc<OwnedFd>,
        writable: bool,
        policy: LocalCachePolicy,
    ) -> Result<Arc<LocalDataIo>> {
        let write_error = Arc::new(WriteError::new(info));
        let writebehind = if writable && policy == LocalCachePolicy::WriteBehind {
            lock_unpoison(&self.writebehind_pool)
                .register(
                    id,
                    info.name_str(),
                    fd,
                    info.local_cache_writebehind_threshold,
                    Arc::clone(&write_error),
                )
                .map_err(|e| Error::from_io("start writebehind worker", e))?
        } else {
            writebehind::Tracker::default()
        };
        Ok(Arc::new(LocalDataIo {
            block_size: info.block_size,
            policy,
            writebehind,
            local_fd: Arc::clone(fd),
            write_error,
        }))
    }

    pub fn set_local_prealloc_window_bytes(&self, window_bytes: u64) {
        self.local_prealloc_window_bytes
            .store(window_bytes, Ordering::Release);
    }

    pub fn local_prealloc_window_bytes(&self) -> u64 {
        self.local_prealloc_window_bytes.load(Ordering::Acquire)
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
            cache_shared: false,
            cache_fill_paused: OnceLock::new(),
            emergency: Emergency::default(),
            cache_shared_max_io_bytes: 0,
            verify_policy: AtomicU8::new(VerifyPolicy::Off as u8),
            local_cache_policy: AtomicU8::new(LocalCachePolicy::WriteBack as u8),
            writebehind_pool: Mutex::new(writebehind::Pool::new(Default::default())),
            local_prealloc_window_bytes: AtomicU64::new(DEFAULT_LOCAL_PREALLOC_WINDOW_BYTES),
            volume_limits: RwLimit::unlimited(),
            storage: Arc::new(StorageRateLimit::unlimited()),
            cache: Mutex::new(ImageCache {
                images: Vec::new(),
                openings: Vec::new(),
                shutting_down: false,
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
            (inner.virtual_size, inner.data_verify)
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

    fn image_open_local(&self, name: &str, writable: bool) -> Result<Arc<ImageEntry>> {
        let ldfd = self.local_dirfd.as_raw_fd();
        let flags = (if writable {
            libc::O_RDWR
        } else {
            libc::O_RDONLY
        }) | libc::O_CLOEXEC
            | libc::O_NOCTTY;
        let (local_fd, lst) = open_and_lock_local(ldfd, name, flags)?;

        let linfo = read_header(local_fd.as_raw_fd())?;
        if !linfo.local_header_present {
            return Err(Error::einval(format!("{name}: local header is missing")));
        }
        if linfo.block_remap() {
            return Err(Error::einval(format!(
                "{name}: local-block-remap requires overlay backend"
            )));
        }
        let effective_writable = writable;
        let cache_policy = self.image_cache_policy(&linfo);
        let local_write_fd = open_local_write_fd(
            ldfd,
            name,
            &linfo,
            &lst,
            local_fd.as_raw_fd(),
            effective_writable,
            cache_policy,
        )?;
        let track = Self::load_alloc_track(&linfo, name)?;
        let data_dirty = ensure_data_len(name, local_fd.as_raw_fd(), &linfo, effective_writable)?;
        let vol_id = self.shared_meta_cache.alloc_vol_id();

        let local_fd = Arc::new(local_fd);
        let mut img = Image {
            name: name.to_string(),
            vol_id,
            writable: effective_writable,
            data_io: self.local_data_io(
                &linfo,
                vol_id,
                &local_fd,
                effective_writable,
                cache_policy,
            )?,
            local_fd,
            local_write_fd,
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
            prealloc_end: vec![0; linfo.chunk_count as usize],
            prealloc_seq_last: vec![0; linfo.chunk_count as usize],
            prealloc_seq_run: vec![0; linfo.chunk_count as usize],
            defer_alloc_mirror: false,
            deferred_alloc_range: None,
            prealloc_windows: Vec::new(),
            prealloc_disabled: Arc::new(AtomicBool::new(false)),
            prealloc_epoch: Arc::new(AtomicU64::new(0)),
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
            fence_flags: Arc::new(AtomicU8::new(0)),
            data_dirty,
            dev_written: false,
            full: (linfo.global_flags & CUBESTOR_G_F_FULL) != 0,
            follow: (linfo.local_flags & CUBESTOR_L_F_FOLLOW) != 0,
            delta: (linfo.local_flags & CUBESTOR_L_F_DELTA) != 0,
            reclaimable: (linfo.local_flags & CUBESTOR_L_F_RECLAIMABLE) != 0,
            readonly: (linfo.local_flags & CUBESTOR_L_F_READONLY) != 0,
            block_remap: false,
            flags_dirty: false,
            cache_shared: false,
            base: RwLock::new(None),
            base_alive: AtomicBool::new(false),
            base_reads: AtomicU32::new(0),
            shared_meta_cache: Arc::clone(&self.shared_meta_cache),
            shared_meta_fill_lock: Arc::new(Mutex::new(())),
            shared_mount_gen: Arc::new(AtomicU64::new(0)),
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
        let flags = (if writable {
            libc::O_RDWR
        } else {
            libc::O_RDONLY
        }) | libc::O_CLOEXEC
            | libc::O_NOCTTY;
        let (local_fd, lst) = open_and_lock_local(ldfd, name, flags)?;
        self.finish_open(name, writable, local_fd, lst)
    }

    fn finish_open(
        &self,
        name: &str,
        writable: bool,
        local_fd: OwnedFd,
        lst: libc::stat,
    ) -> Result<Arc<ImageEntry>> {
        let ldfd = self.local_dirfd.as_raw_fd();
        let store = self.shared_store.as_ref().expect("overlay shared store");

        let shared = store.open_volume(name, false)?;
        let meta = shared.read_open_metadata()?;
        let sinfo = meta.info;
        let shared_len = meta.len;
        if let Some((dev, ino)) = meta.file_id {
            if lst.st_dev == dev && lst.st_ino == ino {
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
        shared.pin_header_identity(&sinfo, shared_required);
        let shared_mount_gen = shared.mount_generation();
        let sblocks = sinfo.block_count;
        let linfo = read_header(local_fd.as_raw_fd())?;
        if let Some(field) = overlay_pair_mismatch(&linfo, &sinfo) {
            return Err(Error::einval(format!(
                "{name}: local and shared metadata field {field} differs"
            )));
        }
        if !linfo.local_header_present {
            return Err(Error::einval(format!("{name}: local header is missing")));
        }
        let effective_writable = writable;
        let cache_policy = self.image_cache_policy(&linfo);
        let local_write_fd = open_local_write_fd(
            ldfd,
            name,
            &linfo,
            &lst,
            local_fd.as_raw_fd(),
            effective_writable,
            cache_policy,
        )?;
        let track = Self::load_alloc_track(&linfo, name)?;
        let data_dirty = ensure_data_len(name, local_fd.as_raw_fd(), &linfo, effective_writable)?;
        let vol_id = self.shared_meta_cache.alloc_vol_id();
        let local_fd = Arc::new(local_fd);
        let mut img = Image {
            name: name.to_string(),
            vol_id,
            writable: effective_writable,
            data_io: self.local_data_io(
                &linfo,
                vol_id,
                &local_fd,
                effective_writable,
                cache_policy,
            )?,
            local_fd,
            local_write_fd,
            meta: None,
            chunk_metas: Vec::new(),
            shared: Some(Arc::from(shared)),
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
            prealloc_end: vec![0; linfo.chunk_count as usize],
            prealloc_seq_last: vec![0; linfo.chunk_count as usize],
            prealloc_seq_run: vec![0; linfo.chunk_count as usize],
            defer_alloc_mirror: false,
            deferred_alloc_range: None,
            prealloc_windows: Vec::new(),
            prealloc_disabled: Arc::new(AtomicBool::new(false)),
            prealloc_epoch: Arc::new(AtomicU64::new(0)),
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
            fence_flags: Arc::new(AtomicU8::new(0)),
            data_dirty,
            dev_written: false,
            full: (linfo.global_flags & CUBESTOR_G_F_FULL) != 0,
            follow: (linfo.local_flags & CUBESTOR_L_F_FOLLOW) != 0,
            delta: (linfo.local_flags & CUBESTOR_L_F_DELTA) != 0,
            reclaimable: (linfo.local_flags & CUBESTOR_L_F_RECLAIMABLE) != 0,
            readonly: (linfo.local_flags & CUBESTOR_L_F_READONLY) != 0,
            block_remap: linfo.block_remap(),
            flags_dirty: false,
            cache_shared: self.cache_shared,
            base: RwLock::new(None),
            base_alive: AtomicBool::new(false),
            base_reads: AtomicU32::new(0),
            shared_meta_cache: Arc::clone(&self.shared_meta_cache),
            shared_meta_fill_lock: Arc::new(Mutex::new(())),
            shared_mount_gen: Arc::new(AtomicU64::new(shared_mount_gen)),
            shared_block_count: sblocks,
            shared_data_begin: sinfo.data_begin,
            shared_name: sinfo.name,
            stamped_dev_write_sec: AtomicU64::new(0),
            storage: Arc::clone(&self.storage),
        };
        img.prepare_tracking();
        img.attach_local_meta()?;
        // A legacy fallback image may have pages only on shared. Never treat
        // local holes as zeroes. Non-remap allocation already merges both
        // bitmaps lazily in ensure_alloc_blk; no shared writes are needed.
        if linfo.local_flags & CUBESTOR_L_F_FALLBACK != 0 {
            img.full = false;
            if img.writable {
                img.reclaimable = false;
                img.mirror_global_flags()?;
                img.mirror_local_flags()?;
                img.flags_dirty = true;
            }
        }
        if img.writable && img.dirty() {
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

    pub(crate) fn append_space_stats(&self, out: &mut String) {
        let paused = self
            .cache_fill_paused
            .get()
            .is_some_and(|v| v.load(Ordering::Relaxed));
        self.emergency.stats(out, paused);
    }

    /// Never wait on a busy image or hold the cache lock while punching holes.
    pub(super) fn release_unused_prealloc(&self) -> bool {
        let images: Vec<_> = lock_unpoison(&self.cache)
            .images
            .iter()
            .map(|c| Arc::downgrade(&c.entry))
            .collect();
        let mut retry = false;
        for entry in images.into_iter().filter_map(|weak| weak.upgrade()) {
            match entry.inner.try_write() {
                Ok(mut img) if !img.prealloc_windows.is_empty() => img.reclaim_unused_prealloc(),
                Err(std::sync::TryLockError::WouldBlock) => retry = true,
                _ => {}
            }
        }
        retry
    }

    fn attached_image(&self, name: &str) -> Result<Arc<ImageEntry>> {
        lock_unpoison(&self.cache)
            .images
            .iter()
            .find(|c| c.entry.name == name)
            .map(|c| Arc::clone(&c.entry))
            .ok_or_else(|| Error::new(libc::ENOENT, format!("{name}: export is not attached")))
    }

    pub(crate) fn check_write(&self, name: &str) -> Result<WriteCheck> {
        let entry = self.attached_image(name)?;
        let io = &entry.data_io;
        io.write_error.check(&io.local_fd, name)?;
        Ok(if self.emergency.active.load(Ordering::Relaxed) {
            WriteCheck::NeedFlush
        } else {
            WriteCheck::Ready
        })
    }

    pub fn set_local_flags(&self, name: &str, mask: u64) -> Result<()> {
        const ALLOWED: u64 = CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE;
        if !valid_export_name(name) {
            return Err(Error::einval("invalid export name"));
        }
        if mask == 0 || (mask & !ALLOWED) != 0 {
            return Err(Error::einval("invalid local policy flags"));
        }
        if self.shared_store.is_none() && (mask & CUBESTOR_L_F_RECLAIMABLE) != 0 {
            return Err(Error::enotsup(
                "reclaimable is only supported by the overlay backend",
            ));
        }

        let entry = self.attached_image(name)?;

        let mut img = write_unpoison(&entry.inner);
        let want_ro = img.readonly || (mask & CUBESTOR_L_F_READONLY) != 0;
        let want_reclaim = img.reclaimable || (mask & CUBESTOR_L_F_RECLAIMABLE) != 0;
        if want_reclaim && !want_ro {
            return Err(Error::einval(format!(
                "{name}: --reclaimable requires READONLY"
            )));
        }
        if want_ro == img.readonly && want_reclaim == img.reclaimable {
            return Ok(());
        }
        if want_reclaim && !img.reclaimable && img.live_sync_state() != CUBESTOR_SYNC_SYNCED {
            if !img.delta {
                return Err(Error::einval(format!(
                    "{name}: cannot set RECLAIMABLE on an unsynced non-delta volume"
                )));
            }
            if img.dev_written {
                return Err(Error::einval(format!(
                    "{name}: cannot set RECLAIMABLE on a volume with unpublished writes"
                )));
            }
            let stamped = img.stamped_dev_write_sec.load(Ordering::Acquire);
            let dev_write_time = if stamped != 0 {
                stamped
            } else {
                let mut raw = [0u8; 8];
                let off = img.local_header_begin + CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME as u64;
                pread_full(img.local_fd.as_raw_fd(), &mut raw, off)
                    .map_err(|e| Error::from_io(&format!("read metadata {}", img.name), e))?;
                u64::from_le_bytes(raw)
            };
            if dev_write_time != 0 {
                return Err(Error::einval(format!(
                    "{name}: cannot set RECLAIMABLE on a volume with unpublished writes"
                )));
            }
        }

        let now = unix_time();
        if img.writable {
            let prev_ro = img.readonly;
            let prev_reclaim = img.reclaimable;
            let prev_flags_dirty = img.flags_dirty;
            img.readonly = want_ro;
            img.reclaimable = want_reclaim;
            if let Err(err) = img.mirror_local_flags().and_then(|()| {
                let _ = img.stamp_local_time_at(CUBESTOR_LOCAL_OFF_META_WRITE_TIME, now);
                fdatasync_fd(img.local_fd.as_raw_fd())
                    .inspect_err(|err| img.data_io.write_error.record(&img.local_fd, name, err))
                    .map_err(|e| Error::from_io(&format!("fdatasync {}", img.name), e))
            }) {
                img.readonly = prev_ro;
                img.reclaimable = prev_reclaim;
                img.flags_dirty = prev_flags_dirty;
                return Err(err);
            }
            img.flags_dirty = prev_flags_dirty;
        } else {
            let cur_st = fstat_fd(img.local_fd.as_raw_fd())
                .map_err(|e| Error::from_io(&format!("fstat local {}", img.name), e))?;
            let wfd = openat_fd(
                self.local_dirfd.as_raw_fd(),
                name,
                libc::O_RDWR | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NOCTTY,
                0,
            )
            .map_err(|e| Error::from_io(&format!("open local {}", img.name), e))?;
            let wst = fstat_fd(wfd.as_raw_fd())
                .map_err(|e| Error::from_io(&format!("fstat local {}", img.name), e))?;
            if cur_st.st_nlink == 0
                || wst.st_nlink == 0
                || wst.st_dev != cur_st.st_dev
                || wst.st_ino != cur_st.st_ino
            {
                return Err(Error::eio(format!(
                    "{}: local file changed while updating local flags",
                    img.name
                )));
            }
            let flags_off = img.local_header_begin + CUBESTOR_LOCAL_OFF_FLAGS as u64;
            let mut raw = [0u8; 8];
            pread_full(wfd.as_raw_fd(), &mut raw, flags_off)
                .map_err(|e| Error::from_io(&format!("read local flags {}", img.name), e))?;
            let mut flags = u64::from_le_bytes(raw);
            if want_ro {
                flags |= CUBESTOR_L_F_READONLY;
            }
            if want_reclaim {
                flags |= CUBESTOR_L_F_RECLAIMABLE;
            }
            pwrite_full(wfd.as_raw_fd(), &flags.to_le_bytes(), flags_off)
                .map_err(|e| Error::from_io(&format!("write local flags {}", img.name), e))?;
            if now != 0 {
                let ts_off = img.local_header_begin + CUBESTOR_LOCAL_OFF_META_WRITE_TIME as u64;
                pwrite_full(wfd.as_raw_fd(), &now.to_le_bytes(), ts_off)
                    .map_err(|e| Error::from_io(&format!("write metadata {}", img.name), e))?;
            }
            fdatasync_fd(wfd.as_raw_fd())
                .map_err(|e| Error::from_io(&format!("fdatasync {}", img.name), e))?;
            img.readonly = want_ro;
            img.reclaimable = want_reclaim;
        }
        Ok(())
    }

    // Frontends drop sessions before flush_all_and_drain sees the cache.
    pub(crate) fn begin_shutdown(&self) {
        lock_unpoison(&self.cache).shutting_down = true;
    }

    pub fn image_release(&self, entry: &Arc<ImageEntry>) {
        let shutting_down = {
            let mut cache = lock_unpoison(&self.cache);
            let Some(idx) = cache
                .images
                .iter()
                .position(|c| Arc::ptr_eq(&c.entry, entry))
            else {
                return; // Already drained by shutdown.
            };
            debug_assert!(cache.images[idx].refcount > 0);
            cache.images[idx].refcount -= 1;
            if cache.images[idx].refcount != 0 {
                return;
            }
            cache.images.remove(idx);
            cache.shutting_down
        };
        let mut img = write_unpoison(&entry.inner);
        if img.writable {
            img.reclaim_unused_prealloc();
            // Buffered data and metadata are already in the page cache. Leave
            // normal writeback to the kernel instead of stalling the closing worker.
            if shutting_down
                || self.emergency.active.load(Ordering::Relaxed)
                || img.pending_device_write_stamp()
                || img.data_io.write_error.active()
            {
                let _ = img.flush_locked();
            }
        }
    }

    pub fn flush_all_and_drain(&self) {
        let drained = {
            let mut cache = lock_unpoison(&self.cache);
            std::mem::take(&mut cache.images)
        };
        if drained.len() <= 1 {
            for c in drained {
                let mut img = write_unpoison(&c.entry.inner);
                if img.writable {
                    img.reclaim_unused_prealloc();
                    let _ = img.flush_locked();
                }
            }
            return;
        }
        let workers = std::thread::available_parallelism()
            .map(|n| n.get())
            .unwrap_or(4)
            .clamp(2, 32)
            .min(drained.len());
        let next = std::sync::atomic::AtomicUsize::new(0);
        std::thread::scope(|scope| {
            for _ in 0..workers {
                scope.spawn(|| loop {
                    let idx = next.fetch_add(1, Ordering::Relaxed);
                    let Some(c) = drained.get(idx) else {
                        break;
                    };
                    let mut img = write_unpoison(&c.entry.inner);
                    if img.writable {
                        img.reclaim_unused_prealloc();
                        let _ = img.flush_locked();
                    }
                });
            }
        });
    }
}

/// Open `local_dirfd/name`, acquire its exclusive `flock`, and verify that the
/// locked descriptor is still the live regular file at `local_dirfd/name`.
/// Prevents attaching an unlinked ghost inode if concurrent reclaim unlinked
/// `name` between `openat` and `flock`.
fn open_and_lock_local(
    local_dirfd: RawFd,
    name: &str,
    open_flags: libc::c_int,
) -> Result<(OwnedFd, libc::stat)> {
    let cname = std::ffi::CString::new(name)
        .map_err(|_| Error::einval(format!("invalid export name '{name}'")))?;
    let open_flags = open_flags | libc::O_NOFOLLOW;
    for _ in 0..3 {
        let local_fd = openat_fd(local_dirfd, name, open_flags, 0).map_err(|e| {
            if e.raw_os_error() == Some(libc::ELOOP) {
                Error::einval(format!("local {name} is not a regular file"))
            } else {
                Error::from_io(&format!("open local {name}"), e)
            }
        })?;
        let pre = fstat_fd(local_fd.as_raw_fd())
            .map_err(|e| Error::from_io(&format!("fstat local {name}"), e))?;
        if (pre.st_mode & libc::S_IFMT) != libc::S_IFREG {
            return Err(Error::einval(format!("local {name} is not a regular file")));
        }
        lock_file_ex(local_fd.as_raw_fd())
            .map_err(|e| Error::from_io(&format!("flock {name}"), e))?;

        let opened = fstat_fd(local_fd.as_raw_fd())
            .map_err(|e| Error::from_io(&format!("fstat local {name}"), e))?;
        // SAFETY: `libc::stat` is a plain C struct initialized by `fstatat` below.
        let mut dir_stat: libc::stat = unsafe { std::mem::zeroed() };
        // SAFETY: `local_dirfd` is a valid directory fd and `cname` is NUL-terminated.
        let rc = unsafe {
            libc::fstatat(
                local_dirfd,
                cname.as_ptr(),
                &mut dir_stat,
                libc::AT_SYMLINK_NOFOLLOW,
            )
        };
        if rc != 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::NotFound {
                return Err(Error::from_io(&format!("open local {name}"), err));
            }
            return Err(Error::from_io(&format!("fstatat local {name}"), err));
        }
        if opened.st_nlink > 0
            && (opened.st_mode & libc::S_IFMT) == libc::S_IFREG
            && (dir_stat.st_mode & libc::S_IFMT) == libc::S_IFREG
            && dir_stat.st_nlink > 0
            && opened.st_dev == dir_stat.st_dev
            && opened.st_ino == dir_stat.st_ino
        {
            return Ok((local_fd, opened));
        }
    }
    Err(Error::new(
        libc::ENOENT,
        format!("local {name} was removed or replaced while opening"),
    ))
}

/// Open a dedicated `O_WRONLY | O_DIRECT` descriptor for `LocalCachePolicy::WriteAround`
/// on writable opens, validating the block size and inode identity
/// against the already-flocked `local_fd`.
fn open_local_write_fd(
    local_dirfd: RawFd,
    name: &str,
    linfo: &CubestorInfo,
    lst: &libc::stat,
    local_fd: RawFd,
    writable: bool,
    cache_policy: LocalCachePolicy,
) -> Result<Option<OwnedFd>> {
    if !writable || cache_policy != LocalCachePolicy::WriteAround {
        return Ok(None);
    }
    // header_load has already validated the chunk layout. The resolved
    // policy may come from the daemon, so recheck it even for old images.
    cache_policy
        .validate_block_size(linfo.block_size)
        .map_err(|e| Error::einval(format!("{name}: {}", e.message)))?;
    let flags = libc::O_WRONLY | libc::O_DIRECT | libc::O_CLOEXEC | libc::O_NOCTTY;
    let wfd = openat_fd(local_dirfd, name, flags, 0).map_err(|e| {
        Error::from_io(
            &format!("open local {name} with O_DIRECT for local-cache-policy=writearound"),
            e,
        )
    })?;
    let wst = fstat_fd(wfd.as_raw_fd())
        .map_err(|e| Error::from_io(&format!("fstat O_DIRECT local {name}"), e))?;
    if wst.st_dev != lst.st_dev || wst.st_ino != lst.st_ino {
        return Err(Error::eio(format!(
            "{name}: local file changed while opening O_DIRECT write descriptor"
        )));
    }
    // Disable kernel sequential readahead on the buffered read fd so neighbor
    // pages are not prefetched into page cache concurrently with O_DIRECT writes.
    fadvise_random(local_fd).map_err(|err| {
        Error::from_io(&format!("{name}: disable readahead for writearound"), err)
    })?;
    Ok(Some(wfd))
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

fn push_prealloc_range(ranges: &mut Vec<PlannedPrealloc>, range: PlannedPrealloc) {
    if range.len == 0 {
        return;
    }
    if let Some(last) = ranges.last_mut() {
        if last.chunk == range.chunk
            && last.end_blk.saturating_add(1) == range.start_blk
            && last.off.saturating_add(last.len) == range.off
        {
            last.end_blk = range.end_blk;
            last.len = last.len.saturating_add(range.len);
            return;
        }
    }
    ranges.push(range);
}

/// Full pages stay in the worker's response buffer. Only unaligned edges
/// need separate storage because the response contains just part of a page.
struct CopyupPlan {
    edge_pages: Vec<(u64, Vec<u8>)>,
    shared_pages: Vec<u64>,
    aligned_at: Option<(usize, u64)>,
    blk: usize,
    chunk_blocks: u32,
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

    #[inline]
    fn prealloc_window_bytes(&self) -> u64 {
        if self.img.prealloc_disabled.load(Ordering::Relaxed)
            || self.state.emergency.active.load(Ordering::Relaxed)
        {
            0
        } else {
            self.state.local_prealloc_window_bytes()
        }
    }

    fn apply_prealloc_ranges(
        &self,
        fd: RawFd,
        ranges: &[PlannedPrealloc],
    ) -> (Vec<PlannedPrealloc>, Vec<PlannedPrealloc>) {
        if self.img.prealloc_disabled.load(Ordering::Relaxed) {
            return (Vec::new(), ranges.to_vec());
        }
        let mut succeeded = Vec::with_capacity(ranges.len());
        let mut failed = Vec::new();
        for (idx, &range) in ranges.iter().enumerate() {
            match fallocate_keep_size(fd, range.off, range.len) {
                Ok(()) => succeeded.push(range),
                Err(err) => {
                    if matches!(
                        err.raw_os_error(),
                        Some(libc::EOPNOTSUPP | libc::ENOSYS | libc::EINVAL)
                    ) {
                        self.img.prealloc_disabled.store(true, Ordering::Relaxed);
                        failed.extend_from_slice(&ranges[idx..]);
                        break;
                    }
                    failed.push(range);
                }
            }
        }
        (succeeded, failed)
    }

    /// Execute planned `fallocate` ranges outside `RwLock::write`, rolling back
    /// failed windows and reconciling if a concurrent `reclaim_unused_prealloc`
    /// ran while `fallocate` was in flight.
    fn finish_prealloc_ranges(&self, fd: RawFd, ranges: &[PlannedPrealloc], planned_epoch: u64) {
        if ranges.is_empty() {
            return;
        }
        let _local = crate::perf::enter_stage(crate::perf::Stage::Local);
        let (succeeded, failed) = self.apply_prealloc_ranges(fd, ranges);
        if failed.is_empty() && self.img.prealloc_epoch.load(Ordering::Acquire) == planned_epoch {
            return;
        }
        let mut img = write_unpoison(&self.img.inner);
        if img.prealloc_epoch.load(Ordering::Acquire) == planned_epoch {
            if !failed.is_empty() {
                img.rollback_prealloc_windows(&failed);
            }
            return;
        }
        if succeeded.is_empty() {
            return;
        }
        for r in succeeded {
            img.record_prealloc_window(r.chunk, r.start_blk, r.end_blk);
        }
        // Reclaim unconditionally after an epoch mismatch: if the concurrent
        // reclaim ran before `fallocate`, this punches the freshly fallocated tail
        // immediately; if it ran after `fallocate`, punching the already-holed
        // range is a no-op and clearing `prealloc_end` avoids suppressing later
        // sequential preallocation.
        img.reclaim_unused_prealloc();
    }

    pub fn pread(&self, buf: &mut [u8], offset: u64) -> Result<()> {
        let _budget = RequestBudget::enter();
        if let Some(plan) = self.read_for_reply(buf, offset)? {
            self.fill_read_cache(buf, plan)?;
        }
        Ok(())
    }

    fn read_for_reply(&self, buf: &mut [u8], offset: u64) -> Result<Option<CopyupPlan>> {
        let bytes = buf.len() as u64;
        if self.limit_read {
            self.img.ratelimit.read.reserve(1, bytes)?;
        }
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

    fn lock_read_pages(
        &self,
        offset: u64,
        len: usize,
        verify_policy: VerifyPolicy,
    ) -> PageGuards<RwLockReadGuard<'_, ()>> {
        // A read-only session can share an image with a writer. Only an image
        // opened read-only is guaranteed never to gain one. Under WriteAround
        // we serialize buffered reads against O_DIRECT writes; when read CRC
        // verification is active we also serialize against unlocked in-place
        // overwrites whose CRC updates run after the physical write.
        let need_locks = self.img.data_io.policy == LocalCachePolicy::WriteAround
            || verify_policy != VerifyPolicy::Off;
        if !need_locks || !self.img.writable.load(Ordering::Relaxed) || len == 0 {
            return PageGuards::None;
        }
        let bs = u64::from(self.img.data_io.block_size);
        let first = offset / bs;
        let last = offset.saturating_add(len as u64 - 1) / bs;
        let count = (last - first + 1).min(PAGE_LOCKS as u64) as usize;
        lock_page_range(&self.img.page_locks, first, count, read_unpoison)
    }

    fn cache_fill_paused(&self) -> bool {
        self.state.emergency.active.load(Ordering::Relaxed)
            || self
                .state
                .cache_fill_paused
                .get()
                .is_some_and(|paused| paused.load(Ordering::Relaxed))
    }

    // Capacity failures pause future fills. The caller must first release
    // outstanding claims or finish publication error handling (unless metadata
    // recovery fenced the volume).
    fn cache_fill_aborted(&self, err: Error) -> Result<()> {
        if !matches!(err.errno, libc::ENOSPC | libc::EDQUOT) {
            return Err(err);
        }
        if let Some(paused) = self.state.cache_fill_paused.get() {
            paused.store(true, Ordering::Relaxed);
        }
        Ok(())
    }

    fn pread_inner(&self, buf: &mut [u8], mut offset: u64) -> Result<Option<CopyupPlan>> {
        let count_u32 = u32::try_from(buf.len()).map_err(|_| Error::einval("count overflow"))?;
        let follow_enabled = self.state.follow_enabled;
        let verify_policy = self.io_verify_policy();
        let read_offset = offset;
        let read_len = buf.len();
        let mut edge_pages: Vec<(u64, Vec<u8>)> = Vec::new();
        let mut shared_pages: Vec<u64> = Vec::new();
        let mut aligned_at: Option<(usize, u64)> = None;
        let (blk, chunk_blocks, cache) = {
            let _meta = crate::perf::enter_stage(crate::perf::Stage::Meta);
            // Under `writearound` or active CRC verification, hold shared
            // page-stripe read locks across local `pread` so a concurrent write
            // cannot race with page-cache population or CRC updates. Lock order
            // is strictly `page_locks` -> `inner`; unlocked shared reads drop
            // both before I/O and reacquire in the same order, and the read
            // guards drop before `cache_shared_pages` acquires write stripes.
            let mut page_read_guards = self.lock_read_pages(read_offset, read_len, verify_policy);
            let (blk, chunk_blocks, cache) = {
                let img = read_unpoison(&self.img.inner);
                img.check_reads_allowed()?;
                img.check_range(offset, count_u32)?;
                let blk = img.block_size as usize;
                let chunk_blocks = img.chunk_blocks.max(1);
                let cache = self.writable
                    && img.shared_cache_active()
                    && !self.cache_fill_paused()
                    && (self.state.cache_shared_max_io_bytes == 0
                        || (buf.len() as u64) <= self.state.cache_shared_max_io_bytes);
                (blk, chunk_blocks, cache)
            };
            let mut pagebuf: Option<Vec<u8>> = None;
            let mut pos = 0usize;
            let mut rem = buf.len();

            let head_off = (offset % (blk as u64)) as usize;
            if rem > 0 && head_off != 0 {
                let n = (blk - head_off).min(rem);
                let page = offset / (blk as u64);
                let scratch = pagebuf.get_or_insert_with(|| vec![0u8; blk]);
                let from_shared = self.read_single_page(
                    page,
                    scratch,
                    follow_enabled,
                    verify_policy,
                    Some((
                        &mut page_read_guards,
                        read_offset + read_len as u64,
                        verify_policy,
                    )),
                )?;
                buf[pos..pos + n].copy_from_slice(&scratch[head_off..head_off + n]);
                if cache && from_shared {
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
                let img = read_unpoison(&self.img.inner);
                img.check_reads_allowed()?;
                self.read_aligned_pages(
                    img,
                    &mut page_read_guards,
                    read_offset + read_len as u64,
                    start_page,
                    &mut buf[pos..pos + full_bytes],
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
                let from_shared = self.read_single_page(
                    page,
                    scratch,
                    follow_enabled,
                    verify_policy,
                    Some((
                        &mut page_read_guards,
                        read_offset + read_len as u64,
                        verify_policy,
                    )),
                )?;
                buf[pos..pos + rem].copy_from_slice(&scratch[..rem]);
                if cache && from_shared {
                    edge_pages.push((page, scratch.clone()));
                }
            }
            (blk, chunk_blocks, cache)
        };
        if !cache || (edge_pages.is_empty() && shared_pages.is_empty()) {
            return Ok(None);
        }
        Ok(Some(CopyupPlan {
            edge_pages,
            shared_pages,
            aligned_at,
            blk,
            chunk_blocks,
        }))
    }

    fn fill_read_cache(&self, buf: &[u8], plan: CopyupPlan) -> Result<()> {
        let _copyup = crate::perf::enter_exclusive_stage(crate::perf::Stage::Copyup);
        for (page, bytes) in &plan.edge_pages {
            self.cache_shared_pages(&[*page], bytes, *page, plan.blk, plan.chunk_blocks)?;
        }
        if let Some((buf_off, start_page)) = plan.aligned_at {
            if !plan.shared_pages.is_empty() {
                self.cache_shared_pages(
                    &plan.shared_pages,
                    &buf[buf_off..],
                    start_page,
                    plan.blk,
                    plan.chunk_blocks,
                )?;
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
            let slice_start = ((first_page - buf_start_page) as usize) * blk;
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
        let _guards = lock_page_range(&self.img.page_locks, first_page, count, write_unpoison);
        let shared_maps = match self.fetch_shared_maps_for_batch(first_page, count) {
            Ok(maps) => maps,
            Err(err) => return self.cache_fill_aborted(err),
        };
        let mut claims;
        let mut present;
        let mut any_claimed;
        let (meta_fd, data_fd, data_begin, prealloc_ranges, prealloc_epoch) = loop {
            claims = [(0u32, false); MAX_BATCH_PAGES];
            present = [false; MAX_BATCH_PAGES];
            any_claimed = false;
            let mut need_alloc: Option<(usize, usize)> = None;
            let attempt = {
                let mut img = write_unpoison(&self.img.inner);
                // Space may have fallen below low during the shared read or an
                // earlier batch. Never abandon a batch after claiming blocks.
                if !img.shared_cache_active() || self.cache_fill_paused() {
                    return Ok(());
                }
                let (chunk, _) = img.split_page(first_page)?;
                let meta_fd = img.local_fd.as_raw_fd();
                let data_fd = img.data_write_fd();
                let data_begin = img.data_begin_for_page(first_page)?;
                let prealloc_window = self.prealloc_window_bytes();
                let prealloc_epoch = img.prealloc_epoch.load(Ordering::Acquire);
                let mut prealloc_ranges: Vec<PlannedPrealloc> = Vec::new();
                img.begin_alloc_mirror_batch();
                let mut claimed_upto = 0usize;
                let mut claim_err: Option<Error> = None;
                for i in 0..count {
                    let page = first_page + i as u64;
                    match img.local_map_get(page) {
                        Ok(ent) if ent != CUBESTOR_ABSENT => {
                            claimed_upto = i + 1;
                            continue;
                        }
                        Ok(_) => {}
                        Err(err) => {
                            claim_err = Some(err);
                            break;
                        }
                    }
                    match img.try_block_for_unmapped_loaded(page, shared_maps[i]) {
                        Ok(AllocClaim::Claimed(b, fresh)) => {
                            claims[i] = (b, fresh);
                            present[i] = true;
                            any_claimed = true;
                            claimed_upto = i + 1;
                        }
                        Ok(AllocClaim::Exhausted) => break,
                        Ok(AllocClaim::NeedSharedAlloc(c, lp)) => {
                            need_alloc = Some((c, lp));
                            break;
                        }
                        Err(err) => {
                            claim_err = Some(err);
                            break;
                        }
                    }
                }
                if let Err(err) = img.finish_alloc_mirror_batch() {
                    if claim_err.is_none() && need_alloc.is_none() {
                        claim_err = Some(err);
                    }
                }
                if need_alloc.is_some() {
                    for k in 0..claimed_upto {
                        if present[k] {
                            img.release_claim(first_page + k as u64, claims[k].0, claims[k].1);
                        }
                    }
                    None
                } else if claimed_upto < count || claim_err.is_some() {
                    for k in 0..claimed_upto {
                        if present[k] {
                            img.release_claim(first_page + k as u64, claims[k].0, claims[k].1);
                        }
                    }
                    // A short batch without an I/O error is volume-local exhaustion.
                    return match claim_err {
                        Some(err) => self.cache_fill_aborted(err),
                        None => Ok(()),
                    };
                } else {
                    if prealloc_window > 0 && any_claimed {
                        for i in 0..count {
                            if present[i] && claims[i].1 {
                                if let Some(range) =
                                    img.plan_prealloc_for_alloc(chunk, claims[i].0, prealloc_window)
                                {
                                    push_prealloc_range(&mut prealloc_ranges, range);
                                }
                            }
                        }
                    }
                    Some((
                        meta_fd,
                        data_fd,
                        data_begin,
                        prealloc_ranges,
                        prealloc_epoch,
                    ))
                }
            };
            if let Some(done) = attempt {
                break done;
            }
            if let Some((c, lp)) = need_alloc {
                if let Err(err) = self.preload_shared_alloc_page(c, lp) {
                    return self.cache_fill_aborted(err);
                }
            }
        };
        if !any_claimed {
            return Ok(());
        }
        self.finish_prealloc_ranges(meta_fd, &prealloc_ranges, prealloc_epoch);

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
            if let Err(err) = self.img.data_io.write(
                data_fd,
                data_begin,
                start_blk,
                &buf[sub_off..sub_off + sub_bytes],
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
        let publish = write_err.is_none() && img.shared_cache_active();
        for k in 0..count {
            if present[k] && (!written[k] || !publish) {
                img.release_claim(first_page + k as u64, claims[k].0, claims[k].1);
            }
        }
        if let Some(err) = write_err {
            return self.cache_fill_aborted(err);
        }
        if !publish {
            return Ok(());
        }

        let mut entries = [0u32; MAX_BATCH_PAGES];
        for k in 0..count {
            if written[k] {
                entries[k] = claims[k].0 | CUBESTOR_FROM_SHARED;
            } else {
                // Already released above, or skipped because it was mapped.
                claims[k].1 = false;
            }
        }
        if written[..count].contains(&true) {
            img.data_dirty = true;
            img.stamp_copyup();
            if let Err(err) =
                img.publish_pending(first_page, &entries[..count], &buf[slice_start..])
            {
                img.release_unpublished(first_page, &claims[..count]);
                if !img.is_fenced() {
                    return self.cache_fill_aborted(err);
                }
                return Err(err);
            }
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

    /// Read a shared baseline page directly into `dst` without holding
    /// `page_locks` or `ImageEntry::inner`.
    fn read_shared_baseline_into(
        sr: &SharedReader,
        page: u64,
        dst: &mut [u8],
        policy: VerifyPolicy,
    ) -> Result<()> {
        let sent = sr.map_get(page)?;
        match sr.classify_map_entry(sent)? {
            PageReadSource::SharedZero => {
                dst.fill(0);
                sr.verify_page_crc(page, dst, policy)?;
            }
            PageReadSource::Shared(sblk) => {
                sr.read_data(page, sblk, dst)?;
                sr.verify_page_crc(page, dst, policy)?;
            }
            _ => unreachable!("SharedReader::classify_map_entry only returns Shared or SharedZero"),
        }
        Ok(())
    }

    /// If `page` is currently absent locally and backed by a shared baseline,
    /// prefetch its immutable shared bytes directly into `dst` without holding
    /// `page_locks` or `ImageEntry::inner`. Returns `Ok(true)` when `dst` was
    /// populated from shared storage.
    fn prefetch_shared_page_into(
        &self,
        page: u64,
        dst: &mut [u8],
        policy: VerifyPolicy,
    ) -> Result<bool> {
        let sr = {
            let img = read_unpoison(&self.img.inner);
            if img.device_writes_closed() {
                return Err(img.device_write_error());
            }
            if img.full || !img.has_shared() || img.local_map_get(page)? != CUBESTOR_ABSENT {
                return Ok(false);
            }
            img.shared_reader()
        };
        let Some(sr) = sr else {
            return Ok(false);
        };
        Self::read_shared_baseline_into(&sr, page, dst, policy)?;
        Ok(true)
    }

    fn write_partial_page<F>(
        &self,
        page: u64,
        scratch: &mut [u8],
        mut scratch_has_shared: bool,
        mutate: F,
    ) -> Result<()>
    where
        F: FnOnce(&mut [u8]),
    {
        let policy = self.io_verify_policy();
        loop {
            let _page = lock_page(&self.img.page_locks, page as usize);
            let need_shared_prefetch = {
                let img = read_unpoison(&self.img.inner);
                if img.device_writes_closed() {
                    return Err(img.device_write_error());
                }
                let absent_shared =
                    !img.full && img.has_shared() && img.local_map_get(page)? == CUBESTOR_ABSENT;
                if absent_shared {
                    // Use the caller's unlocked shared prefetch if present;
                    // otherwise drop `page_locks` and fetch shared unlocked.
                    !scratch_has_shared
                } else {
                    drop(img);
                    self.read_single_page(page, scratch, self.state.follow_enabled, policy, None)?;
                    false
                }
            };
            if need_shared_prefetch {
                drop(_page);
                scratch_has_shared = self.prefetch_shared_page_into(page, scratch, policy)?;
                continue;
            }
            mutate(scratch);
            return self.write_locked_batch(page, scratch, 1, scratch.len());
        }
    }

    /// Do not taint a volume for invalid requests, read-only policy, or an
    /// internal retry. A valid device write may already have been acknowledged
    /// by the kernel even if no local block could be allocated.
    fn device_write(
        &self,
        offset: u64,
        count: u32,
        fast_zero: bool,
        apply: impl FnOnce(UnalignedEdges) -> Result<()>,
    ) -> Result<()> {
        let edges = {
            let img = read_unpoison(&self.img.inner);
            if !self.writable {
                return Err(Error::erofs(format!("{}: export is read-only", img.name)));
            }
            if img.device_writes_closed() {
                return Err(img.device_write_error());
            }
            img.check_range(offset, count)?;
            if fast_zero && !range_is_page_aligned(offset, count, img.block_size) {
                return Err(Error::enotsup(format!(
                    "fast zero requires {}-byte alignment",
                    img.block_size
                )));
            }
            self.img.data_io.write_error.begin_device_write();
            UnalignedEdges::prepare(&img, offset, count as usize, !fast_zero)
        };
        edges.and_then(apply).inspect_err(|err| {
            if !err.is_throttle() {
                let fd = Arc::clone(&read_unpoison(&self.img.inner).local_fd);
                self.img
                    .data_io
                    .write_error
                    .record(&fd, &self.img.name, err);
            }
        })
    }

    fn pwrite_inner(&self, buf: &[u8], offset: u64) -> Result<()> {
        let _meta = crate::perf::enter_stage(crate::perf::Stage::Meta);
        let count = u32::try_from(buf.len()).map_err(|_| Error::einval("count overflow"))?;
        self.device_write(offset, count, false, |edges| {
            self.write_pages(buf, offset, edges)
        })
    }

    fn write_pages(&self, buf: &[u8], mut offset: u64, mut edges: UnalignedEdges) -> Result<()> {
        let mut pos = 0usize;
        let mut rem = buf.len();
        edges.prefetch(self.io_verify_policy())?;
        let blk = edges.blk;
        let chunk_blocks = edges.chunk_blocks;
        let mut _mutated_local: Option<NoDeferGuard> = None;

        if edges.has_head {
            let head_off = edges.head_off;
            let head_page = edges.head_page;
            let n = (blk - head_off).min(rem);
            let (scratch, prefetched) = edges.head_scratch();
            self.write_partial_page(head_page, scratch, prefetched, |s| {
                s[head_off..head_off + n].copy_from_slice(&buf[pos..pos + n]);
            })?;
            _mutated_local = Some(NoDeferGuard::enter());
            pos += n;
            offset += n as u64;
            rem -= n;
        }

        let full_pages = rem / blk;
        if full_pages > 0 {
            let full_bytes = full_pages * blk;
            let start_page = offset / (blk as u64);
            self.write_aligned_pages(start_page, &buf[pos..pos + full_bytes], blk, chunk_blocks)?;
            if _mutated_local.is_none() {
                _mutated_local = Some(NoDeferGuard::enter());
            }
            pos += full_bytes;
            offset += full_bytes as u64;
            rem -= full_bytes;
        }

        if rem > 0 {
            let page = offset / (blk as u64);
            let (scratch, prefetched) = edges.tail_scratch();
            self.write_partial_page(page, scratch, prefetched, |s| {
                s[..rem].copy_from_slice(&buf[pos..pos + rem]);
            })?;
        }
        Ok(())
    }

    fn write_aligned_pages(
        &self,
        mut start_page: u64,
        mut buf: &[u8],
        blk: usize,
        chunk_blocks: u32,
    ) -> Result<()> {
        let cblk = u64::from(chunk_blocks.max(1));
        let mut _mutated_local: Option<NoDeferGuard> = None;
        while !buf.is_empty() {
            let rem_pages = buf.len() / blk;
            let in_chunk_rem = (cblk - (start_page % cblk)) as usize;
            let count = rem_pages.min(MAX_BATCH_PAGES).min(in_chunk_rem);
            let batch_bytes = count * blk;
            self.write_aligned_batch(start_page, &buf[..batch_bytes], count, blk)?;
            if _mutated_local.is_none() {
                _mutated_local = Some(NoDeferGuard::enter());
            }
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
        let _guards = lock_page_range(&self.img.page_locks, start_page, count, write_unpoison);
        self.write_locked_batch(start_page, buf, count, blk)
    }

    // The caller holds all page stripes, including across a partial-page RMW.
    fn write_locked_batch(
        &self,
        start_page: u64,
        buf: &[u8],
        count: usize,
        blk: usize,
    ) -> Result<()> {
        let mut blks = [0u32; MAX_BATCH_PAGES];

        // Already dirty, unverified overwrites need no metadata preparation.
        if !self.needs_verify {
            let img = read_unpoison(&self.img.inner);
            if img.device_writes_closed() {
                return Err(img.device_write_error());
            }
            let mut all_mapped = true;
            for (i, slot) in blks.iter_mut().enumerate().take(count) {
                let page = start_page + i as u64;
                let ent = img.local_map_get(page)?;
                if !img.can_overwrite_mapped(ent)
                    || ent & CUBESTOR_FROM_SHARED != 0
                    || !img.delta_test(page)?
                {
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
            }
            if all_mapped {
                let fd = img.data_write_fd();
                let data_begin = img.data_begin_for_page(start_page)?;
                drop(img);
                let result = self.write_physical_runs(fd, data_begin, blk, &blks[..count], buf);
                let touched = match &result {
                    Ok(()) => true,
                    Err(e) => e.completed > 0 || !e.uncertain.is_empty(),
                };
                if touched {
                    let now = unix_time();
                    let img = read_unpoison(&self.img.inner);
                    if !img.data_dirty
                        || !img.dev_written
                        || now == 0
                        || img.stamped_dev_write_sec.load(Ordering::Acquire) != now
                    {
                        drop(img);
                        let mut img = write_unpoison(&self.img.inner);
                        img.data_dirty = true;
                        img.stamp_device_write();
                    }
                }
                return result.map_err(|e| e.err);
            }
        }

        // A reused shared block ID is not a fresh allocation, but still needs
        // a new local map entry. Track publication separately from ownership.
        let shared_maps = self.fetch_shared_maps_for_batch(start_page, count)?;
        let mut claims;
        let mut pending;
        let (meta_fd, data_fd, data_begin, prealloc_ranges, prealloc_epoch) = loop {
            claims = [(0u32, false); MAX_BATCH_PAGES];
            pending = [0u32; MAX_BATCH_PAGES];
            let mut need_alloc: Option<(usize, usize)> = None;
            let attempt = {
                let mut img = write_unpoison(&self.img.inner);
                if img.device_writes_closed() {
                    return Err(img.device_write_error());
                }
                let (chunk, _) = img.split_page(start_page)?;
                let meta_fd = img.local_fd.as_raw_fd();
                let data_fd = img.data_write_fd();
                let data_begin = img.data_begin_for_page(start_page)?;
                let prealloc_window = self.prealloc_window_bytes();
                let prealloc_epoch = img.prealloc_epoch.load(Ordering::Acquire);
                let mut prealloc_ranges: Vec<PlannedPrealloc> = Vec::new();
                img.begin_alloc_mirror_batch();
                let mut claimed_upto = 0usize;
                let mut claim_err: Option<Error> = None;
                for i in 0..count {
                    let page = start_page + i as u64;
                    let ent = match img.local_map_get(page) {
                        Ok(ent) => ent,
                        Err(err) => {
                            claim_err = Some(err);
                            break;
                        }
                    };
                    if img.can_overwrite_mapped(ent) {
                        let b = cubestor_block(ent);
                        if b == 0 || b > img.block_count {
                            claim_err = Some(Error::eio(format!(
                                "{}: map entry {b} is out of range",
                                img.name
                            )));
                            break;
                        }
                        blks[i] = ent;
                        claims[i] = (b, false);
                    } else {
                        match img.try_block_for_unmapped_loaded(page, shared_maps[i]) {
                            Ok(AllocClaim::Claimed(b, fresh)) => {
                                claims[i] = (b, fresh);
                                pending[i] = b;
                            }
                            Ok(AllocClaim::Exhausted) => {
                                claim_err = Some(Error::new(
                                    libc::ENOSPC,
                                    format!("{}: no free block", img.name),
                                ));
                                break;
                            }
                            Ok(AllocClaim::NeedSharedAlloc(c, lp)) => {
                                need_alloc = Some((c, lp));
                                break;
                            }
                            Err(err) => {
                                claim_err = Some(err);
                                break;
                            }
                        }
                    }
                    claimed_upto = i + 1;
                }
                if let Err(err) = img.finish_alloc_mirror_batch() {
                    if claim_err.is_none() && need_alloc.is_none() {
                        claim_err = Some(err);
                    }
                }
                if need_alloc.is_some() {
                    for (k, &(blk_no, is_new)) in claims.iter().enumerate().take(claimed_upto) {
                        img.release_claim(start_page + k as u64, blk_no, is_new);
                    }
                    None
                } else {
                    // Keep delta and FROM_SHARED updates batched on cloned/cached
                    // ranges. No overwrite is promoted if the allocation phase fails.
                    let mut i = 0;
                    while claim_err.is_none() && i < count {
                        if pending[i] != 0 {
                            blks[i] = pending[i];
                            i += 1;
                            continue;
                        }
                        let start = i;
                        while i < count && pending[i] == 0 {
                            i += 1;
                        }
                        claim_err = img
                            .prepare_overwrite_run(start_page + start as u64, &mut blks[start..i])
                            .err();
                    }
                    if let Some(err) = claim_err {
                        for (k, &(blk_no, is_new)) in claims.iter().enumerate().take(claimed_upto) {
                            img.release_claim(start_page + k as u64, blk_no, is_new);
                        }
                        return Err(err);
                    }
                    // Plan preallocation windows only after all claims succeed so a
                    // partial-batch error rollback never leaves prealloc state ahead
                    // of on-disk allocations.
                    if prealloc_window > 0 {
                        for &(blk_no, is_new) in &claims[..count] {
                            if is_new {
                                if let Some(range) =
                                    img.plan_prealloc_for_alloc(chunk, blk_no, prealloc_window)
                                {
                                    push_prealloc_range(&mut prealloc_ranges, range);
                                }
                            }
                        }
                    }
                    Some((
                        meta_fd,
                        data_fd,
                        data_begin,
                        prealloc_ranges,
                        prealloc_epoch,
                    ))
                }
            };
            if let Some(done) = attempt {
                break done;
            }
            if let Some((c, lp)) = need_alloc {
                self.preload_shared_alloc_page(c, lp)?;
            }
        };
        self.finish_prealloc_ranges(meta_fd, &prealloc_ranges, prealloc_epoch);

        let (completed, uncertain, mut result) =
            match self.write_physical_runs(data_fd, data_begin, blk, &blks[..count], buf) {
                Ok(()) => (count, count..count, Ok(())),
                Err(e) => (e.completed, e.uncertain, Err(e.err)),
            };
        let mut img = write_unpoison(&self.img.inner);
        let has_existing_overwrite = (0..completed)
            .chain(uncertain.clone())
            .any(|k| pending[k] == 0);
        if has_existing_overwrite {
            img.data_dirty = true;
            img.stamp_device_write();
        }
        // Even if a later run failed, completed overwrites are already visible.
        // Finish all their CRCs before trying to expose any new mappings, and
        // reconcile any mapped block that may have been partially overwritten.
        if img.data_verify && has_existing_overwrite {
            for i in 0..completed {
                if pending[i] == 0 {
                    let data = &buf[i * blk..(i + 1) * blk];
                    result =
                        result.and(img.finish_overwrite_crc(start_page + i as u64, Some(data)));
                }
            }
            for u in uncertain {
                if pending[u] == 0 {
                    img.reconcile_overwrite_crc(start_page + u as u64, blks[u], data_begin);
                }
            }
        }
        let has_pending = pending[..count].iter().any(|&e| e != 0);
        let result = result.and_then(|()| {
            let pub_res = img.publish_pending(start_page, &pending[..count], buf);
            if has_pending && !has_existing_overwrite {
                let any_published = pub_res.is_ok()
                    || pending[..count].iter().enumerate().any(|(k, &e)| {
                        e != 0 && img.local_map_get(start_page + k as u64).ok() == Some(e)
                    });
                if any_published {
                    img.data_dirty = true;
                    img.stamp_device_write();
                }
            }
            pub_res
        });
        if result.is_err() {
            img.release_unpublished(start_page, &claims[..count]);
        }
        result
    }

    fn write_physical_runs(
        &self,
        data_fd: RawFd,
        data_begin: u64,
        blk: usize,
        blks: &[u32],
        buf: &[u8],
    ) -> std::result::Result<(), DataWriteError> {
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
                .charge_request(1, sub_bytes as u64)
                .map_err(|err| DataWriteError {
                    completed: i,
                    uncertain: i..i,
                    err,
                })?;
            if let Err((written, e)) = self.img.data_io.write_counted(
                data_fd,
                data_begin,
                start_blk,
                &buf[sub_off..sub_off + sub_bytes],
            ) {
                let full_blocks = (written / blk).min(sub_len);
                let completed = i + full_blocks;
                return Err(DataWriteError {
                    completed,
                    uncertain: completed..i + sub_len,
                    err: Error::from_io(&format!("pwrite {}", self.img.name), e),
                });
            }
            i += sub_len;
        }
        Ok(())
    }

    pub fn flush_cache(&self) -> Result<()> {
        if self.limit_write {
            self.img.ratelimit.write.reserve(1, 0)?;
        }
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
            // Metadata is already buffered. Wait for in-flight metadata updates
            // under the image lock without forcing a durable flush.
            drop(write_unpoison(&self.img.inner));
            let mut gate = lock_unpoison(&self.img.flush_gate);
            gate.running = false;
            gate.epoch = gate.epoch.wrapping_add(1);
            self.img.flush_cv.notify_all();
            return Ok(());
        }
    }

    pub fn flush(&self) -> Result<()> {
        if self.limit_write {
            self.img.ratelimit.write.reserve(1, 0)?;
        }
        let result = self.img.flush_inner();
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
                let result = self.img.flush_inner();
                if result.is_err() {
                    self.img.ratelimit.write.refund(1, 0);
                }
                result
            }
            Err(err) => Err(err),
        }
    }
}

impl ImageEntry {
    fn flush_inner(&self) -> Result<()> {
        let _flush = crate::perf::enter_exclusive_stage(crate::perf::Stage::Flush);
        loop {
            let mut gate = lock_unpoison(&self.flush_gate);
            if gate.running {
                let epoch = gate.epoch;
                #[cfg(test)]
                if let Some(tx) = &gate.on_wait {
                    tx.send(()).unwrap();
                }
                while gate.running && gate.epoch == epoch {
                    gate = self
                        .flush_cv
                        .wait(gate)
                        .unwrap_or_else(|err| err.into_inner());
                }
                // A newer round may have taken our dirty flags but not yet
                // completed fdatasync. Only trust a clean image at an idle gate.
                if !gate.running && !read_unpoison(&self.inner).dirty() {
                    return Ok(());
                }
                continue;
            }
            gate.running = true;
            drop(gate);
            let result = self.flush_once();
            let mut gate = lock_unpoison(&self.flush_gate);
            gate.running = false;
            gate.epoch = gate.epoch.wrapping_add(1);
            self.flush_cv.notify_all();
            return result;
        }
    }

    fn flush_once(&self) -> Result<()> {
        let local_fd = Arc::clone(&read_unpoison(&self.inner).local_fd);
        let fd = local_fd.as_raw_fd();
        self.data_io.write_error.persist(&local_fd, &self.name);
        let generation = self.data_io.writebehind.snapshot_gen();
        let plan = {
            let mut img = write_unpoison(&self.inner);
            img.extract_flush_plan()?
        };
        let result = match &plan {
            Some(plan) => plan.execute(fd),
            None => {
                fdatasync_fd(fd).map_err(|e| Error::from_io(&format!("fdatasync {}", self.name), e))
            }
        };
        if let Err(err) = result {
            self.data_io.write_error.record(&local_fd, &self.name, &err);
            if let Some(plan) = plan {
                plan.restore(&mut write_unpoison(&self.inner));
            }
            return Err(err);
        }
        self.data_io.writebehind.clear_if_unchanged(generation);
        Ok(())
    }
}

impl ExportSession {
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
        let _meta = crate::perf::enter_stage(crate::perf::Stage::Meta);
        let result = self.device_write(offset, count, fast_zero, |edges| {
            self.write_zeroes_inner(count, offset, edges, no_hole)
        });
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
        count: u32,
        mut offset: u64,
        mut edges: UnalignedEdges,
        no_hole: bool,
    ) -> Result<()> {
        let mut rem = count as usize;
        let block_size = edges.block_size;
        edges.prefetch(self.io_verify_policy())?;
        let blk = edges.blk;
        let chunk_blocks = edges.chunk_blocks;
        let mut _mutated_local: Option<NoDeferGuard> = None;

        if edges.has_head {
            let head_off = edges.head_off;
            let head_page = edges.head_page;
            let n = (blk - head_off).min(rem);
            let (scratch, prefetched) = edges.head_scratch();
            self.write_partial_page(head_page, scratch, prefetched, |s| {
                s[head_off..head_off + n].fill(0);
            })?;
            _mutated_local = Some(NoDeferGuard::enter());
            offset += n as u64;
            rem -= n;
        }

        let full_pages = rem / blk;
        if full_pages > 0 {
            let start_page = offset / u64::from(block_size);
            self.write_zeroes_aligned_pages(start_page, full_pages, blk, chunk_blocks, !no_hole)?;
            if _mutated_local.is_none() {
                _mutated_local = Some(NoDeferGuard::enter());
            }
            let full_bytes = full_pages * blk;
            offset += full_bytes as u64;
            rem -= full_bytes;
        }

        if rem > 0 {
            let page = offset / u64::from(block_size);
            let (scratch, prefetched) = edges.tail_scratch();
            self.write_partial_page(page, scratch, prefetched, |s| {
                s[..rem].fill(0);
            })?;
        }
        Ok(())
    }

    fn write_zeroes_aligned_pages(
        &self,
        mut start_page: u64,
        mut remaining_pages: usize,
        blk: usize,
        chunk_blocks: u32,
        punch: bool,
    ) -> Result<()> {
        let cblk = u64::from(chunk_blocks.max(1));
        let mut _mutated_local: Option<NoDeferGuard> = None;
        while remaining_pages > 0 {
            let in_chunk_rem = (cblk - (start_page % cblk)) as usize;
            let chunk_take = remaining_pages.min(in_chunk_rem);
            // Avoid splitting a multi-page contiguous discard on the
            // MAX_BATCH_PAGES boundary into `256 + 1`, which would otherwise
            // turn the trailing page right next to a punched hole into a
            // single-block zero-fill.
            let count = if chunk_take > MAX_BATCH_PAGES && chunk_take % MAX_BATCH_PAGES == 1 {
                MAX_BATCH_PAGES - 1
            } else {
                chunk_take.min(MAX_BATCH_PAGES)
            };
            self.write_zeroes_aligned_batch(start_page, count, blk, punch)?;
            if _mutated_local.is_none() {
                _mutated_local = Some(NoDeferGuard::enter());
            }
            start_page += count as u64;
            remaining_pages -= count;
        }
        Ok(())
    }

    fn commit_zeroed_owned_blocks(&self, owned: &[(u64, u32, bool)]) -> Result<()> {
        if owned.is_empty() {
            return Ok(());
        }
        // Local data blocks were already zeroed/punched; never defer this
        // commit phase back to the frontend. `fetch_shared_maps_for_batch`
        // already preloaded shared alloc pages for every `from_absent_shared`
        // block before the batch began.
        let _no_defer = NoDeferGuard::enter();
        let mut img = write_unpoison(&self.img.inner);
        let mut stamped = owned
            .iter()
            .any(|&(_, _, from_absent_shared)| !from_absent_shared);
        if stamped {
            img.data_dirty = true;
            img.stamp_device_write();
        }
        if img.data_verify && stamped {
            let mut result = Ok(());
            for &(page, _, from_absent_shared) in owned {
                if !from_absent_shared {
                    result = result.and(img.finish_overwrite_crc(page, None));
                }
            }
            result?;
        }
        for &(page, blk_no, from_absent_shared) in owned {
            if from_absent_shared {
                let (chunk, _) = img.split_page(page)?;
                img.ensure_alloc_blk(chunk, blk_no)?;
                img.mark_allocated(chunk, blk_no)?;
                img.publish_new_run(page, &[blk_no], None)?;
                if !stamped {
                    img.data_dirty = true;
                    img.stamp_device_write();
                    stamped = true;
                }
            }
        }
        Ok(())
    }

    fn finish_failed_zero_overwrites(
        &self,
        data_begin: u64,
        completed: &[(u64, u32, bool)],
        uncertain: &[(u64, u32, bool)],
    ) {
        let any_existing = completed
            .iter()
            .chain(uncertain.iter())
            .any(|&(_, _, from_absent_shared)| !from_absent_shared);
        if !any_existing {
            return;
        }
        let mut img = write_unpoison(&self.img.inner);
        img.data_dirty = true;
        img.stamp_device_write();
        if !img.data_verify {
            return;
        }
        for &(page, _, from_absent_shared) in completed {
            if !from_absent_shared {
                let _ = img.finish_overwrite_crc(page, None);
            }
        }
        for &(page, blk_no, from_absent_shared) in uncertain {
            if !from_absent_shared {
                img.reconcile_overwrite_crc(page, blk_no, data_begin);
            }
        }
    }

    fn write_zeroes_aligned_batch(
        &self,
        start_page: u64,
        count: usize,
        blk: usize,
        punch: bool,
    ) -> Result<()> {
        let _guards = lock_page_range(&self.img.page_locks, start_page, count, write_unpoison);
        let shared_maps = self.fetch_shared_maps_for_batch(start_page, count)?;
        let mut owned: Vec<(u64, u32, bool)> = Vec::new();
        let (meta_fd, data_fd, data_begin, block_size) = {
            let mut img = write_unpoison(&self.img.inner);
            if img.device_writes_closed() {
                return Err(img.device_write_error());
            }
            let _ = img.split_page(start_page)?;
            let meta_fd = img.local_fd.as_raw_fd();
            let data_fd = img.data_write_fd();
            let data_begin = img.data_begin_for_page(start_page)?;
            let block_size = img.block_size;
            for (i, &shared_entry) in shared_maps[..count].iter().enumerate() {
                let page = start_page + i as u64;
                let ent = img.local_map_get(page)?;
                if cubestor_is_block(ent) {
                    let b = cubestor_block(ent);
                    if b == 0 || b > img.block_count {
                        return Err(Error::eio(format!(
                            "{}: map entry {b} is out of range",
                            img.name
                        )));
                    }
                    img.prepare_overwrite_run(page, &mut [ent])?;
                    owned.push((page, b, false));
                    continue;
                }
                if ent == CUBESTOR_ABSENT {
                    if !img.block_remap && !img.full && img.has_shared() {
                        if let Some(sent) = shared_entry {
                            if cubestor_is_block(sent) {
                                let b = cubestor_block(sent);
                                if b == 0 || b > img.block_count {
                                    return Err(Error::eio(format!(
                                        "{}: shared map entry {b} is out of range",
                                        img.name
                                    )));
                                }
                                owned.push((page, b, true));
                                continue;
                            }
                        }
                    }
                    img.publish_new_run(page, &[CUBESTOR_ZERO], None)?;
                    img.stamp_device_write();
                    continue;
                }
                if ent == CUBESTOR_ZERO {
                    continue;
                }
                return Err(Error::eio(format!("{}: invalid map entry {ent}", img.name)));
            }
            (meta_fd, data_fd, data_begin, block_size)
        };

        if owned.is_empty() {
            return Ok(());
        }

        // Sort by physical block index so adjacent blocks coalesce into a single
        // hole punch or zero write.
        owned.sort_unstable_by_key(|&(_, b, _)| b);
        let mut zeros: Vec<u8> = Vec::new();
        let mut i = 0usize;
        while i < owned.len() {
            let start_blk = owned[i].1;
            let mut sub_len = 1usize;
            while i + sub_len < owned.len() && owned[i + sub_len].1 == start_blk + sub_len as u32 {
                sub_len += 1;
            }
            let sub_bytes = sub_len * blk;
            if let Err(err) = self
                .img
                .storage
                .local
                .write
                .charge_request(1, sub_bytes as u64)
            {
                self.finish_failed_zero_overwrites(data_begin, &owned[..i], &[]);
                return Err(err);
            }
            // Coalesce multi-block discards into a single hole punch. For an
            // isolated single-block discard, zero-fill in place whenever the
            // offset is already a private allocated local extent (including
            // unwritten preallocated extents before writeback, so we don't
            // punch a 4 KiB hole through a freshly fallocated 8 MiB extent),
            // while still punching sparse holes and reflink-shared extents.
            let off = data_begin + u64::from(start_blk - 1) * u64::from(block_size);
            let zero_in_place_single = punch
                && sub_len == 1
                && !owned[i].2
                && probe_range_extents(meta_fd, off, u64::from(block_size)).is_private_allocated();
            let punched = if punch && !zero_in_place_single {
                #[cfg(test)]
                {
                    if let Some((_, prefix_len)) =
                        FAIL_PUNCH_HOLE.get().filter(|&(at, _)| at == off)
                    {
                        FAIL_PUNCH_HOLE.set(None);
                        if prefix_len > 0 {
                            let _ = try_punch_hole(meta_fd, off, prefix_len.min(sub_bytes as u64));
                        }
                        Err(io::Error::from_raw_os_error(libc::EIO))
                    } else {
                        try_punch_hole(meta_fd, off, sub_bytes as u64)
                    }
                }
                #[cfg(not(test))]
                {
                    try_punch_hole(meta_fd, off, sub_bytes as u64)
                }
            } else {
                Ok(false)
            };
            match punched {
                Ok(true) => {}
                Err(e) => {
                    self.finish_failed_zero_overwrites(
                        data_begin,
                        &owned[..i],
                        &owned[i..i + sub_len],
                    );
                    return Err(Error::from_io(&format!("discard {}", self.img.name), e));
                }
                Ok(false) => {
                    if let Err((written, e)) = self.img.data_io.zero_counted(
                        data_fd,
                        data_begin,
                        start_blk,
                        sub_len as u32,
                        &mut zeros,
                    ) {
                        let full_blocks = (written / blk).min(sub_len);
                        let completed = i + full_blocks;
                        self.finish_failed_zero_overwrites(
                            data_begin,
                            &owned[..completed],
                            &owned[completed..i + sub_len],
                        );
                        return Err(Error::from_io(
                            &format!("pwrite zeroes {}", self.img.name),
                            e,
                        ));
                    }
                }
            }
            i += sub_len;
        }

        self.commit_zeroed_owned_blocks(&owned)
    }

    /// Appends `(length, status_flags)` descriptors directly into `out` under `RwLock::read()`.
    pub fn collect_extents(
        &self,
        mut count: u32,
        mut offset: u64,
        req_one: bool,
        out: &mut Vec<(u32, u32)>,
    ) -> Result<()> {
        let mut img = read_unpoison(&self.img.inner);
        img.check_reads_allowed()?;
        img.check_range(offset, count)?;
        out.clear();
        let blk = img.block_size as u64;
        let total_pages = img.virtual_size / blk;
        let max_chunk = (!0xffffu32) as u64;

        while count > 0 {
            let page = offset / blk;
            let (reacquired, kind_raw) = self.page_kind_unlocked(img, page)?;
            img = reacquired;
            let kind = kind_raw & 3;
            let end = offset + (count as u64);
            let mut run = ((page + 1) * blk).min(end);
            let mut next = page.checked_add(1);
            while !req_one && run < end {
                let Some(next_page) = next else {
                    break;
                };
                if next_page >= total_pages {
                    break;
                }
                let (reacquired, next_kind_raw) = self.page_kind_unlocked(img, next_page)?;
                img = reacquired;
                if (next_kind_raw & 3) != kind {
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
        let inner = read_unpoison(&self.img.inner);
        let writable = self.writable && !inner.device_writes_closed();
        SessionInfo {
            virtual_size: self.virtual_size,
            min_block: 512,
            preferred_block: inner.block_size,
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

    fn pread_for_reply(
        &self,
        buf: &mut [u8],
        offset: u64,
        _flags: IoFlags,
    ) -> Result<Option<ReadCache>> {
        let _budget = RequestBudget::enter();
        let plan = self.measured(observe::BackendOp::Read, offset, buf.len() as u64, || {
            self.read_for_reply(buf, offset)
        })?;
        Ok(plan.map(ReadCache::new))
    }

    fn finish_read_cache(&self, cache: ReadCache, buf: &[u8]) {
        let Some(plan) = cache.take::<CopyupPlan>() else {
            debug_assert!(false, "mismatched ReadCache for ExportSession");
            return;
        };
        // The worker's defer guard still applies, but this optional
        // work must never retry an already completed read.
        let _budget = RequestBudget::enter();
        if let Err(err) = self.fill_read_cache(buf, plan) {
            if err.is_throttle() {
                return;
            }
            if let Err(err) = self.cache_fill_aborted(err) {
                observe::warn(format_args!(
                    "{}: post-read cache fill: {err}",
                    self.img.name
                ));
            }
        }
    }

    fn check_write_throttle(&self, bytes: u64) -> Result<()> {
        if self.limit_write {
            self.img.ratelimit.write.peek_defer(1, bytes)?;
        }
        Ok(())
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
            let _meta = crate::perf::enter_stage(crate::perf::Stage::Meta);
            let mut img = read_unpoison(&self.img.inner);
            img.check_reads_allowed()?;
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
                let (reacquired, kind_raw) = self.page_kind_unlocked(img, page)?;
                img = reacquired;
                let kind = kind_raw & 3;
                let end = cur + (rem as u64);
                let mut run = ((page + 1) * blk).min(end);
                let mut next = page.checked_add(1);
                while !req_one && run < end {
                    let Some(next_page) = next else {
                        break;
                    };
                    if next_page >= total_pages {
                        break;
                    }
                    let (reacquired, next_kind_raw) = self.page_kind_unlocked(img, next_page)?;
                    img = reacquired;
                    if (next_kind_raw & 3) != kind {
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
    use crate::io_util::{pwrite_block, range_is_private_written, store_map_at};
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

        // Shrinking max_bytes evicts down to the new cap immediately.
        cache.set_max_bytes(8 * 1024);
        assert!(cache.used_bytes() <= 8 * 1024);

        // Removing both volumes frees all tracked bytes.
        cache.remove_volume(vol_a);
        cache.remove_volume(vol_b);
        assert_eq!(cache.used_bytes(), 0);

        // All-zero pages do not allocate a 4 KiB buffer.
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

        // Unaligned reads hit read_page directly and must agree.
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
    fn page_stripes_are_ordered_and_unique_for_reads_and_writes() {
        let locks = [const { RwLock::new(()) }; 4];
        for (start, count, expected) in [
            (0, 0, &[][..]),
            (5, 1, &[1]),
            (1, 2, &[1, 2]),
            (3, 3, &[0, 1, 3]),
            (2, 4, &[0, 1, 2, 3]),
            (3, 6, &[0, 1, 2, 3]),
        ] {
            let mut order = Vec::new();
            let guards = lock_page_range(&locks, start, count, |lock| {
                order.push(locks.iter().position(|l| std::ptr::eq(l, lock)).unwrap());
                read_unpoison(lock)
            });
            assert_eq!(order, expected);
            for (i, lock) in locks.iter().enumerate() {
                assert_eq!(lock.try_write().is_err(), expected.contains(&i));
            }
            drop(guards);
            let _writers = lock_page_range(&locks, start, count, write_unpoison);
            for (i, lock) in locks.iter().enumerate() {
                assert_eq!(lock.try_read().is_err(), expected.contains(&i));
            }
        }
    }

    fn supports_direct_write(path: &std::path::Path) -> bool {
        use std::os::unix::fs::OpenOptionsExt;
        match OpenOptions::new()
            .write(true)
            .custom_flags(libc::O_DIRECT)
            .open(path)
        {
            Ok(_) => true,
            Err(e) if matches!(e.raw_os_error(), Some(libc::EINVAL | libc::EOPNOTSUPP)) => false,
            Err(e) => panic!("probe O_DIRECT: {e}"),
        }
    }

    #[test]
    fn writearound_read_locks_follow_image_not_session_writability() {
        let dir = TempDir::new("writearound-read-locks");
        crate::backend::local::create(dir.path(), "vol", 65536, 0, 4096).unwrap();
        let dirfd = fs::File::open(dir.path()).unwrap().into();
        let state = Arc::new(
            CubestorState::open_local(dir.path().to_string_lossy().into_owned(), dirfd, false)
                .unwrap(),
        );
        state.set_local_cache_policy(LocalCachePolicy::WriteAround);
        {
            let ro = state.open_session("vol", true).unwrap();
            assert!(matches!(
                ro.lock_read_pages(0, 8192, VerifyPolicy::Off),
                PageGuards::None
            ));
            assert!(matches!(state.open_session("vol", false), Err(e) if e.errno == libc::EROFS));
        }
        if !supports_direct_write(&dir.path().join("vol")) {
            return;
        }
        let rw = state.open_session("vol", false).unwrap();
        let ro = state.open_session("vol", true).unwrap();
        assert!(!ro.writable && Arc::ptr_eq(&ro.img, &rw.img));
        assert!(matches!(
            ro.lock_read_pages(0, 0, VerifyPolicy::Off),
            PageGuards::None
        ));
        let _guards = ro.lock_read_pages(4095, 2, VerifyPolicy::Off);
        assert!(rw.img.page_locks[0].try_write().is_err());
        assert!(rw.img.page_locks[1].try_write().is_err());
        assert!(rw.img.page_locks[2].try_write().is_ok());
    }

    #[test]
    fn verified_buffered_reads_serialize_with_concurrent_overwrites() {
        let dir = TempDir::new("verify-read-locks");
        crate::backend::local::create_with_verify(dir.path(), "vol", 65536, 0, 4096, true).unwrap();
        let dirfd = fs::File::open(dir.path()).unwrap().into();
        let state = Arc::new(
            CubestorState::open_local(dir.path().to_string_lossy().into_owned(), dirfd, false)
                .unwrap(),
        );
        state.set_local_cache_policy(LocalCachePolicy::WriteBack);
        state.set_verify_policy(VerifyPolicy::Error);
        let rw = state.open_session("vol", false).unwrap();
        let ro = state.open_session("vol", true).unwrap();
        assert!(matches!(
            ro.lock_read_pages(0, 4096, VerifyPolicy::Off),
            PageGuards::None
        ));
        {
            let _guards = ro.lock_read_pages(0, 4096, VerifyPolicy::Error);
            assert!(rw.img.page_locks[0].try_write().is_err());
            assert!(rw.img.page_locks[1].try_write().is_ok());
        }
        rw.pwrite(&[0x11; 4096], 0).unwrap();
        let stop = AtomicBool::new(false);
        std::thread::scope(|scope| {
            let writer = scope.spawn(|| {
                for i in 0..400u32 {
                    let byte = (i as u8).wrapping_add(1);
                    rw.pwrite(&[byte; 4096], 0).unwrap();
                }
                stop.store(true, Ordering::Release);
            });
            let reader = scope.spawn(|| {
                let mut buf = [0u8; 4096];
                let mut reads = 0usize;
                while !stop.load(Ordering::Acquire) || reads < 100 {
                    ro.pread(&mut buf, 0).unwrap();
                    assert!(buf.iter().all(|&b| b == buf[0]));
                    reads += 1;
                }
            });
            writer.join().unwrap();
            reader.join().unwrap();
        });
    }

    #[test]
    fn chunk_exhaustion_does_not_pause_other_volumes() {
        let dir = TempDir::new("cache-chunk-full");
        let local = dir.path().join("local");
        let shared = dir.path().join("shared");
        fs::create_dir_all(&local).unwrap();
        fs::create_dir_all(&shared).unwrap();
        for name in ["a", "b"] {
            write_test_image(
                &shared.join(name),
                name,
                4096,
                2,
                2,
                &[1, 2],
                &[(1, 11), (2, 22)],
                &[],
                CUBESTOR_G_F_FULL,
                false,
            );
            write_test_image(
                &local.join(name),
                name,
                4096,
                2,
                2,
                &[0; 2],
                &[],
                &[],
                0,
                true,
            );
        }
        let backend = super::super::OverlayBackend::open_with_options(
            &local,
            &shared,
            super::super::OverlayOptions {
                cache_shared: true,
                ..Default::default()
            },
        )
        .unwrap();
        let state = &backend.state;
        let paused = Arc::new(AtomicBool::new(false));
        state.cache_fill_paused.set(Arc::clone(&paused)).unwrap();
        let a = state.open_session("a", false).unwrap();
        let b = state.open_session("b", false).unwrap();
        {
            let mut img = write_unpoison(&a.img.inner);
            img.block_remap = true;
            // Exhaust A's block IDs on the second claim of a two-page fill.
            img.block_count = 1;
        }
        let mut data = [0; 8192];
        a.pread(&mut data, 0).unwrap();
        assert_eq!(&data[..4096], &[11; 4096]);
        assert_eq!(&data[4096..], &[22; 4096]);
        assert!(!paused.load(Ordering::Relaxed));
        assert_eq!(read_unpoison(&a.img.inner).alloc[0], 0);
        assert_eq!(map_word(&local.join("a"), 0), CUBESTOR_ABSENT);
        assert_eq!(a.pwrite(&data, 0).unwrap_err().errno, libc::ENOSPC);

        b.pread(&mut data, 0).unwrap();
        assert_eq!(map_word(&local.join("b"), 0), 1 | CUBESTOR_FROM_SHARED);
        assert_eq!(map_word(&local.join("b"), 1), 2 | CUBESTOR_FROM_SHARED);
    }

    #[test]
    fn shared_cache_pressure_skips_new_fills_and_preserves_local_hits() {
        let dir = TempDir::new("cache-pressure");
        let local = dir.path().join("local");
        let shared = dir.path().join("shared");
        fs::create_dir_all(&local).unwrap();
        fs::create_dir_all(&shared).unwrap();
        write_test_image(
            &shared.join("vol"),
            "vol",
            4096,
            4,
            4,
            &[1, 2, 3, 4],
            &[(1, 1), (2, 2), (3, 3), (4, 4)],
            &[],
            CUBESTOR_G_F_FULL,
            false,
        );
        let path = local.join("vol");
        write_test_image(&path, "vol", 4096, 4, 4, &[0; 4], &[], &[], 0, true);
        let backend = super::super::OverlayBackend::open_with_options(
            &local,
            &shared,
            super::super::OverlayOptions {
                cache_shared: true,
                ..Default::default()
            },
        )
        .unwrap();
        let state = &backend.state;
        let paused = Arc::new(AtomicBool::new(false));
        state.cache_fill_paused.set(Arc::clone(&paused)).unwrap();
        let session = state.open_session("vol", false).unwrap();
        write_unpoison(&session.img.inner).block_remap = true;
        let mut page = [0u8; 4096];
        session.pread(&mut page, 0).unwrap();
        assert_eq!(map_word(&path, 0), 1 | CUBESTOR_FROM_SHARED);

        paused.store(true, Ordering::Relaxed);
        // Change the shared source so a local hit is distinguishable from a miss.
        let file = OpenOptions::new()
            .write(true)
            .open(shared.join("vol"))
            .unwrap();
        let data_begin = read_unpoison(&session.img.inner).data_begin;
        pwrite_block(file.as_raw_fd(), data_begin, 1, 4096, &[9; 4096]).unwrap();
        session.pread(&mut page, 0).unwrap();
        assert_eq!(page, [1; 4096]);
        let mut mixed = [0u8; 8192];
        session.pread(&mut mixed, 4097).unwrap();
        assert_eq!(&mixed[..4095], &[2; 4095]);
        assert_eq!(&mixed[4095..8191], &[3; 4096]);
        assert_eq!(mixed[8191], 4);
        for p in 1..4 {
            assert_eq!(map_word(&path, p), CUBESTOR_ABSENT);
        }

        paused.store(false, Ordering::Relaxed);
        state.emergency.active.store(true, Ordering::Relaxed);
        session.pread(&mut page, 4096).unwrap();
        assert_eq!(map_word(&path, 1), CUBESTOR_ABSENT);
        state.emergency.active.store(false, Ordering::Relaxed);
        // Inject a data-write ENOSPC after a successful shared read and claims.
        let full = OpenOptions::new().write(true).open("/dev/full").unwrap();
        write_unpoison(&session.img.inner).local_write_fd = Some(full.into());
        session.pread(&mut mixed, 4096).unwrap();
        assert_eq!(&mixed[..4096], &[2; 4096]);
        assert_eq!(&mixed[4096..], &[3; 4096]);
        assert!(paused.load(Ordering::Relaxed));
        assert_eq!(map_word(&path, 1), CUBESTOR_ABSENT);
        assert_eq!(map_word(&path, 2), CUBESTOR_ABSENT);
        {
            let mut img = write_unpoison(&session.img.inner);
            assert_eq!(img.alloc[0], 1);
            img.local_write_fd = None;
        }
        paused.store(false, Ordering::Relaxed);
        session.pread(&mut page, 4096).unwrap();
        assert_eq!(map_word(&path, 1), 2 | CUBESTOR_FROM_SHARED);
        assert!(session.cache_fill_aborted(Error::eio("cache")).is_err());
        assert!(!paused.load(Ordering::Relaxed));
        session
            .cache_fill_aborted(Error::new(libc::EDQUOT, "quota"))
            .unwrap();
        assert!(paused.load(Ordering::Relaxed));
        state.check_write("vol").unwrap();
        assert_eq!(
            file_header(&path).local_flags & CUBESTOR_L_F_WRITE_ERROR_SEEN,
            0
        );
    }

    #[test]
    fn batched_write_and_shared_cache_mirror_to_mmap_without_flush_and_stripes_do_not_deadlock() {
        // 1. Concurrent wraparound stripe locking (`PAGE_LOCKS`) never deadlocks.
        let locks = std::sync::Arc::new(
            (0..PAGE_LOCKS)
                .map(|_| RwLock::new(()))
                .collect::<Vec<RwLock<()>>>(),
        );
        let mut threads = Vec::new();
        for t in 0..8usize {
            let locks = std::sync::Arc::clone(&locks);
            threads.push(std::thread::spawn(move || {
                for iter in 0..200u64 {
                    let start = (PAGE_LOCKS as u64 - 8) + ((t as u64 + iter) % 16);
                    let _g = lock_page_range(&locks, start, 32, write_unpoison);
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
        let write_pages = MAX_BATCH_PAGES + 16;
        let nentries = (write_pages + 16) as u32;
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

        // Multi-batch aligned write (> MAX_BATCH_PAGES) overlapping cached
        // pages 8..16 and unmapped pages 16..8+write_pages, WITHOUT calling flush().
        let mut wbuf = vec![0u8; write_pages * block];
        for p in 0..write_pages {
            wbuf[p * block..(p + 1) * block].fill((0x80 + (p % 64)) as u8);
        }
        session.pwrite(&wbuf, (8 * block) as u64).unwrap();
        // Overwrite already-private pages 10..20 (fast mapped path with zero RwLock::write).
        let ow = vec![0xeeu8; 10 * block];
        session.pwrite(&ow, (10 * block) as u64).unwrap();

        // Inspect on-disk local file directly via pread BEFORE flush or close:
        // MAP_SHARED must already expose cached pages 0..8 and written pages 8..8+write_pages.
        for p in 0..8u64 {
            let w = map_word(&local_path, p);
            assert!(
                crate::backend::overlay::cubestor_is_cached(w),
                "page {p} should be cached in mmap: {w:#x}"
            );
        }
        for p in 8..(8 + write_pages as u64) {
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
    fn failed_alloc_mirror_preserves_free_blocks_on_retry() {
        let dir = TempDir::new("alloc-mirror-retry");
        let session = flush_test_session(&dir);
        // Keep one sibling bit set and the allocation bitmap resident so
        // /dev/full fails the bitmap write, not the initial metadata read.
        session.pwrite(&[1; 4096], 0).unwrap();
        let real_fd = {
            let mut img = write_unpoison(&session.img.inner);
            let full = OpenOptions::new().write(true).open("/dev/full").unwrap();
            std::mem::replace(&mut img.local_fd, Arc::new(full.into()))
        };
        for len in [512, 512, 8192] {
            let err = session.pwrite(&vec![42; len], 4096).unwrap_err();
            assert_eq!(err.errno, libc::ENOSPC);
            let img = read_unpoison(&session.img.inner);
            assert_eq!(img.alloc[0], 1);
            assert_eq!(img.local_map_get(1u64).unwrap(), CUBESTOR_ABSENT);
            assert!(!img.delta_test(1u64).unwrap());
        }
        write_unpoison(&session.img.inner).local_fd = real_fd;
        session.pwrite(&[42; 512], 4096).unwrap();
        assert_eq!(map_word(&dir.path().join("vol"), 1), 2);
        assert_eq!(read_unpoison(&session.img.inner).alloc[0], 3);
    }

    #[test]
    fn local_meta_propagates_write_errors_even_with_a_live_mapping() {
        let dir = TempDir::new("meta-fallback-err");
        crate::backend::local::create(dir.path(), "vol", 1024 * 1024, 0, 4096).unwrap();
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
        state.set_local_prealloc_window_bytes(0);
        let session = state.open_session("vol", false).unwrap();
        {
            let mut img = write_unpoison(&session.img.inner);
            // Set page 1's delta bit first while mmap is active.
            img.delta_set(1u64).unwrap();
            assert!(img.delta_test(1u64).unwrap());

            // With preallocation off the old writable mapping bypassed the
            // descriptor entirely. Keep it mapped and inject ENOSPC on writes.
            let full = fs::OpenOptions::new()
                .write(true)
                .open("/dev/full")
                .unwrap();
            let real_fd = std::mem::replace(&mut img.local_fd, Arc::new(full.into()));
            assert_eq!(img.delta_set(2u64).unwrap_err().errno, libc::ENOSPC);
            assert_eq!(
                img.local_map_set(0u64, CUBESTOR_ZERO).unwrap_err().errno,
                libc::ENOSPC
            );
            assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_ABSENT);
            assert!(!img.delta_test(2u64).unwrap());
            assert!(img.delta_test(1u64).unwrap());

            // Without a mapping, a failed pread must not clobber sibling bits.
            let poisoned = crate::io_util::open_path(
                &dir.path().join("vol"),
                libc::O_PATH | libc::O_CLOEXEC,
                0,
            )
            .unwrap();
            img.local_fd = Arc::new(poisoned);
            img.meta = None;
            img.chunk_metas.clear();
            assert!(img.mirror_bytes(img.bitmap_begin, &[0xFF]).is_err());
            assert!(img.local_map_set(0u64, 1).is_err());
            assert!(img.delta_test(1u64).is_err());
            assert!(img.delta_set(2u64).is_err());

            // Restore real fd and verify sibling delta bit on page 1 was NOT clobbered.
            img.local_fd = real_fd;
            img.attach_local_meta().unwrap();
            assert!(img.delta_test(1u64).unwrap());
            assert!(!img.delta_test(2u64).unwrap());
        }
    }

    #[test]
    fn prealloc_window_allocates_and_reclaims_unused_tail_safely() {
        let dir = TempDir::new("prealloc-window");
        let local_dir = dir.path().join("local");
        let shared_dir = dir.path().join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();

        let block_size = 4096u32;
        let virtual_size = 4 * 1024 * 1024u64; // 1024 pages
                                               // Shared image has page 300 mapped to physical block 200 (inside the 2 MiB window 1..=512).
        let shared_path = shared_dir.join("vol");
        let mut sh_hdr =
            CubestorInfo::with_journal(virtual_size, "vol", "", block_size, 0).unwrap();
        sh_hdr.global_flags |= CUBESTOR_G_F_FULL;
        let mut sh_map = vec![CUBESTOR_ABSENT; sh_hdr.nentries as usize];
        sh_map[300] = 200;
        let mut sh_alloc = vec![0u8; bitmap_bytes(sh_hdr.nentries) as usize];
        sh_alloc[(200 - 1) / 8] |= 1u8 << ((200 - 1) % 8);
        let sh_file = fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&shared_path)
            .unwrap();
        let sh_fd = sh_file.as_raw_fd();
        let sh_len = volume_image_len(
            sh_hdr.chunk_meta_offset,
            sh_hdr.chunk_meta_bytes,
            sh_hdr.chunk_blocks,
            sh_hdr.block_size,
            sh_hdr.chunk_count,
        );
        ftruncate_fd(sh_fd, sh_len).unwrap();
        let mut raw_sh = [0u8; CUBESTOR_HEADER_SIZE];
        header_store(&mut raw_sh, &sh_hdr);
        pwrite_full(sh_fd, &raw_sh, 0).unwrap();
        crate::io_util::store_map_at(sh_fd, &sh_map, block_size, sh_hdr.chunk_meta_offset).unwrap();
        let sh_alloc_off = chunk_alloc_bitmap_begin(
            sh_hdr.chunk_meta_offset,
            sh_hdr.chunk_blocks,
            sh_hdr.block_size,
        );
        pwrite_full(sh_fd, &sh_alloc, sh_alloc_off).unwrap();
        pwrite_block(
            sh_fd,
            sh_hdr.data_begin,
            200,
            block_size,
            &vec![0x55u8; 4096],
        )
        .unwrap();
        drop(sh_file);

        // Local overlay starts empty (all ABSENT).
        let local_path = local_dir.join("vol");
        let mut loc_hdr =
            CubestorInfo::with_journal(virtual_size, "vol", "", block_size, 0).unwrap();
        loc_hdr.local_flags |= CUBESTOR_L_F_DELTA;
        let loc_file = fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&local_path)
            .unwrap();
        let loc_fd = loc_file.as_raw_fd();
        ftruncate_fd(loc_fd, sh_len).unwrap();
        let mut raw_loc = [0u8; CUBESTOR_HEADER_SIZE];
        header_store(&mut raw_loc, &loc_hdr);
        pwrite_full(loc_fd, &raw_loc, 0).unwrap();
        let mut raw_l = [0u8; CUBESTOR_HEADER_SIZE];
        local_header_store(&mut raw_l, &loc_hdr);
        pwrite_full(loc_fd, &raw_l, loc_hdr.local_header_begin).unwrap();
        drop(loc_file);

        let local_dirfd = crate::io_util::open_path(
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
                local_dirfd,
                shared_store,
                false,
                true,
                0,
            )
            .unwrap(),
        );
        state.set_local_prealloc_window_bytes(2 * 1024 * 1024);

        let session = state.open_session("vol", false).unwrap();
        // A small 16 KiB write stays below the 256 KiB ramp-up threshold and
        // must not trigger speculative preallocation.
        session.pwrite(&vec![0xAAu8; 16 * 1024], 0).unwrap();
        {
            let img = read_unpoison(&session.img.inner);
            assert!(
                img.prealloc_windows.is_empty(),
                "short write below ramp-up threshold should not preallocate"
            );
        }
        // Continuing sequentially past 256 KiB (pages 4..64) triggers a 2 MiB
        // initial fallocate window covering [64..=575] (crossing shared blk 200).
        session
            .pwrite(&vec![0xAAu8; 60 * 4096], 4 * u64::from(block_size))
            .unwrap();
        // Overwrite page 300 -> reuses shared block 200 right inside the prealloc window.
        session
            .pwrite(&vec![0xEEu8; 4096], 300 * u64::from(block_size))
            .unwrap();
        session.flush().unwrap();

        let blocks_during =
            std::os::unix::fs::MetadataExt::blocks(&fs::metadata(&local_path).unwrap());
        // Dropping the session runs image_release -> reclaim_unused_prealloc.
        drop(session);

        let blocks_after =
            std::os::unix::fs::MetadataExt::blocks(&fs::metadata(&local_path).unwrap());
        if blocks_during * 512 >= 1024 * 1024 {
            assert!(
                blocks_after < blocks_during,
                "expected trailing unused prealloc blocks to be reclaimed: during={} after={}",
                blocks_during,
                blocks_after
            );
        }

        // Reopen and confirm written sequential pages and block 200 inside the window are intact.
        let session2 = state.open_session("vol", true).unwrap();
        let mut head = vec![0u8; 64 * 4096];
        session2.pread(&mut head, 0).unwrap();
        assert_eq!(head, vec![0xAAu8; 64 * 4096]);
        let mut mid = vec![0u8; 4096];
        session2
            .pread(&mut mid, 300 * u64::from(block_size))
            .unwrap();
        assert_eq!(mid, vec![0xEEu8; 4096]);
        drop(session2);

        // Window size 0 disables preallocation cleanly.
        state.set_local_prealloc_window_bytes(0);
        let session3 = state.open_session("vol", false).unwrap();
        session3
            .pwrite(&vec![0xBBu8; 4096], 10 * u64::from(block_size))
            .unwrap();
        {
            let img = read_unpoison(&session3.img.inner);
            assert!(img.prealloc_windows.is_empty());
        }
    }

    #[test]
    fn write_zeroes_coalesces_multi_block_punch_and_keeps_single_block_contiguous() {
        let dir = TempDir::new("write-zeroes-coalesce");
        let block = 4096usize;
        crate::backend::local::create_with_verify(
            dir.path(),
            "vol",
            1024 * 1024,
            0,
            block as u32,
            true,
        )
        .unwrap();
        let path = dir.path().join("vol");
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
        state.set_verify_policy(VerifyPolicy::Error);
        // Disable preallocation so st_blocks reflects only written/punched data blocks.
        state.set_local_prealloc_window_bytes(0);

        let session = state.open_session("vol", false).unwrap();
        // Write 32 contiguous pages (128 KiB).
        session.pwrite(&vec![0xCCu8; 32 * block], 0).unwrap();
        session.flush().unwrap();
        let blocks_full = std::os::unix::fs::MetadataExt::blocks(&fs::metadata(&path).unwrap());

        // Single-block write_zeroes (page 4) zeroes in place without punching a 4 KiB hole.
        session
            .write_zeroes(block as u32, (4 * block) as u64, false, false)
            .unwrap();
        session.flush().unwrap();
        let blocks_after_single =
            std::os::unix::fs::MetadataExt::blocks(&fs::metadata(&path).unwrap());
        assert_eq!(
            blocks_after_single, blocks_full,
            "isolated single-block discard should zero in place rather than punch a 4 KiB hole"
        );
        let mut p4 = vec![0xFFu8; block];
        session.pread(&mut p4, (4 * block) as u64).unwrap();
        assert_eq!(p4, vec![0u8; block]);

        // Multi-block write_zeroes (pages 8..24 = 64 KiB) coalesces and punches one hole.
        session
            .write_zeroes((16 * block) as u32, (8 * block) as u64, false, false)
            .unwrap();
        session.flush().unwrap();
        let blocks_after_multi =
            std::os::unix::fs::MetadataExt::blocks(&fs::metadata(&path).unwrap());
        assert!(
            blocks_after_multi < blocks_full,
            "multi-block discard should reclaim blocks: before={} after={}",
            blocks_full,
            blocks_after_multi
        );
        let mut mid = vec![0xFFu8; 16 * block];
        session.pread(&mut mid, (8 * block) as u64).unwrap();
        assert_eq!(mid, vec![0u8; 16 * block]);

        // Unaligned head + aligned middle + unaligned tail with NO_HOLE preserves neighbors.
        let unaligned_off = (25 * block + 512) as u64;
        let unaligned_len = (3 * block) as u32; // crosses pages 25, 26, 27, 28
        session
            .write_zeroes(unaligned_len, unaligned_off, false, true)
            .unwrap();
        let mut check = vec![0u8; 4 * block];
        session.pread(&mut check, (25 * block) as u64).unwrap();
        assert_eq!(&check[..512], &vec![0xCCu8; 512][..]);
        assert_eq!(&check[512..512 + 3 * block], &vec![0u8; 3 * block][..]);
        assert_eq!(&check[512 + 3 * block..], &vec![0xCCu8; block - 512][..]);
    }

    #[test]
    fn data_preallocation_does_not_materialize_untouched_map_pages() {
        let dir = TempDir::new("sparse-meta");
        let block = 4096usize;
        let vol_size = 1024 * 1024 * 1024u64;
        crate::backend::local::create_with_verify(
            dir.path(),
            "vol",
            vol_size,
            0,
            block as u32,
            false,
        )
        .unwrap();
        let path = dir.path().join("vol");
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

        state.set_local_prealloc_window_bytes(0);
        {
            let s = state.open_session("vol", false).unwrap();
            s.pwrite(&vec![0xAAu8; block], 0).unwrap();
            s.flush().unwrap();
        }
        state.set_local_prealloc_window_bytes(DEFAULT_LOCAL_PREALLOC_WINDOW_BYTES);
        {
            let s = state.open_session("vol", false).unwrap();
            s.pwrite(&vec![0xBBu8; block], 60_000u64 * block as u64)
                .unwrap();
            s.flush().unwrap();
        }
        // Cross the data preallocation threshold. Untouched map pages
        // should remain sparse and both earlier entries must survive.
        {
            let s = state.open_session("vol", false).unwrap();
            s.pwrite(&vec![0xCCu8; 64 * block], 100u64 * block as u64)
                .unwrap();
            s.flush().unwrap();

            let mut p0 = vec![0u8; block];
            s.pread(&mut p0, 0).unwrap();
            assert_eq!(p0, vec![0xAAu8; block]);

            let mut p60k = vec![0u8; block];
            s.pread(&mut p60k, 60_000u64 * block as u64).unwrap();
            assert_eq!(p60k, vec![0xBBu8; block]);
        }

        let f = fs::File::open(&path).unwrap();
        let info = read_header(f.as_raw_fd()).unwrap();
        assert!(!range_is_private_written(
            f.as_raw_fd(),
            info.chunk_meta_offset + 128 * 1024,
            block as u64
        ));
    }

    #[test]
    fn reclaim_unused_prealloc_runs_after_live_sync_marks_synced() {
        let dir = TempDir::new("prealloc-reclaim-synced");
        let local_dir = dir.path().join("local");
        let shared_dir = dir.path().join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();

        let block_size = 4096u32;
        let virtual_size = 8 * 1024 * 1024u64;
        let nentries = (virtual_size / u64::from(block_size)) as u32;
        let shared_map = vec![CUBESTOR_ABSENT; nentries as usize];
        write_test_image(
            &shared_dir.join("vol"),
            "vol",
            block_size,
            nentries,
            nentries,
            &shared_map,
            &[],
            &[],
            CUBESTOR_G_F_FULL,
            false,
        );
        let local_path = local_dir.join("vol");
        write_test_image(
            &local_path,
            "vol",
            block_size,
            nentries,
            nentries,
            &vec![CUBESTOR_ABSENT; nentries as usize],
            &[],
            &[],
            0,
            true,
        );

        let local_dirfd = crate::io_util::open_path(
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
                local_dirfd,
                shared_store,
                false,
                true,
                0,
            )
            .unwrap(),
        );
        state.set_local_prealloc_window_bytes(2 * 1024 * 1024);

        let session = state.open_session("vol", false).unwrap();
        // Write 256 KiB (64 pages) to cross the ramp-up threshold and trigger a
        // 1 MiB prealloc window with an unused trailing tail.
        session.pwrite(&vec![0xABu8; 64 * 4096], 0).unwrap();
        session.flush().unwrap();

        let blocks_during =
            std::os::unix::fs::MetadataExt::blocks(&fs::metadata(&local_path).unwrap());

        // Simulate live `cubestorcli sync` marking CUBESTOR_SYNC_SYNCED in the
        // local header while the daemon session is still open.
        {
            let f = fs::OpenOptions::new()
                .read(true)
                .write(true)
                .open(&local_path)
                .unwrap();
            let info = read_header(f.as_raw_fd()).unwrap();
            let off = info.local_header_begin
                + crate::backend::overlay::format::CUBESTOR_LOCAL_OFF_SYNC_STATE as u64;
            pwrite_full(f.as_raw_fd(), &CUBESTOR_SYNC_SYNCED.to_le_bytes(), off).unwrap();
            let img = read_unpoison(&session.img.inner);
            assert!(
                img.device_writes_closed(),
                "live sync should close device writes via MAP_SHARED sync_state"
            );
        }

        // Closing the session must still reclaim the unused trailing prealloc
        // blocks even though the volume is now CUBESTOR_SYNC_SYNCED.
        drop(session);

        let blocks_after =
            std::os::unix::fs::MetadataExt::blocks(&fs::metadata(&local_path).unwrap());
        if blocks_during * 512 >= 1024 * 1024 {
            assert!(
                blocks_after < blocks_during,
                "live-synced volume must still reclaim trailing unused prealloc: during={} after={}",
                blocks_during,
                blocks_after
            );
        }

        let session2 = state.open_session("vol", true).unwrap();
        let mut head = vec![0u8; 64 * 4096];
        session2.pread(&mut head, 0).unwrap();
        assert_eq!(head, vec![0xABu8; 64 * 4096]);
    }

    #[test]
    fn write_zeroes_handles_absent_shared_holes_and_65_page_batch_boundary() {
        // Part A: 65-page contiguous write_zeroes must not split 64+1 and leave
        // the trailing 65th page zero-filled right next to a punched hole.
        let dir = TempDir::new("write-zeroes-65-pages");
        let block = 4096usize;
        crate::backend::local::create_with_verify(
            dir.path(),
            "vol",
            1024 * 1024,
            0,
            block as u32,
            false,
        )
        .unwrap();
        let path = dir.path().join("vol");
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
        state.set_local_prealloc_window_bytes(0);

        {
            let session = state.open_session("vol", false).unwrap();
            session.pwrite(&vec![0x5Au8; 80 * block], 0).unwrap();
            session.flush().unwrap();

            session
                .write_zeroes((65 * block) as u32, 0, false, false)
                .unwrap();
            session.flush().unwrap();

            let mut out = vec![0xFFu8; 66 * block];
            session.pread(&mut out, 0).unwrap();
            assert_eq!(&out[..65 * block], &vec![0u8; 65 * block][..]);
            assert_eq!(&out[65 * block..], &vec![0x5Au8; block][..]);
        }
        {
            let f = fs::File::open(&path).unwrap();
            let info = read_header(f.as_raw_fd()).unwrap();
            // Page 64 (0-based) was allocated as physical block 65 (1-based).
            let page64_off = info.data_begin + 64u64 * block as u64;
            assert!(
                !range_is_private_written(f.as_raw_fd(), page64_off, block as u64),
                "trailing 65th page of contiguous write_zeroes should be punched, not zero-filled"
            );
        }

        // Part B: single-block write_zeroes on a CUBESTOR_ABSENT shared-backed
        // page must keep the local offset sparse instead of allocating 4 KiB.
        let ov_dir = TempDir::new("write-zeroes-absent-shared");
        let local_dir = ov_dir.path().join("local");
        let shared_dir = ov_dir.path().join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();

        let virtual_size = 1024 * 1024u64;
        let nentries = (virtual_size / block as u64) as u32;
        let mut shared_map = vec![CUBESTOR_ABSENT; nentries as usize];
        shared_map[50] = 25;
        write_test_image(
            &shared_dir.join("ov"),
            "ov",
            block as u32,
            nentries,
            nentries,
            &shared_map,
            &[(25, 0x77u8)],
            &[25],
            CUBESTOR_G_F_FULL,
            false,
        );
        let local_path = local_dir.join("ov");
        write_test_image(
            &local_path,
            "ov",
            block as u32,
            nentries,
            nentries,
            &vec![CUBESTOR_ABSENT; nentries as usize],
            &[],
            &[],
            0,
            true,
        );

        let ov_local_dirfd = crate::io_util::open_path(
            &local_dir,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared_dir).unwrap());
        let ov_state = Arc::new(
            CubestorState::new(
                local_dir.to_string_lossy().into_owned(),
                shared_dir.to_string_lossy().into_owned(),
                false,
                ov_local_dirfd,
                shared_store,
                false,
                true,
                0,
            )
            .unwrap(),
        );
        ov_state.set_local_prealloc_window_bytes(0);

        {
            let session = ov_state.open_session("ov", false).unwrap();
            session
                .write_zeroes(block as u32, (50 * block) as u64, false, false)
                .unwrap();
            session.flush().unwrap();

            let mut buf = vec![0xFFu8; block];
            session.pread(&mut buf, (50 * block) as u64).unwrap();
            assert_eq!(buf, vec![0u8; block]);
        }
        {
            let f = fs::File::open(&local_path).unwrap();
            let info = read_header(f.as_raw_fd()).unwrap();
            let blk25_off = info.data_begin + 24u64 * block as u64;
            assert!(
                !range_is_private_written(f.as_raw_fd(), blk25_off, block as u64),
                "single-block write_zeroes on an absent shared-backed page must not allocate a 4 KiB extent in local"
            );
        }
    }

    #[test]
    fn prealloc_rollback_and_small_window_and_unaligned_write_consistency() {
        // Rollback restores prealloc_end and trims prealloc_windows.
        let dir = TempDir::new("prealloc-rollback-unaligned");
        let block = 4096usize;
        crate::backend::local::create_with_verify(
            dir.path(),
            "vol",
            8 * 1024 * 1024,
            0,
            block as u32,
            false,
        )
        .unwrap();
        let path = dir.path().join("vol");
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
        state.set_local_prealloc_window_bytes(2 * 1024 * 1024);

        {
            let session = state.open_session("vol", false).unwrap();
            {
                let mut img = write_unpoison(&session.img.inner);
                for small in [0, 1, 4095, 4096] {
                    assert!(img.plan_prealloc(0, 1, small).is_none());
                }
                let w1 = img.plan_prealloc(0, 1, 2 * 1024 * 1024).unwrap();
                let w2 = img.plan_prealloc(0, 513, 2 * 1024 * 1024).unwrap();
                assert_eq!(img.prealloc_end[0], 1024);
                assert_eq!(img.prealloc_windows, vec![(0, 1, 1024)]);

                // Rolling back w2 trims the merged window back to w1.
                img.rollback_prealloc_windows(&[w2]);
                assert_eq!(img.prealloc_end[0], 512);
                assert_eq!(img.prealloc_windows, vec![(0, 1, 512)]);
                assert!(img.plan_prealloc(0, 513, 2 * 1024 * 1024).is_some());

                // Rolling back both resets completely.
                img.rollback_prealloc_windows(&[w1, w2]);
                assert_eq!(img.prealloc_end[0], 0);
                assert!(img.prealloc_windows.is_empty());
            }

            // Unaligned partial pwrite allocates, preallocates outside lock,
            // persists accurately, and reclaims unused tail on close.
            session.pwrite(&vec![0x3Cu8; 1024], 512).unwrap();
            session.flush().unwrap();
            let mut check = vec![0xFFu8; block];
            session.pread(&mut check, 0).unwrap();
            assert_eq!(&check[..512], &vec![0u8; 512][..]);
            assert_eq!(&check[512..1536], &vec![0x3Cu8; 1024][..]);
            assert_eq!(&check[1536..], &vec![0u8; block - 1536][..]);
        }

        // Reopen and verify data survived close-time prealloc reclamation.
        let session2 = state.open_session("vol", true).unwrap();
        let mut check2 = vec![0xFFu8; block];
        session2.pread(&mut check2, 0).unwrap();
        assert_eq!(&check2[..512], &vec![0u8; 512][..]);
        assert_eq!(&check2[512..1536], &vec![0x3Cu8; 1024][..]);
        assert_eq!(&check2[1536..], &vec![0u8; block - 1536][..]);
        drop(session2);
        let blocks_after = std::os::unix::fs::MetadataExt::blocks(&fs::metadata(&path).unwrap());
        assert!(
            blocks_after * 512 < 2 * 1024 * 1024,
            "unused 2 MiB prealloc tail after unaligned write should be reclaimed (blocks={blocks_after})"
        );
    }

    #[test]
    fn plan_prealloc_stops_before_allocated_bit_and_epoch_reconciles_concurrent_reclaim() {
        let dir = TempDir::new("prealloc-stop-epoch");
        let block = 4096usize;
        crate::backend::local::create(dir.path(), "vol", 8 * 1024 * 1024, 0, block as u32).unwrap();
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
        state.set_local_prealloc_window_bytes(2 * 1024 * 1024);
        let session = state.open_session("vol", false).unwrap();

        // 1. Mark block 10 allocated (e.g. a shared-reserved block on a fragmented
        //    non-remap overlay). Planning from block 1 must stop at block 9.
        let planned = {
            let mut img = write_unpoison(&session.img.inner);
            img.ensure_alloc_blk(0, 1).unwrap();
            let bit1 = 0usize; // blk 1
            let bit10 = 9usize; // blk 10
            img.alloc[bit1 / 8] |= 1u8 << (bit1 % 8);
            img.alloc[bit10 / 8] |= 1u8 << (bit10 % 8);
            let p = img.plan_prealloc(0, 1, 2 * 1024 * 1024).unwrap();
            assert_eq!(p.start_blk, 1);
            assert_eq!(p.end_blk, 9, "must stop before already-allocated blk 10");
            // Clear blk 10 and test epoch reconciliation: simulate reclaim_unused_prealloc
            // running between plan_prealloc and finish_prealloc_ranges.
            img.alloc[bit10 / 8] &= !(1u8 << (bit10 % 8));
            let epoch = img.prealloc_epoch.load(Ordering::Acquire);
            img.reclaim_unused_prealloc();
            assert!(img.prealloc_windows.is_empty());
            (img.local_fd.as_raw_fd(), p, epoch)
        };

        // Calling finish_prealloc_ranges with the stale epoch must reclaim the
        // tail immediately and reset prealloc_end so neither leaked tails nor
        // stale frontier suppression remain.
        let epoch_after_reclaim = read_unpoison(&session.img.inner)
            .prealloc_epoch
            .load(Ordering::Acquire);
        session.finish_prealloc_ranges(planned.0, &[planned.1], planned.2);
        {
            let img = read_unpoison(&session.img.inner);
            assert!(img.prealloc_windows.is_empty());
            assert_eq!(img.prealloc_end[0], 0);
            assert!(img.prealloc_epoch.load(Ordering::Acquire) > epoch_after_reclaim);
        }
    }

    #[test]
    fn record_prealloc_window_checks_lower_bound_before_merging() {
        let dir = TempDir::new("prealloc-window-bounds");
        let block = 4096usize;
        crate::backend::local::create(dir.path(), "vol", 8 * 1024 * 1024, 0, block as u32).unwrap();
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
        let mut img = write_unpoison(&session.img.inner);
        img.record_prealloc_window(0, 100, 200);
        // Disjoint earlier range must NOT merge into (0, 100, 200).
        img.record_prealloc_window(0, 10, 20);
        assert_eq!(img.prealloc_windows, vec![(0, 100, 200), (0, 10, 20)]);

        // Adjacent lower range merges and expands lower bound.
        img.record_prealloc_window(0, 5, 9);
        assert_eq!(img.prealloc_windows, vec![(0, 100, 200), (0, 5, 20)]);

        // Overlapping range expanding both bounds merges cleanly.
        img.record_prealloc_window(0, 1, 30);
        assert_eq!(img.prealloc_windows, vec![(0, 100, 200), (0, 1, 30)]);
    }

    #[test]
    fn write_zeroes_single_block_on_preallocated_unwritten_extent_zero_fills_in_place() {
        let dir = TempDir::new("zero-unwritten-prealloc");
        let block = 4096usize;
        crate::backend::local::create(dir.path(), "vol", 8 * 1024 * 1024, 0, block as u32).unwrap();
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
        state.set_local_prealloc_window_bytes(2 * 1024 * 1024);
        let session = state.open_session("vol", false).unwrap();

        // Cross the 256 KiB ramp-up threshold so blocks 64..=71 land inside
        // the preallocated unwritten extent, then issue a single-block discard
        // on page 67 BEFORE flush/fdatasync.
        session.pwrite(&vec![0x5Au8; 72 * block], 0).unwrap();
        session
            .write_zeroes(block as u32, 67 * block as u64, true, false)
            .unwrap();

        let (fd, blk_off) = {
            let img = read_unpoison(&session.img.inner);
            let ent = img.local_map_get(67u64).unwrap();
            let blk = cubestor_block(ent);
            assert!(blk > 0);
            (
                img.local_fd.as_raw_fd(),
                img.chunk_data_begin(0) + u64::from(blk - 1) * block as u64,
            )
        };
        session.flush().unwrap();
        // Single-block discard must have zero-filled in place (not punched a hole).
        assert!(
            probe_range_extents(fd, blk_off, block as u64).is_private_written(),
            "single-block discard inside preallocated extent should zero-fill in place"
        );
        let mut readback = vec![0xFFu8; block];
        session.pread(&mut readback, 67 * block as u64).unwrap();
        assert_eq!(readback, vec![0u8; block]);
    }

    fn make_overlay_pair_for_test(
        dir: &Path,
        name: &str,
        size: u64,
        block_size: u32,
    ) -> (PathBuf, PathBuf) {
        make_overlay_pair_with_verify(dir, name, size, block_size, false)
    }

    fn make_overlay_pair_with_verify(
        dir: &Path,
        name: &str,
        size: u64,
        block_size: u32,
        verify: bool,
    ) -> (PathBuf, PathBuf) {
        let local_dir = dir.join("local");
        let shared_dir = dir.join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();
        crate::backend::local::create_with_verify(&local_dir, name, size, 0, block_size, verify)
            .unwrap();
        fs::copy(local_dir.join(name), shared_dir.join(name)).unwrap();
        for (idx, p) in [local_dir.join(name), shared_dir.join(name)]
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
        (local_dir, shared_dir)
    }

    #[test]
    fn failed_partial_delta_releases_unpublished_block() {
        let dir = TempDir::new("partial-delta");
        let s = flush_test_session(&dir);
        inject_mirror_fault(read_unpoison(&s.img.inner).bitmap_begin, 0);
        assert_eq!(s.pwrite(&[42; 512], 0).unwrap_err().errno, libc::ENOSPC);
        {
            let img = read_unpoison(&s.img.inner);
            assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_ABSENT);
            assert!(!img.delta_test(0u64).unwrap());
            assert_eq!(img.alloc[0], 0);
        }
        s.pwrite(&[42; 512], 0).unwrap();
        assert_eq!(map_word(&dir.path().join("vol"), 0), 1);
        s.flush().unwrap();
        assert_eq!(s.state.check_write("vol").unwrap_err().errno, libc::EIO);
        s.state
            .set_local_flags("vol", CUBESTOR_L_F_READONLY)
            .unwrap();
        drop(s);
        let s = open_verified_session(&dir);
        assert!(s
            .state
            .check_write("vol")
            .unwrap_err()
            .message
            .contains("WRITE_ERROR_SEEN"));
        assert!(crate::backend::local::clone_with_cache(
            dir.path(),
            "vol",
            "bad-clone",
            0,
            false,
            Default::default(),
            false
        )
        .is_err());
        assert!(!dir.path().join("bad-clone").exists());
    }

    #[test]
    fn local_clone_rechecks_parent_after_copy_and_removes_failed_child() {
        use crate::backend::local;

        let dir = TempDir::new("local-clone-write-error");
        let s = flush_test_session(&dir);
        s.pwrite(&[42; 4096], 0).unwrap();
        s.flush().unwrap();
        s.state.check_write("vol").unwrap();
        // Deliver a delayed writebehind error after the clean header has
        // already been copied. No new device write races the clone.
        let parent = Arc::clone(&s);
        local::AFTER_CLONE_COPY.set(Some(Box::new(move || {
            let img = read_unpoison(&parent.img.inner);
            parent.img.data_io.write_error.record(
                &img.local_fd,
                "vol",
                &std::io::Error::from_raw_os_error(libc::ENOSPC),
            );
        })));
        let err = local::clone(dir.path(), "vol", "child", 0, false).unwrap_err();
        assert_eq!(err.code, Some(crate::ErrorCode::VolumeWriteErrorSeen));
        assert!(!dir.path().join("child").exists());
        assert_ne!(
            file_header(&dir.path().join("vol")).local_flags & CUBESTOR_L_F_WRITE_ERROR_SEEN,
            0
        );
        assert!(local::clone(dir.path(), "vol", "child", 0, false).is_err());
        assert!(!dir.path().join("child").exists());
    }

    #[test]
    fn emergency_retries_busy_images_and_only_releases_unused_preallocation() {
        let dir = TempDir::new("emergency-prealloc");
        crate::backend::local::create(dir.path(), "vol", 8 << 20, 0, 4096).unwrap();
        let s = open_verified_session(&dir);
        let data = vec![0x5a; 256 << 10];
        s.pwrite(&data, 0).unwrap();
        s.state.emergency.active.store(true, Ordering::Relaxed);
        {
            let img = read_unpoison(&s.img.inner);
            assert!(s.state.release_unused_prealloc());
            if !s.img.prealloc_disabled.load(Ordering::Relaxed) {
                assert!(!img.prealloc_windows.is_empty());
            }
        }
        assert!(!s.state.release_unused_prealloc());
        s.pwrite(&data, data.len() as u64).unwrap();
        assert!(read_unpoison(&s.img.inner).prealloc_windows.is_empty());
        s.state.check_write("vol").unwrap();
        let mut actual = vec![0; 2 * data.len()];
        s.pread(&mut actual, 0).unwrap();
        assert_eq!(actual, data.repeat(2));
    }

    #[test]
    fn emergency_sync_failure_is_sticky_even_after_successful_retry() {
        let dir = TempDir::new("emergency-sync-error");
        let s = flush_test_session(&dir);
        s.pwrite(&[0x5a; 4096], 0).unwrap();
        s.state.emergency.active.store(true, Ordering::Relaxed);
        // /dev/full rejects fdatasync and cannot store the marker. Restore
        // the image fd to test that the next flush retries persistence.
        let full = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open("/dev/full")
            .unwrap();
        let original = std::mem::replace(
            &mut write_unpoison(&s.img.inner).local_fd,
            Arc::new(full.into()),
        );
        assert_eq!(s.state.check_write("vol").unwrap(), WriteCheck::NeedFlush);
        let failure = s.flush().unwrap_err();
        assert_ne!(failure.code, Some(crate::ErrorCode::VolumeWriteErrorSeen));
        write_unpoison(&s.img.inner).local_fd = original;
        assert!(read_unpoison(&s.img.inner).dirty());
        s.state.emergency.active.store(false, Ordering::Relaxed);
        let marked = s.state.check_write("vol").unwrap_err();
        assert_eq!(marked.code, Some(crate::ErrorCode::VolumeWriteErrorSeen));
        assert_eq!(marked.errno, libc::EIO);
        s.flush().unwrap();
        assert_ne!(
            file_header(&dir.path().join("vol")).local_flags & CUBESTOR_L_F_WRITE_ERROR_SEEN,
            0
        );
    }

    #[test]
    fn live_sync_error_reaches_attached_image_and_survives_policy_changes() {
        let dir = TempDir::new("live-sync-write-error");
        let s = flush_test_session(&dir);
        s.pwrite(&[1; 4096], 0).unwrap();
        s.state.check_write("vol").unwrap();
        let path = dir.path().join("vol");
        let begin = file_header(&path).local_header_begin;
        let fd = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&path)
            .unwrap()
            .into();
        crate::backend::overlay::persist_write_error(&fd, begin).unwrap();
        assert_eq!(s.state.check_write("vol").unwrap_err().errno, libc::EIO);
        s.state
            .set_local_flags("vol", CUBESTOR_L_F_READONLY)
            .unwrap();
        let expected = CUBESTOR_L_F_WRITE_ERROR_SEEN | CUBESTOR_L_F_READONLY;
        assert_eq!(file_header(&path).local_flags & expected, expected);
    }

    #[test]
    fn check_write_reports_emergency_without_flushing_or_waiting_for_image_lock() {
        let dir = TempDir::new("check-write");
        let s = flush_test_session(&dir);
        assert_eq!(
            s.state.check_write("absent").unwrap_err().errno,
            libc::ENOENT
        );
        assert!(s.pwrite(&[1], s.virtual_size).is_err());
        assert!(s.write_zeroes(512, 1, true, false).is_err());
        s.pwrite(&[1; 4096], 0).unwrap();
        assert_eq!(s.state.check_write("vol").unwrap(), WriteCheck::Ready);
        assert!(read_unpoison(&s.img.inner).dirty());
        s.state.emergency.active.store(true, Ordering::Relaxed);
        assert_eq!(s.prealloc_window_bytes(), 0);
        std::thread::scope(|scope| {
            let (tx, rx) = std::sync::mpsc::channel();
            let img = write_unpoison(&s.img.inner);
            let state = &s.state;
            scope.spawn(move || tx.send(state.check_write("vol")).unwrap());
            let status = rx.recv_timeout(std::time::Duration::from_secs(2)).unwrap();
            assert_eq!(status.unwrap(), WriteCheck::NeedFlush);
            assert!(img.dirty());
        });
        s.flush().unwrap();
        assert_eq!(s.state.check_write("vol").unwrap(), WriteCheck::NeedFlush);
        assert!(!read_unpoison(&s.img.inner).dirty());
        s.pwrite(&[2; 4096], 0).unwrap();
        s.state.emergency.active.store(false, Ordering::Relaxed);
        assert_ne!(s.prealloc_window_bytes(), 0);
        assert_eq!(s.state.check_write("vol").unwrap(), WriteCheck::Ready);
        assert!(read_unpoison(&s.img.inner).dirty());
        s.flush().unwrap();
        assert!(!read_unpoison(&s.img.inner).dirty());
    }

    fn open_verified_session(dir: &TempDir) -> ExportSession {
        let state = Arc::new(
            CubestorState::open_local(
                dir.path().to_string_lossy().into_owned(),
                fs::File::open(dir.path()).unwrap().into(),
                false,
            )
            .unwrap(),
        );
        state.set_verify_policy(VerifyPolicy::Error);
        state.open_session("vol", false).unwrap()
    }

    #[test]
    fn failed_overwrite_crc_finishes_mixed_batch_without_publishing_new_blocks() {
        let dir = TempDir::new("mixed-crc");
        crate::backend::local::create_with_verify(dir.path(), "vol", 65536, 0, 4096, true).unwrap();
        let s = open_verified_session(&dir);
        s.pwrite(&[1; 4096], 0).unwrap();
        s.pwrite(&[2; 4096], 8192).unwrap();
        let crc = {
            let img = read_unpoison(&s.img.inner);
            img.mirror_bytes(img.bitmap_begin, &[0]).unwrap();
            chunk_crc_begin(img.chunk_meta_at(0), img.chunk_blocks, img.block_size)
        };
        inject_mirror_fault(crc, 0);
        assert_eq!(s.pwrite(&[3; 3 * 4096], 0).unwrap_err().errno, libc::ENOSPC);
        let mut buf = [0xff; 3 * 4096];
        s.pread(&mut buf, 0).unwrap();
        assert_eq!(&buf[..4096], &[3; 4096]);
        assert_eq!(&buf[4096..8192], &[0; 4096]);
        assert_eq!(&buf[8192..], &[3; 4096]);
        let img = read_unpoison(&s.img.inner);
        assert!(img.delta_test(0u64).unwrap());
        assert!(img.delta_test(2u64).unwrap());
        assert_eq!(img.local_map_get(1u64).unwrap(), CUBESTOR_ABSENT);
        assert_eq!(img.alloc[0], 3);
    }

    #[test]
    fn short_map_write_preserves_verified_prefix_and_releases_suffix() {
        let dir = TempDir::new("short-map");
        crate::backend::local::create_with_verify(dir.path(), "vol", 65536, 0, 4096, true).unwrap();
        {
            let s = open_verified_session(&dir);
            s.write_zeroes(4096, 4096, false, false).unwrap();
            let off = chunk_map_begin(read_unpoison(&s.img.inner).chunk_meta_at(0));
            // One whole entry followed by a torn transition from ZERO to block 2.
            inject_mirror_fault(off, 5);
            assert_eq!(
                s.pwrite(&[42; 3 * 4096], 0).unwrap_err().errno,
                libc::ENOSPC
            );
            s.flush().unwrap();
        }
        let s = open_verified_session(&dir);
        let mut buf = [0xff; 3 * 4096];
        s.pread(&mut buf, 0).unwrap();
        assert_eq!(&buf[..4096], &[42; 4096]);
        assert_eq!(&buf[4096..], &[0; 8192]);
        {
            let mut img = write_unpoison(&s.img.inner);
            img.ensure_alloc_blk(0, 1).unwrap();
            assert_eq!(img.alloc[0], 1);
            assert!(img.delta_test(0u64).unwrap());
            assert_eq!(img.local_map_get(1u64).unwrap(), CUBESTOR_ZERO);
            assert_eq!(img.local_map_get(2u64).unwrap(), CUBESTOR_ABSENT);
        }
        s.pwrite(&[7; 8192], 4096).unwrap();
        assert_eq!(map_word(&dir.path().join("vol"), 1), 2);
    }

    #[test]
    fn failed_delta_precedes_overwrite_and_zeroes() {
        let dir = TempDir::new("overwrite-delta");
        let s = flush_test_session(&dir);
        s.pwrite(&[7; 4096], 0).unwrap();
        let off = {
            let img = read_unpoison(&s.img.inner);
            // A clone starts with an existing local mapping and a clear delta.
            img.mirror_bytes(img.bitmap_begin, &[0]).unwrap();
            img.bitmap_begin
        };
        for zero in [false, true] {
            inject_mirror_fault(off, 0);
            let result = if zero {
                s.write_zeroes(4096, 0, false, false)
            } else {
                s.pwrite(&[42; 4096], 0)
            };
            assert_eq!(result.unwrap_err().errno, libc::ENOSPC);
            let mut buf = [0; 4096];
            s.pread(&mut buf, 0).unwrap();
            assert_eq!(buf, [7; 4096]);
        }
        inject_mirror_fault(off, 0);
        assert_eq!(
            s.write_zeroes(4096, 4096, false, false).unwrap_err().errno,
            libc::ENOSPC
        );
        assert_eq!(map_word(&dir.path().join("vol"), 1), CUBESTOR_ABSENT);
        assert!(s.state.check_write("vol").is_err());
    }

    #[test]
    fn partial_coalesced_overwrite_and_zero_reconcile_crcs() {
        let dir = TempDir::new("partial-run-crc");
        crate::backend::local::create_with_verify(dir.path(), "vol", 65536, 0, 4096, true).unwrap();
        {
            let s = open_verified_session(&dir);
            s.pwrite(&[0x11; 3 * 4096], 0).unwrap();
            let data_begin = read_unpoison(&s.img.inner)
                .data_begin_for_page(0u64)
                .unwrap();
            // Fail mid-run after writing 1 full block + 512 bytes of block 2.
            FAIL_DATA_WRITE.set(Some(DataWriteFault {
                at: data_begin,
                write_off: 0,
                write_len: 4096 + 512,
                reported: 4096 + 512,
                errno: libc::ENOSPC,
            }));
            assert_eq!(
                s.pwrite(&[0x22; 3 * 4096], 0).unwrap_err().errno,
                libc::ENOSPC
            );
            let mut buf = [0u8; 3 * 4096];
            s.pread(&mut buf, 0).unwrap();
            assert_eq!(&buf[..4096], &[0x22; 4096]);
            assert_eq!(&buf[4096..4096 + 512], &[0x22; 512]);
            assert_eq!(&buf[4096 + 512..8192], &[0x11; 4096 - 512]);
            assert_eq!(&buf[8192..], &[0x11; 4096]);

            // Fail mid-run during coalesced zero-fill (NO_HOLE -> pwrite zeroes).
            FAIL_DATA_WRITE.set(Some(DataWriteFault {
                at: data_begin,
                write_off: 0,
                write_len: 4096 + 1024,
                reported: 4096 + 1024,
                errno: libc::ENOSPC,
            }));
            assert_eq!(
                s.write_zeroes(2 * 4096, 0, false, true).unwrap_err().errno,
                libc::ENOSPC
            );
            s.pread(&mut buf, 0).unwrap();
            assert_eq!(&buf[..4096], &[0u8; 4096]);
            assert_eq!(&buf[4096..4096 + 1024], &[0u8; 1024]);
            assert_eq!(&buf[4096 + 1024..8192], &[0x11; 4096 - 1024]);

            // Fail mid-run during coalesced hole punch after punching block 1.
            s.pwrite(&[0x33; 2 * 4096], 0).unwrap();
            FAIL_PUNCH_HOLE.set(Some((data_begin, 4096)));
            assert_eq!(
                s.write_zeroes(2 * 4096, 0, false, false).unwrap_err().errno,
                libc::EIO
            );
            s.flush().unwrap();
        }
        // Reopen and verify all pages pass strict CRC verification.
        let s = open_verified_session(&dir);
        let mut buf = [0xff; 3 * 4096];
        s.pread(&mut buf, 0).unwrap();
        assert_eq!(&buf[..4096], &[0u8; 4096]);
        assert_eq!(&buf[4096..8192], &[0x33; 4096]);
        assert_eq!(&buf[8192..], &[0x11; 4096]);
    }

    #[test]
    fn direct_eio_coalesced_overwrite_and_zero_reconcile_full_run() {
        let dir = TempDir::new("direct-eio-crc");
        crate::backend::local::create_with_verify(dir.path(), "vol", 65536, 0, 4096, true).unwrap();
        let open_writearound = || {
            let state = Arc::new(
                CubestorState::open_local(
                    dir.path().to_string_lossy().into_owned(),
                    fs::File::open(dir.path()).unwrap().into(),
                    false,
                )
                .unwrap(),
            );
            state.set_verify_policy(VerifyPolicy::Error);
            state.set_local_cache_policy(LocalCachePolicy::WriteAround);
            state.open_session("vol", false).unwrap()
        };
        {
            let s = open_writearound();
            s.pwrite(&[0x11; 3 * 4096], 0).unwrap();
            let data_begin = read_unpoison(&s.img.inner)
                .data_begin_for_page(0u64)
                .unwrap();
            // Simulate O_DIRECT parallel BIO failure: BIO 0 fails (-EIO, written == 0)
            // while BIO 1 overwrites block 2 on disk.
            FAIL_DATA_WRITE.set(Some(DataWriteFault {
                at: data_begin,
                write_off: 4096,
                write_len: 4096,
                reported: 0,
                errno: libc::EIO,
            }));
            assert_eq!(s.pwrite(&[0x22; 3 * 4096], 0).unwrap_err().errno, libc::EIO);
            let mut buf = [0u8; 3 * 4096];
            s.pread(&mut buf, 0).unwrap();
            assert_eq!(&buf[..4096], &[0x11; 4096]);
            assert_eq!(&buf[4096..8192], &[0x22; 4096]);
            assert_eq!(&buf[8192..], &[0x11; 4096]);

            // Same O_DIRECT -EIO pattern during coalesced zero-fill (NO_HOLE).
            FAIL_DATA_WRITE.set(Some(DataWriteFault {
                at: data_begin,
                write_off: 4096,
                write_len: 4096,
                reported: 0,
                errno: libc::EIO,
            }));
            assert_eq!(
                s.write_zeroes(3 * 4096, 0, false, true).unwrap_err().errno,
                libc::EIO
            );
            s.pread(&mut buf, 0).unwrap();
            assert_eq!(&buf[..4096], &[0x11; 4096]);
            assert_eq!(&buf[4096..8192], &[0u8; 4096]);
            assert_eq!(&buf[8192..], &[0x11; 4096]);
            s.flush().unwrap();
        }
        let s = open_writearound();
        let mut buf = [0xff; 3 * 4096];
        s.pread(&mut buf, 0).unwrap();
        assert_eq!(&buf[..4096], &[0x11; 4096]);
        assert_eq!(&buf[4096..8192], &[0u8; 4096]);
        assert_eq!(&buf[8192..], &[0x11; 4096]);
    }

    #[test]
    fn unrecoverable_map_repair_failure_fences_reads_and_extents() {
        let dir = TempDir::new("meta-fence-reads");
        let s = flush_test_session(&dir);
        let map_off = chunk_map_begin(read_unpoison(&s.img.inner).chunk_meta_at(0));
        // 1-byte short write of CUBESTOR_ZERO tears ABSENT (0) into block 255,
        // followed by a failed repair write at the same offset.
        inject_mirror_fault(map_off, 1);
        inject_mirror_fault(map_off, 0);
        assert_eq!(
            s.write_zeroes(4096, 0, false, false).unwrap_err().errno,
            libc::ENOSPC
        );
        assert!(read_unpoison(&s.img.inner).is_meta_fenced());
        let mut buf = [0u8; 4096];
        assert_eq!(s.pread(&mut buf, 0).unwrap_err().errno, libc::EIO);
        let mut exts = Vec::new();
        assert_eq!(
            s.collect_extents(4096, 0, false, &mut exts)
                .unwrap_err()
                .errno,
            libc::EIO
        );
        assert_eq!(s.pwrite(&[1; 4096], 0).unwrap_err().errno, libc::EIO);
    }

    #[test]
    fn failed_alloc_loaded_mirror_does_not_advance_in_memory_state() {
        let dir = TempDir::new("alloc-loaded-rollback");
        let s = flush_test_session(&dir);
        let loaded_off =
            read_unpoison(&s.img.inner).local_header_begin + CUBESTOR_LOCAL_OFF_ALLOC_LOADED as u64;
        assert_eq!(read_unpoison(&s.img.inner).alloc_loaded, 0);
        inject_mirror_fault(loaded_off, 0);
        assert_eq!(s.pwrite(&[0x55; 4096], 0).unwrap_err().errno, libc::ENOSPC);
        {
            let img = read_unpoison(&s.img.inner);
            assert_eq!(img.alloc_loaded, 0);
            assert_eq!(img.read_local_meta_u32(loaded_off).unwrap(), 0);
        }
        // Subsequent write retries mirroring alloc_loaded and persists it.
        s.pwrite(&[0x55; 4096], 0).unwrap();
        let img = read_unpoison(&s.img.inner);
        assert_eq!(img.alloc_loaded, 1);
        assert_eq!(img.read_local_meta_u32(loaded_off).unwrap(), 1);
    }

    #[test]
    fn failed_alloc_loaded_mirror_retries_on_non_remap_shared_reuse() {
        let dir = TempDir::new("alloc-loaded-shared-reuse");
        let (local, shared) = make_overlay_pair_for_test(dir.path(), "vol", 65536, 4096);
        // Populate page 0 and page 1 on the shared baseline only (local stays ABSENT).
        {
            let shared_fd = crate::io_util::open_path(
                &shared,
                libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
                0,
            )
            .unwrap();
            let shared_state = Arc::new(
                CubestorState::open_local(shared.to_string_lossy().into_owned(), shared_fd, false)
                    .unwrap(),
            );
            let ss = shared_state.open_session("vol", false).unwrap();
            ss.pwrite(&[0x77; 2 * 4096], 0).unwrap();
            ss.flush().unwrap();
        }
        let local_fd = crate::io_util::open_path(
            &local,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared).unwrap());
        let state = Arc::new(
            CubestorState::new(
                local.to_string_lossy().into_owned(),
                shared.to_string_lossy().into_owned(),
                false,
                local_fd,
                shared_store,
                false,
                false,
                0,
            )
            .unwrap(),
        );
        let s = state.open_session("vol", false).unwrap();
        let loaded_off = {
            let img = read_unpoison(&s.img.inner);
            assert!(!img.block_remap);
            assert_eq!(img.alloc_loaded, 0);
            img.local_header_begin + CUBESTOR_LOCAL_OFF_ALLOC_LOADED as u64
        };
        // First write merges shared alloc page 0 into `alloc_resident`, then fails
        // mirroring `alloc_loaded`.
        inject_mirror_fault(loaded_off, 0);
        assert_eq!(s.pwrite(&[0x88; 4096], 0).unwrap_err().errno, libc::ENOSPC);
        {
            let img = read_unpoison(&s.img.inner);
            assert!(page_bit_test(&img.alloc_resident, 0));
            assert_eq!(img.alloc_loaded, 0);
            assert_eq!(img.read_local_meta_u32(loaded_off).unwrap(), 0);
        }
        // Retrying a shared-mapped page in the same resident alloc page must still
        // advance and persist `alloc_loaded` even though `mark_allocated` sees the
        // merged bit already set.
        s.pwrite(&[0x99; 4096], 4096).unwrap();
        let img = read_unpoison(&s.img.inner);
        assert_eq!(img.alloc_loaded, 1);
        assert_eq!(img.read_local_meta_u32(loaded_off).unwrap(), 1);
    }

    #[test]
    fn failed_stamp_device_write_retries_reclaimable_and_timestamp() {
        let dir = TempDir::new("stamp-retry");
        let s = flush_test_session(&dir);
        s.pwrite(&[0x11; 4096], 0).unwrap();
        let (flags_off, dev_time_off) = {
            let mut img = write_unpoison(&s.img.inner);
            let flags_off = img.local_header_begin + CUBESTOR_LOCAL_OFF_FLAGS as u64;
            let dev_time_off = img.local_header_begin + CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME as u64;
            img.reclaimable = true;
            img.mirror_local_flags().unwrap();
            img.stamped_dev_write_sec.store(0, Ordering::Release);
            img.mirror_u64(dev_time_off, 0).unwrap();
            (flags_off, dev_time_off)
        };

        // Failing the flags mirror must keep `reclaimable` set and skip caching the stamp.
        inject_mirror_fault(flags_off, 0);
        s.pwrite(&[0x22; 4096], 0).unwrap();
        {
            let mut img = write_unpoison(&s.img.inner);
            assert!(img.reclaimable);
            assert_eq!(img.stamped_dev_write_sec.load(Ordering::Acquire), 0);
            // Reset DEV_WRITE_TIME to 0 before testing a DEV_WRITE_TIME failure in the same second.
            img.mirror_u64(dev_time_off, 0).unwrap();
        }

        // Failing DEV_WRITE_TIME clears RECLAIMABLE but must not cache stamped_dev_write_sec.
        inject_mirror_fault(dev_time_off, 0);
        s.pwrite(&[0x33; 4096], 0).unwrap();
        {
            let img = read_unpoison(&s.img.inner);
            assert!(!img.reclaimable);
            assert_eq!(img.stamped_dev_write_sec.load(Ordering::Acquire), 0);
            assert_eq!(
                img.meta.as_ref().unwrap().load_u64(dev_time_off as usize),
                Some(0)
            );
        }

        // Next write within the same second takes the fast path and retries DEV_WRITE_TIME.
        s.pwrite(&[0x44; 4096], 0).unwrap();
        let img = read_unpoison(&s.img.inner);
        let stamped = img.stamped_dev_write_sec.load(Ordering::Acquire);
        assert_ne!(stamped, 0);
        assert_eq!(
            img.meta.as_ref().unwrap().load_u64(dev_time_off as usize),
            Some(stamped)
        );
    }

    #[test]
    fn failed_stamp_device_write_guards_reclaimable_and_retries_on_flush() {
        let dir = TempDir::new("stamp-guard-flush");
        let (local, shared) = make_overlay_pair_for_test(dir.path(), "vol", 65536, 4096);
        mark_prepared_delta_pair(&local, &shared, "vol");
        let local_fd = crate::io_util::open_path(
            &local,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared).unwrap());
        let state = Arc::new(
            CubestorState::new(
                local.to_string_lossy().into_owned(),
                shared.to_string_lossy().into_owned(),
                false,
                local_fd,
                shared_store,
                false,
                false,
                0,
            )
            .unwrap(),
        );
        let s = state.open_session("vol", false).unwrap();
        let (flags_off, dev_time_off) = {
            let img = read_unpoison(&s.img.inner);
            (
                img.local_header_begin + CUBESTOR_LOCAL_OFF_FLAGS as u64,
                img.local_header_begin + CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME as u64,
            )
        };
        // Commit a device write whose DEV_WRITE_TIME mirror fails.
        inject_mirror_fault(dev_time_off, 0);
        s.pwrite(&[0xaa; 4096], 0).unwrap();
        {
            let img = read_unpoison(&s.img.inner);
            assert!(img.dev_written);
            assert_eq!(img.stamped_dev_write_sec.load(Ordering::Acquire), 0);
            assert_eq!(
                img.meta.as_ref().unwrap().load_u64(dev_time_off as usize),
                Some(0)
            );
        }
        // Even with DEV_WRITE_TIME == 0 on disk, set_local_flags(RECLAIMABLE) must fail.
        assert_eq!(
            state
                .set_local_flags("vol", CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE)
                .unwrap_err()
                .errno,
            libc::EINVAL
        );
        // If DEV_WRITE_TIME still fails during flush, flush must report the error.
        inject_mirror_fault(dev_time_off, 0);
        assert_eq!(s.flush().unwrap_err().errno, libc::ENOSPC);
        // Once space recovers, flush retries and persists DEV_WRITE_TIME without another write.
        s.flush().unwrap();
        {
            let img = read_unpoison(&s.img.inner);
            let stamped = img.stamped_dev_write_sec.load(Ordering::Acquire);
            assert_ne!(stamped, 0);
            assert_eq!(
                img.meta.as_ref().unwrap().load_u64(dev_time_off as usize),
                Some(stamped)
            );
        }
        // If clearing RECLAIMABLE fails during flush, flush must also fail and keep it pending.
        {
            let mut img = write_unpoison(&s.img.inner);
            img.reclaimable = true;
            img.mirror_local_flags().unwrap();
        }
        inject_mirror_fault(flags_off, 0);
        assert_eq!(s.flush().unwrap_err().errno, libc::ENOSPC);
        assert!(read_unpoison(&s.img.inner).reclaimable);
        s.flush().unwrap();
        assert!(!read_unpoison(&s.img.inner).reclaimable);
    }

    #[test]
    fn failed_fresh_batch_write_does_not_stamp_delta_device_write() {
        let dir = TempDir::new("fresh-write-no-stamp");
        let (local, shared) = make_overlay_pair_for_test(dir.path(), "vol", 65536, 4096);
        mark_prepared_delta_pair(&local, &shared, "vol");
        let local_fd = crate::io_util::open_path(
            &local,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared).unwrap());
        let state = Arc::new(
            CubestorState::new(
                local.to_string_lossy().into_owned(),
                shared.to_string_lossy().into_owned(),
                false,
                local_fd,
                shared_store,
                false,
                false,
                0,
            )
            .unwrap(),
        );
        let s = state.open_session("vol", false).unwrap();
        let (data_begin, dev_time_off) = {
            let img = read_unpoison(&s.img.inner);
            (
                img.data_begin_for_page(0u64).unwrap(),
                img.local_header_begin + CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME as u64,
            )
        };
        FAIL_DATA_WRITE.set(Some(DataWriteFault {
            at: data_begin,
            write_off: 0,
            write_len: 0,
            reported: 0,
            errno: libc::ENOSPC,
        }));
        assert_eq!(s.pwrite(&[0x55; 4096], 0).unwrap_err().errno, libc::ENOSPC);
        {
            let img = read_unpoison(&s.img.inner);
            assert!(!img.dev_written);
            assert_eq!(img.stamped_dev_write_sec.load(Ordering::Acquire), 0);
            assert_eq!(
                img.meta.as_ref().unwrap().load_u64(dev_time_off as usize),
                Some(0)
            );
            assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_ABSENT);
            assert_eq!(img.alloc[0], 0);
        }
        // Volume remains logically unmodified and can still be marked READONLY | RECLAIMABLE.
        state
            .set_local_flags("vol", CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE)
            .unwrap();
    }

    mod cold_read {
        use super::*;
        use crate::backend::overlay::{OverlayBackend, OverlayOptions};
        use std::sync::mpsc;
        use std::time::Duration;

        const BS: usize = 4096;
        const TIMEOUT: Duration = Duration::from_secs(5);

        // Stop one data read after obtaining its bytes, not the preceding map lookup.
        struct PausedVolume {
            inner: Arc<dyn SharedVolume>,
            offset: u64,
            gate: Mutex<Option<(mpsc::Sender<usize>, mpsc::Receiver<()>)>>,
        }

        impl SharedVolume for PausedVolume {
            fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
                self.inner.read_at(offset, buf)?;
                if offset == self.offset {
                    let gate = lock_unpoison(&self.gate).take();
                    if let Some((started, resume)) = gate {
                        started.send(buf.len()).unwrap();
                        resume.recv_timeout(TIMEOUT).expect("resume shared read");
                    }
                }
                Ok(())
            }

            fn write_at(&self, _: u64, _: &[u8]) -> io::Result<()> {
                panic!("device writes must stay local")
            }

            fn get_size(&self) -> io::Result<u64> {
                self.inner.get_size()
            }

            fn sync_data(&self) -> io::Result<()> {
                panic!("device flush must stay local")
            }
        }

        fn session(tmp: &TempDir, verify: bool) -> ExportSession {
            let (local, shared) =
                make_overlay_pair_with_verify(tmp.path(), "vol", 4 << 20, BS as u32, verify);
            // Seed two runs separated by a hole before opening the baseline read-only.
            {
                let state = CubestorState::open_local(
                    shared.to_string_lossy().into_owned(),
                    fs::File::open(&shared).unwrap().into(),
                    false,
                )
                .unwrap();
                let seed = Arc::new(state).open_session("vol", false).unwrap();
                seed.pwrite(&[0x11; 2 * BS], 0).unwrap();
                seed.pwrite(&[0x33; BS], 3 * BS as u64).unwrap();
                seed.flush().unwrap();
            }
            let backend = OverlayBackend::open_with_options(
                &local,
                &shared,
                OverlayOptions {
                    cache_shared: true,
                    ..Default::default()
                },
            )
            .unwrap();
            backend.state.set_verify_policy(VerifyPolicy::Error);
            backend
                .state
                .set_local_cache_policy(LocalCachePolicy::WriteBack);
            backend.state.open_session("vol", false).unwrap()
        }

        fn while_reading(
            s: &ExportSession,
            pause_page: u64,
            pages: usize,
            concurrent: impl FnOnce(usize),
        ) -> Vec<u8> {
            let (started, ready) = mpsc::channel();
            let (resume, paused) = mpsc::channel();
            {
                let mut img = write_unpoison(&s.img.inner);
                let sr = img.shared_reader().unwrap();
                let block = cubestor_block(sr.map_get(pause_page).unwrap());
                img.shared = Some(Arc::new(PausedVolume {
                    inner: img.shared.take().unwrap(),
                    offset: img.data_begin + u64::from(block - 1) * BS as u64,
                    gate: Mutex::new(Some((started, paused))),
                }));
            }
            std::thread::scope(|scope| {
                let reader = scope.spawn(|| {
                    let mut buf = vec![0; pages * BS];
                    s.pread(&mut buf, 0).unwrap();
                    buf
                });
                let len = ready.recv_timeout(TIMEOUT).expect("shared read started");
                let unlocked = s.img.inner.try_write().is_ok();
                if unlocked {
                    concurrent(len);
                }
                resume.send(()).unwrap();
                let data = reader.join().unwrap();
                assert!(unlocked, "shared data I/O held the image lock");
                data
            })
        }

        #[test]
        fn stalled_run_allows_copyup_and_write_and_discards_lookahead() {
            let tmp = TempDir::new("cold-read-progress");
            let s = session(&tmp, false);
            let got = while_reading(&s, 0, 3, |len| {
                assert_eq!(len, 2 * BS);
                let mut other = [0; BS];
                s.pread(&mut other, 3 * BS as u64).unwrap();
                assert_eq!(other, [0x33; BS]);
                let ent = read_unpoison(&s.img.inner).local_map_get(3u64).unwrap();
                assert_ne!(ent & CUBESTOR_FROM_SHARED, 0);
                // The run builder already looked up page 2 as a hole.
                s.pwrite(&[0x22; BS], 2 * BS as u64).unwrap();
            });
            assert_eq!(&got[..2 * BS], &[0x11; 2 * BS]);
            assert_eq!(&got[2 * BS..], &[0x22; BS]);
            let img = read_unpoison(&s.img.inner);
            for page in 0..2u64 {
                assert_ne!(img.local_map_get(page).unwrap() & CUBESTOR_FROM_SHARED, 0);
            }
        }

        #[test]
        fn local_overwrite_wins_over_late_copyup() {
            let tmp = TempDir::new("cold-read-write");
            let s = session(&tmp, false);
            while_reading(&s, 0, 1, |_| s.pwrite(&[0xbb; BS], 0).unwrap());
            let mut buf = [0; BS];
            s.pread(&mut buf, 0).unwrap();
            assert_eq!(buf, [0xbb; BS]);
            let ent = read_unpoison(&s.img.inner).local_map_get(0u64).unwrap();
            assert_eq!(ent & CUBESTOR_FROM_SHARED, 0);
        }

        #[test]
        fn low_space_during_unlocked_read_skips_pending_copyups() {
            let tmp = TempDir::new("cold-read-pressure");
            let s = session(&tmp, true);
            let paused = Arc::new(AtomicBool::new(false));
            s.state.cache_fill_paused.set(Arc::clone(&paused)).unwrap();
            let got = while_reading(&s, 3, 4, |_| paused.store(true, Ordering::Relaxed));
            assert_eq!(&got[..2 * BS], &[0x11; 2 * BS]);
            assert_eq!(&got[3 * BS..], &[0x33; BS]);
            let img = read_unpoison(&s.img.inner);
            for page in [0u64, 1, 3] {
                assert_eq!(img.local_map_get(page).unwrap(), CUBESTOR_ABSENT);
            }
        }

        #[test]
        fn local_zero_wins_over_late_copyup() {
            let tmp = TempDir::new("cold-read-zero");
            let s = session(&tmp, true);
            while_reading(&s, 0, 1, |_| {
                s.write_zeroes(BS as u32, 0, false, false).unwrap();
            });
            let mut buf = [0xff; BS];
            s.pread(&mut buf, 0).unwrap();
            assert_eq!(buf, [0; BS]);
            // Non-remap zeroes reuse the shared block number in the local layer.
            let img = read_unpoison(&s.img.inner);
            let sr = img.shared_reader().unwrap();
            let block = cubestor_block(sr.map_get(0u64).unwrap());
            assert_eq!(img.local_map_get(0u64).unwrap(), block);
            sr.read_data(0u64, block, &mut buf).unwrap();
            sr.verify_page_crc(0u64, &buf, VerifyPolicy::Error).unwrap();
            assert_eq!(buf, [0x11; BS]);
        }

        #[test]
        fn failed_copyup_crc_and_cached_promotion_leave_baseline_readable() {
            let tmp = TempDir::new("copyup-commit");
            let s = session(&tmp, true);
            let paused = Arc::new(AtomicBool::new(false));
            s.state.cache_fill_paused.set(Arc::clone(&paused)).unwrap();
            let (crc, map) = {
                let mut img = write_unpoison(&s.img.inner);
                img.block_remap = true;
                let meta = img.chunk_meta_at(0);
                (
                    chunk_crc_begin(meta, img.chunk_blocks, img.block_size),
                    chunk_map_begin(meta),
                )
            };
            // Sparse metadata ENOSPC during optional copy-up must not fail the
            // already-successful shared read; it releases claims and pauses fills.
            inject_mirror_fault(crc + 4, 0);
            let mut buf = [0; 2 * BS];
            s.pread(&mut buf, 0).unwrap();
            assert_eq!(buf, [0x11; 2 * BS]);
            assert!(paused.load(Ordering::Relaxed));
            {
                let img = read_unpoison(&s.img.inner);
                assert!(!img.is_fenced());
                assert_eq!(img.alloc[0], 0);
                assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_ABSENT);
                assert_eq!(img.local_map_get(1u64).unwrap(), CUBESTOR_ABSENT);
            }
            paused.store(false, Ordering::Relaxed);
            s.pread(&mut buf, 0).unwrap();
            inject_mirror_fault(map, 0);
            assert_eq!(s.pwrite(&[42; 512], 0).unwrap_err().errno, libc::ENOSPC);
            s.pread(&mut buf, 0).unwrap();
            assert_eq!(buf, [0x11; 2 * BS]);
            assert_ne!(
                read_unpoison(&s.img.inner).local_map_get(0u64).unwrap() & CUBESTOR_FROM_SHARED,
                0
            );
        }

        #[test]
        fn reply_precedes_copyup_and_newer_local_writes_win() {
            let tmp = TempDir::new("reply-before-copyup");
            let s = session(&tmp, true);
            let mut buf = [0; 2 * BS - 1];
            let fill = s
                .pread_for_reply(&mut buf, 1, IoFlags::default())
                .unwrap()
                .unwrap();
            assert_eq!(buf, [0x11; 2 * BS - 1]);
            {
                let img = s.img.inner.try_write().expect("image locked during reply");
                for page in 0..2u64 {
                    assert_eq!(img.local_map_get(page).unwrap(), CUBESTOR_ABSENT);
                }
            }
            s.pwrite(&[0x55; BS], 0).unwrap();
            s.finish_read_cache(fill, &buf);
            let img = read_unpoison(&s.img.inner);
            assert_ne!(img.local_map_get(1u64).unwrap() & CUBESTOR_FROM_SHARED, 0);
            drop(img);
            assert!(s
                .pread_for_reply(&mut buf, 1, IoFlags::default())
                .unwrap()
                .is_none());
            assert_eq!(&buf[..BS - 1], &[0x55; BS - 1]);
            assert_eq!(&buf[BS - 1..], &[0x11; BS]);
        }

        #[test]
        fn failed_reply_skips_copyup_and_metadata_enospc_cannot_fail_a_reply() {
            let tmp = TempDir::new("reply-copyup-enospc");
            let s = session(&tmp, true);
            let paused = Arc::new(AtomicBool::new(false));
            s.state.cache_fill_paused.set(Arc::clone(&paused)).unwrap();
            let mut buf = [0; 2 * BS];
            let read = |buf: &mut [u8]| {
                s.pread_for_reply(buf, 0, IoFlags::default())
                    .unwrap()
                    .unwrap()
            };
            drop(read(&mut buf));
            let crc = {
                let mut img = write_unpoison(&s.img.inner);
                assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_ABSENT);
                img.block_remap = true;
                chunk_crc_begin(img.chunk_meta_at(0), img.chunk_blocks, img.block_size)
            };
            let fill = read(&mut buf);
            assert_eq!(buf, [0x11; 2 * BS]);
            inject_mirror_fault(crc + 4, 0);
            s.finish_read_cache(fill, &buf);
            assert!(paused.load(Ordering::Relaxed));
            let img = read_unpoison(&s.img.inner);
            assert_eq!(img.alloc[0], 0);
            for page in 0..2u64 {
                assert_eq!(img.local_map_get(page).unwrap(), CUBESTOR_ABSENT);
            }
        }

        #[test]
        fn failed_shared_crc_does_not_publish_copyup() {
            let tmp = TempDir::new("cold-read-crc");
            let s = session(&tmp, true);
            poke_mapped_block(&tmp.path().join("shared/vol"), 1, 0xff);
            let err = s
                .pread_for_reply(&mut [0; 2 * BS], 0, IoFlags::default())
                .err()
                .expect("corrupt shared data must not be sent");
            assert_eq!(err.errno, libc::EIO);
            assert!(err.message.contains("CRC mismatch on page 1 from shared"));
            let img = read_unpoison(&s.img.inner);
            for page in 0..2u64 {
                assert_eq!(img.local_map_get(page).unwrap(), CUBESTOR_ABSENT);
            }
        }

        #[test]
        fn copyup_preserves_partial_edges_and_aligned_middle() {
            let tmp = TempDir::new("cold-read-edges");
            let s = session(&tmp, true);
            let mut buf = vec![0; 4 * BS - 2];
            s.pread(&mut buf, 1).unwrap();
            assert_eq!(&buf[..2 * BS - 1], &[0x11; 2 * BS - 1]);
            assert_eq!(&buf[2 * BS - 1..3 * BS - 1], &[0; BS]);
            assert_eq!(&buf[3 * BS - 1..], &[0x33; BS - 1]);
            let img = read_unpoison(&s.img.inner);
            for page in [0u64, 1, 3] {
                assert_ne!(img.local_map_get(page).unwrap() & CUBESTOR_FROM_SHARED, 0);
            }
            assert_eq!(img.local_map_get(2u64).unwrap(), CUBESTOR_ABSENT);
        }

        fn pause_shared_at(
            s: &ExportSession,
            offset: u64,
        ) -> (mpsc::Receiver<usize>, mpsc::Sender<()>) {
            let (started, ready) = mpsc::channel();
            let (resume, paused) = mpsc::channel();
            let mut img = write_unpoison(&s.img.inner);
            img.shared = Some(Arc::new(PausedVolume {
                inner: img.shared.take().unwrap(),
                offset,
                gate: Mutex::new(Some((started, paused))),
            }));
            (ready, resume)
        }

        #[test]
        fn stalled_shared_map_and_crc_fetch_leave_image_unlocked() {
            let tmp = TempDir::new("cold-meta-unlocked");
            let s = session(&tmp, true);
            // Seed a local page (page 6) so concurrent local reads/writes/flush
            // can be exercised on the SAME volume while shared metadata stalls.
            s.pwrite(&[0x66; BS], 6 * BS as u64).unwrap();
            s.flush().unwrap();

            // 1) Stall on cold shared map fetch (chunk 0 map begins at chunk_meta_offset).
            let (map_off, crc_off) = {
                let img = read_unpoison(&s.img.inner);
                img.shared_meta_cache.remove_volume(img.vol_id);
                let meta = img.chunk_meta_at(0);
                (
                    meta,
                    chunk_crc_begin(meta, img.chunk_blocks, img.block_size),
                )
            };
            let (ready, resume) = pause_shared_at(&s, map_off);
            std::thread::scope(|scope| {
                let reader = scope.spawn(|| {
                    let mut buf = [0u8; BS];
                    s.pread(&mut buf, 0).unwrap();
                    buf
                });
                ready
                    .recv_timeout(TIMEOUT)
                    .expect("shared map read started");
                assert!(
                    s.img.inner.try_write().is_ok(),
                    "shared map fetch held img.inner lock"
                );
                assert!(
                    s.img.page_locks[0].try_write().is_ok(),
                    "shared map fetch held page_locks across shared I/O"
                );
                let mut local_buf = [0u8; BS];
                s.pread(&mut local_buf, 6 * BS as u64).unwrap();
                assert_eq!(local_buf, [0x66; BS]);
                s.pwrite(&[0x77; BS], 6 * BS as u64).unwrap();
                s.flush().unwrap();
                resume.send(()).unwrap();
                assert_eq!(reader.join().unwrap(), [0x11; BS]);
            });

            // 2) Stall on cold shared CRC fetch (page 3 is still absent locally).
            {
                let img = read_unpoison(&s.img.inner);
                img.shared_meta_cache.remove_volume(img.vol_id);
            }
            let (ready, resume) = pause_shared_at(&s, crc_off);
            std::thread::scope(|scope| {
                let reader = scope.spawn(|| {
                    let mut buf = [0u8; BS];
                    s.pread(&mut buf, 3 * BS as u64).unwrap();
                    buf
                });
                ready
                    .recv_timeout(TIMEOUT)
                    .expect("shared CRC read started");
                assert!(
                    s.img.inner.try_write().is_ok(),
                    "shared CRC fetch held img.inner lock"
                );
                let mut local_buf = [0u8; BS];
                s.pread(&mut local_buf, 6 * BS as u64).unwrap();
                assert_eq!(local_buf, [0x77; BS]);
                resume.send(()).unwrap();
                assert_eq!(reader.join().unwrap(), [0x33; BS]);
            });
        }

        #[test]
        fn stalled_partial_write_rmw_and_unaligned_read_leave_image_unlocked() {
            let tmp = TempDir::new("cold-rmw-unlocked");
            let s = session(&tmp, false);
            s.pwrite(&[0x44; BS], 5 * BS as u64).unwrap();
            s.flush().unwrap();

            // Stall on shared data read for page 0 during a partial-page RMW write.
            let page0_data_off = {
                let img = read_unpoison(&s.img.inner);
                let sr = img.shared_reader().unwrap();
                let blk = cubestor_block(sr.map_get(0u64).unwrap());
                img.data_begin + u64::from(blk - 1) * BS as u64
            };
            let (ready, resume) = pause_shared_at(&s, page0_data_off);
            std::thread::scope(|scope| {
                let writer = scope.spawn(|| {
                    s.pwrite(&[0x99; 512], 512).unwrap();
                });
                ready
                    .recv_timeout(TIMEOUT)
                    .expect("RMW shared read started");
                assert!(
                    s.img.inner.try_write().is_ok(),
                    "write_partial_page RMW held img.inner lock across shared read"
                );
                assert!(
                    s.img.page_locks[0].try_write().is_ok(),
                    "write_partial_page RMW held page_locks across shared read"
                );
                let mut local_buf = [0u8; BS];
                s.pread(&mut local_buf, 5 * BS as u64).unwrap();
                assert_eq!(local_buf, [0x44; BS]);
                s.pwrite(&[0x55; BS], 5 * BS as u64).unwrap();
                s.flush().unwrap();
                resume.send(()).unwrap();
                writer.join().unwrap();
            });

            let mut page0 = [0u8; BS];
            s.pread(&mut page0, 0).unwrap();
            assert_eq!(&page0[..512], &[0x11; 512]);
            assert_eq!(&page0[512..1024], &[0x99; 512]);
            assert_eq!(&page0[1024..], &[0x11; BS - 1024]);

            // Also verify unaligned read releases `page_locks` across shared data fetch (page 3).
            let page3_data_off = {
                let img = read_unpoison(&s.img.inner);
                let sr = img.shared_reader().unwrap();
                let blk = cubestor_block(sr.map_get(3u64).unwrap());
                img.data_begin + u64::from(blk - 1) * BS as u64
            };
            let (ready, resume) = pause_shared_at(&s, page3_data_off);
            std::thread::scope(|scope| {
                let reader = scope.spawn(|| {
                    let mut buf = [0u8; 512];
                    s.pread(&mut buf, 3 * BS as u64 + 512).unwrap();
                    buf
                });
                ready
                    .recv_timeout(TIMEOUT)
                    .expect("unaligned shared read started");
                assert!(
                    s.img.inner.try_write().is_ok(),
                    "unaligned read held img.inner lock across shared read"
                );
                assert!(
                    s.img.page_locks[3].try_write().is_ok(),
                    "unaligned read held page_locks across shared read"
                );
                resume.send(()).unwrap();
                assert_eq!(reader.join().unwrap(), [0x33; 512]);
            });
        }

        #[test]
        fn stalled_non_remap_shared_alloc_and_zeroes_leave_image_unlocked() {
            let tmp = TempDir::new("cold-nonremap-alloc");
            let s = session(&tmp, false);
            {
                let img = read_unpoison(&s.img.inner);
                assert!(!img.block_remap, "helper creates non-remap local image");
                // Ensure chunk 0 alloc page 0 is not yet resident.
                assert!(!page_bit_test(&img.alloc_resident, 0));
                img.shared_meta_cache.remove_volume(img.vol_id);
            }
            let alloc_off = {
                let img = read_unpoison(&s.img.inner);
                chunk_alloc_bitmap_begin(img.chunk_meta_at(0), img.chunk_blocks, img.block_size)
            };

            // Stall write_zeroes on page 0 (absent locally, present on shared) while
            // preloading the shared allocation bitmap.
            let (ready, resume) = pause_shared_at(&s, alloc_off);
            std::thread::scope(|scope| {
                let zeroer = scope.spawn(|| {
                    s.write_zeroes(BS as u32, 0, false, false).unwrap();
                });
                ready
                    .recv_timeout(TIMEOUT)
                    .expect("shared alloc read started");
                assert!(
                    s.img.inner.try_write().is_ok(),
                    "non-remap shared alloc preload held img.inner lock"
                );
                // Another thread can read a different page without deadlocking.
                let mut other = [0u8; BS];
                s.pread(&mut other, 3 * BS as u64).unwrap();
                assert_eq!(other, [0x33; BS]);
                resume.send(()).unwrap();
                zeroer.join().unwrap();
            });

            let mut page0 = [0xffu8; BS];
            s.pread(&mut page0, 0).unwrap();
            assert_eq!(page0, [0u8; BS]);
        }

        #[test]
        fn stalled_extents_shared_map_leaves_image_unlocked() {
            let tmp = TempDir::new("cold-extents-unlocked");
            let s = session(&tmp, false);
            s.pwrite(&[0x22; BS], 5 * BS as u64).unwrap();

            let map_off = {
                let img = read_unpoison(&s.img.inner);
                img.shared_meta_cache.remove_volume(img.vol_id);
                img.chunk_meta_at(0)
            };
            let (ready, resume) = pause_shared_at(&s, map_off);
            std::thread::scope(|scope| {
                let ext = scope.spawn(|| {
                    let mut out = Vec::new();
                    s.extents(0, (4 * BS) as u32, IoFlags::default(), &mut out)
                        .unwrap();
                    out
                });
                ready
                    .recv_timeout(TIMEOUT)
                    .expect("extents shared map read started");
                assert!(
                    s.img.inner.try_write().is_ok(),
                    "extents held img.inner lock across shared map fetch"
                );
                s.pwrite(&[0x88; BS], 5 * BS as u64).unwrap();
                s.flush().unwrap();
                resume.send(()).unwrap();
                let ranges = ext.join().unwrap();
                assert!(!ranges.is_empty());
            });
        }
    }

    #[test]
    fn prealloc_ramp_up_skips_short_writes_and_ramps_sequential_window() {
        let dir = TempDir::new("prealloc-ramp-up");
        let block = 4096usize;
        let max_win = 8 * 1024 * 1024u64;
        crate::backend::local::create(dir.path(), "vol", 32 * 1024 * 1024, 0, block as u32)
            .unwrap();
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
        state.set_local_prealloc_window_bytes(max_win);

        let session = state.open_session("vol", false).unwrap();
        let mut img = write_unpoison(&session.img.inner);
        img.ensure_alloc_blk(0, 1).unwrap();

        // Blocks 1..=63 (252 KiB < 256 KiB): no preallocation planned.
        for blk in 1..=63u32 {
            assert!(
                img.plan_prealloc_for_alloc(0, blk, max_win).is_none(),
                "blk {blk} below 256 KiB ramp-up threshold must not preallocate"
            );
        }
        assert!(img.prealloc_windows.is_empty());

        // Block 64 (256 KiB): initial 2 MiB window [64..=575].
        let p1 = img.plan_prealloc_for_alloc(0, 64, max_win).unwrap();
        assert_eq!(p1.len, 2 * 1024 * 1024);
        assert_eq!((p1.start_blk, p1.end_blk), (64, 575));

        // Blocks 65..=575 stay covered by p1; block 576 (>= 2 MiB run) reaches
        // the full 8 MiB configured window immediately.
        for blk in 65..=575u32 {
            assert!(img.plan_prealloc_for_alloc(0, blk, max_win).is_none());
        }
        let p2 = img.plan_prealloc_for_alloc(0, 576, max_win).unwrap();
        assert_eq!(p2.len, max_win);

        // Non-sequential jump (> PREALLOC_SEQ_MAX_GAP_BLOCKS) resets the run so
        // isolated random allocations do not immediately fire an 8 MiB fallocate.
        assert!(img.plan_prealloc_for_alloc(0, 6000, max_win).is_none());
        assert_eq!(img.prealloc_seq_run[0], 1);

        // Small forward gaps (<= PREALLOC_SEQ_MAX_GAP_BLOCKS, e.g. non-remap
        // overlay skipping shared-reserved blocks) keep advancing the run and
        // still trigger preallocation at 64 blocks.
        let mut blk = 6000u32;
        for step in 2..=63u32 {
            blk += if step % 10 == 0 { 4 } else { 1 };
            assert!(img.plan_prealloc_for_alloc(0, blk, max_win).is_none());
        }
        assert_eq!(img.prealloc_seq_run[0], 63);
        blk += 3;
        let p_gap = img.plan_prealloc_for_alloc(0, blk, max_win).unwrap();
        assert_eq!(p_gap.len, 2 * 1024 * 1024);

        // Rolling back a failed fallocate resets sequential ramp tracking so
        // transient ENOSPC/EDQUOT backs off for another 256 KiB instead of
        // retrying fallocate on every single 4 KiB block.
        img.rollback_prealloc_windows(&[p_gap]);
        assert_eq!(img.prealloc_seq_run[0], 0);
        assert_eq!(img.prealloc_seq_last[0], 0);
        assert!(img.plan_prealloc_for_alloc(0, blk + 1, max_win).is_none());
    }

    #[test]
    fn reflink_metadata_writes_leave_unmodified_pages_shared() {
        let dir = TempDir::new("reflink-meta-no-unshare");
        let block = 4096usize;
        let untouched_page = 127 * 4096u64;
        let vol_size = 1024 * 1024 * 1024u64;
        crate::backend::local::create_with_verify(
            dir.path(),
            "parent",
            vol_size,
            0,
            block as u32,
            false,
        )
        .unwrap();
        let parent_path = dir.path().join("parent");
        let child_path = dir.path().join("child");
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
        state.set_local_prealloc_window_bytes(DEFAULT_LOCAL_PREALLOC_WINDOW_BYTES);

        // Populate two distant map pages before cloning.
        {
            let s = state.open_session("parent", false).unwrap();
            s.pwrite(&vec![0x11u8; 64 * block], 0).unwrap();
            s.pwrite(&vec![0x33u8; block], untouched_page / 4 * block as u64)
                .unwrap();
            s.flush().unwrap();
        }
        // Try FICLONE parent -> child; skip assertion if temp fs does not support reflink.
        let src = fs::File::open(&parent_path).unwrap();
        let dst = fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&child_path)
            .unwrap();
        let cloned = unsafe { libc::ioctl(dst.as_raw_fd(), libc::FICLONE as _, src.as_raw_fd()) };
        drop(src);
        drop(dst);
        if cloned != 0 {
            return;
        }

        let info = {
            let f = fs::File::open(&child_path).unwrap();
            let info = read_header(f.as_raw_fd()).unwrap();
            if !probe_range_extents(f.as_raw_fd(), info.chunk_meta_offset + untouched_page, 4096)
                .has_shared
            {
                // Filesystem supports FICLONE but does not report FIEMAP_EXTENT_SHARED.
                return;
            }
            info
        };
        // Only the first map page needs to be copied on write.
        let new_off = (64 * block) as u64;
        {
            let s = state.open_session("child", false).unwrap();
            s.pwrite(&vec![0x22u8; 64 * block], new_off).unwrap();
            s.flush().unwrap();
        }
        let f = fs::File::open(&child_path).unwrap();
        let tail_extents =
            probe_range_extents(f.as_raw_fd(), info.chunk_meta_offset + untouched_page, 4096);
        assert!(
            tail_extents.has_shared,
            "untouched map page should stay shared"
        );

        let s2 = state.open_session("child", true).unwrap();
        let mut parent_readback = vec![0u8; 64 * block];
        s2.pread(&mut parent_readback, 0).unwrap();
        assert_eq!(parent_readback, vec![0x11u8; 64 * block]);
        let mut child_readback = vec![0u8; 64 * block];
        s2.pread(&mut child_readback, new_off).unwrap();
        assert_eq!(child_readback, vec![0x22u8; 64 * block]);
    }

    #[test]
    fn batched_alloc_mirror_handles_contiguous_gapped_and_error_rollback() {
        let dir = TempDir::new("batched-alloc-mirror");
        let block = 4096usize;
        let vol_size = 8 * 1024 * 1024u64; // 2048 blocks -> 256-byte alloc bitmap
        crate::backend::local::create_with_verify(
            dir.path(),
            "vol",
            vol_size,
            0,
            block as u32,
            false,
        )
        .unwrap();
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
        state.set_local_prealloc_window_bytes(DEFAULT_LOCAL_PREALLOC_WINDOW_BYTES);

        // 1. Contiguous + gapped (> 64 bytes apart in alloc_bitmap) deferred spans
        //    must both persist to disk and reset `defer_alloc_mirror` cleanly.
        {
            let s = state.open_session("vol", false).unwrap();
            {
                let mut img = write_unpoison(&s.img.inner);
                img.ensure_alloc_blk(0, 1).unwrap();
                img.begin_alloc_mirror_batch();
                let base = img.chunk_alloc_offset(0);
                // First contiguous cluster: blocks 1..=16 (bytes 0..=1)
                for blk in 1..=16u32 {
                    let bit = base * 8 + (blk - 1) as usize;
                    img.alloc[bit / 8] |= 1u8 << (bit % 8);
                    img.touch_alloc(0, blk).unwrap();
                }
                // Jump > 64 bytes away in alloc_bitmap (block 1000 -> byte 124)
                // to force a mid-batch span flush of bytes 0..=1.
                let far_blk = 1000u32;
                let far_bit = base * 8 + (far_blk - 1) as usize;
                img.alloc[far_bit / 8] |= 1u8 << (far_bit % 8);
                img.touch_alloc(0, far_blk).unwrap();
                assert_eq!(img.deferred_alloc_range, Some((0, 124, 124)));
                img.finish_alloc_mirror_batch().unwrap();
                assert!(!img.defer_alloc_mirror);
                assert!(img.deferred_alloc_range.is_none());
            }

            // 2. Write a 512 KiB batch (128 pages) via write_aligned_batch and
            //    verify all 128 bits + the far bit survive reopen without flush.
            s.pwrite(&vec![0x5Du8; 128 * block], 0).unwrap();
            s.flush().unwrap();
        }

        // Reopen and verify on-disk alloc_bitmap has both clusters and data intact.
        {
            let s2 = state.open_session("vol", false).unwrap();
            {
                let mut img = write_unpoison(&s2.img.inner);
                img.ensure_alloc_blk(0, 1).unwrap();
                let base = img.chunk_alloc_offset(0);
                for blk in 1..=144u32 {
                    let bit = base * 8 + (blk - 1) as usize;
                    assert_ne!(
                        img.alloc[bit / 8] & (1u8 << (bit % 8)),
                        0,
                        "expected blk {blk} allocated on disk"
                    );
                }
                let far_bit = base * 8 + (1000 - 1);
                assert_ne!(
                    img.alloc[far_bit / 8] & (1u8 << (far_bit % 8)),
                    0,
                    "expected gapped blk 1000 allocated on disk"
                );

                // 3. Error during finish_alloc_mirror_batch must still clear
                //    `defer_alloc_mirror` and propagate the I/O error.
                let poisoned = crate::io_util::open_path(
                    &dir.path().join("vol"),
                    libc::O_PATH | libc::O_CLOEXEC,
                    0,
                )
                .unwrap();
                let real_fd = std::mem::replace(&mut img.local_fd, Arc::new(poisoned));
                img.meta = None;
                img.chunk_metas.clear();
                img.begin_alloc_mirror_batch();
                let err_blk = 1500u32;
                let err_bit = base * 8 + (err_blk - 1) as usize;
                img.alloc[err_bit / 8] |= 1u8 << (err_bit % 8);
                img.touch_alloc(0, err_blk).unwrap();
                assert!(img.finish_alloc_mirror_batch().is_err());
                assert!(!img.defer_alloc_mirror);
                assert!(img.deferred_alloc_range.is_none());
                // Restore fd & clear test bit cleanly.
                img.alloc[err_bit / 8] &= !(1u8 << (err_bit % 8));
                img.local_fd = real_fd;
                img.attach_local_meta().unwrap();
            }
            let mut rb = vec![0u8; 128 * block];
            s2.pread(&mut rb, 0).unwrap();
            assert_eq!(rb, vec![0x5Du8; 128 * block]);
        }
    }

    #[test]
    fn local_block_remap_random_overwrites_and_cache_shared_allocate_sequentially_even_when_shared_full(
    ) {
        let dir = TempDir::new("remap-full-shared");
        let local_dir = dir.path().join("local");
        let shared_dir = dir.path().join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();

        let block_size = 4096u32;
        let pages = 256usize;
        let virtual_size = (pages as u64) * u64::from(block_size);

        // Build a 100%-full shared volume with reversed/scattered physical block numbers.
        let shared_path = shared_dir.join("vol");
        let mut sh_hdr =
            CubestorInfo::with_journal(virtual_size, "vol", "", block_size, 0).unwrap();
        sh_hdr.global_flags |= CUBESTOR_G_F_FULL;
        assert_eq!(sh_hdr.block_count as usize, pages);
        let mut sh_map = vec![CUBESTOR_ABSENT; sh_hdr.nentries as usize];
        let mut sh_alloc = vec![0u8; bitmap_bytes(sh_hdr.nentries) as usize];
        let sh_file = fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&shared_path)
            .unwrap();
        let sh_fd = sh_file.as_raw_fd();
        let sh_len = volume_image_len(
            sh_hdr.chunk_meta_offset,
            sh_hdr.chunk_meta_bytes,
            sh_hdr.chunk_blocks,
            sh_hdr.block_size,
            sh_hdr.chunk_count,
        );
        ftruncate_fd(sh_fd, sh_len).unwrap();
        for (p, slot) in sh_map.iter_mut().enumerate().take(pages) {
            let sblk = (pages - p) as u32; // reverse order: page 0 -> sblk 256, page 255 -> sblk 1
            *slot = sblk;
            sh_alloc[(sblk - 1) as usize / 8] |= 1u8 << ((sblk - 1) % 8);
            pwrite_block(
                sh_fd,
                sh_hdr.data_begin,
                sblk,
                block_size,
                &vec![(p & 0xff) as u8; block_size as usize],
            )
            .unwrap();
        }
        let mut raw_sh = [0u8; CUBESTOR_HEADER_SIZE];
        header_store(&mut raw_sh, &sh_hdr);
        pwrite_full(sh_fd, &raw_sh, 0).unwrap();
        crate::io_util::store_map_at(sh_fd, &sh_map, block_size, sh_hdr.chunk_meta_offset).unwrap();
        let sh_alloc_off = chunk_alloc_bitmap_begin(
            sh_hdr.chunk_meta_offset,
            sh_hdr.chunk_blocks,
            sh_hdr.block_size,
        );
        pwrite_full(sh_fd, &sh_alloc, sh_alloc_off).unwrap();
        drop(sh_file);

        // Create sparse local overlay with CUBESTOR_L_INCOMPAT_BLOCK_REMAP.
        let local_path = local_dir.join("vol");
        let mut loc_hdr =
            CubestorInfo::with_journal(virtual_size, "vol", "", block_size, 0).unwrap();
        loc_hdr.local_flags |= CUBESTOR_L_F_DELTA;
        loc_hdr.local_incompat_features = super::super::format::CUBESTOR_L_INCOMPAT_BLOCK_REMAP;
        let loc_file = fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&local_path)
            .unwrap();
        let loc_fd = loc_file.as_raw_fd();
        ftruncate_fd(loc_fd, sh_len).unwrap();
        let mut raw_loc = [0u8; CUBESTOR_HEADER_SIZE];
        header_store(&mut raw_loc, &loc_hdr);
        pwrite_full(loc_fd, &raw_loc, 0).unwrap();
        let mut raw_l = [0u8; CUBESTOR_HEADER_SIZE];
        local_header_store(&mut raw_l, &loc_hdr);
        pwrite_full(loc_fd, &raw_l, loc_hdr.local_header_begin).unwrap();
        drop(loc_file);

        // Local backend must refuse a block-remap volume.
        let local_only_dirfd = crate::io_util::open_path(
            &local_dir,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let local_only_state = Arc::new(
            CubestorState::open_local(
                local_dir.to_string_lossy().into_owned(),
                local_only_dirfd,
                false,
            )
            .unwrap(),
        );
        assert!(local_only_state.open_session("vol", false).is_err());

        let local_dirfd = crate::io_util::open_path(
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
                local_dirfd,
                shared_store,
                false,
                true,
                0,
            )
            .unwrap(),
        );
        state.set_local_prealloc_window_bytes(256 * 1024);

        let session = state.open_session("vol", false).unwrap();

        // 1. Random reads under cache_shared=all allocate sequential local blocks 1, 2, 3 with FROM_SHARED.
        for (idx, &page) in [10u64, 200, 77].iter().enumerate() {
            let mut buf = vec![0u8; block_size as usize];
            session
                .pread(&mut buf, page * u64::from(block_size))
                .unwrap();
            assert_eq!(buf, vec![(page & 0xff) as u8; block_size as usize]);
            let img = read_unpoison(&session.img.inner);
            let ent = img.local_map_get(page).unwrap();
            assert_eq!(ent, ((idx + 1) as u32) | CUBESTOR_FROM_SHARED);
        }

        // 2. Overwriting a cached page clears FROM_SHARED and keeps the exact same lblk (no new bit).
        session
            .pwrite(
                &vec![0xA1u8; block_size as usize],
                200 * u64::from(block_size),
            )
            .unwrap();
        {
            let img = read_unpoison(&session.img.inner);
            assert_eq!(img.local_map_get(200u64).unwrap(), 2);
        }

        // 3. Random overwrites of unmapped shared pages allocate lblks 4, 5, 6 sequentially even
        //    though shared is 100% full.
        for (idx, &page) in [5u64, 250, 123].iter().enumerate() {
            session
                .pwrite(
                    &vec![(0xB0 + idx) as u8; block_size as usize],
                    page * u64::from(block_size),
                )
                .unwrap();
            let img = read_unpoison(&session.img.inner);
            assert_eq!(img.local_map_get(page).unwrap(), (4 + idx) as u32);
        }

        // 4. WRITE_ZEROES on an unmapped shared page records CUBESTOR_ZERO without allocating an lblk.
        session
            .write_zeroes(block_size, 99 * u64::from(block_size), false, false)
            .unwrap();
        {
            let img = read_unpoison(&session.img.inner);
            assert_eq!(img.local_map_get(99u64).unwrap(), CUBESTOR_ZERO);
            // Local alloc must have ONLY bits 1..=6 set (never merged shared's 256 bits).
            let mut set_bits = Vec::new();
            for blk in 1..=img.block_count {
                let bit = (blk - 1) as usize;
                if (img.alloc[bit / 8] & (1u8 << (bit % 8))) != 0 {
                    set_bits.push(blk);
                }
            }
            assert_eq!(set_bits, vec![1, 2, 3, 4, 5, 6]);
        }

        // 5. Overwrite EVERY remaining page (including page 99 which was CUBESTOR_ZERO) to verify
        //    100% full capacity conservation with zero ENOSPC.
        for p in 0..pages {
            if matches!(p, 10 | 77) {
                continue; // keep two clean cached pages
            }
            session
                .pwrite(
                    &vec![((p ^ 0x5A) & 0xff) as u8; block_size as usize],
                    (p as u64) * u64::from(block_size),
                )
                .unwrap();
        }
        session.flush().unwrap();
        drop(session);

        // Reopen read-only and verify every single page.
        let ro = state.open_session("vol", true).unwrap();
        for p in 0..pages {
            let mut buf = vec![0u8; block_size as usize];
            ro.pread(&mut buf, (p as u64) * u64::from(block_size))
                .unwrap();
            let expected = if matches!(p, 10 | 77) {
                (p & 0xff) as u8
            } else {
                ((p ^ 0x5A) & 0xff) as u8
            };
            assert_eq!(buf, vec![expected; block_size as usize], "page {p}");
        }
    }

    fn flush_test_session(dir: &TempDir) -> Arc<ExportSession> {
        crate::backend::local::create(dir.path(), "vol", 65536, 0, 4096).unwrap();
        let fd = crate::io_util::open_path(
            dir.path(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let state = Arc::new(
            CubestorState::open_local(dir.path().to_string_lossy().into_owned(), fd, false)
                .unwrap(),
        );
        state.set_local_cache_policy(LocalCachePolicy::WriteBehind);
        Arc::new(state.open_session("vol", false).unwrap())
    }

    #[test]
    fn last_close_uses_current_emergency_state_and_drains_on_shutdown() {
        use crate::io_util::{FDATASYNC_CALLS, RANGE_SYNC_CALLS};

        for (emergency, shutdown) in [(false, false), (true, false), (false, true)] {
            let dir = TempDir::new("last-close");
            let s = flush_test_session(&dir);
            let state = Arc::clone(&s.state);
            let last = state.open_session("vol", true).unwrap();
            let entry = Arc::clone(&s.img);
            s.pwrite(&[0x5a; 4096], 0).unwrap();
            state.emergency.active.store(true, Ordering::Relaxed);
            drop(s);
            assert!(read_unpoison(&entry.inner).dirty());
            state.emergency.active.store(emergency, Ordering::Relaxed);
            if shutdown {
                state.begin_shutdown();
            }
            let range_syncs = RANGE_SYNC_CALLS.get();
            let data_syncs = FDATASYNC_CALLS.get();
            drop(last);
            assert_eq!(RANGE_SYNC_CALLS.get(), range_syncs);
            assert_eq!(
                FDATASYNC_CALLS.get() - data_syncs,
                usize::from(emergency || shutdown)
            );
            // Only a completed synchronous flush may clear the dirty state.
            assert_eq!(read_unpoison(&entry.inner).dirty(), !emergency && !shutdown);
            drop(entry);
            if !shutdown {
                let reopened = state.open_session("vol", false).unwrap();
                let mut actual = [0; 4096];
                reopened.pread(&mut actual, 0).unwrap();
                assert_eq!(actual, [0x5a; 4096]);
                reopened.flush().unwrap();
            }
        }
    }

    #[test]
    fn shutdown_drains_open_dirty_volume_before_session_drop() {
        use crate::io_util::FDATASYNC_CALLS;

        let dir = TempDir::new("shutdown-drain");
        let session = flush_test_session(&dir);
        let state = Arc::clone(&session.state);
        session.pwrite(&[0x5a; 4096], 0).unwrap();
        assert!(read_unpoison(&session.img.inner).dirty());

        // With one cached image the drain runs on this thread.
        let before = FDATASYNC_CALLS.get();
        state.begin_shutdown();
        state.flush_all_and_drain();
        assert_eq!(FDATASYNC_CALLS.get() - before, 1);
        assert!(!read_unpoison(&session.img.inner).dirty());
        assert!(lock_unpoison(&state.cache).images.is_empty());
        drop(session);
        assert_eq!(FDATASYNC_CALLS.get() - before, 1);
    }

    #[test]
    fn last_close_retries_pending_device_write_stamp() {
        let dir = TempDir::new("last-close-stamp");
        let s = flush_test_session(&dir);
        let entry = Arc::clone(&s.img);
        let header = read_unpoison(&entry.inner).local_header_begin;
        inject_mirror_fault(header + CUBESTOR_LOCAL_OFF_DEV_WRITE_TIME as u64, 0);
        s.pwrite(&[0x5a; 4096], 0).unwrap();
        assert!(read_unpoison(&entry.inner).pending_device_write_stamp());
        drop(s);
        assert!(!read_unpoison(&entry.inner).dirty());
        assert_ne!(file_header(&dir.path().join("vol")).last_dev_write_time, 0);
    }

    #[test]
    fn last_close_retries_persisting_a_recorded_write_error() {
        let dir = TempDir::new("last-close-marker");
        let s = flush_test_session(&dir);
        let entry = Arc::clone(&s.img);
        s.pwrite(&[0x5a; 4096], 0).unwrap();
        let readonly = fs::File::open(dir.path().join("vol")).unwrap();
        entry
            .data_io
            .write_error
            .record(&readonly.into(), "vol", &"injected error");
        assert_eq!(
            file_header(&dir.path().join("vol")).local_flags & CUBESTOR_L_F_WRITE_ERROR_SEEN,
            0
        );
        drop(s);
        assert!(!read_unpoison(&entry.inner).dirty());
        assert_ne!(
            file_header(&dir.path().join("vol")).local_flags & CUBESTOR_L_F_WRITE_ERROR_SEEN,
            0
        );
    }

    #[test]
    fn last_close_emergency_records_failed_sync() {
        let dir = TempDir::new("last-close-error");
        let s = flush_test_session(&dir);
        s.pwrite(&[0x5a; 4096], 0).unwrap();
        s.state.emergency.active.store(true, Ordering::Relaxed);
        let entry = Arc::clone(&s.img);
        let full = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open("/dev/full")
            .unwrap();
        let original = std::mem::replace(
            &mut write_unpoison(&entry.inner).local_fd,
            Arc::new(full.into()),
        );
        drop(s);
        assert!(entry.data_io.write_error.active());
        let mut img = write_unpoison(&entry.inner);
        img.local_fd = original;
        assert!(img.dirty());
        img.flush_locked().unwrap();
        assert_ne!(
            file_header(&dir.path().join("vol")).local_flags & CUBESTOR_L_F_WRITE_ERROR_SEEN,
            0
        );
    }

    #[test]
    fn flush_fua_waits_for_the_round_that_took_its_dirty_data() {
        use crate::core::{IoFlags, Session};
        use std::sync::mpsc;
        use std::time::Duration;

        let dir = TempDir::new("flush-handoff");
        let s = flush_test_session(&dir);
        let (tx, rx) = mpsc::channel();
        // A is already past its snapshot when B issues its FUA write.
        {
            let mut gate = lock_unpoison(&s.img.flush_gate);
            gate.running = true;
            gate.on_wait = Some(tx);
        }
        let b = Arc::clone(&s);
        let writer =
            std::thread::spawn(move || Session::pwrite(&*b, &[42; 4096], 0, IoFlags(IoFlags::FUA)));
        let timeout = Duration::from_secs(3);
        rx.recv_timeout(timeout).expect("B did not wait for A");
        // Model C winning the gate before B wakes from A. C has taken B's
        // dirty flags but has not issued fdatasync yet.
        let (plan, fd) = {
            let mut gate = lock_unpoison(&s.img.flush_gate);
            gate.epoch += 1;
            let mut img = write_unpoison(&s.img.inner);
            let plan = img.extract_flush_plan().unwrap().unwrap();
            assert!(!img.dirty());
            s.img.flush_cv.notify_all();
            (plan, img.local_fd.as_raw_fd())
        };
        rx.recv_timeout(timeout).expect("B must wait again for C");
        plan.execute(fd).unwrap();
        {
            let mut gate = lock_unpoison(&s.img.flush_gate);
            gate.running = false;
            gate.epoch += 1;
            s.img.flush_cv.notify_all();
        }
        writer.join().unwrap().unwrap();
    }

    #[test]
    fn writebehind_stalled_shard_does_not_block_another_volumes_write_or_flush() {
        use std::sync::mpsc;
        use std::time::Duration;

        let dir = TempDir::new("writebehind-stalled");
        for name in ["slow", "other"] {
            crate::backend::local::create(dir.path(), name, 64 << 20, 0, 4096).unwrap();
        }
        let dirfd = fs::File::open(dir.path()).unwrap().into();
        let mut state =
            CubestorState::open_local(dir.path().to_string_lossy().into_owned(), dirfd, false)
                .unwrap();
        state.set_local_cache_policy(LocalCachePolicy::WriteBehind);
        let (started, blocked) = mpsc::channel();
        let (release, resume) = mpsc::channel();
        let mut first = true;
        *state.writebehind_pool.get_mut().unwrap() =
            writebehind::Pool::with_submit(move |_, _, _| {
                if first {
                    first = false;
                    started.send(()).unwrap();
                    resume.recv_timeout(Duration::from_secs(10)).unwrap();
                }
                Ok(())
            });
        let state = Arc::new(state);
        let slow = state.open_session("slow", false).unwrap();
        let other = state.open_session("other", false).unwrap();
        // Fill the single shard's budget without writing 256 MiB to the test disk.
        slow.img.data_io.writebehind.record(0, 0, 256 << 20);
        blocked.recv_timeout(Duration::from_secs(5)).unwrap();
        let (done, result) = mpsc::channel();
        let writer = std::thread::spawn(move || {
            other.pwrite(&[0x5a; 4096], 0).unwrap();
            assert_eq!(other.img.data_io.writebehind.snapshot_gen(), 0);
            other.flush().unwrap();
            drop(other);
            done.send(()).unwrap();
        });
        let completed = result.recv_timeout(Duration::from_secs(5));
        release.send(()).unwrap();
        writer.join().unwrap();
        completed.expect("a full hint queue must not stall foreground I/O");
        let reopened = state.open_session("other", true).unwrap();
        let mut buf = [0; 4096];
        reopened.pread(&mut buf, 0).unwrap();
        assert_eq!(buf, [0x5a; 4096]);
    }

    #[test]
    fn writebehind_subpage_blocks_submit_and_roundtrip() {
        use std::sync::mpsc;
        use std::time::Duration;

        for block_size in [512, 2048] {
            let dir = TempDir::new("writebehind-subpage");
            crate::backend::local::create(dir.path(), "vol", 65536, 0, block_size).unwrap();
            let dirfd = fs::File::open(dir.path()).unwrap().into();
            let mut state =
                CubestorState::open_local(dir.path().to_string_lossy().into_owned(), dirfd, false)
                    .unwrap();
            state.set_local_cache_policy(LocalCachePolicy::WriteBehind);
            let (tx, rx) = mpsc::channel();
            *state.writebehind_pool.get_mut().unwrap() =
                writebehind::Pool::with_submit(move |fd, off, len| {
                    let result = crate::io_util::sync_file_range_write(fd, off, len);
                    tx.send((len, result.as_ref().err().and_then(io::Error::raw_os_error)))
                        .unwrap();
                    result
                });
            let state = Arc::new(state);
            let rw = state.open_session("vol", false).unwrap();
            let data = vec![0x5a; block_size as usize];
            rw.pwrite(&data, 0).unwrap();
            let (len, errno) = rx.recv_timeout(Duration::from_secs(5)).unwrap();
            assert_eq!(len, u64::from(block_size));
            assert!(
                matches!(errno, None | Some(libc::ENOSYS | libc::EOPNOTSUPP)),
                "{errno:?}"
            );
            rw.flush().unwrap();
            drop(rw);
            let ro = state.open_session("vol", true).unwrap();
            let mut buf = vec![0; data.len()];
            ro.pread(&mut buf, 0).unwrap();
            assert_eq!(buf, data);
        }
    }

    #[test]
    fn writebehind_close_and_reopen_during_background_writes() {
        use crate::backend::local;
        use crate::core::IoFlags;
        let dir = TempDir::new("writebehind-reopen");
        let size = 8 << 20;
        local::create(dir.path(), "vol", size, 0, 4096).unwrap();
        let backend = local::LocalBackend::open(dir.path(), false).unwrap();
        backend.set_local_cache_policy(LocalCachePolicy::WriteBehind);
        for value in 1..=3 {
            let rw = backend.open("vol", false).unwrap();
            rw.pwrite(&vec![value; size as usize], 0, IoFlags::default())
                .unwrap();
            drop(rw);
            let ro = backend.open("vol", true).unwrap();
            let mut buf = [0; 4096];
            ro.pread(&mut buf, size - 4096, IoFlags::default()).unwrap();
            assert_eq!(buf, [value; 4096]);
        }
    }

    #[test]
    fn local_cache_template_matrix_only_local_and_daemon_affect_io() {
        use crate::backend::{local, overlay::LocalCacheOptions};
        use LocalCachePolicy::{WriteAround, WriteBack, WriteBehind};

        let dir = TempDir::new("cache-template");
        let path = dir.path().join("vol");
        local::create(dir.path(), "vol", 65536, 0, 4096).unwrap();
        let direct = supports_direct_write(&path);
        let dirfd = fs::File::open(dir.path()).unwrap().into();
        let state = Arc::new(
            CubestorState::open_local(dir.path().to_string_lossy().into_owned(), dirfd, false)
                .unwrap(),
        );
        let config = writebehind::WriteBehindConfig::new(1, 65536).unwrap();
        let file = OpenOptions::new().write(true).open(&path).unwrap();
        let mut header = [0; CUBESTOR_HEADER_SIZE];
        let mut run =
            |daemon, global, local: Option<u32>, global_threshold, threshold: Option<u32>| {
                state.configure_local_cache(daemon, config).unwrap();
                let mut info = file_header(&path);
                info.global_cache_policy = global;
                info.global_cache_writebehind_threshold = global_threshold;
                info.store(&mut header);
                pwrite_full(file.as_raw_fd(), &header, 0).unwrap();
                let options = LocalCacheOptions {
                    policy: local,
                    writebehind_threshold: threshold,
                };
                options.resolve(&info).initialize_local(&mut info);
                info.store_local(&mut header);
                pwrite_full(file.as_raw_fd(), &header, info.local_header_begin).unwrap();

                let stored = local.unwrap_or(global);
                let stored_threshold = threshold.unwrap_or(global_threshold);
                let policy = match stored {
                    1 => WriteBack,
                    2 => WriteBehind,
                    3 => WriteAround,
                    _ => daemon,
                };
                let ro = policy == WriteAround && !direct;
                let session = state.open_session("vol", ro).unwrap();
                assert_eq!(
                    session.img.data_io.policy, policy,
                    "{daemon:?} {global} {options:?}"
                );
                assert_eq!(
                    read_unpoison(&session.img.inner).local_write_fd.is_some(),
                    !ro && policy == WriteAround
                );
                let effective = if stored_threshold == 0 {
                    65536
                } else {
                    u64::from(stored_threshold)
                };
                assert_eq!(
                    session.img.data_io.writebehind.threshold(),
                    (policy == WriteBehind).then_some(effective)
                );
                if !ro {
                    let data = [policy as u8; 4096];
                    session.pwrite(&data, 0).unwrap();
                    session.flush().unwrap();
                    let mut read = [0; 4096];
                    session.pread(&mut read, 0).unwrap();
                    assert_eq!(read, data);
                }
                drop(session);
                let loaded = file_header(&path);
                assert_eq!(loaded.cache_template(), info.cache_template());
                assert_eq!(loaded.local_cache_policy, stored);
                assert_eq!(loaded.local_cache_writebehind_threshold, stored_threshold);
            };
        for daemon in [WriteBack, WriteBehind, WriteAround] {
            for global in 0..=3 {
                for local in [None, Some(0), Some(1), Some(2), Some(3)] {
                    run(daemon, global, local, 8192, None);
                }
            }
        }
        // Thresholds are independent. Exercise omission, explicit daemon default
        // and both bounds while the policy comes from each possible source.
        for (daemon, global, local) in [
            (WriteBehind, 1, Some(0)),
            (WriteBack, 2, None),
            (WriteBack, 0, Some(2)),
        ] {
            for global_threshold in [0, 16384] {
                for threshold in [None, Some(0), Some(4096), Some(8 << 20)] {
                    run(daemon, global, local, global_threshold, threshold);
                }
            }
        }
    }

    #[test]
    fn local_cache_resolves_each_header_once_per_open_and_never_persists_defaults() {
        use crate::backend::{local, overlay::LocalCacheOptions};
        use LocalCachePolicy::{WriteBack, WriteBehind};
        let dir = TempDir::new("cache-inheritance");
        let fd = crate::io_util::open_path(
            dir.path(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let state = Arc::new(
            CubestorState::open_local(dir.path().to_string_lossy().into_owned(), fd, false)
                .unwrap(),
        );
        state
            .configure_local_cache(
                WriteBack,
                writebehind::WriteBehindConfig::new(1, 65536).unwrap(),
            )
            .unwrap();
        let cases = [
            ("inherit", 0, 8192),
            ("force", 2, 0),
            ("buffered", 1, 4096),
            ("future", 0x102, 4097),
        ];
        for (name, code, threshold) in cases {
            local::create_with_cache(
                dir.path(),
                name,
                65536,
                0,
                4096,
                false,
                LocalCacheOptions {
                    policy: Some(code),
                    writebehind_threshold: Some(threshold),
                },
            )
            .unwrap();
        }
        let check = |name, ro, policy, threshold| {
            let s = state.open_session(name, ro).unwrap();
            assert_eq!(s.img.data_io.policy, policy);
            assert_eq!(s.img.data_io.writebehind.threshold(), threshold);
            if !ro {
                s.pwrite(&[42; 4096], 0).unwrap();
                s.flush().unwrap();
            }
        };
        check("force", true, WriteBehind, None);
        check("force", false, WriteBehind, Some(65536));
        check("future", false, WriteBack, None);
        {
            let first = state.open_session("inherit", false).unwrap();
            state.set_local_cache_policy(WriteBehind);
            let second = state.open_session("inherit", false).unwrap();
            assert!(Arc::ptr_eq(&first.img, &second.img));
            assert_eq!(second.img.data_io.policy, WriteBack);
        }
        check("inherit", false, WriteBehind, Some(8192));
        check("future", false, WriteBehind, Some(65536));
        check("buffered", false, WriteBack, None);
        for (name, code, threshold) in cases {
            let info = file_header(&dir.path().join(name));
            assert_eq!(info.local_cache_policy, code);
            assert_eq!(info.local_cache_writebehind_threshold, threshold);
        }
    }

    #[test]
    fn local_cache_policy_writearound_rejects_sub_4k_block_size() {
        let dir = TempDir::new("writearound-sub4k");
        let local_dir = dir.path().join("local");
        fs::create_dir_all(&local_dir).unwrap();
        let block_size = 512u32;
        let virtual_size = 64 * 1024u64;
        let hdr = CubestorInfo::with_journal(virtual_size, "vol", "", block_size, 0).unwrap();
        let path = local_dir.join("vol");
        let f = fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        let len = volume_image_len(
            hdr.chunk_meta_offset,
            hdr.chunk_meta_bytes,
            hdr.chunk_blocks,
            hdr.block_size,
            hdr.chunk_count,
        );
        ftruncate_fd(f.as_raw_fd(), len).unwrap();
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        header_store(&mut raw, &hdr);
        pwrite_full(f.as_raw_fd(), &raw, 0).unwrap();
        let mut raw_l = [0u8; CUBESTOR_HEADER_SIZE];
        local_header_store(&mut raw_l, &hdr);
        pwrite_full(f.as_raw_fd(), &raw_l, hdr.local_header_begin).unwrap();
        drop(f);

        let local_dirfd = crate::io_util::open_path(
            &local_dir,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let state = Arc::new(
            CubestorState::open_local(local_dir.to_string_lossy().into_owned(), local_dirfd, false)
                .unwrap(),
        );
        state.set_local_cache_policy(super::LocalCachePolicy::WriteAround);

        // Writable open must fail fast with EINVAL because block_size < 4096.
        let err = match state.open_session("vol", false) {
            Ok(_) => panic!("expected EINVAL for sub-4K writearound open"),
            Err(err) => err,
        };
        assert_eq!(err.errno, libc::EINVAL, "{err}");

        // Read-only open does not open O_DIRECT and must still succeed.
        let ro = state.open_session("vol", true).unwrap();
        let mut buf = vec![0xffu8; 512];
        ro.pread(&mut buf, 0).unwrap();
        assert!(buf.iter().all(|&b| b == 0));
    }

    #[test]
    fn local_cache_writearound_rejects_failed_readahead_setup() {
        use std::os::unix::fs::OpenOptionsExt;
        let dir = TempDir::new("writearound-fadvise");
        let dirfd = fs::File::open(dir.path()).unwrap();
        let info = CubestorInfo::with_journal(64 * 1024, "vol", "", 4096, 0).unwrap();
        let fd = match OpenOptions::new()
            .create_new(true)
            .write(true)
            .custom_flags(libc::O_DIRECT)
            .open(dir.path().join("vol"))
        {
            Ok(file) => file,
            Err(e) if matches!(e.raw_os_error(), Some(libc::EINVAL | libc::EOPNOTSUPP)) => return,
            Err(e) => panic!("create O_DIRECT probe: {e}"),
        };
        let st = fstat_fd(fd.as_raw_fd()).unwrap();
        // Only the buffered fd is invalid: the direct open and inode check succeed.
        let err = open_local_write_fd(
            dirfd.as_raw_fd(),
            "vol",
            &info,
            &st,
            -1,
            true,
            LocalCachePolicy::WriteAround,
        )
        .unwrap_err();
        assert_eq!(err.errno, libc::EBADF);
        assert!(err.message.contains("disable readahead"));
    }

    #[test]
    fn local_cache_policy_writebehind_and_writearound_roundtrip_and_concurrency() {
        use std::os::unix::fs::OpenOptionsExt;

        let dir = TempDir::new("cache-policy-e2e");
        let probe_path = dir.path().join("direct-probe");
        let supports_direct = fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .write(true)
            .custom_flags(libc::O_DIRECT)
            .open(&probe_path)
            .is_ok();
        let _ = fs::remove_file(&probe_path);

        let mut policies = vec![super::LocalCachePolicy::WriteBehind];
        if supports_direct {
            policies.push(super::LocalCachePolicy::WriteAround);
        }

        for policy in policies {
            let sub = dir.path().join(format!("p-{}", policy as u8));
            let local_dir = sub.join("local");
            let shared_dir = sub.join("shared");
            fs::create_dir_all(&local_dir).unwrap();
            fs::create_dir_all(&shared_dir).unwrap();

            let block_size = 4096u32;
            let nentries = 128u32;
            let mut shared_map = vec![CUBESTOR_ABSENT; nentries as usize];
            let mut shared_blocks = Vec::new();
            let mut shared_alloc = Vec::new();
            for p in 0..32u32 {
                shared_map[p as usize] = p + 1;
                shared_blocks.push((p + 1, (0x10 + p) as u8));
                shared_alloc.push(p + 1);
            }
            write_test_image(
                &shared_dir.join("vol"),
                "vol",
                block_size,
                nentries,
                nentries,
                &shared_map,
                &shared_blocks,
                &shared_alloc,
                0,
                false,
            );
            write_test_image(
                &local_dir.join("vol"),
                "vol",
                block_size,
                nentries,
                nentries,
                &vec![CUBESTOR_ABSENT; nentries as usize],
                &[],
                &[],
                0,
                true,
            );

            let local_dirfd = crate::io_util::open_path(
                &local_dir,
                libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
                0,
            )
            .unwrap();
            let shared_store = Arc::new(
                crate::backend::overlay::shared::DirectoryShared::open(&shared_dir).unwrap(),
            );
            let state = Arc::new(
                CubestorState::new(
                    local_dir.to_string_lossy().into_owned(),
                    shared_dir.to_string_lossy().into_owned(),
                    false,
                    local_dirfd,
                    shared_store,
                    false,
                    true, // exercise cache-shared copy-up under both policies
                    256 * 1024,
                )
                .unwrap(),
            );
            let path = local_dir.join("vol");
            let mut info = file_header(&path);
            info.local_cache_policy = policy as u32;
            info.local_cache_writebehind_threshold = 16384;
            let mut header = [0; CUBESTOR_HEADER_SIZE];
            info.store_local(&mut header);
            let file = OpenOptions::new().write(true).open(path).unwrap();
            pwrite_full(file.as_raw_fd(), &header, info.local_header_begin).unwrap();

            let session = Arc::new(state.open_session("vol", false).unwrap());
            assert_eq!(session.img.data_io.policy, policy);
            assert_eq!(
                session.img.data_io.writebehind.threshold(),
                (policy == LocalCachePolicy::WriteBehind).then_some(16384)
            );
            if policy == super::LocalCachePolicy::WriteAround {
                assert!(read_unpoison(&session.img.inner).local_write_fd.is_some());
            } else {
                assert!(read_unpoison(&session.img.inner).local_write_fd.is_none());
            }

            // 1) Read shared pages [0..16) -> triggers cache-shared copy-up into local.
            let mut rbuf = vec![0u8; 16 * block_size as usize];
            session.pread(&mut rbuf, 0).unwrap();
            for p in 0..16usize {
                assert!(
                    rbuf[p * 4096..(p + 1) * 4096]
                        .iter()
                        .all(|&b| b == (0x10 + p as u8)),
                    "policy={policy:?} shared read page {p}"
                );
            }

            // 2) Aligned write exceeding the volume's writebehind threshold
            //    using an unaligned slice offset to also exercise O_DIRECT bounce.
            let write_pages = 72usize;
            let mut raw_w = vec![0u8; write_pages * 4096 + 13];
            for p in 0..write_pages {
                raw_w[13 + p * 4096..13 + (p + 1) * 4096].fill(0x80 + (p % 64) as u8);
            }
            let unaligned_w = &raw_w[13..13 + write_pages * 4096];
            session.pwrite(unaligned_w, 32 * 4096).unwrap();

            // Under WriteAround, freshly written data pages must bypass the
            // host page cache (0 resident pages via mincore before any read).
            if policy == super::LocalCachePolicy::WriteAround {
                let (fd, off) = {
                    let img = read_unpoison(&session.img.inner);
                    let ent = img.local_map_get(40u64).unwrap();
                    let blk = cubestor_block(ent);
                    let off = img.data_begin_for_page(40u64).unwrap()
                        + (u64::from(blk) - 1) * u64::from(img.block_size);
                    (img.local_fd.as_raw_fd(), off)
                };
                // SAFETY: `fd` is an open file covering `[off, off + 4096)`.
                let map = unsafe {
                    libc::mmap(
                        std::ptr::null_mut(),
                        4096,
                        libc::PROT_READ,
                        libc::MAP_SHARED,
                        fd,
                        off as libc::off_t,
                    )
                };
                assert_ne!(map, libc::MAP_FAILED);
                let mut vec = [0u8; 1];
                // SAFETY: `map` is a 1-page valid mapping and `vec` has 1 byte.
                let rc = unsafe { libc::mincore(map, 4096, vec.as_mut_ptr()) };
                // SAFETY: `map` was returned by `mmap` above.
                unsafe { libc::munmap(map, 4096) };
                assert_eq!(rc, 0);
                assert_eq!(
                    vec[0] & 1,
                    0,
                    "writearound data page should not be resident in host page cache"
                );
            }

            // 3) Partial-page RMW on page 2 (previously copied up from shared).
            session.pwrite(&[0xee; 128], 2 * 4096 + 64).unwrap();

            // 4) In-place write_zeroes (`no_hole = true`) on pages 34..36 and
            //    punch-hole write_zeroes (`no_hole = false`) on pages 36..38.
            session
                .write_zeroes(2 * 4096, 34 * 4096, false, true)
                .unwrap();
            session
                .write_zeroes(2 * 4096, 36 * 4096, false, false)
                .unwrap();

            // 5) Only writearound serializes reads with overlapping writes.
            // Buffered reads may see bytes from multiple rounds. Check every
            // byte against the page's initial value and the writer's patterns,
            // then verify the exact last generation after flush and reopen.
            let start = Arc::new(std::sync::Barrier::new(4));
            let s_w = Arc::clone(&session);
            let start_w = Arc::clone(&start);
            let writer = std::thread::spawn(move || {
                let mut page_buf = crate::io_util::AlignedBuf::new(4096);
                start_w.wait();
                for round in 1u8..=40 {
                    for p in 16u64..24 {
                        page_buf.fill(round + (p - 16) as u8 * 16);
                        s_w.pwrite(&page_buf, p * 4096).unwrap();
                    }
                }
            });
            let mut readers = Vec::new();
            for _ in 0..3 {
                let s_r = Arc::clone(&session);
                let start_r = Arc::clone(&start);
                readers.push(std::thread::spawn(move || {
                    let mut buf = vec![0u8; 4096];
                    start_r.wait();
                    for _ in 0..40 {
                        for p in 16u64..24 {
                            s_r.pread(&mut buf, p * 4096).unwrap();
                            let initial = 0x10 + p as u8;
                            let base = (p - 16) as u8 * 16;
                            assert!(
                                buf.iter()
                                    .all(|&b| b == initial || (base + 1..=base + 40).contains(&b)),
                                "unexpected data under {policy:?} on page {p}"
                            );
                            if policy == LocalCachePolicy::WriteAround {
                                assert!(
                                    buf.iter().all(|&b| b == buf[0]),
                                    "torn direct write on page {p}"
                                );
                            }
                        }
                    }
                }));
            }
            writer.join().unwrap();
            for r in readers {
                r.join().unwrap();
            }

            session.flush().unwrap();
            drop(session);

            // Reopen read-only and verify durability and exact contents.
            let ro = state.open_session("vol", true).unwrap();
            assert!(read_unpoison(&ro.img.inner).local_write_fd.is_none());
            let mut verify = vec![0u8; 4096];
            ro.pread(&mut verify, 2 * 4096).unwrap();
            assert!(verify[..64].iter().all(|&b| b == 0x12));
            assert!(verify[64..192].iter().all(|&b| b == 0xee));
            assert!(verify[192..].iter().all(|&b| b == 0x12));

            for p in 32..34 {
                ro.pread(&mut verify, (p as u64) * 4096).unwrap();
                let exp = 0x80 + ((p - 32) % 64) as u8;
                assert!(verify.iter().all(|&b| b == exp));
            }
            for p in 34..38 {
                ro.pread(&mut verify, (p as u64) * 4096).unwrap();
                assert!(verify.iter().all(|&b| b == 0));
            }
            for p in 16u64..24 {
                ro.pread(&mut verify, p * 4096).unwrap();
                assert!(verify.iter().all(|&b| b == 40 + (p - 16) as u8 * 16));
            }
        }
    }

    #[test]
    fn open_and_lock_local_rejects_unlinked_ghost_inode() {
        let dir = TempDir::new("ghost-inode-open");
        let path = dir.path().join("vol");
        fs::write(&path, b"placeholder").unwrap();

        let dir_fd = crate::io_util::open_path(
            dir.path(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let holder = crate::io_util::open_path(&path, libc::O_RDONLY | libc::O_CLOEXEC, 0).unwrap();
        crate::io_util::lock_file_ex(holder.as_raw_fd()).unwrap();

        let dir_raw = dir_fd.as_raw_fd();
        let opener = std::thread::spawn(move || {
            open_and_lock_local(dir_raw, "vol", libc::O_RDWR | libc::O_CLOEXEC)
        });
        // Give the opener thread time to complete openat() and block in flock().
        std::thread::sleep(std::time::Duration::from_millis(50));
        // Simulate reclaim unlinking the file while holding LOCK_EX, then releasing the lock.
        fs::remove_file(&path).unwrap();
        drop(holder);

        let err = opener.join().unwrap().unwrap_err();
        assert_eq!(err.errno, libc::ENOENT, "unexpected error: {err:?}");

        // Symlinks must be rejected immediately with EINVAL (via O_NOFOLLOW).
        let target = dir.path().join("target");
        fs::write(&target, b"real").unwrap();
        let link = dir.path().join("symlink_vol");
        std::os::unix::fs::symlink(&target, &link).unwrap();
        let sym_err = open_and_lock_local(
            dir_fd.as_raw_fd(),
            "symlink_vol",
            libc::O_RDONLY | libc::O_CLOEXEC,
        )
        .unwrap_err();
        assert_eq!(sym_err.errno, libc::EINVAL, "unexpected error: {sym_err:?}");
    }

    fn mark_prepared_delta_pair(local_dir: &Path, shared_dir: &Path, name: &str) {
        let sf = OpenOptions::new()
            .read(true)
            .write(true)
            .open(shared_dir.join(name))
            .unwrap();
        let mut sinfo = read_header(sf.as_raw_fd()).unwrap();
        sinfo.global_flags |= CUBESTOR_G_F_FULL;
        let mut sh = [0u8; CUBESTOR_HEADER_SIZE];
        header_store(&mut sh, &sinfo);
        pwrite_full(sf.as_raw_fd(), &sh, 0).unwrap();

        let lf = OpenOptions::new()
            .read(true)
            .write(true)
            .open(local_dir.join(name))
            .unwrap();
        let mut linfo = read_header(lf.as_raw_fd()).unwrap();
        linfo.local_flags |= CUBESTOR_L_F_DELTA;
        let mut lh = [0u8; CUBESTOR_HEADER_SIZE];
        local_header_store(&mut lh, &linfo);
        pwrite_full(lf.as_raw_fd(), &lh, linfo.local_header_begin).unwrap();
    }

    #[test]
    fn set_local_flags_marks_attached_overlay_readonly_reclaimable_on_rw_and_ro_sessions() {
        let dir = TempDir::new("set-local-flags-live");
        let (local, shared) = make_overlay_pair_for_test(dir.path(), "vol", 4 << 20, 4096);
        mark_prepared_delta_pair(&local, &shared, "vol");
        let local_fd = crate::io_util::open_path(
            &local,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared).unwrap());
        let state = Arc::new(
            CubestorState::new(
                local.to_string_lossy().into_owned(),
                shared.to_string_lossy().into_owned(),
                false,
                local_fd,
                shared_store,
                false,
                false,
                0,
            )
            .unwrap(),
        );

        // Unattached export must fail with ENOENT.
        let err = state
            .set_local_flags("vol", CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE)
            .unwrap_err();
        assert_eq!(err.errno, libc::ENOENT);

        // 1) Read-only session (e.g. ublk attach --readonly --reclaimable): local_fd is O_RDONLY.
        {
            let ro = state.open_session("vol", true).unwrap();
            // RECLAIMABLE without READONLY must fail with EINVAL.
            let err = state
                .set_local_flags("vol", CUBESTOR_L_F_RECLAIMABLE)
                .unwrap_err();
            assert_eq!(err.errno, libc::EINVAL);

            state
                .set_local_flags("vol", CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE)
                .unwrap();
            // Idempotent repeat succeeds.
            state
                .set_local_flags("vol", CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE)
                .unwrap();
            drop(ro);
        }
        let f = OpenOptions::new()
            .read(true)
            .open(local.join("vol"))
            .unwrap();
        let hdr = read_header(f.as_raw_fd()).unwrap();
        assert_eq!(
            hdr.local_flags & (CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE),
            CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE
        );

        // 2) Writable session (e.g. NBD/NVMe attach --readonly --reclaimable) on a clean volume:
        //    marks local header and immediately closes device writes with EROFS.
        let (local2, shared2) = make_overlay_pair_for_test(dir.path(), "vol2", 4 << 20, 4096);
        mark_prepared_delta_pair(&local2, &shared2, "vol2");
        let local2_fd = crate::io_util::open_path(
            &local2,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared2_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared2).unwrap());
        let state2 = Arc::new(
            CubestorState::new(
                local2.to_string_lossy().into_owned(),
                shared2.to_string_lossy().into_owned(),
                false,
                local2_fd,
                shared2_store,
                false,
                false,
                0,
            )
            .unwrap(),
        );
        {
            let rw = state2.open_session("vol2", false).unwrap();
            state2
                .set_local_flags("vol2", CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE)
                .unwrap();
            let err = rw.pwrite(&[0x55; 4096], 0).unwrap_err();
            assert_eq!(err.errno, libc::EROFS);
            drop(rw);
        }
        let f2 = OpenOptions::new()
            .read(true)
            .open(local2.join("vol2"))
            .unwrap();
        let hdr2 = read_header(f2.as_raw_fd()).unwrap();
        assert_eq!(
            hdr2.local_flags & (CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE),
            CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE
        );

        // 3) Volume with unpublished device writes must reject RECLAIMABLE.
        let (local3, shared3) = make_overlay_pair_for_test(dir.path(), "dirty", 4 << 20, 4096);
        mark_prepared_delta_pair(&local3, &shared3, "dirty");
        let local3_fd = crate::io_util::open_path(
            &local3,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared3_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared3).unwrap());
        let state3 = Arc::new(
            CubestorState::new(
                local3.to_string_lossy().into_owned(),
                shared3.to_string_lossy().into_owned(),
                false,
                local3_fd,
                shared3_store,
                false,
                false,
                0,
            )
            .unwrap(),
        );
        {
            let rw = state3.open_session("dirty", false).unwrap();
            rw.pwrite(&[0xaa; 4096], 0).unwrap();
            let err = state3
                .set_local_flags("dirty", CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE)
                .unwrap_err();
            assert_eq!(err.errno, libc::EINVAL);
            drop(rw);
        }

        // 4) Unsynced non-delta volume (e.g. cloned from an unsynced parent with dev_write_time == 0)
        //    must reject RECLAIMABLE even though no new device write happened after open, while
        //    READONLY alone still succeeds.
        let (local4, shared4) = make_overlay_pair_for_test(dir.path(), "cloned", 4 << 20, 4096);
        let local4_fd = crate::io_util::open_path(
            &local4,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared4_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared4).unwrap());
        let state4 = Arc::new(
            CubestorState::new(
                local4.to_string_lossy().into_owned(),
                shared4.to_string_lossy().into_owned(),
                false,
                local4_fd,
                shared4_store,
                false,
                false,
                0,
            )
            .unwrap(),
        );
        {
            let rw = state4.open_session("cloned", false).unwrap();
            let err = state4
                .set_local_flags("cloned", CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE)
                .unwrap_err();
            assert_eq!(err.errno, libc::EINVAL);
            state4
                .set_local_flags("cloned", CUBESTOR_L_F_READONLY)
                .unwrap();
            drop(rw);
        }
    }

    #[test]
    fn overlay_open_rejects_data_verify_compat_and_global_meta_mismatches() {
        use super::super::format::{
            CUBESTOR_OFF_COMPAT_FEATURES, CUBESTOR_OFF_FLAGS, CUBESTOR_OFF_GLOBAL_META_BYTES,
            CUBESTOR_OFF_GLOBAL_META_OFFSET,
        };
        let dir = TempDir::new("overlay-pair-mismatch");
        let (local, shared) = make_overlay_pair_for_test(dir.path(), "vol", 4 << 20, 4096);
        let local_fd = crate::io_util::open_path(
            &local,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared).unwrap());
        let state = Arc::new(
            CubestorState::new(
                local.to_string_lossy().into_owned(),
                shared.to_string_lossy().into_owned(),
                false,
                local_fd,
                shared_store,
                false,
                false,
                0,
            )
            .unwrap(),
        );

        let shared_path = shared.join("vol");
        let orig_hdr = {
            let mut f = fs::File::open(&shared_path).unwrap();
            let mut buf = [0u8; CUBESTOR_HEADER_SIZE];
            std::io::Read::read_exact(&mut f, &mut buf).unwrap();
            buf
        };
        let write_shared_hdr = |buf: &[u8; CUBESTOR_HEADER_SIZE]| {
            let f = fs::OpenOptions::new()
                .write(true)
                .open(&shared_path)
                .unwrap();
            pwrite_full(f.as_raw_fd(), buf, 0).unwrap();
        };

        // 1) DATA_VERIFY mismatch on a 4 MiB volume (same 64 KiB chunk_meta_bytes).
        let mut hdr = orig_hdr;
        let flags = u64::from_ne_bytes(
            hdr[CUBESTOR_OFF_FLAGS..CUBESTOR_OFF_FLAGS + 8]
                .try_into()
                .unwrap(),
        ) | CUBESTOR_G_F_DATA_VERIFY;
        hdr[CUBESTOR_OFF_FLAGS..CUBESTOR_OFF_FLAGS + 8].copy_from_slice(&flags.to_ne_bytes());
        write_shared_hdr(&hdr);
        let err = state.open_session("vol", false).err().unwrap();
        assert_eq!(err.errno, libc::EINVAL);
        assert!(err.message.contains("data_verify"), "{}", err.message);

        // 2) Unknown compat_features and unknown global_flags bits on shared stay
        //    forward-compatible and still open cleanly.
        let mut hdr = orig_hdr;
        hdr[CUBESTOR_OFF_COMPAT_FEATURES..CUBESTOR_OFF_COMPAT_FEATURES + 8]
            .copy_from_slice(&(1u64 << 40).to_ne_bytes());
        let unknown_flag = u64::from_ne_bytes(
            hdr[CUBESTOR_OFF_FLAGS..CUBESTOR_OFF_FLAGS + 8]
                .try_into()
                .unwrap(),
        ) | (1u64 << 40);
        hdr[CUBESTOR_OFF_FLAGS..CUBESTOR_OFF_FLAGS + 8]
            .copy_from_slice(&unknown_flag.to_ne_bytes());
        write_shared_hdr(&hdr);
        let sess = state.open_session("vol", false).unwrap();
        drop(sess);

        // 3) global_meta_offset / global_meta_bytes mismatch.
        let mut hdr = orig_hdr;
        hdr[CUBESTOR_OFF_GLOBAL_META_OFFSET..CUBESTOR_OFF_GLOBAL_META_OFFSET + 8]
            .copy_from_slice(&8192u64.to_ne_bytes());
        hdr[CUBESTOR_OFF_GLOBAL_META_BYTES..CUBESTOR_OFF_GLOBAL_META_BYTES + 8]
            .copy_from_slice(&4096u64.to_ne_bytes());
        write_shared_hdr(&hdr);
        let err = state.open_session("vol", false).err().unwrap();
        assert_eq!(err.errno, libc::EINVAL);
        assert!(
            err.message.contains("global_meta_offset"),
            "{}",
            err.message
        );

        // 4) Restoring matching header succeeds.
        write_shared_hdr(&orig_hdr);
        let sess = state.open_session("vol", false).unwrap();
        drop(sess);
    }

    #[test]
    fn remount_generation_bump_evicts_shared_meta_cache() {
        struct BumpingVolume {
            inner: Box<dyn SharedVolume>,
            gen: Arc<AtomicU64>,
        }
        impl SharedVolume for BumpingVolume {
            fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
                self.inner.read_at(offset, buf)
            }
            fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
                self.inner.write_at(offset, buf)
            }
            fn get_size(&self) -> io::Result<u64> {
                self.inner.get_size()
            }
            fn sync_data(&self) -> io::Result<()> {
                self.inner.sync_data()
            }
            fn file_id(&self) -> io::Result<Option<(u64, u64)>> {
                self.inner.file_id()
            }
            fn mount_generation(&self) -> u64 {
                self.gen.load(Ordering::Acquire)
            }
        }
        struct BumpingStore {
            inner: crate::backend::overlay::shared::DirectoryShared,
            gen: Arc<AtomicU64>,
        }
        impl SharedStore for BumpingStore {
            fn capabilities(&self) -> crate::backend::overlay::shared::SharedCapabilities {
                self.inner.capabilities()
            }
            fn open_volume(&self, name: &str, writable: bool) -> Result<Box<dyn SharedVolume>> {
                Ok(Box::new(BumpingVolume {
                    inner: self.inner.open_volume(name, writable)?,
                    gen: Arc::clone(&self.gen),
                }))
            }
            fn list_volumes(&self) -> Result<Vec<String>> {
                self.inner.list_volumes()
            }
        }

        let dir = TempDir::new("remount-cache-evict");
        let local = dir.path().join("local");
        let shared = dir.path().join("shared");
        fs::create_dir_all(&local).unwrap();
        fs::create_dir_all(&shared).unwrap();

        let virtual_size = 8 * 4096;
        let mut sinfo = CubestorInfo::new_empty(virtual_size, "vol", "").unwrap();
        sinfo.global_flags |= CUBESTOR_G_F_FULL;
        let mut sraw = [0u8; CUBESTOR_HEADER_SIZE];
        sinfo.store(&mut sraw);
        let shared_len = volume_image_len(
            sinfo.chunk_meta_offset,
            sinfo.chunk_meta_bytes,
            sinfo.chunk_blocks,
            sinfo.block_size,
            sinfo.chunk_count,
        );
        let sf = fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(shared.join("vol"))
            .unwrap();
        sf.set_len(shared_len).unwrap();
        pwrite_full(sf.as_raw_fd(), &sraw, 0).unwrap();

        let mut linfo = CubestorInfo::new_empty(virtual_size, "vol", "").unwrap();
        linfo.local_header_present = true;
        let mut lraw = [0u8; CUBESTOR_HEADER_SIZE];
        linfo.store(&mut lraw);
        let mut llraw = [0u8; CUBESTOR_HEADER_SIZE];
        local_header_store(&mut llraw, &linfo);
        let lf = fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(local.join("vol"))
            .unwrap();
        lf.set_len(shared_len).unwrap();
        pwrite_full(lf.as_raw_fd(), &lraw, 0).unwrap();
        pwrite_full(lf.as_raw_fd(), &llraw, linfo.local_header_begin).unwrap();

        let gen = Arc::new(AtomicU64::new(1));
        let store = Arc::new(BumpingStore {
            inner: crate::backend::overlay::shared::DirectoryShared::open(&shared).unwrap(),
            gen: Arc::clone(&gen),
        });
        let local_dirfd = crate::io_util::open_path(
            &local,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let state = Arc::new(
            CubestorState::new(
                local.to_string_lossy().into_owned(),
                shared.to_string_lossy().into_owned(),
                false,
                local_dirfd,
                store,
                false,
                false,
                0,
            )
            .unwrap(),
        );
        let sess = state.open_session("vol", false).unwrap();
        let vol_id = read_unpoison(&sess.img.inner).vol_id;
        let key = SharedMetaKey {
            vol_id,
            kind: META_KIND_SHARED_MAP,
            chunk: 0,
            page: 0,
        };
        let mut buf = [0u8; 4096];
        sess.pread(&mut buf, 0).unwrap();
        assert!(state.shared_meta_cache.has_page(key));

        // Simulate a remount generation bump and verify cached entries are dropped.
        gen.store(2, Ordering::Release);
        {
            let img = read_unpoison(&sess.img.inner);
            img.shared_reader().unwrap().sync_mount_gen();
        }
        assert!(!state.shared_meta_cache.has_page(key));
        assert_eq!(state.shared_meta_cache_used_bytes(), 0);
    }

    #[test]
    fn shared_outage_defer_refunds_ratelimit_tokens() {
        use crate::backend::overlay::shared::{
            DirectoryShared, RecoveringSharedStore, SharedCapabilities, SharedRetryPolicy,
            SharedStore, SharedVolume, ShutdownSignal,
        };
        use crate::ratelimit::{DeferGuard, RwLimit, StorageRateLimit};
        use std::time::Duration;

        struct OutageVol {
            inner: Box<dyn SharedVolume>,
            outage: Arc<AtomicBool>,
        }
        impl SharedVolume for OutageVol {
            fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
                if self.outage.load(Ordering::Acquire) {
                    return Err(io::Error::from_raw_os_error(libc::ENOTCONN));
                }
                self.inner.read_at(offset, buf)
            }
            fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
                self.inner.write_at(offset, buf)
            }
            fn get_size(&self) -> io::Result<u64> {
                self.inner.get_size()
            }
            fn sync_data(&self) -> io::Result<()> {
                self.inner.sync_data()
            }
        }
        struct OutageStore {
            inner: DirectoryShared,
            outage: Arc<AtomicBool>,
        }
        impl SharedStore for OutageStore {
            fn capabilities(&self) -> SharedCapabilities {
                self.inner.capabilities()
            }
            fn open_volume(&self, name: &str, writable: bool) -> Result<Box<dyn SharedVolume>> {
                if self.outage.load(Ordering::Acquire) {
                    return Err(Error::new(libc::ENOTCONN, "injected outage"));
                }
                Ok(Box::new(OutageVol {
                    inner: self.inner.open_volume(name, writable)?,
                    outage: Arc::clone(&self.outage),
                }))
            }
            fn list_volumes(&self) -> Result<Vec<String>> {
                self.inner.list_volumes()
            }
        }

        let dir = TempDir::new("defer-ratelimit-refund");
        let local = dir.path().join("local");
        let shared = dir.path().join("shared");
        fs::create_dir_all(&local).unwrap();
        fs::create_dir_all(&shared).unwrap();

        let virtual_size = 64 * 1024;
        let page_data = vec![0x5Au8; 4096];
        // Build a valid shared image containing page 0 = 0x5A, then pair a clean local overlay.
        {
            let tmp_local = dir.path().join("seed-local");
            fs::create_dir_all(&tmp_local).unwrap();
            let mut sinfo = CubestorInfo::new_empty(virtual_size, "vol", "").unwrap();
            sinfo.global_flags |= CUBESTOR_G_F_FULL;
            sinfo.local_header_present = true;
            let mut sraw = [0u8; CUBESTOR_HEADER_SIZE];
            sinfo.store(&mut sraw);
            let mut slraw = [0u8; CUBESTOR_HEADER_SIZE];
            local_header_store(&mut slraw, &sinfo);
            let min_len = volume_image_len(
                sinfo.chunk_meta_offset,
                sinfo.chunk_meta_bytes,
                sinfo.chunk_blocks,
                sinfo.block_size,
                sinfo.chunk_count,
            );
            let sf = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(tmp_local.join("vol"))
                .unwrap();
            sf.set_len(min_len).unwrap();
            pwrite_full(sf.as_raw_fd(), &sraw, 0).unwrap();
            pwrite_full(sf.as_raw_fd(), &slraw, sinfo.local_header_begin).unwrap();
            drop(sf);

            let seed = crate::backend::local::LocalBackend::open(&tmp_local, false).unwrap();
            let s = seed.open("vol", false).unwrap();
            s.pwrite(&page_data, 0, IoFlags::default()).unwrap();
            s.flush().unwrap();
            drop(s);
            seed.shutdown();
            fs::copy(tmp_local.join("vol"), shared.join("vol")).unwrap();

            let shdr = crate::io_util::read_header(
                fs::File::open(shared.join("vol")).unwrap().as_raw_fd(),
            )
            .unwrap();
            let mut linfo = CubestorInfo::new_empty(virtual_size, "vol", "").unwrap();
            linfo.uuid = shdr.uuid;
            linfo.local_header_present = true;
            let mut lraw = [0u8; CUBESTOR_HEADER_SIZE];
            linfo.store(&mut lraw);
            let mut llraw = [0u8; CUBESTOR_HEADER_SIZE];
            local_header_store(&mut llraw, &linfo);
            let lf = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(local.join("vol"))
                .unwrap();
            lf.set_len(min_len).unwrap();
            pwrite_full(lf.as_raw_fd(), &lraw, 0).unwrap();
            pwrite_full(lf.as_raw_fd(), &llraw, linfo.local_header_begin).unwrap();
        }

        let outage = Arc::new(AtomicBool::new(false));
        let raw = Arc::new(OutageStore {
            inner: DirectoryShared::open(&shared).unwrap(),
            outage: Arc::clone(&outage),
        });
        let recovering: Arc<dyn SharedStore> = Arc::new(RecoveringSharedStore::new(
            raw,
            SharedRetryPolicy::daemon(None, Arc::new(ShutdownSignal::new())),
        ));

        let local_dirfd = crate::io_util::open_path(
            &local,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        // Tight 1-IOPS limits on both volume read and storage shared read:
        // if deferred shared-outage retries leaked tokens, the first read
        // after recovery would be rate-limited.
        let vol_limit = RwLimit::new(1, 0, 0, 0);
        let storage_limit = StorageRateLimit {
            local: RwLimit::unlimited(),
            shared: RwLimit::new(1, 0, 0, 0),
        };
        let mut state_inner = CubestorState::new(
            local.to_string_lossy().into_owned(),
            shared.to_string_lossy().into_owned(),
            false,
            local_dirfd,
            recovering,
            false,
            false,
            0,
        )
        .unwrap();
        state_inner.install_limits(vol_limit, storage_limit);
        let state = Arc::new(state_inner);
        let sess = state.open_session("vol", false).unwrap();

        // Trigger shared outage under DeferGuard: repeated deferred reads must
        // refund both volume and storage.shared read tokens.
        outage.store(true, Ordering::Release);
        let _defer = DeferGuard::enter();
        for _ in 0..5 {
            let mut buf = [0u8; 4096];
            let err = sess.pread(&mut buf, 0).unwrap_err();
            assert!(err.is_throttle(), "expected throttle during outage: {err}");
        }

        // Heal outage and wait for the 20ms recovery backoff window.
        outage.store(false, Ordering::Release);
        std::thread::sleep(Duration::from_millis(35));

        let mut buf = [0u8; 4096];
        sess.pread(&mut buf, 0)
            .expect("read after outage recovery must not be starved by leaked tokens");
        assert_eq!(buf, page_data.as_slice());
    }

    #[test]
    fn local_read_throttle_does_not_block_concurrent_write_zeroes_and_flush() {
        use crate::ratelimit::{RwLimit, StorageRateLimit};
        use std::sync::{mpsc, Barrier};
        use std::time::{Duration, Instant};

        let dir = TempDir::new("local-read-throttle-no-block");
        let (local, shared) = make_overlay_pair_for_test(dir.path(), "vol", 1024 * 1024, 4096);
        let local_fd = crate::io_util::open_path(
            &local,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared).unwrap());
        let mut state_inner = CubestorState::new(
            local.to_string_lossy().into_owned(),
            shared.to_string_lossy().into_owned(),
            false,
            local_fd,
            shared_store,
            false,
            false,
            0,
        )
        .unwrap();
        // 1 IOPS on local read so the second read sleeps ~1s inside charge_request;
        // local writes remain unlimited.
        state_inner.install_limits(
            RwLimit::unlimited(),
            StorageRateLimit {
                local: RwLimit::new(1, 0, 0, 0),
                shared: RwLimit::unlimited(),
            },
        );
        let state = Arc::new(state_inner);
        let reader_sess = Arc::new(state.open_session("vol", false).unwrap());
        let writer_sess = Arc::new(state.open_session("vol", false).unwrap());

        // Seed pages 0..4 locally and flush.
        for p in 0..4u64 {
            let data = vec![0x10 + p as u8; 4096];
            writer_sess.pwrite(&data, p * 4096).unwrap();
        }
        writer_sess.flush().unwrap();

        // Exercise both aligned (`read_aligned_pages`) and unaligned (`read_single_page`)
        // local reads while throttled.
        for (case_idx, (read_off, read_len)) in [(0u64, 4096usize), (128u64, 256usize)]
            .into_iter()
            .enumerate()
        {
            if case_idx == 0 {
                // Consume the initial 1-IOPS burst token so the next read sleeps ~1s.
                let mut warm = vec![0u8; 4096];
                reader_sess.pread(&mut warm, 0).unwrap();
            }

            let barrier = Arc::new(Barrier::new(2));
            let read_done = Arc::new(AtomicBool::new(false));
            let (done_tx, done_rx) = mpsc::channel();

            let r_sess = Arc::clone(&reader_sess);
            let r_bar = Arc::clone(&barrier);
            let r_done = Arc::clone(&read_done);
            let reader = std::thread::spawn(move || {
                let mut buf = vec![0u8; read_len];
                r_bar.wait();
                r_sess.pread(&mut buf, read_off).unwrap();
                r_done.store(true, Ordering::Release);
                let _ = done_tx.send(buf);
            });

            barrier.wait();
            let started = Instant::now();
            // Concurrent pwrite (fresh + overwrite), write_zeroes, and flush on other pages
            // all require `inner.write()` and must finish well before the ~1s throttled read.
            let write_page = 10 + case_idx as u64;
            let zero_page = 2 + case_idx as u64;
            let payload = vec![0xA0 + case_idx as u8; 4096];
            writer_sess.pwrite(&payload, write_page * 4096).unwrap();
            writer_sess
                .write_zeroes(4096, zero_page * 4096, false, false)
                .unwrap();
            writer_sess.flush().unwrap();
            let write_elapsed = started.elapsed();

            assert!(
                !read_done.load(Ordering::Acquire),
                "case {case_idx}: writer waited for throttled read ({write_elapsed:?})"
            );
            assert!(
                write_elapsed < Duration::from_millis(500),
                "case {case_idx}: concurrent write/zero/flush took too long: {write_elapsed:?}"
            );

            let read_buf = done_rx
                .recv_timeout(Duration::from_secs(5))
                .expect("throttled local read timed out");
            reader.join().unwrap();
            assert!(read_buf.iter().all(|&b| b == 0x10));
        }
    }

    #[test]
    fn base_follow_read_and_unlink_fallback_do_not_block_concurrent_writer() {
        use crate::ratelimit::{RwLimit, StorageRateLimit};
        use std::sync::{mpsc, Barrier};
        use std::time::{Duration, Instant};

        let dir = TempDir::new("base-follow-read-no-block");
        let block = 4096u32;
        let size = 1024 * 1024u64;
        crate::backend::local::create(dir.path(), "parent", size, 0, block).unwrap();
        {
            let backend = crate::backend::local::LocalBackend::open(dir.path(), true).unwrap();
            let psess = backend.open("parent", false).unwrap();
            psess.pwrite(&vec![0x11u8; 4096], 0, IoFlags(0)).unwrap();
            psess.pwrite(&vec![0x12u8; 4096], 4096, IoFlags(0)).unwrap();
            psess.flush().unwrap();
        }
        crate::backend::local::clone(dir.path(), "parent", "child", 0, true).unwrap();
        // Diverge parent page 0 so we can confirm reads follow the parent while alive.
        poke_mapped_block(&dir.path().join("parent"), 0, 0x22);

        let local_fd = crate::io_util::open_path(
            dir.path(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let mut state_inner =
            CubestorState::open_local(dir.path().to_string_lossy().into_owned(), local_fd, true)
                .unwrap();
        state_inner.install_limits(
            RwLimit::unlimited(),
            StorageRateLimit {
                local: RwLimit::new(1, 0, 0, 0),
                shared: RwLimit::unlimited(),
            },
        );
        let state = Arc::new(state_inner);
        let reader_sess = Arc::new(state.open_session("child", false).unwrap());
        let writer_sess = Arc::new(state.open_session("child", false).unwrap());
        assert!(read_unpoison(&reader_sess.img.inner)
            .base_alive
            .load(Ordering::Acquire));

        // 1) Warm read consumes the 1-IOPS burst and verifies parent follow works.
        let mut warm = vec![0u8; 4096];
        reader_sess.pread(&mut warm, 0).unwrap();
        assert!(warm.iter().all(|&b| b == 0x22));

        // 2) Throttled parent follow read must not block concurrent pwrite on another page.
        let barrier = Arc::new(Barrier::new(2));
        let read_done = Arc::new(AtomicBool::new(false));
        let (done_tx, done_rx) = mpsc::channel();
        let r_sess = Arc::clone(&reader_sess);
        let r_bar = Arc::clone(&barrier);
        let r_done = Arc::clone(&read_done);
        let reader = std::thread::spawn(move || {
            let mut buf = vec![0u8; 4096];
            r_bar.wait();
            r_sess.pread(&mut buf, 0).unwrap();
            r_done.store(true, Ordering::Release);
            let _ = done_tx.send(buf);
        });

        barrier.wait();
        let started = Instant::now();
        writer_sess.pwrite(&vec![0x77u8; 4096], 8 * 4096).unwrap();
        let write_elapsed = started.elapsed();
        assert!(
            !read_done.load(Ordering::Acquire),
            "writer waited for throttled parent follow read ({write_elapsed:?})"
        );
        assert!(
            write_elapsed < Duration::from_millis(500),
            "concurrent write during parent follow took too long: {write_elapsed:?}"
        );
        let followed = done_rx
            .recv_timeout(Duration::from_secs(5))
            .expect("throttled parent follow read timed out");
        reader.join().unwrap();
        assert!(followed.iter().all(|&b| b == 0x22));

        // 3) Unlink parent and trigger the 4096-read nlink check: fstat_fd detects
        //    st_nlink == 0, deactivates base without holding inner across fstat/pread,
        //    and falls back to child's local block (0x11) without blocking concurrent writes.
        fs::remove_file(dir.path().join("parent")).unwrap();
        read_unpoison(&reader_sess.img.inner)
            .base_reads
            .store(4095, Ordering::Relaxed);

        let barrier2 = Arc::new(Barrier::new(2));
        let read_done2 = Arc::new(AtomicBool::new(false));
        let (done_tx2, done_rx2) = mpsc::channel();
        let r_sess2 = Arc::clone(&reader_sess);
        let r_bar2 = Arc::clone(&barrier2);
        let r_done2 = Arc::clone(&read_done2);
        let reader2 = std::thread::spawn(move || {
            let mut buf = vec![0u8; 256];
            r_bar2.wait();
            // Unaligned single-page read hits `read_single_page`'s BaseOrLocal path.
            r_sess2.pread(&mut buf, 64).unwrap();
            r_done2.store(true, Ordering::Release);
            let _ = done_tx2.send(buf);
        });

        barrier2.wait();
        let started2 = Instant::now();
        writer_sess.pwrite(&vec![0x88u8; 4096], 9 * 4096).unwrap();
        let write_elapsed2 = started2.elapsed();
        assert!(
            !read_done2.load(Ordering::Acquire),
            "writer waited for parent unlink fallback read ({write_elapsed2:?})"
        );
        assert!(
            write_elapsed2 < Duration::from_millis(500),
            "concurrent write during parent unlink fallback took too long: {write_elapsed2:?}"
        );
        let fallback = done_rx2
            .recv_timeout(Duration::from_secs(5))
            .expect("parent unlink fallback read timed out");
        reader2.join().unwrap();
        assert!(
            fallback.iter().all(|&b| b == 0x11),
            "expected local fallback bytes after parent unlink"
        );
        let img = read_unpoison(&reader_sess.img.inner);
        assert!(!img.base_alive.load(Ordering::Acquire));
        assert!(read_unpoison(&img.base).is_none());
    }

    #[test]
    fn writearound_and_data_verify_concurrent_read_write_no_false_crc_or_deadlock() {
        use std::sync::{mpsc, Barrier};
        use std::time::Duration;

        let dir = TempDir::new("writearound-verify-concurrent");
        let (local, shared) =
            make_overlay_pair_with_verify(dir.path(), "vol", 1024 * 1024, 4096, true);
        let path = local.join("vol");
        let mut info = file_header(&path);
        info.local_cache_policy = LocalCachePolicy::WriteAround as u32;
        let mut lh = [0u8; CUBESTOR_HEADER_SIZE];
        info.store_local(&mut lh);
        let f = OpenOptions::new().write(true).open(&path).unwrap();
        pwrite_full(f.as_raw_fd(), &lh, info.local_header_begin).unwrap();

        let local_fd = crate::io_util::open_path(
            &local,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        let shared_store =
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(&shared).unwrap());
        let state_inner = CubestorState::new(
            local.to_string_lossy().into_owned(),
            shared.to_string_lossy().into_owned(),
            false,
            local_fd,
            shared_store,
            false,
            false,
            0,
        )
        .unwrap();
        state_inner
            .verify_policy
            .store(VerifyPolicy::Error as u8, Ordering::Release);
        let state = Arc::new(state_inner);
        let session = Arc::new(state.open_session("vol", false).unwrap());
        assert_eq!(session.img.data_io.policy, LocalCachePolicy::WriteAround);

        // Seed 16 pages with uniform byte patterns.
        for p in 0..16u64 {
            session
                .pwrite(&vec![0x20 + p as u8; 4096], p * 4096)
                .unwrap();
        }
        session.flush().unwrap();

        let threads = 4usize; // 2 readers + 2 writers
        let barrier = Arc::new(Barrier::new(threads));
        let (done_tx, done_rx) = mpsc::channel();
        let mut handles = Vec::with_capacity(threads);

        for r in 0..2usize {
            let s = Arc::clone(&session);
            let b = Arc::clone(&barrier);
            let tx = done_tx.clone();
            handles.push(std::thread::spawn(move || {
                let mut aligned = vec![0u8; 4 * 4096];
                let mut unaligned = vec![0u8; 2048];
                b.wait();
                for iter in 0..150usize {
                    let base_page = ((iter + r * 3) % 9) as u64;
                    s.pread(&mut aligned, base_page * 4096)
                        .expect("aligned verified writearound read must not fail CRC");
                    // Pages 0..12 are only written as full uniform pages or zeroed.
                    for p in 0..4usize {
                        let slice = &aligned[p * 4096..(p + 1) * 4096];
                        let first = slice[0];
                        assert!(
                            slice.iter().all(|&byte| byte == first),
                            "torn page observed under WriteAround + data_verify"
                        );
                    }
                    let edge_off = ((iter + r) % 15) as u64 * 4096 + 512;
                    s.pread(&mut unaligned, edge_off)
                        .expect("unaligned verified writearound read must not fail CRC");
                }
                let _ = tx.send(());
            }));
        }

        for w in 0..2usize {
            let s = Arc::clone(&session);
            let b = Arc::clone(&barrier);
            let tx = done_tx.clone();
            handles.push(std::thread::spawn(move || {
                let mut buf = vec![0u8; 4096];
                b.wait();
                for iter in 0..120usize {
                    let page = ((iter + w * 5) % 12) as u64;
                    let fill = 0x40 + ((iter + w * 17) % 120) as u8;
                    if iter % 7 == 0 {
                        // Partial-page RMW on pages 12..16 exercises `write_partial_page` -> `read_single_page`.
                        let rmw_page = 12 + ((iter + w) % 4) as u64;
                        s.pwrite(&[fill; 512], rmw_page * 4096 + 256).unwrap();
                    } else if iter % 11 == 0 {
                        s.write_zeroes(4096, page * 4096, false, false).unwrap();
                    } else {
                        buf.fill(fill);
                        s.pwrite(&buf, page * 4096).unwrap();
                    }
                    if iter % 30 == 0 {
                        s.flush().unwrap();
                    }
                }
                let _ = tx.send(());
            }));
        }
        drop(done_tx);

        for _ in 0..threads {
            done_rx
                .recv_timeout(Duration::from_secs(15))
                .expect("concurrent WriteAround + data_verify test deadlocked or timed out");
        }
        for h in handles {
            h.join().unwrap();
        }
        assert_eq!(
            read_unpoison(&session.img.inner)
                .fence_flags
                .load(Ordering::Acquire),
            0,
            "volume must not be fenced"
        );
    }
}
