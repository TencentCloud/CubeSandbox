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
//! When nearly the whole clone is resident, residency says nothing (a capture
//! that reads the clone back makes every page resident). Such a capture has
//! also synced the clone, so in that case the extent map is already complete
//! and the restore syncs (a no-op) and trusts FIEMAP alone.
//!
//! Any doubt about the clone/base relationship makes [`prepare`] return
//! `Ok(None)` / `Err`, and the caller falls back to the legacy single-file
//! restore. The whole path is gated by the `CUBE_VMM_REFLINK_OVERLAY_RESTORE`
//! environment switch ([`enabled`]).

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
/// enables it; `0`, `false`, `off` or `no` (case-insensitive) disables it and
/// makes every restore take the legacy share-map path.
pub const ENABLED_ENV: &str = "CUBE_VMM_REFLINK_OVERLAY_RESTORE";

static ENABLED: Lazy<bool> = Lazy::new(|| parse_switch(std::env::var(ENABLED_ENV).ok().as_deref()));

/// Whether the reflink-overlay restore is enabled.
pub fn enabled() -> bool {
    *ENABLED
}

fn parse_switch(value: Option<&str>) -> bool {
    let disabled = ["0", "false", "off", "no"];
    match value {
        Some(v) => !disabled.contains(&v.trim().to_ascii_lowercase().as_str()),
        None => true,
    }
}

// _IOWR('f', 11, struct fiemap)
const FIEMAP_IOCTL: libc::c_ulong = 0xC020_660B;
// NOTE: deliberately NOT passing FIEMAP_FLAG_SYNC - it forces writeback of
// the pause-side dirty pages, whose XFS reflink CoW remap serializes on the
// journal under concurrency. Their residency identifies them instead (see
// `resident_ranges`).
const FIEMAP_EXTENT_LAST: u32 = 0x0001;
// One ioctl per 2048 extents: a clone carries a few thousand extents, and
// under a concurrent restore wave each ioctl costs far more than the copy of
// its buffer (~12 ms versus 3 ms when idle).
const FIEMAP_QUERY_EXTENTS: usize = 2048;

// A dirty set above this fraction of the clone gains nothing from the
// overlay: an eager copy of (nearly) the whole file would be slower than the
// legacy lazy single-file restore.
const MAX_DIRTY_FRACTION: u64 = 4;
// Above this fraction of the clone resident, residency carries no
// information (see the module docs).
const MAX_TRUSTED_RESIDENT_FRACTION: u64 = 4;

