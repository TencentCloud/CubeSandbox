// Copyright © 2026 Tencent Corporation
//
// SPDX-License-Identifier: Apache-2.0

//! Reflink-overlay fast restore.
//!
//! Pause snapshots are per-sandbox reflink clones of the shared template base
//! memory volume, with only the CoW'd anonymous pages overwritten in place.
//! The page cache is per-inode, so restoring by mapping the clone forces each
//! sandbox to re-read the untouched pages (byte-identical to the base) from
//! disk through its own cold inode; aggregate disk bandwidth then makes the
//! resume wall time grow linearly with concurrency.
//!
//! When the clone's base volume can be identified, restore maps the warm base
//! instead and copies only the clone's *dirty set* on top of the MAP_PRIVATE
//! mapping, where the copied pages become anonymous pages exactly like the
//! guest CoW writes of a fresh create.
//!
//! The dirty set is the union of
//!
//! - the clone extents that do not resolve to the base's physical blocks
//!   (FIEMAP; XFS tags reflink-shared extents with `FIEMAP_EXTENT_SHARED`), and
//! - the clone's page-cache-resident pages (`mincore`): XFS performs the
//!   reflink CoW remap only at writeback, so a page the pause wrote and that
//!   is still dirty in the page cache looks shared to FIEMAP. A written page
//!   stays resident until both writeback and reclaim, so residency identifies
//!   it. Over-copying is always safe, under-copying would corrupt the guest.
//!
//! When more than a quarter of the clone is resident, residency says nothing
//! (a capture that reads the clone back makes every page resident, and so
//! does a pause that wrote a large part of it). The two cannot be told apart
//! without syncing the clone, which is a real writeback on the resume path
//! (the incremental pause never syncs), so in that case [`prepare`] rejects
//! the overlay and the restore falls back to the legacy path.
//!
//! # Base quiescence
//!
//! The overlay is only correct while the base volume is immutable: a clone
//! shares the base's physical blocks, so a write to the base after the clone
//! was taken changes what the guest would read for every untouched page. XFS
//! performs the reflink CoW remap of a buffered write only at writeback, so
//! during that window the base's extents still look identical to the clone's
//! while its page cache already holds the newer bytes. The template base
//! memory volume is written only when the template is captured, never
//! afterwards; [`prepare`] narrows the window of a violated invariant by
//! querying the base's extents with `FIEMAP_FLAG_SYNC`, which forces that
//! writeback (a no-op for a clean base) and turns the shared blocks into a
//! detectable physical mismatch. It is a check, not a lock: the base must not
//! be written while sandboxes derived from it exist.
//!
//! Any doubt about the clone/base relationship makes [`prepare`] return
//! `Ok(None)` / `Err`, and the caller falls back to the legacy single-file
//! restore. Once the base is mapped, a failure while replaying the dirty set
//! aborts the restore: the guest memory would have to be rebuilt to fall
//! back, so the sandbox fails to resume instead of starting with stale pages.
//! # Migration
//!
//! After an overlay restore the sandbox's guest RAM is mapped over the
//! template base inode, so no file holds its complete guest image and the
//! memory fds handed out by `MemoryManager::memory_slot_fds()` are the
//! base's. Local fd-passing migration (`send_memory_fds`) therefore refuses
//! such a VM: the destination would map the base `MAP_SHARED`, write into
//! the template base and start without the overlay pages.
//!
//! The whole path is gated by the `CUBE_VMM_REFLINK_OVERLAY_RESTORE`
//! environment switch ([`enabled`]), which is off unless set.

use std::fs::File;
use std::io::{self, Seek, SeekFrom};
use std::os::unix::io::AsRawFd;
use std::path::{Path, PathBuf};

use anyhow::{anyhow, Context};
use log::{debug, info};
use once_cell::sync::Lazy;
use vm_memory::{GuestAddress, GuestMemory, GuestMemoryMmap};
use vm_migration::protocol::MemoryRangeTable;

/// Environment switch for the reflink-overlay restore. Unset (the default)
/// disables it: every restore takes the legacy share-map path, exactly as
/// before this module existed. `1`, `true`, `on` or `yes` (case-insensitive)
/// enables it.
pub const ENABLED_ENV: &str = "CUBE_VMM_REFLINK_OVERLAY_RESTORE";

static ENABLED: Lazy<bool> = Lazy::new(|| parse_switch(std::env::var(ENABLED_ENV).ok().as_deref()));

/// Whether the reflink-overlay restore is enabled.
pub fn enabled() -> bool {
    *ENABLED
}

fn parse_switch(value: Option<&str>) -> bool {
    let enabled = ["1", "true", "on", "yes"];
    match value {
        Some(v) => enabled.contains(&v.trim().to_ascii_lowercase().as_str()),
        None => false,
    }
}

