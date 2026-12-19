// SPDX-License-Identifier: Apache-2.0

//! Best-effort page-cache read ahead on the host serving the snapshot.
use crate::pagemap_anon::host_page_size;
use std::collections::hash_map::DefaultHasher;
use std::fs::File;
use std::hash::{Hash, Hasher};
use std::io::{self, Seek, SeekFrom};
use std::os::unix::fs::{FileTypeExt, MetadataExt};
use vm_memory::{FileOffset, MmapRegion};
use vm_migration::protocol::{MemoryRange, MemoryRangeTable};

pub(crate) const MAX_RANGES: usize = 65_536;
const MAX_REQUESTS: usize = 8192;
const MAX_BYTES: u64 = 256 << 20;

pub(crate) fn enabled() -> bool {
    std::fs::read_to_string("/etc/cube/snapshot-resident-pages")
        .is_ok_and(|value| value.trim() == "read")
}

// A cache-locality hint only. Never persist the host's raw boot UUID.
pub(crate) fn boot_tag() -> Option<u64> {
    let id = std::fs::read_to_string("/proc/sys/kernel/random/boot_id").ok()?;
    let uuid = uuid::Uuid::parse_str(id.trim()).ok()?;
    if uuid.is_nil() {
        return None;
    }
    let mut hasher = DefaultHasher::new();
    uuid.hash(&mut hasher);
    Some(hasher.finish())
}

pub(crate) fn regular_file_id(file: &File) -> io::Result<Option<(u64, u64)>> {
    let meta = file.metadata()?;
    Ok(meta.is_file().then_some((meta.dev(), meta.ino())))
}

fn backing_len(mut file: &File) -> io::Result<u64> {
    let metadata = file.metadata()?;
    if !metadata.file_type().is_block_device() {
        return Ok(metadata.len());
    }
    // Linux block devices have st_size == 0. The mapping fds are dup'ed
    // from this file, so restore their shared cursor after querying capacity.
    let position = file.stream_position()?;
    let length = file.seek(SeekFrom::End(0))?;
    file.seek(SeekFrom::Start(position))?;
    Ok(length)
}

pub(crate) fn read_ahead<'a>(
    file: &File,
    layout: &MemoryRangeTable,
    ranges: impl Iterator<Item = &'a MemoryRange>,
    phase: &str,
) {
    let start = std::time::Instant::now();
    match advise(file, layout, ranges) {
        Ok((bytes, count)) => info!(
            "Working-set read ahead phase={} advised={} ranges={} us={}",
            phase,
            bytes,
            count,
            start.elapsed().as_micros()
        ),
        Err(err) => warn!("Skipping {} working-set read ahead: {}", phase, err),
    }
}

// The image packs regions in snapshot order, without holes between GPAs.
fn file_offset(layout: &MemoryRangeTable, range: &MemoryRange) -> Option<u64> {
    let end = range.gpa.checked_add(range.length)?;
    let mut base = 0u64;
    for region in layout.regions() {
        if range.gpa >= region.gpa && end <= region.gpa.checked_add(region.length)? {
            return base.checked_add(range.gpa - region.gpa);
        }
        base = base.checked_add(region.length)?;
    }
    None
}

fn advise<'a>(
    file: &File,
    layout: &MemoryRangeTable,
    ranges: impl Iterator<Item = &'a MemoryRange>,
) -> io::Result<(u64, usize)> {
    let size = backing_len(file)?;
    if size == 0 || size > isize::MAX as u64 {
        return Err(io::Error::other("invalid snapshot size"));
    }
    let mapping = MmapRegion::<()>::build(
        Some(FileOffset::new(file.try_clone()?, 0)),
        size as usize,
        libc::PROT_READ,
        libc::MAP_PRIVATE,
    )
    .map_err(|_| io::Error::other("cannot map snapshot for read ahead"))?;
    visit_ranges(layout, size, ranges, |offset, length| {
        // SAFETY: The aligned, nonempty span lies entirely within the live mapping.
        let rc = unsafe {
            libc::madvise(
                mapping.as_ptr().add(offset as usize).cast(),
                length as usize,
                libc::MADV_WILLNEED,
            )
        };
        if rc != 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(())
    })
}

fn visit_ranges<'a>(
    layout: &MemoryRangeTable,
    size: u64,
    ranges: impl Iterator<Item = &'a MemoryRange>,
    mut issue: impl FnMut(u64, u64) -> io::Result<()>,
) -> io::Result<(u64, usize)> {
    let page = host_page_size();
    let mut bytes = 0;
    let mut count = 0;
    for range in ranges.take(MAX_REQUESTS) {
        let offset = file_offset(layout, range)
            .ok_or_else(|| io::Error::other("invalid working-set GPA"))?;
        if range.length == 0
            || range.length % page != 0
            || range.gpa % page != 0
            || offset % page != 0
            || range.length > size.saturating_sub(offset)
        {
            return Err(io::Error::other("invalid working-set range"));
        }
        let length = range.length.min(MAX_BYTES - bytes);
        issue(offset, length)?;
        count += 1;
        bytes += length;
        if bytes == MAX_BYTES {
            break;
        }
    }
    Ok((bytes, count))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::fs::FileExt;

    #[test]
    fn read_ahead_stops_at_the_first_budget_limit() {
        let page = host_page_size();
        let size = MAX_BYTES + page;
        let mut layout = MemoryRangeTable::default();
        layout.push(MemoryRange {
            gpa: 0,
            length: size,
        });
        let large = MemoryRange {
            gpa: 0,
            length: size,
        };
        let small = MemoryRange {
            gpa: 0,
            length: page,
        };
        let mut requests = Vec::new();
        visit_ranges(
            &layout,
            size,
            [&small, &large, &small].into_iter(),
            |offset, len| {
                requests.push((offset, len));
                Ok(())
            },
        )
        .unwrap();
        assert_eq!(requests, [(0, page), (0, MAX_BYTES - page)]);
        let expected = MAX_REQUESTS.min((MAX_BYTES / page) as usize);
        let (_, count) =
            visit_ranges(&layout, size, std::iter::repeat(&small), |_, _| Ok(())).unwrap();
        assert_eq!(count, expected);
    }

    #[test]
    fn read_ahead_uses_packed_offsets_without_modifying_the_image() {
        let page = host_page_size();
        let file = vmm_sys_util::tempfile::TempFile::new().unwrap().into_file();
        let original = vec![0x5a; 2 * page as usize];
        file.write_all_at(&original, 0).unwrap();
        let mut layout = MemoryRangeTable::default();
        layout.push(MemoryRange {
            gpa: 0,
            length: page,
        });
        layout.push(MemoryRange {
            gpa: 8 * page,
            length: 2 * page,
        });
        let valid = MemoryRange {
            gpa: 8 * page,
            length: page,
        };
        assert_eq!(file_offset(&layout, &valid), Some(page));
        assert_eq!(
            advise(&file, &layout, std::iter::once(&valid)).unwrap(),
            (page, 1)
        );
        for (gpa, length) in [
            (0, 0),
            (0, 1),
            (1, page),
            (0, 2 * page),
            (9 * page, page),
            (u64::MAX, page),
        ] {
            assert!(advise(
                &file,
                &layout,
                std::iter::once(&MemoryRange { gpa, length })
            )
            .is_err());
        }
        let mut actual = vec![0; original.len()];
        file.read_exact_at(&mut actual, 0).unwrap();
        assert_eq!(actual, original);
    }
}
