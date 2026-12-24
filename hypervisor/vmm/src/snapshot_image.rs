// SPDX-License-Identifier: Apache-2.0

use std::fs::File;
use std::io::{self, ErrorKind};
use std::os::unix::fs::FileExt;

const COMPARE_CHUNK_BYTES: usize = 1024 * 1024;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) struct ImageRange {
    pub gpa: u64,
    pub len: u64,
    pub file_offset: u64,
}

#[derive(Debug, PartialEq, Eq)]
pub(super) struct ImageLayout {
    ranges: Vec<ImageRange>,
    len: u64,
    page_size: usize,
}

impl ImageLayout {
    /// File offsets follow snapshot serialization order, not GPA order.
    pub fn new(
        regions: impl IntoIterator<Item = (u64, u64)>,
        page_size: usize,
    ) -> io::Result<Self> {
        if !page_size.is_power_of_two() || page_size > COMPARE_CHUNK_BYTES {
            return Err(invalid("invalid snapshot page size"));
        }
        let align = page_size as u64;
        let mut len = 0u64;
        let mut ranges = Vec::new();
        let mut gpa_spans = Vec::new();
        for (gpa, size) in regions {
            if size == 0 || gpa % align != 0 || size % align != 0 {
                return Err(invalid("unaligned or empty snapshot region"));
            }
            let end = gpa
                .checked_add(size)
                .ok_or_else(|| invalid("GPA overflow"))?;
            gpa_spans.push((gpa, end));
            ranges.push(ImageRange {
                gpa,
                len: size,
                file_offset: len,
            });
            len = len
                .checked_add(size)
                .ok_or_else(|| invalid("snapshot size overflow"))?;
        }
        gpa_spans.sort_unstable();
        if ranges.is_empty() || gpa_spans.windows(2).any(|p| p[0].1 > p[1].0) {
            return Err(invalid("empty or overlapping snapshot layout"));
        }
        if len > i64::MAX as u64 {
            return Err(invalid("snapshot exceeds positional I/O offset limit"));
        }
        Ok(Self {
            ranges,
            len,
            page_size,
        })
    }

    pub fn len(&self) -> u64 {
        self.len
    }

    pub fn ranges(&self) -> &[ImageRange] {
        &self.ranges
    }
}

fn invalid(msg: &str) -> io::Error {
    io::Error::new(ErrorKind::InvalidData, msg)
}

#[derive(Debug, Default)]
pub(super) struct CompareStats {
    pub compared_bytes: u64,
    pub diff_bytes: u64,
    pub runs: usize,
    pub read_compare_time: std::time::Duration,
    pub emit_time: std::time::Duration,
}

/// Compare logical pages, including holes and zeros. The callbacks must read
/// all requested bytes; the inputs must not change during comparison except
/// for writes to the already-compared part of `reference` by `emit`.
fn compare_image(
    layout: &ImageLayout,
    reference: &File,
    mut read_image: impl FnMut(u64, u64, &mut [u8]) -> io::Result<()>,
    mut emit: impl FnMut(ImageRange, &[u8]) -> io::Result<()>,
) -> io::Result<CompareStats> {
    let mut expected = vec![0; COMPARE_CHUNK_BYTES];
    let mut actual = vec![0; COMPARE_CHUNK_BYTES];
    let mut stats = CompareStats::default();
    for r in layout.ranges() {
        let mut done = 0u64;
        while done < r.len {
            let n = (r.len - done).min(COMPARE_CHUNK_BYTES as u64) as usize;
            let file_off = r.file_offset + done;
            let gpa = r.gpa + done;
            let t = std::time::Instant::now();
            reference.read_exact_at(&mut expected[..n], file_off)?;
            read_image(gpa, file_off, &mut actual[..n])?;
            stats.compared_bytes += n as u64;
            let mut pages = (0..n).step_by(layout.page_size).peekable();
            while let Some(start) = pages.next() {
                if actual[start..start + layout.page_size]
                    == expected[start..start + layout.page_size]
                {
                    continue;
                }
                let mut end = start + layout.page_size;
                while pages.peek().is_some()
                    && actual[end..end + layout.page_size] != expected[end..end + layout.page_size]
                {
                    pages.next();
                    end += layout.page_size;
                }
                let difference = ImageRange {
                    gpa: gpa + start as u64,
                    len: (end - start) as u64,
                    file_offset: file_off + start as u64,
                };
                stats.diff_bytes += difference.len;
                stats.runs += 1;
                let emit_started = std::time::Instant::now();
                emit(difference, &actual[start..end])?;
                stats.emit_time += emit_started.elapsed();
            }
            stats.read_compare_time += t.elapsed();
            done += n as u64;
        }
    }
    stats.read_compare_time = stats.read_compare_time.saturating_sub(stats.emit_time);
    Ok(stats)
}