// _IOWR('f', 11, struct fiemap)
const FIEMAP_IOCTL: libc::c_ulong = 0xC020_660B;
const FIEMAP_FLAG_SYNC: u32 = 0x0001;
// NOTE: the clone's extents are queried deliberately WITHOUT
// FIEMAP_FLAG_SYNC - it forces writeback of the pause-side dirty pages, whose
// XFS reflink CoW remap serializes on the journal under concurrency. Their
// residency identifies them instead (see `resident_ranges`). The base is
// queried WITH the flag (see "Base quiescence" in the module docs).
const FIEMAP_EXTENT_LAST: u32 = 0x0001;
// One ioctl per 2048 extents: a clone carries a few thousand extents, and
// under a concurrent restore wave each ioctl costs far more than the copy of
// its buffer (~12 ms versus 3 ms when idle).
const FIEMAP_QUERY_EXTENTS: usize = 2048;

// Divisors of the clone length. A dirty set above 1 / MAX_DIRTY_DIVISOR of the
// clone gains nothing from the overlay: an eager copy of (nearly) the whole
// file would be slower than the legacy lazy single-file restore.
const MAX_DIRTY_DIVISOR: u64 = 4;
// With more than 1 / MAX_TRUSTED_RESIDENT_DIVISOR of the clone resident,
// residency carries no information (see the module docs).
const MAX_TRUSTED_RESIDENT_DIVISOR: u64 = 4;

#[repr(C)]
#[allow(dead_code)]
#[derive(Clone, Copy)]
struct FiemapExtent {
    fe_logical: u64,
    fe_physical: u64,
    fe_length: u64,
    fe_reserved64: [u64; 2],
    fe_flags: u32,
    fe_reserved32: [u32; 3],
}

#[repr(C)]
#[allow(dead_code)]
struct Fiemap {
    fm_start: u64,
    fm_length: u64,
    fm_flags: u32,
    fm_mapped_extents: u32,
    fm_extent_count: u32,
    fm_reserved: u32,
    fm_extents: [FiemapExtent; FIEMAP_QUERY_EXTENTS],
}

/// One FIEMAP extent of a file, trimmed to the fields used here.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Extent {
    /// File offset.
    pub logical: u64,
    /// Host physical block.
    pub physical: u64,
    /// Length in bytes.
    pub length: u64,
}

/// Logical file ranges in the form `(offset, length)`.
pub type Ranges = Vec<(u64, u64)>;

/// The prepared overlay of one restore: the base volume to map, the clone to
/// copy from and the clone's dirty set.
#[derive(Debug)]
pub struct OverlayRestore {
    /// The shared base volume, to be mapped as the guest's clean pages.
    pub base_file: File,
    /// Everything needed to replay the clone's writes over that mapping.
    pub sources: OverlayRestoreSources,
}

/// The clone side of a prepared overlay.
#[derive(Debug)]
pub struct OverlayRestoreSources {
    snap_file: File,
    /// The base volume the clone derives from.
    pub base_path: PathBuf,
    /// Sorted, coalesced `(file offset, length)` ranges of the clone that
    /// are not backed by the base volume.
    pub dirty: Ranges,
    /// Sum of `dirty` lengths.
    pub dirty_bytes: u64,
}

