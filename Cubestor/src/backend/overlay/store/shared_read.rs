// SPDX-License-Identifier: Apache-2.0

//! Shared reads without the volume lock. Lock order for cache misses is
//! page stripes (if needed), then the window mutex, then a short read
//! guard for publication. A caller already holding inner never waits for
//! a window mutex, and no cache shard lock is held during backing I/O.

use super::{
    chunk_crc_begin, chunk_map_begin, crc32c, cubestor_block, cubestor_is_block, decode_u32s,
    load_crc32c, lock_unpoison, read_unpoison, volume_read, CachePage, CrcMismatch, Error, Image,
    ImageEntry, Result, SharedMetaCache, SharedMetaKey, SharedVolume, VerifyPolicy,
    CUBESTOR_ABSENT, META_KIND_SHARED_CRC, META_KIND_SHARED_MAP, SHARED_MAP_CHUNK_BYTES,
};
use std::io;
use std::sync::Arc;

// A concurrent FALLBACK write can prevent publication of a prefetched
// window. Keep its bytes only for this request, never for another reader.
struct PrivateWindow {
    first: usize,
    bytes: Vec<u8>,
}

impl PrivateWindow {
    fn word(&self, local: u32) -> Option<&[u8]> {
        let off = (local as usize).checked_sub(self.first)? * 4;
        self.bytes.get(off..off + 4)
    }
}

fn shared_block(ent: u32, count: u32, name: &str) -> Result<u32> {
    if !cubestor_is_block(ent) {
        return Ok(0);
    }
    let block = cubestor_block(ent);
    if block == 0 || block > count {
        return Err(Error::eio(format!(
            "{name}: shared map entry {block} is out of range"
        )));
    }
    Ok(block)
}

impl SharedMetaKey {
    fn for_word(vol_id: u64, chunk: usize, local: u32, kind: u8, block_size: u32) -> (Self, usize) {
        let per_page = block_size / 4;
        (
            Self {
                vol_id,
                kind,
                chunk: chunk as u32,
                page: local / per_page,
            },
            (local % per_page) as usize,
        )
    }
}

/// Geometry and handles for one shared chunk, with no reference to the
/// mutable Image. Normal reads validate the epoch before using the result.
/// In FALLBACK, readers also hold stripes because writers can overwrite
/// shared data in place.
pub(super) struct SharedChunk {
    volume: Arc<dyn SharedVolume>,
    cache: Arc<SharedMetaCache>,
    vol_id: u64,
    pub(super) epoch: u64,
    chunk: usize,
    meta_at: u64,
    data_at: u64,
    block_size: u32,
    chunk_blocks: u32,
    block_count: u32,
    data_verify: bool,
    local_verify: bool,
    in_fallback: bool,
    private: [Option<PrivateWindow>; 2],
}

impl Image {
    pub(super) fn meta_word(&self, chunk: usize, local: u32, kind: u8) -> (SharedMetaKey, usize) {
        SharedMetaKey::for_word(self.vol_id, chunk, local, kind, self.block_size)
    }

    pub(super) fn cached_shared_block(&self, chunk: usize, local: u32) -> Result<Option<u32>> {
        let (key, slot) = self.meta_word(chunk, local, META_KIND_SHARED_MAP);
        self.shared_meta_cache
            .get_word(key, slot)
            .map(|ent| shared_block(ent, self.shared_block_count, &self.name))
            .transpose()
    }

    pub(super) fn shared_chunk(&self, chunk: usize) -> Option<SharedChunk> {
        Some(SharedChunk {
            volume: Arc::clone(self.shared.as_ref()?),
            cache: Arc::clone(&self.shared_meta_cache),
            vol_id: self.vol_id,
            epoch: self.shared_epoch,
            chunk,
            meta_at: self.chunk_meta_at(chunk),
            data_at: self.chunk_data_begin(chunk),
            block_size: self.block_size,
            chunk_blocks: self.chunk_blocks,
            block_count: self.shared_block_count,
            data_verify: self.shared_data_verify,
            local_verify: self.data_verify,
            in_fallback: self.shared_fallback,
            private: [None, None],
        })
    }