/// Update an unpublished, exclusively owned clone while the guest is frozen.
/// A failed comparison or write must abort publication of this destination.
pub(super) fn rebase_image(
    layout: &ImageLayout,
    destination: &File,
    mut read_guest: impl FnMut(u64, &mut [u8]) -> io::Result<()>,
) -> io::Result<CompareStats> {
    let metadata = destination.metadata()?;
    if !metadata.is_file() || metadata.len() < layout.len() {
        return Err(invalid(
            "rebase destination does not cover the snapshot layout",
        ));
    }
    compare_image(
        layout,
        destination,
        |gpa, _, bytes| read_guest(gpa, bytes),
        |range, bytes| destination.write_all_at(bytes, range.file_offset),
    )
}

// CubeCow does not yet expose immutable, pinned generations. Keep this planner
// in the controlled fixture until storage can supply that contract.
#[cfg(test)]
mod overlay {
    use super::*;
    use std::os::fd::AsRawFd;

    pub(super) struct OverlayPlan<'a> {
        pub base: &'a File,
        pub snapshot: &'a File,
        pub layout: &'a ImageLayout,
        differences: Vec<ImageRange>,
    }

    fn verify_sealed(file: &File, layout: &ImageLayout) -> io::Result<()> {
        let metadata = file.metadata()?;
        let required = libc::F_SEAL_WRITE | libc::F_SEAL_GROW | libc::F_SEAL_SHRINK;
        let seals = unsafe { libc::fcntl(file.as_raw_fd(), libc::F_GET_SEALS) };
        if !metadata.is_file()
            || metadata.len() != layout.len()
            || seals < 0
            || seals & required != required
        {
            return Err(invalid(
                "overlay requires a sealed file with matching logical image length",
            ));
        }
        Ok(())
    }

    impl<'a> OverlayPlan<'a> {
        pub fn build(
            layout: &'a ImageLayout,
            base: &'a File,
            snapshot: &'a File,
        ) -> io::Result<Self> {
            verify_sealed(base, layout)?;
            verify_sealed(snapshot, layout)?;
            let mut differences = Vec::new();
            compare_image(
                layout,
                base,
                |_, offset, bytes| snapshot.read_exact_at(bytes, offset),
                |range, _| {
                    differences.push(range);
                    Ok(())
                },
            )?;
            Ok(Self {
                base,
                snapshot,
                layout,
                differences,
            })
        }

        pub fn replay(
            &self,
            mut apply: impl FnMut(ImageRange, &[u8]) -> io::Result<()>,
        ) -> io::Result<u64> {
            let mut buffer = vec![0; COMPARE_CHUNK_BYTES];
            let mut bytes = 0;
            for &range in &self.differences {
                let payload = &mut buffer[..range.len as usize];
                self.snapshot.read_exact_at(payload, range.file_offset)?;
                apply(range, payload)?;
                bytes += range.len;
            }
            Ok(bytes)
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs::OpenOptions;
    use std::sync::atomic::{AtomicUsize, Ordering};

    fn scratch(len: u64) -> File {
        static NEXT: AtomicUsize = AtomicUsize::new(0);
        let path = std::env::temp_dir().join(format!(
            "cube-snapshot-image-{}-{}",
            std::process::id(),
            NEXT.fetch_add(1, Ordering::Relaxed)
        ));
        let file = OpenOptions::new()
            .create_new(true)
            .read(true)
            .write(true)
            .open(&path)
            .unwrap();
        std::fs::remove_file(path).unwrap();
        file.set_len(len).unwrap();
        file
    }

    #[test]
    fn byte_parity_over_multiple_generations_with_holes_and_unsorted_regions() {
        for page in [4096, 65536] {
            let p = page as u64;
            // The two high GPAs touch each other, but run order follows the image.
            let layout = ImageLayout::new([(4 * p, 2 * p), (0, 2 * p), (6 * p, p)], page).unwrap();
            let mut guest = vec![0; (7 * p) as usize];
            guest[..page].fill(1);
            guest[4 * page..5 * page].fill(2);
            for cycle in 0..3 {
                let dest = scratch(layout.len());
                dest.write_all_at(&vec![7; page], p).unwrap();
                dest.write_all_at(&vec![8; page], 4 * p).unwrap();
                guest[page..2 * page].fill(cycle);
                let result = rebase_image(&layout, &dest, |gpa, bytes| {
                    let start = gpa as usize;
                    bytes.copy_from_slice(&guest[start..start + bytes.len()]);
                    Ok(())
                })
                .unwrap();
                let mut image = vec![0; layout.len() as usize];
                dest.read_exact_at(&mut image, 0).unwrap();
                let expected: Vec<_> = layout
                    .ranges()
                    .iter()
                    .flat_map(|r| {
                        guest[r.gpa as usize..(r.gpa + r.len) as usize]
                            .iter()
                            .copied()
                    })
                    .collect();
                assert_eq!(image, expected);
                assert_eq!(result.compared_bytes, 5 * p);
                assert_eq!(result.diff_bytes, if cycle == 0 { 4 * p } else { 5 * p });
                assert_eq!(result.runs, 3);
            }
        }
    }

    fn sealed_image(bytes: &[u8]) -> File {
        use std::os::fd::{AsRawFd, FromRawFd};
        let fd = unsafe {
            libc::memfd_create(
                b"snapshot-image-test\0".as_ptr().cast(),
                libc::MFD_ALLOW_SEALING | libc::MFD_CLOEXEC,
            )
        };
        assert!(fd >= 0, "memfd_create: {}", io::Error::last_os_error());
        let file = unsafe { File::from_raw_fd(fd) };
        file.write_all_at(bytes, 0).unwrap();
        let seals = libc::F_SEAL_WRITE | libc::F_SEAL_SHRINK | libc::F_SEAL_GROW;
        assert_eq!(
            unsafe { libc::fcntl(file.as_raw_fd(), libc::F_ADD_SEALS, seals) },
            0
        );
        file
    }

    struct PrivateImage {
        ptr: *mut u8,
        len: usize,
    }

    impl PrivateImage {
        fn map(file: &File, len: usize) -> io::Result<Self> {
            use std::os::fd::AsRawFd;
            let ptr = unsafe {
                libc::mmap(
                    std::ptr::null_mut(),
                    len,
                    libc::PROT_READ | libc::PROT_WRITE,
                    libc::MAP_PRIVATE,
                    file.as_raw_fd(),
                    0,
                )
            };
            if ptr == libc::MAP_FAILED {
                return Err(io::Error::last_os_error());
            }
            Ok(Self {
                ptr: ptr.cast(),
                len,
            })
        }

        fn bytes(&self) -> &[u8] {
            unsafe { std::slice::from_raw_parts(self.ptr, self.len) }
        }

        fn apply(&mut self, range: ImageRange, bytes: &[u8]) -> io::Result<()> {
            let offset = range.file_offset as usize;
            let mapped = unsafe { std::slice::from_raw_parts_mut(self.ptr, self.len) };
            mapped[offset..offset + bytes.len()].copy_from_slice(bytes);
            Ok(())
        }
    }

    impl Drop for PrivateImage {
        fn drop(&mut self) {
            unsafe { libc::munmap(self.ptr.cast(), self.len) };
        }
    }

    fn restore_fixture(
        plan: &overlay::OverlayPlan<'_>,
        inject_error: bool,
    ) -> io::Result<(PrivateImage, bool)> {
        let len = plan.layout.len() as usize;
        let candidate = (|| {
            let mut image = PrivateImage::map(plan.base, len)?;
            plan.replay(|range, bytes| {
                image.apply(range, bytes)?;
                if inject_error {
                    return Err(io::Error::from(ErrorKind::Other));
                }
                Ok(())
            })?;
            Ok::<_, io::Error>(image)
        })();
        match candidate {
            Ok(image) => Ok((image, true)),
            Err(_) => Ok((PrivateImage::map(plan.snapshot, len)?, false)),
        }
    }

    #[test]
    fn four_arm_memory_fixture_matches_full_capture_and_falls_back_before_use() {
        for page in [4096, 65536] {
            let layout = ImageLayout::new([(0, (8 * page) as u64)], page).unwrap();
            let mut template = vec![0; layout.len() as usize];
            template[2 * page..3 * page].fill(0xF0);
            template[6 * page..7 * page].fill(0xF1);
            let base = sealed_image(&template);
            for (overlay_enabled, rebase_enabled) in
                [(false, false), (true, false), (false, true), (true, true)]
            {
                let mut guest = template.clone();
                for cycle in 0..3 {
                    // Keep the cycle-1 marker intact in subsequent generations.
                    if cycle == 0 {
                        guest[..page].fill(0x42);
                    }
                    guest[2 * page..3 * page].fill(if cycle == 1 { 0 } else { 0xF0 });
                    guest[4 * page..5 * page].fill(cycle + 1);
                    let destination = scratch(layout.len());
                    if rebase_enabled {
                        destination.write_all_at(&template, 0).unwrap();
                        let stats = rebase_image(&layout, &destination, |gpa, bytes| {
                            bytes.copy_from_slice(&guest[gpa as usize..gpa as usize + bytes.len()]);
                            Ok(())
                        })
                        .unwrap();
                        assert!(stats.diff_bytes > 0);
                    } else {
                        destination.write_all_at(&guest, 0).unwrap();
                    }
                    let mut captured = vec![0; guest.len()];
                    destination.read_exact_at(&mut captured, 0).unwrap();
                    assert_eq!(captured, guest);
                    let snapshot = sealed_image(&captured);
                    let image = if overlay_enabled {
                        let plan = overlay::OverlayPlan::build(&layout, &base, &snapshot).unwrap();
                        let (image, used_overlay) = restore_fixture(&plan, false).unwrap();
                        assert!(used_overlay);
                        let (fallback, used_overlay) = restore_fixture(&plan, true).unwrap();
                        assert!(!used_overlay);
                        assert_eq!(fallback.bytes(), guest);
                        image
                    } else {
                        PrivateImage::map(&snapshot, captured.len()).unwrap()
                    };
                    assert_eq!(image.bytes(), guest);
                    assert_eq!(
                        PrivateImage::map(&base, template.len()).unwrap().bytes(),
                        template
                    );
                }
            }
            assert!(overlay::OverlayPlan::build(&layout, &scratch(layout.len()), &base).is_err());
        }
    }

    #[test]
    fn invalid_layout_and_short_file_fail() {
        assert!(ImageLayout::new([(0, 4096), (0, 4096)], 4096).is_err());
        assert!(ImageLayout::new([(u64::MAX - 4095, 4096)], 4096).is_err());
        assert!(ImageLayout::new([(1, 4096)], 4096).is_err());
        assert!(ImageLayout::new([(0, 4096)], 0).is_err());
        let layout = ImageLayout::new([(0, 4096)], 4096).unwrap();
        assert!(rebase_image(&layout, &scratch(2048), |_, _| unreachable!()).is_err());
        assert!(
            rebase_image(&layout, &scratch(4096), |_, _| Err(io::Error::from(
                ErrorKind::Other
            )))
            .is_err()
        );
    }
}