/// Decide whether the snapshot at `snap_path` is a reflink clone whose base
/// volume can be mapped instead.
///
/// `Ok(None)` means the overlay is not applicable and the caller should
/// restore the snapshot file itself; `Err` carries the reason why a suspected
/// clone/base pair was rejected.
/// Decide whether the clone at `snap_path` can be restored over its base
/// volume. The caller checks [`enabled`] first; this only looks at the files.
pub fn prepare(snap_path: &Path) -> Result<Option<OverlayRestore>, String> {
    let base_path = match base_volume_candidate(snap_path) {
        Some(p) => p,
        None => return Ok(None),
    };
    let snap_file = File::open(snap_path).map_err(|e| format!("open clone: {}", e))?;
    let snap_len = snap_file
        .metadata()
        .map_err(|e| format!("stat clone: {}", e))?
        .len();
    // Residency is sampled before the extent map, and the order is
    // load-bearing. Writeback moves a page out of the resident set (once
    // reclaimed) and into the extent map, never the other way round, so
    // with mincore() first a page that is dirty at either moment is in at
    // least one of the two sets. FIEMAP first would leave a window: a page
    // still dirty at the ioctl (shared, so not in the map) could be
    // written back and reclaimed before mincore() and appear in neither.
    let resident =
        resident_ranges(&snap_file, snap_len).map_err(|e| format!("mincore clone: {}", e))?;
    let resident_bytes: u64 = resident.iter().map(|(_, l)| *l).sum();
    let trust_residency = resident_bytes <= snap_len / MAX_TRUSTED_RESIDENT_DIVISOR;
    if !trust_residency {
        // Either a capture read the whole clone back (synced, FIEMAP alone
        // would be complete) or the pause wrote a large part of it (dirty,
        // FIEMAP alone would under-copy). Only a sync of the clone - a real
        // writeback on the resume path - could tell the two apart, and the
        // second case could not take the overlay anyway. Fall back instead.
        return Err(format!(
            "{} of the {} clone is resident: dirty set cannot be determined without a sync",
            resident_bytes, snap_len
        ));
    }
    let snap_extents = fiemap_extents(&snap_file, 0).map_err(|e| format!("fiemap clone: {}", e))?;
    let base_file = File::open(&base_path).map_err(|e| format!("open base: {}", e))?;
    // With FIEMAP_FLAG_SYNC: flushes a base that is being written (which
    // must not happen, see "Base quiescence") so that the write's CoW remap
    // shows up as a physical mismatch below instead of hiding behind shared
    // blocks. A clean base - the only supported state - has nothing to flush.
    let base_extents =
        fiemap_extents(&base_file, FIEMAP_FLAG_SYNC).map_err(|e| format!("fiemap base: {}", e))?;

    let classified = classify_extents(&snap_extents, &base_extents);
    if !classified.any_base {
        return Err("no extents match the candidate base: not a reflink clone".to_string());
    }
    let mut non_base = classified.non_base;
    non_base.extend(resident);
    let dirty = coalesce_ranges(non_base);
    let dirty_bytes: u64 = dirty.iter().map(|(_, l)| *l).sum();
    if dirty_bytes > snap_len / MAX_DIRTY_DIVISOR {
        return Err(format!(
            "dirty set {} bytes covers more than 1/{} of the {} clone",
            dirty_bytes, MAX_DIRTY_DIVISOR, snap_len
        ));
    }

    debug!(
        "reflink-overlay restore: clone {} shares extents with base {}, dirty set {} bytes in {} ranges",
        snap_path.display(),
        base_path.display(),
        dirty_bytes,
        dirty.len()
    );
    Ok(Some(OverlayRestore {
        base_file,
        sources: OverlayRestoreSources {
            snap_file,
            base_path,
            dirty,
            dirty_bytes,
        },
    }))
}

impl OverlayRestoreSources {
    /// Copy the clone's dirty ranges onto the freshly base-mapped guest RAM.
    ///
    /// `saved_regions` carries the gpa -> file offset layout used when the
    /// snapshot was written. Returns the number of bytes copied.
    ///
    /// An error means the guest memory may hold a partially overlaid image;
    /// the caller must fail the restore rather than resume the VM (see the
    /// module docs).
    pub fn overlay_onto<B: vm_memory::bitmap::Bitmap + 'static>(
        &mut self,
        guest_memory: &GuestMemoryMmap<B>,
        saved_regions: &MemoryRangeTable,
    ) -> anyhow::Result<u64> {
        if self.dirty.is_empty() {
            info!(
                "reflink-overlay restore: clone fully shared with base {}, no overlay copy needed",
                self.base_path.display()
            );
            return Ok(0);
        }

        // gpa -> file offset layout, identical to the snapshot write path.
        let mut gpa_to_file_offset: Vec<(u64, u64, u64)> = Vec::new();
        let mut offset: u64 = 0;
        for range in saved_regions.regions() {
            gpa_to_file_offset.push((range.gpa, range.length, offset));
            offset += range.length;
        }
        // The volume may be larger than the saved regions (an external volume
        // is never shrunk to the memory size). Bytes past the layout back no
        // guest page: restoring them is a no-op, not an error.
        let total = offset;
        let dirty = clamp_ranges(&self.dirty, total);
        let mut copied: u64 = 0;
        for (file_off, length) in &dirty {
            let mut remaining = *length;
            let mut cur_off = *file_off;
            while remaining > 0 {
                let (gpa, range_len, range_off) = *gpa_to_file_offset
                    .iter()
                    .find(|(_, len, off)| cur_off >= *off && cur_off < *off + *len)
                    .ok_or_else(|| {
                        anyhow!(
                            "dirty extent at file offset {} outside saved regions",
                            cur_off
                        )
                    })?;
                let delta = cur_off - range_off;
                let chunk = remaining.min(range_len - delta);
                self.snap_file
                    .seek(SeekFrom::Start(cur_off))
                    .context("seek clone")?;
                let mut done: u64 = 0;
                loop {
                    let bytes = guest_memory
                        .read_volatile_from(
                            GuestAddress(gpa + delta + done),
                            &mut self.snap_file,
                            (chunk - done) as usize,
                        )
                        .context("copy clone page into guest memory")?;
                    if bytes == 0 {
                        return Err(anyhow!(
                            "short read of clone at file offset {}",
                            cur_off + done
                        ));
                    }
                    done += bytes as u64;
                    if done == chunk {
                        break;
                    }
                }
                cur_off += chunk;
                remaining -= chunk;
                copied += chunk;
            }
        }
        info!(
            "reflink-overlay restore: copied {} bytes ({} dirty ranges within the saved regions) from clone onto base mapping",
            copied,
            dirty.len()
        );
        Ok(copied)
    }
}