#[repr(C)]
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
pub fn prepare(snap_path: &Path) -> Result<Option<OverlayRestore>, String> {
    if !enabled() {
        debug!("reflink-overlay restore disabled by {}", ENABLED_ENV);
        return Ok(None);
    }
    let base_path = match base_volume_candidate(snap_path) {
        Some(p) => p,
        None => return Ok(None),
    };
    let snap_file = File::open(snap_path).map_err(|e| format!("open clone: {}", e))?;
    let snap_len = snap_file
        .metadata()
        .map_err(|e| format!("stat clone: {}", e))?
        .len();
    let resident =
        resident_ranges(&snap_file, snap_len).map_err(|e| format!("mincore clone: {}", e))?;
    let resident_bytes: u64 = resident.iter().map(|(_, l)| *l).sum();
    let trust_residency = resident_bytes <= snap_len / MAX_TRUSTED_RESIDENT_FRACTION;
    if !trust_residency {
        // The clone was read back in full by the capture, which synced it:
        // nothing is left to write back, this only makes the guarantee
        // explicit for the extent map below.
        snap_file
            .sync_all()
            .map_err(|e| format!("sync clone: {}", e))?;
    }
    let snap_extents = fiemap_extents(&snap_file).map_err(|e| format!("fiemap clone: {}", e))?;
    let base_file = File::open(&base_path).map_err(|e| format!("open base: {}", e))?;
    let base_extents = fiemap_extents(&base_file).map_err(|e| format!("fiemap base: {}", e))?;

    let classified = classify_extents(&snap_extents, &base_extents);
    if !classified.any_base {
        return Err("no extents match the candidate base: not a reflink clone".to_string());
    }
    let mut non_base = classified.non_base;
    if trust_residency {
        non_base.extend(resident);
    }
    let dirty = coalesce_ranges(non_base);
    let dirty_bytes: u64 = dirty.iter().map(|(_, l)| *l).sum();
    if dirty_bytes > snap_len / MAX_DIRTY_FRACTION {
        return Err(format!(
            "dirty set {} bytes covers over a quarter of the {} clone",
            dirty_bytes, snap_len
        ));
    }

    info!(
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

        let mut copied: u64 = 0;
        for (file_off, length) in &self.dirty {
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
            "reflink-overlay restore: copied {} bytes ({} dirty ranges) from clone onto base mapping",
            copied,
            self.dirty.len()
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
        // FIEMAP returns extents ordered by logical offset, so the only
        // candidate is the base extent that could contain this one.
        let idx = base.partition_point(|b| b.logical + b.length <= ext.logical);
        let matches_base = idx < base.len() && {
            let b = &base[idx];
            ext.logical + ext.length <= b.logical + b.length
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

/// File offsets of `file` that are resident in the host page cache, as
/// `(offset, length)` ranges aligned to the host page size.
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
    let pages = ((len + page - 1) / page) as usize;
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
        ranges.push((first as u64 * page, (pages - first) as u64 * page));
    }
    Ok(ranges)
}

/// All extents of `file` in logical order.
fn fiemap_extents(file: &File) -> io::Result<Vec<Extent>> {
    let zero_extent = FiemapExtent {
        fe_logical: 0,
        fe_physical: 0,
        fe_length: 0,
        fe_reserved64: [0; 2],
        fe_flags: 0,
        fe_reserved32: [0; 3],
    };
    let mut extents = Vec::new();
    let mut start: u64 = 0;
    loop {
        let mut fm = Box::new(Fiemap {
            fm_start: start,
            fm_length: u64::MAX - start,
            fm_flags: 0,
            fm_mapped_extents: 0,
            fm_extent_count: FIEMAP_QUERY_EXTENTS as u32,
            fm_reserved: 0,
            fm_extents: [zero_extent; FIEMAP_QUERY_EXTENTS],
        });
        let ret = unsafe { libc::ioctl(file.as_raw_fd(), FIEMAP_IOCTL, &mut *fm) };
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
        if last.fe_flags & FIEMAP_EXTENT_LAST != 0 {
            break;
        }
        start = last.fe_logical + last.fe_length;
    }
    Ok(extents)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn ext(logical: u64, physical: u64, length: u64) -> Extent {
        Extent {
            logical,
            physical,
            length,
        }
    }

    #[test]
    fn switch_defaults_to_enabled() {
        assert!(parse_switch(None));
        assert!(parse_switch(Some("")));
        assert!(parse_switch(Some("1")));
        assert!(parse_switch(Some("ON")));
        assert!(!parse_switch(Some("0")));
        assert!(!parse_switch(Some("false")));
        assert!(!parse_switch(Some(" Off ")));
        assert!(!parse_switch(Some("NO")));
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

    #[test]
    fn resident_ranges_reports_written_pages() {
        let path =
            std::env::temp_dir().join(format!("reflink-overlay-resident-{}", std::process::id()));
        std::fs::write(&path, vec![7u8; 3 * 4096]).unwrap();
        let file = File::open(&path).unwrap();
        let resident = resident_ranges(&file, 3 * 4096).unwrap();
        assert_eq!(resident, vec![(0, 3 * 4096)]);
        assert_eq!(resident_ranges(&file, 0).unwrap(), vec![]);
        std::fs::remove_file(&path).unwrap();
    }

    #[test]
    fn fiemap_extents_covers_whole_file() {
        let path =
            std::env::temp_dir().join(format!("reflink-overlay-fiemap-{}", std::process::id()));
        std::fs::write(&path, vec![7u8; 1 << 20]).unwrap();
        let file = File::open(&path).unwrap();
        // FIEMAP is not implemented by every filesystem (tmpfs, for one).
        let extents = match fiemap_extents(&file) {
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
}