    /// A FALLBACK writer already under inner must never wait for the
    /// window mutex: a detached fill needs inner to publish the window.
    pub(super) fn shared_map_get<P: Into<u64>>(&self, page: P) -> Result<u32> {
        let (chunk, local) = self.split_page(page.into())?;
        let Some(mut source) = self.shared_chunk(chunk) else {
            return Ok(CUBESTOR_ABSENT);
        };
        source
            .word(local, META_KIND_SHARED_MAP, None)
            .map_err(|e| Error::from_io(&format!("read shared map {}", self.name), e))
    }
}

impl SharedChunk {
    fn shared_meta_region_begin(&self, kind: u8) -> u64 {
        let meta_at = self.meta_at;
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

    fn word(&mut self, local: u32, kind: u8, detached: Option<&ImageEntry>) -> io::Result<u32> {
        let volume = self.volume.as_ref();
        let chunk = self.chunk;
        if local >= self.chunk_blocks {
            return Err(io::Error::from_raw_os_error(libc::EINVAL));
        }
        let block = self.block_size as usize;
        let entries_per_page = block / 4;
        let total_pages = (self.chunk_blocks as usize).div_ceil(entries_per_page);
        let (key, slot) = SharedMetaKey::for_word(self.vol_id, chunk, local, kind, self.block_size);
        let pi = key.page as usize;
        if let Some(val) = self.cache.get_word(key, slot) {
            return Ok(val);
        }
        if let Some(bytes) = self.private[kind as usize]
            .as_ref()
            .and_then(|w| w.word(local))
        {
            let mut word = [0u32; 1];
            Self::decode_shared_meta_words(kind, bytes, &mut word);
            return Ok(word[0]);
        }

        let region_begin = self.shared_meta_region_begin(kind);
        let max_bytes = self.cache.max_bytes();
        if max_bytes < block {
            // Cache disabled (or smaller than one page): read just the target word.
            let mut raw = [0u8; 4];
            volume_read(volume, region_begin + u64::from(local) * 4, &mut raw)?;
            let mut word = [0u32; 1];
            Self::decode_shared_meta_words(kind, &raw, &mut word);
            return Ok(word[0]);
        }

        let max_chunk_pages = (SHARED_MAP_CHUNK_BYTES / block)
            .min(max_bytes / block)
            .max(1);
        let first_page = (pi / max_chunk_pages) * max_chunk_pages;
        let _fill = detached.map(|entry| {
            let window = SharedMetaKey {
                page: first_page as u32,
                ..key
            };
            lock_unpoison(&entry.shared_fills[window.shard_index()])
        });
        if let Some(val) = self.cache.get_word(key, slot) {
            return Ok(val);
        }
        let end_page = (first_page + max_chunk_pages).min(total_pages);
        let start_entry = first_page * entries_per_page;
        let end_entry = (end_page * entries_per_page).min(self.chunk_blocks as usize);
        let byte_len = (end_entry - start_entry) * 4;
        let mut raw = vec![0u8; byte_len];
        // A write before this fill cannot invalidate bytes fetched after
        // it. The snapshot epoch is still used for the caller's data check.
        let fill_epoch =
            detached.map_or(self.epoch, |entry| read_unpoison(&entry.inner).shared_epoch);
        volume_read(volume, region_begin + (start_entry as u64) * 4, &mut raw)?;

        // Decode the whole window before taking inner. Only publishing
        // the already decoded pages needs to be atomic with FALLBACK.
        let mut decoded = Vec::with_capacity(end_page - first_page);
        let mut target = 0;
        for (i, bytes) in raw.chunks(block).enumerate() {
            let p = first_page + i;
            let page_key = SharedMetaKey {
                page: p as u32,
                ..key
            };
            if bytes.iter().all(|&b| b == 0) {
                decoded.push((page_key, None));
            } else {
                let mut words = vec![0u32; entries_per_page];
                Self::decode_shared_meta_words(kind, bytes, &mut words[..bytes.len() / 4]);
                if p == pi {
                    target = words[slot];
                }
                decoded.push((page_key, Some(words.into_boxed_slice())));
            }
        }
        let guard = detached.map(|entry| read_unpoison(&entry.inner));
        if guard
            .as_ref()
            .is_some_and(|img| img.shared_epoch != fill_epoch)
        {
            // A writer may have updated another word in this window.
            // Do not republish it. The caller either holds the target's
            // stripe or must revalidate the epoch before using the word.
            self.private[kind as usize] = Some(PrivateWindow {
                first: start_entry,
                bytes: raw,
            });
            return Ok(target);
        }
        for (key, words) in decoded {
            match words {
                Some(words) => self.cache.insert_page(key, words),
                None => self.cache.insert_zero_page(key, entries_per_page),
            }
        }
        Ok(target)
    }

    /// Zero here means no shared physical block (ABSENT or explicit ZERO).
    pub(super) fn block(&mut self, entry: &ImageEntry, local: u32) -> Result<u32> {
        let ent = self
            .word(local, META_KIND_SHARED_MAP, Some(entry))
            .map_err(|e| Error::from_io(&format!("read shared map {}", entry.name), e))?;
        shared_block(ent, self.block_count, &entry.name)
    }

    /// Only the caller can decide whether this snapshot is still valid.
    /// Report checksum failures separately, so an I/O error from a later
    /// page cannot mask the first failure. No bytes are usable until the
    /// caller has checked the epoch, checksum policy and I/O result.
    pub(super) fn read(
        &mut self,
        entry: &ImageEntry,
        first_page: u64,
        dst: &mut [u8],
        policy: VerifyPolicy,
        mut cache_pages: Option<&mut Vec<CachePage>>,
        mismatches: &mut Vec<CrcMismatch>,
    ) -> Result<()> {
        let verify = self.data_verify && policy != VerifyPolicy::Off;
        let bs = self.block_size as usize;
        let count = dst.len() / bs;
        let start = (first_page % u64::from(self.chunk_blocks)) as u32;
        let mut idx = 0;
        let mut next = None;
        while idx < count {
            let block = match next.take() {
                Some(block) => block,
                None => self.block(entry, start + idx as u32)?,
            };
            let mut end = idx + 1;
            while end < count {
                let candidate = self.block(entry, start + end as u32)?;
                if (block == 0 && candidate != 0)
                    || (block != 0 && block.checked_add((end - idx) as u32) != Some(candidate))
                {
                    next = Some(candidate);
                    break;
                }
                end += 1;
            }
            let data = &mut dst[idx * bs..end * bs];
            if block == 0 {
                data.fill(0);
            } else {
                // Storage limits count actual reads, including a completed
                // read discarded on retry. The volume charge is per request.
                entry
                    .storage
                    .shared
                    .read
                    .charge_request(1, data.len() as u64)?;
                let off = self.data_at + (u64::from(block) - 1) * u64::from(self.block_size);
                // Release this guard before any CRC lookup or reacquiring
                // inner. Metadata readers and flushes cannot race a punch.
                let _guard = (!self.in_fallback).then(|| read_unpoison(&entry.unstriped_reads));
                volume_read(self.volume.as_ref(), off, data)
                    .map_err(|e| Error::from_io(&format!("pread shared {}", entry.name), e))?;
            }
            // Calculate checksums here, outside inner, once per page.
            // Fence/Abort must wait for the caller to validate the epoch.
            if verify || (block != 0 && cache_pages.is_some()) {
                for (i, bytes) in data.chunks_exact(bs).enumerate() {
                    let page = first_page + (idx + i) as u64;
                    let actual = if verify || self.local_verify {
                        crc32c(bytes)
                    } else {
                        0
                    };
                    if verify {
                        let expected = self
                            .word(start + (idx + i) as u32, META_KIND_SHARED_CRC, Some(entry))
                            .map_err(|e| {
                                Error::from_io(&format!("read shared CRC {}", entry.name), e)
                            })?;
                        if actual != expected {
                            mismatches.push(CrcMismatch {
                                page,
                                actual,
                                expected,
                            });
                            if policy != VerifyPolicy::Warn {
                                // Fence, Abort and Error all stop at this page.
                                return Ok(());
                            }
                        }
                    }
                    if block != 0 {
                        if let Some(pages) = cache_pages.as_deref_mut() {
                            pages.push(CachePage {
                                page,
                                shared_block: block + i as u32,
                                crc: actual,
                            });
                        }
                    }
                }
            }
            idx = end;
        }
        Ok(())
    }
}