/// Locate the reflink base volume of a pause snapshot clone. With the xfs
/// storage backend the shared base lives in the same objects directory and is
/// named exactly like the directory itself.
pub fn base_volume_candidate(snap_path: &Path) -> Option<PathBuf> {
    let dir = snap_path.parent()?;
    let dir_name = dir.file_name()?;
    let base = dir.join(dir_name);
    let base_meta = std::fs::metadata(&base).ok()?;
    if !base_meta.is_file() {
        return None;
    }
    let snap_meta = std::fs::metadata(snap_path).ok()?;
    if base_meta.len() != snap_meta.len() {
        return None;
    }
    let base_canon = std::fs::canonicalize(&base).ok()?;
    let snap_canon = std::fs::canonicalize(snap_path).ok()?;
    if base_canon == snap_canon {
        // The volume is its own base (template create): nothing to overlay.
        return None;
    }
    Some(base)
}

/// Result of classifying a clone's extents against the base volume's.
#[derive(Debug, Default, PartialEq, Eq)]
pub struct ExtentClasses {
    /// Whether at least one clone extent is backed by the base volume. If
    /// not, the candidate is not the clone's base.
    pub any_base: bool,
    /// `(offset, length)` of every clone extent that is not backed by the
    /// base volume.
    pub non_base: Ranges,
}

/// Classify every clone extent against the base extents individually instead
/// of rejecting the whole clone when one extent mismatches. A clone taken
/// after an overlay resume is reflinked from the previous clone, so some of
/// its shared extents carry the earlier generation's CoW blocks - physical
/// blocks that do not exist in the base. Their content lives in this clone,
/// so they simply join the copy set.
pub fn classify_extents(snap: &[Extent], base: &[Extent]) -> ExtentClasses {
    let mut classes = ExtentClasses::default();
    for ext in snap {
        // FIEMAP returns extents ordered by logical offset and skips holes,
        // so the first base extent ending after this offset may start after
        // it (a sparse base): the extent must lie wholly inside the candidate.
        let idx = base.partition_point(|b| b.logical + b.length <= ext.logical);
        let matches_base = idx < base.len() && {
            let b = &base[idx];
            ext.logical >= b.logical
                && ext.logical + ext.length <= b.logical + b.length
                && ext.physical == b.physical + (ext.logical - b.logical)
        };
        if matches_base {
            classes.any_base = true;
        } else {
            classes.non_base.push((ext.logical, ext.length));
        }
    }
    classes
}

/// Coalesce an `(offset, length)` range list into a sorted, merged one.
pub fn coalesce_ranges(mut ranges: Ranges) -> Ranges {
    ranges.sort_unstable();
    let mut merged: Ranges = Vec::new();
    for (off, len) in ranges {
        if let Some(last) = merged.last_mut() {
            let last_end = last.0 + last.1;
            if off <= last_end {
                let end = off + len;
                if end > last_end {
                    last.1 = end - last.0;
                }
                continue;
            }
        }
        merged.push((off, len));
    }
    merged
}

/// Drop the parts of `ranges` at or after `total`, trimming a range that
/// straddles it.
pub fn clamp_ranges(ranges: &[(u64, u64)], total: u64) -> Ranges {
    ranges
        .iter()
        .filter_map(|&(off, len)| {
            if off >= total {
                None
            } else {
                Some((off, len.min(total - off)))
            }
        })
        .collect()
}

/// File offsets of `file` that are resident in the host page cache, as
/// `(offset, length)` ranges aligned to the host page size, the last one
/// trimmed to `len`.
pub fn resident_ranges(file: &File, len: u64) -> io::Result<Ranges> {
    if len == 0 {
        return Ok(Vec::new());
    }
    let page = unsafe { libc::sysconf(libc::_SC_PAGESIZE) } as u64;
    // SAFETY: nothing is accessed through this mapping; mincore() only reports
    // residency. PROT_NONE keeps an accidental access fatal.
    let map = unsafe {
        libc::mmap(
            std::ptr::null_mut(),
            len as usize,
            libc::PROT_NONE,
            libc::MAP_SHARED,
            file.as_raw_fd(),
            0,
        )
    };
    if map == libc::MAP_FAILED {
        return Err(io::Error::last_os_error());
    }
    let pages = len.div_ceil(page) as usize;
    let mut vec = vec![0u8; pages];
    let ret = unsafe { libc::mincore(map, len as usize, vec.as_mut_ptr()) };
    let err = if ret == 0 {
        None
    } else {
        Some(io::Error::last_os_error())
    };
    unsafe { libc::munmap(map, len as usize) };
    if let Some(e) = err {
        return Err(e);
    }
    let mut ranges: Ranges = Vec::new();
    let mut start: Option<usize> = None;
    for (i, &bits) in vec.iter().enumerate() {
        if bits & 1 != 0 {
            if start.is_none() {
                start = Some(i);
            }
        } else if let Some(first) = start.take() {
            ranges.push((first as u64 * page, (i - first) as u64 * page));
        }
    }
    if let Some(first) = start {
        let end = (pages as u64 * page).min(len);
        ranges.push((first as u64 * page, end - first as u64 * page));
    }
    Ok(ranges)
}

/// All extents of `file` in logical order, obtained with `flags`.
fn fiemap_extents(file: &File, flags: u32) -> io::Result<Vec<Extent>> {
    // The request buffer is ~112 KiB (FIEMAP_QUERY_EXTENTS extents).
    // `Box::new(Fiemap { .. })` would still build that much on the stack
    // before moving it, so the buffer is allocated zeroed on the heap and
    // the header written through a pointer. `Vec<u64>` keeps the 8-byte
    // alignment the `repr(C)` struct expects.
    let mut buf = vec![0u64; std::mem::size_of::<Fiemap>() / std::mem::size_of::<u64>()];
    let mut extents = Vec::new();
    let mut start: u64 = 0;
    loop {
        // SAFETY: `buf` is `size_of::<Fiemap>()` bytes long and 8-byte
        // aligned, and `Fiemap` is `repr(C)` over integers only. The extent
        // array stays zeroed; only the extents the kernel reports are read.
        let fm = unsafe { &mut *(buf.as_mut_ptr() as *mut Fiemap) };
        fm.fm_start = start;
        fm.fm_length = u64::MAX - start;
        fm.fm_flags = flags;
        fm.fm_mapped_extents = 0;
        fm.fm_extent_count = FIEMAP_QUERY_EXTENTS as u32;
        fm.fm_reserved = 0;
        let ret = unsafe { libc::ioctl(file.as_raw_fd(), FIEMAP_IOCTL, fm as *mut Fiemap) };
        if ret != 0 {
            return Err(io::Error::last_os_error());
        }
        let mapped = fm.fm_mapped_extents as usize;
        if mapped == 0 {
            break;
        }
        let mapped = mapped.min(FIEMAP_QUERY_EXTENTS);
        for ext in &fm.fm_extents[..mapped] {
            if ext.fe_length == 0 {
                continue;
            }
            extents.push(Extent {
                logical: ext.fe_logical,
                physical: ext.fe_physical,
                length: ext.fe_length,
            });
        }
        let last = fm.fm_extents[mapped - 1];
        if last.fe_flags & FIEMAP_EXTENT_LAST != 0 || last.fe_length == 0 {
            // LAST, or an extent that would not advance the next query.
            break;
        }
        start = last.fe_logical + last.fe_length;
    }
    Ok(extents)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Write;

    fn ext(logical: u64, physical: u64, length: u64) -> Extent {
        Extent {
            logical,
            physical,
            length,
        }
    }

    #[test]
    fn switch_defaults_to_disabled() {
        assert!(!parse_switch(None));
        assert!(!parse_switch(Some("")));
        assert!(!parse_switch(Some("0")));
        assert!(!parse_switch(Some("false")));
        assert!(!parse_switch(Some(" Off ")));
        assert!(!parse_switch(Some("NO")));
        assert!(parse_switch(Some("1")));
        assert!(parse_switch(Some("true")));
        assert!(parse_switch(Some(" ON ")));
        assert!(parse_switch(Some("Yes")));
    }

    #[test]
    fn coalesce_merges_overlapping_and_adjacent_ranges() {
        assert_eq!(coalesce_ranges(vec![]), vec![]);
        // Unsorted input, one overlap, one adjacency, one containment.
        assert_eq!(
            coalesce_ranges(vec![(4096, 4096), (0, 4096), (16384, 8192), (2048, 1024)]),
            vec![(0, 8192), (16384, 8192)]
        );
    }

    #[test]
    fn classify_separates_base_backed_extents() {
        let base = [
            ext(0, 100 * 4096, 8 * 4096),
            ext(8 * 4096, 200 * 4096, 8 * 4096),
        ];
        // Fully shared clone: every extent resolves to the base's blocks.
        let shared = [
            ext(0, 100 * 4096, 8 * 4096),
            ext(8 * 4096, 200 * 4096, 8 * 4096),
        ];
        let c = classify_extents(&shared, &base);
        assert!(c.any_base);
        assert_eq!(c.non_base, vec![]);

        // Second half CoW'd to a new block; first half still shared.
        let cow = [
            ext(0, 100 * 4096, 8 * 4096),
            ext(8 * 4096, 300 * 4096, 8 * 4096),
        ];
        let c = classify_extents(&cow, &base);
        assert!(c.any_base);
        assert_eq!(c.non_base, vec![(8 * 4096, 8 * 4096)]);

        // Shared extents may be split differently from the base; a sub-extent
        // of a base extent with the matching physical offset is still shared.
        let split = [
            ext(0, 100 * 4096, 4096),
            ext(4096, 101 * 4096, 4096),
            ext(8192, 102 * 4096, 6 * 4096),
        ];
        let c = classify_extents(&split, &base);
        assert!(c.any_base);
        assert_eq!(c.non_base, vec![]);

        // Not a clone: nothing resolves to the base.
        let other = [ext(0, 900 * 4096, 16 * 4096)];
        let c = classify_extents(&other, &base);
        assert!(!c.any_base);
        assert_eq!(c.non_base, vec![(0, 16 * 4096)]);

        // An extent straddling a base extent boundary is not backed by it.
        let straddle = [ext(4 * 4096, 104 * 4096, 8 * 4096)];
        let c = classify_extents(&straddle, &base);
        assert!(!c.any_base);
        assert_eq!(c.non_base, vec![(4 * 4096, 8 * 4096)]);
    }

    #[test]
    fn classify_with_sparse_base_leading_hole() {
        // A sparse-full base: its first extent starts at 1 MiB, everything
        // below is a hole the clone wrote into.
        let base = [ext(1 << 20, 500 * 4096, 128 * 4096)];
        let c = classify_extents(&[ext(0, 300 * 4096, 4096)], &base);
        assert!(!c.any_base);
        assert_eq!(c.non_base, vec![(0, 4096)]);
        // Extent inside the base's only extent, right physical block: shared.
        let c = classify_extents(&[ext(1 << 20, 500 * 4096, 4096)], &base);
        assert!(c.any_base);
        assert_eq!(c.non_base, vec![]);
        // Starting inside the base extent but ending past it is not shared.
        let c = classify_extents(&[ext(1 << 20, 500 * 4096, 129 * 4096)], &base);
        assert!(!c.any_base);
        // Base extents are not contiguous: an extent in the base's hole.
        let base2 = [ext(0, 100 * 4096, 4096), ext(1 << 20, 500 * 4096, 4096)];
        let c = classify_extents(&[ext(8192, 700 * 4096, 4096)], &base2);
        assert!(!c.any_base);
        assert_eq!(c.non_base, vec![(8192, 4096)]);
    }

    #[test]
    fn clamp_ranges_trims_to_layout() {
        assert_eq!(clamp_ranges(&[], 100), vec![]);
        assert_eq!(
            clamp_ranges(&[(0, 60), (50, 60), (100, 10), (150, 10), (90, 10)], 100),
            vec![(0, 60), (50, 50), (90, 10)]
        );
        assert_eq!(clamp_ranges(&[(0, 60)], 0), vec![]);
    }

    #[test]
    fn base_volume_candidate_requires_same_size_sibling() {
        let dir = std::env::temp_dir().join(format!("reflink-overlay-test-{}", std::process::id()));
        std::fs::create_dir_all(dir.join("obj")).unwrap();
        std::fs::write(dir.join("obj").join("obj"), vec![0u8; 64]).unwrap();
        std::fs::write(dir.join("obj").join("obj-snap-memory"), vec![0u8; 64]).unwrap();

        let snap = dir.join("obj").join("obj-snap-memory");
        assert_eq!(
            base_volume_candidate(&snap),
            Some(dir.join("obj").join("obj"))
        );

        // The base is its own base (template create): nothing to overlay.
        assert_eq!(base_volume_candidate(&dir.join("obj").join("obj")), None);

        // Size mismatch: not the same volume.
        std::fs::write(dir.join("obj").join("obj-small"), vec![0u8; 32]).unwrap();
        assert_eq!(
            base_volume_candidate(&dir.join("obj").join("obj-small")),
            None
        );

        // No sibling named like the directory.
        assert_eq!(base_volume_candidate(&dir.join("other")), None);

        std::fs::remove_dir_all(&dir).unwrap();
    }

    fn host_page() -> u64 {
        (unsafe { libc::sysconf(libc::_SC_PAGESIZE) }) as u64
    }

    #[test]
    fn resident_ranges_reports_written_pages() {
        // mincore is granular at the host page size (4 KiB x86, 64 KiB on
        // some arm64 hosts): the file must be sized accordingly.
        let page = host_page();
        let path =
            std::env::temp_dir().join(format!("reflink-overlay-resident-{}", std::process::id()));
        // Not a page multiple: the reported range is trimmed to the length.
        let len = 3 * page + page / 2;
        std::fs::write(&path, vec![7u8; len as usize]).unwrap();
        let file = File::open(&path).unwrap();
        assert_eq!(resident_ranges(&file, len).unwrap(), vec![(0, len)]);
        assert_eq!(
            resident_ranges(&file, 2 * page).unwrap(),
            vec![(0, 2 * page)]
        );
        assert_eq!(resident_ranges(&file, 0).unwrap(), vec![]);
        std::fs::remove_file(&path).unwrap();
    }

    #[test]
    fn fiemap_extents_covers_whole_file() {
        let path =
            std::env::temp_dir().join(format!("reflink-overlay-fiemap-{}", std::process::id()));
        let mut file = File::create(&path).unwrap();
        file.write_all(&vec![7u8; 1 << 20]).unwrap();
        // Deterministic extent map: delalloc handling differs across filesystems.
        file.sync_all().unwrap();
        // FIEMAP is not implemented by every filesystem (tmpfs, for one).
        let extents = match fiemap_extents(&file, 0) {
            Err(e)
                if matches!(
                    e.raw_os_error(),
                    Some(libc::EOPNOTSUPP) | Some(libc::ENOTTY)
                ) =>
            {
                return
            }
            other => other.unwrap(),
        };
        let covered: u64 = extents.iter().map(|e| e.length).sum();
        assert!(extents.iter().all(|e| e.length > 0));
        assert_eq!(extents.first().map(|e| e.logical), Some(0));
        assert_eq!(covered, 1 << 20);
        std::fs::remove_file(&path).unwrap();
    }

    #[test]
    fn prepare_detects_dirty_pages_of_a_real_clone() {
        use std::os::unix::io::AsRawFd;
        // FICLONE needs a reflink-capable filesystem (XFS with reflink, btrfs);
        // REFLINK_TEST_DIR overrides the directory for hosts whose temp dir
        // is tmpfs.
        let root = std::env::var("REFLINK_TEST_DIR")
            .unwrap_or_else(|_| std::env::temp_dir().to_string_lossy().into_owned());
        let page = host_page();
        let dir = PathBuf::from(&root)
            .join(format!("reflink-overlay-prepare-{}", std::process::id()))
            .join("obj");
        std::fs::create_dir_all(&dir).unwrap();
        let base = dir.join("obj");
        let snap = dir.join("obj-snap-memory");

        // The base: 128 host pages, distinct content per page, synced so that
        // its extent map is deterministic. A synced page write CoWs at least
        // one filesystem block; 128 pages keep that below the quarter-of-the-
        // clone limit even on 64 KiB-block filesystems.
        let pages = 128u64;
        let mut bytes = Vec::new();
        for i in 0..pages {
            bytes.extend(std::iter::repeat(i as u8).take(page as usize));
        }
        {
            let mut f = File::create(&base).unwrap();
            f.write_all(&bytes).unwrap();
            f.sync_all().unwrap();
        }
        {
            let src = File::open(&base).unwrap();
            let dst = File::create(&snap).unwrap();
            let ret = unsafe { libc::ioctl(dst.as_raw_fd(), libc::FICLONE, src.as_raw_fd()) };
            // A filesystem without reflink (ext4, tmpfs) or one that accepts
            // the ioctl but copies nothing (some stacked filesystems).
            let unsupported = ret != 0
                || dst
                    .metadata()
                    .map(|m| m.len() != pages * page)
                    .unwrap_or(true);
            if unsupported {
                eprintln!("skipping: {} does not support FICLONE", root);
                std::fs::remove_dir_all(dir.parent().unwrap()).unwrap();
                return;
            }
            dst.sync_all().unwrap();
        }

        // Page 96: written through a second fd and written back - FIEMAP must
        // report it as no longer shared with the base.
        {
            let mut w = std::fs::OpenOptions::new().write(true).open(&snap).unwrap();
            w.seek(SeekFrom::Start(96 * page)).unwrap();
            w.write_all(&vec![0x80u8; page as usize]).unwrap();
            w.sync_all().unwrap();
        }
        // Page 32: written and left dirty in the page cache - still shared as
        // far as FIEMAP is concerned, so only residency can catch it.
        // (Written last: a sync of this file would write it back too.)
        {
            let mut w = std::fs::OpenOptions::new().write(true).open(&snap).unwrap();
            w.seek(SeekFrom::Start(32 * page)).unwrap();
            w.write_all(&vec![0x40u8; page as usize]).unwrap();
        }

        let overlay = prepare(&snap).unwrap_or_else(|reason| {
            panic!("prepare rejected a clone of an intact base: {}", reason)
        });
        let overlay = overlay.expect("a reflink clone of the base takes the overlay path");
        assert_eq!(overlay.sources.base_path, base);
        let dirty = &overlay.sources.dirty;
        let covers = |off: u64| dirty.iter().any(|&(o, l)| o <= off && off < o + l);
        assert!(
            covers(32 * page),
            "still-dirty page missing from {:?}",
            dirty
        );
        assert!(
            covers(96 * page),
            "written-back page missing from {:?}",
            dirty
        );
        assert!(
            !covers(64 * page),
            "untouched page in the dirty set {:?}",
            dirty
        );
        assert_eq!(
            overlay.sources.dirty_bytes,
            dirty.iter().map(|(_, l)| *l).sum::<u64>()
        );

        // The base is written after the clone was taken - unsupported, but
        // it must not go unnoticed. The sync CoWs the base region, so the
        // clone no longer shares it: either the overlay is rejected, or
        // that region is copied from the clone.
        {
            let mut w = std::fs::OpenOptions::new().write(true).open(&base).unwrap();
            w.seek(SeekFrom::Start(64 * page)).unwrap();
            w.write_all(&vec![0xffu8; page as usize]).unwrap();
            w.sync_all().unwrap();
        }
        match prepare(&snap) {
            Err(reason) => eprintln!("modified base rejected: {}", reason),
            Ok(None) => eprintln!("modified base: overlay not applicable"),
            Ok(Some(overlay)) => {
                let dirty = &overlay.sources.dirty;
                assert!(
                    dirty
                        .iter()
                        .any(|&(o, l)| o <= 64 * page && 64 * page < o + l),
                    "base-modified page missing from {:?}",
                    dirty
                );
            }
        }
        std::fs::remove_dir_all(dir.parent().unwrap()).unwrap();
    }

    #[test]
    fn overlay_onto_copies_dirty_ranges_at_the_saved_layout() {
        use std::sync::Arc;
        use vm_memory::{GuestRegionMmap, MmapRegion};
        use vm_migration::protocol::MemoryRange;

        let page: u64 = 4096;
        let dir = std::env::temp_dir().join(format!("reflink-overlay-onto-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        // Two saved regions: gpa 0 (3 pages) and gpa 2 MiB (2 pages). The file
        // is one page longer than the layout, like a never-shrunk volume.
        let path = dir.join("snap");
        let mut bytes = Vec::new();
        for i in 0..6u8 {
            bytes.extend(std::iter::repeat(i + 1).take(page as usize));
        }
        std::fs::write(&path, &bytes).unwrap();
        let mut regions = MemoryRangeTable::default();
        regions.push(MemoryRange {
            gpa: 0,
            length: 3 * page,
        });
        regions.push(MemoryRange {
            gpa: 2 << 20,
            length: 2 * page,
        });
        let mut sources = OverlayRestoreSources {
            snap_file: File::open(&path).unwrap(),
            base_path: PathBuf::new(),
            // Page 0; a range straddling the region boundary; the whole tail
            // past the layout (must be skipped, not rejected).
            dirty: vec![(0, page), (2 * page, 3 * page), (5 * page, page)],
            dirty_bytes: 5 * page,
        };
        let region =
            GuestRegionMmap::<()>::new(MmapRegion::new(4 << 20).unwrap(), GuestAddress(0)).unwrap();
        let mem = GuestMemoryMmap::from_arc_regions(vec![Arc::new(region)]).unwrap();
        assert_eq!(sources.overlay_onto(&mem, &regions).unwrap(), 4 * page);

        let page_value = |gpa: u64| {
            let mut buf = vec![0u8; page as usize];
            mem.write_volatile_to(GuestAddress(gpa), &mut buf.as_mut_slice(), page as usize)
                .unwrap();
            let first = buf[0];
            assert!(buf.iter().all(|&b| b == first));
            first
        };
        assert_eq!(page_value(0), 1);
        assert_eq!(page_value(page), 0, "untouched page must stay zero");
        assert_eq!(page_value(2 * page), 3);
        assert_eq!(page_value(2 << 20), 4);
        assert_eq!(page_value((2 << 20) + page), 5);
        std::fs::remove_dir_all(&dir).unwrap();
    }
}
