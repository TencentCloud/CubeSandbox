// SPDX-License-Identifier: Apache-2.0
//! Optional snapshot-bound private-page preparation, independent of benchmark tools.

use crate::GuestRegionMmap;
use serde::{Deserialize, Serialize};
use std::fs::{self, File, OpenOptions};
use std::io::{self, Read};
use std::os::fd::AsRawFd;
use std::os::unix::fs::{MetadataExt, OpenOptionsExt};
use std::path::PathBuf;
use vm_memory::{Address, GuestMemoryRegion};

// Profiles use architectural 4 KiB GFNs, independently of the host COW granule.
const PAGE_SIZE: u64 = 4096;
const MAX_PAGES: usize = 4096;
const MAX_PROFILE_BYTES: u64 = 256 * 1024;
// Sample one bounded prefix of native advice runs before choosing how to
// prepare the remaining isolated pages in a single 4 KiB-host mapping.
const SAMPLE_RUNS: usize = 32;

#[derive(Default)]
pub(crate) struct CowFaultSample {
    pub(crate) major_faults: Option<libc::c_long>,
    pub(crate) singleton_pages: usize,
}

fn thread_major_faults() -> Option<libc::c_long> {
    let mut usage = std::mem::MaybeUninit::<libc::rusage>::uninit();
    // SAFETY: getrusage fills the supplied structure on success.
    if unsafe { libc::getrusage(libc::RUSAGE_THREAD, usage.as_mut_ptr()) } != 0 {
        return None;
    }
    Some(unsafe { usage.assume_init() }.ru_majflt)
}

#[derive(Debug, PartialEq, Serialize, Deserialize)]
struct SourceIdentity {
    dev: u64,
    ino: u64,
    len: u64,
    mtime_sec: i64,
    mtime_nsec: i64,
    ctime_sec: i64,
    ctime_nsec: i64,
}

impl SourceIdentity {
    fn read(file: &File) -> io::Result<Self> {
        let meta = file.metadata()?;
        if !meta.is_file() || meta.len() == 0 {
            return Err(invalid("snapshot memory must be a nonempty regular file"));
        }
        Ok(Self {
            dev: meta.dev(),
            ino: meta.ino(),
            len: meta.len(),
            mtime_sec: meta.mtime(),
            mtime_nsec: meta.mtime_nsec(),
            ctime_sec: meta.ctime(),
            ctime_nsec: meta.ctime_nsec(),
        })
    }
}

#[derive(Debug, Serialize, Deserialize)]
pub(crate) struct CowPagePlan {
    #[serde(default = "enabled_by_default")]
    enabled: bool,
    version: u32,
    page_size: u64,
    source: SourceIdentity,
    source_sha256: String,
    gfns: Vec<u64>,
}

// Existing registered profiles remain enabled when the field is absent.
fn enabled_by_default() -> bool {
    true
}

#[derive(Deserialize)]
struct ProfileSwitch {
    #[serde(default = "enabled_by_default")]
    enabled: bool,
}

fn invalid(message: &'static str) -> io::Error {
    io::Error::new(io::ErrorKind::InvalidData, message)
}

fn sidecar_path(file: &File) -> io::Result<PathBuf> {
    let path = fs::read_link(format!("/proc/self/fd/{}", file.as_raw_fd()))?;
    let mut name = path.into_os_string();
    name.push(".cow-pages.json");
    Ok(PathBuf::from(name))
}

fn supported_host_page_size(page_size: u64) -> bool {
    matches!(page_size, 4096 | 16384 | 65536)
}

/// Return one in-bounds byte offset per selected host page. Use host virtual
/// addresses: guest physical alignment need not match the mapping's alignment.
/// Profile validation guarantees strictly increasing GFNs, so touched host pages
/// are monotonic and only the preceding page is needed for deduplication.
fn preparation_offsets(
    gfns: &[u64],
    region_gpa: u64,
    region_len: u64,
    host_addr: u64,
    host_page_size: u64,
) -> Vec<usize> {
    if !supported_host_page_size(host_page_size) {
        return Vec::new();
    }
    let mut offsets = Vec::new();
    let mut previous_page = None;
    for &gfn in gfns {
        let Some(offset) = gfn
            .checked_mul(PAGE_SIZE)
            .and_then(|gpa| gpa.checked_sub(region_gpa))
        else {
            continue;
        };
        let Some(end) = offset
            .checked_add(PAGE_SIZE)
            .filter(|&end| end <= region_len)
        else {
            continue;
        };
        let Some(start_addr) = host_addr.checked_add(offset) else {
            continue;
        };
        let Some(end_addr) = host_addr.checked_add(end - 1) else {
            continue;
        };
        for page in start_addr / host_page_size..=end_addr / host_page_size {
            if previous_page == Some(page) {
                continue;
            }
            let touch_addr = start_addr.max(page * host_page_size);
            if let Ok(touch_offset) = usize::try_from(touch_addr - host_addr) {
                offsets.push(touch_offset);
                previous_page = Some(page);
            }
        }
    }
    offsets
}

impl CowPagePlan {
    fn try_load(file: &File) -> io::Result<Option<Self>> {
        let profile = match OpenOptions::new()
            .read(true)
            .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
            .open(sidecar_path(file)?)
        {
            Ok(profile) => profile,
            Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(None),
            Err(e) => return Err(e),
        };
        if !profile.metadata()?.is_file() {
            return Err(invalid("profile must be a regular file"));
        }
        let mut bytes = Vec::new();
        profile
            .take(MAX_PROFILE_BYTES + 1)
            .read_to_end(&mut bytes)?;
        if bytes.len() as u64 > MAX_PROFILE_BYTES {
            return Err(invalid("profile too large"));
        }
        // Read the switch before source/page validation. A disabled profile must
        // never reach guest-memory preparation, including with stale metadata.
        // Unknown fields are skipped without allocating the selected GFN list.
        let switch: ProfileSwitch =
            serde_json::from_slice(&bytes).map_err(|_| invalid("invalid profile JSON"))?;
        if !switch.enabled {
            return Ok(None);
        }
        let source = SourceIdentity::read(file)?;
        let plan: Self =
            serde_json::from_slice(&bytes).map_err(|_| invalid("invalid profile JSON"))?;
        // SAFETY: sysconf with _SC_PAGESIZE has no pointer arguments or side effects.
        let host_page_size = unsafe { libc::sysconf(libc::_SC_PAGESIZE) };
        if plan.version != 1
            || plan.page_size != PAGE_SIZE
            || !supported_host_page_size(host_page_size as u64)
        {
            return Err(invalid("unsupported profile version or page size"));
        }
        if plan.source != source || SourceIdentity::read(file)? != source {
            return Err(invalid("stale snapshot identity"));
        }
        // The full digest is checked once by the registration tool. Rehashing a
        // multi-GiB immutable snapshot for each restore would dominate creation.
        if plan.source_sha256.len() != 64
            || !plan.source_sha256.bytes().all(|c| c.is_ascii_hexdigit())
        {
            return Err(invalid("invalid source digest"));
        }
        if plan.gfns.is_empty()
            || plan.gfns.len() > MAX_PAGES
            || !plan.gfns.windows(2).all(|p| p[0] < p[1])
            || plan
                .gfns
                .iter()
                .any(|gfn| gfn.checked_mul(PAGE_SIZE).is_none())
        {
            return Err(invalid("invalid page list"));
        }
        Ok(Some(plan))
    }

    pub(crate) fn load(file: &File) -> Option<Self> {
        match Self::try_load(file) {
            Ok(plan) => plan,
            Err(_) => {
                warn!("COW_PREPARE skipped invalid, stale or unreadable snapshot profile");
                None
            }
        }
    }

    pub(crate) fn fits_ranges(&self, ranges: &[(u64, u64)]) -> bool {
        // Snapshot ranges are concatenated in the backing file. An mmap can
        // extend past EOF, but touching it would SIGBUS rather than return Err.
        let bytes = ranges
            .iter()
            .try_fold(0u64, |offset, &(_, len)| offset.checked_add(len));
        if bytes.map(|len| len > self.source.len).unwrap_or(true) {
            return false;
        }
        self.gfns.iter().all(|gfn| {
            let Some(start) = gfn.checked_mul(PAGE_SIZE) else {
                return false;
            };
            let Some(end) = start.checked_add(PAGE_SIZE) else {
                return false;
            };
            ranges.iter().any(|&(base, len)| {
                base <= start
                    && base
                        .checked_add(len)
                        .map(|limit| end <= limit)
                        .unwrap_or(false)
            })
        })
    }

    /// The caller must prepare only newly constructed private snapshot mappings,
    /// before publishing them to KVM or any vCPU thread.
    /// Return one in-bounds offset per host page prepared for write.
    pub(crate) fn prepare(
        &self,
        region: &GuestRegionMmap,
        single_mapping: bool,
        sample: &mut CowFaultSample,
    ) -> Vec<usize> {
        self.prepare_with_fault_sample(
            region,
            single_mapping,
            sample,
            thread_major_faults,
            |addr, length| {
                // SAFETY: the selected span contains only complete host pages in
                // the private mapping, which stays alive until this call returns.
                unsafe { libc::madvise(addr, length, 23) } // MADV_POPULATE_WRITE, Linux 5.14+
            },
        )
    }

    fn prepare_with_fault_sample(
        &self,
        region: &GuestRegionMmap,
        single_mapping: bool,
        sample: &mut CowFaultSample,
        mut major_faults: impl FnMut() -> Option<libc::c_long>,
        mut populate: impl FnMut(*mut libc::c_void, usize) -> i32,
    ) -> Vec<usize> {
        // SAFETY: sysconf with _SC_PAGESIZE has no pointer arguments.
        let host_page_size = unsafe { libc::sysconf(libc::_SC_PAGESIZE) };
        let offsets = preparation_offsets(
            &self.gfns,
            region.start_addr().raw_value(),
            region.len(),
            region.as_ptr() as u64,
            host_page_size as u64,
        );
        let page = host_page_size as usize;
        let base = region.as_ptr() as usize;
        let end = base + region.len() as usize;
        let mut index = 0;
        let mut populate_failed = false;
        let mut remaining = if single_mapping
            && host_page_size as u64 == PAGE_SIZE
            && offsets.len() > SAMPLE_RUNS
        {
            SAMPLE_RUNS
        } else {
            0
        };
        let mut initial = None;
        let mut touch_singletons = false;
        while index < offsets.len() {
            let start = (base + offsets[index]) / page * page;
            if !populate_failed
                && start >= base
                && start.checked_add(page).is_some_and(|next| next <= end)
            {
                let mut next = index + 1;
                let mut limit = start + page;
                while next < offsets.len()
                    && (base + offsets[next]) / page * page == limit
                    && limit.checked_add(page).is_some_and(|value| value <= end)
                {
                    limit += page;
                    next += 1;
                }
                if touch_singletons && next == index + 1 {
                    sample.singleton_pages += 1;
                } else {
                    if remaining == SAMPLE_RUNS {
                        initial = major_faults();
                    }
                    if populate(start as *mut libc::c_void, limit - start) == 0 {
                        if remaining > 0 {
                            remaining -= 1;
                            if remaining == 0 {
                                sample.major_faults = initial
                                    .zip(major_faults())
                                    .and_then(|(first, last)| last.checked_sub(first))
                                    .filter(|&delta| delta >= 0);
                                touch_singletons =
                                    sample.major_faults.is_some_and(|delta| delta > 0);
                            }
                        }
                        index = next;
                        continue;
                    }
                    populate_failed = true;
                    warn!(
                        "COW_PREPARE populate unavailable, using byte touches: {}",
                        io::Error::last_os_error()
                    );
                }
            }
            // Preserve the byte on selected isolated pages, partial host pages,
            // and after an advice failure that may have populated part of a span.
            // SAFETY: offsets lie inside complete selected GFNs in this mapping.
            unsafe {
                let ptr = region.as_ptr().add(offsets[index]);
                let value = std::ptr::read_volatile(ptr);
                std::ptr::write_volatile(ptr, value);
            }
            index += 1;
        }
        // Every offset has either succeeded in madvise or been touched for write.
        offsets
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Write;
    use std::os::unix::fs::FileExt;
    use std::sync::atomic::{AtomicU64, Ordering};
    use vm_memory::{FileOffset, GuestAddress, MmapRegion};

    impl CowPagePlan {
        fn prepare_with(
            &self,
            region: &GuestRegionMmap,
            populate: impl FnMut(*mut libc::c_void, usize) -> i32,
        ) -> Vec<usize> {
            self.prepare_with_fault_sample(
                region,
                false,
                &mut CowFaultSample::default(),
                || None,
                populate,
            )
        }
    }

    static NEXT: AtomicU64 = AtomicU64::new(0);
    struct Fixture {
        file: File,
        path: PathBuf,
    }
    impl Fixture {
        fn new() -> Self {
            let path = std::env::temp_dir().join(format!(
                "cow-profile-{}-{}-{}",
                std::process::id(),
                NEXT.fetch_add(1, Ordering::Relaxed),
                std::time::SystemTime::now()
                    .duration_since(std::time::UNIX_EPOCH)
                    .unwrap()
                    .as_nanos()
            ));
            let mut file = OpenOptions::new()
                .read(true)
                .write(true)
                .create_new(true)
                .open(&path)
                .unwrap();
            let len = 2 * crate::pagemap_anon::host_page_size() as usize;
            file.write_all(&vec![0x5a; len]).unwrap();
            Self { file, path }
        }
        fn plan(&self) -> CowPagePlan {
            CowPagePlan {
                enabled: true,
                version: 1,
                page_size: 4096,
                source: SourceIdentity::read(&self.file).unwrap(),
                source_sha256: "a".repeat(64),
                gfns: vec![4, 5],
            }
        }
        fn write_plan(&self, plan: &CowPagePlan) {
            fs::write(
                sidecar_path(&self.file).unwrap(),
                serde_json::to_vec(plan).unwrap(),
            )
            .unwrap();
        }
    }
    impl Drop for Fixture {
        fn drop(&mut self) {
            let _ = fs::remove_file(sidecar_path(&self.file).unwrap());
            let _ = fs::remove_file(&self.path);
        }
    }

    #[test]
    fn preparation_offsets_follow_host_virtual_pages_at_all_granules() {
        for host_page_size in [4096, 16384, 65536] {
            // GPA starts one GFN after the aligned host mapping, so grouping by
            // guest address would incorrectly merge the two boundary samples.
            let per_host = host_page_size / PAGE_SIZE;
            let mut gfns = vec![1, per_host, per_host + 1, per_host + 2];
            gfns.sort_unstable();
            gfns.dedup();
            let offsets = preparation_offsets(
                &gfns,
                PAGE_SIZE,
                2 * host_page_size,
                8 * host_page_size,
                host_page_size,
            );
            let expected = if host_page_size == PAGE_SIZE {
                vec![0, PAGE_SIZE as usize]
            } else {
                vec![0, host_page_size as usize]
            };
            assert_eq!(offsets, expected, "host page size {host_page_size}");
            // Reject GFNs below the region and partial/outside terminal GFNs.
            assert_eq!(
                preparation_offsets(
                    &[0, 1, 2, 3, u64::MAX],
                    PAGE_SIZE,
                    PAGE_SIZE + 1,
                    0,
                    host_page_size
                ),
                vec![0],
            );
            // A non-aligned synthetic mapping can place one GFN across two
            // host pages. Both touched offsets still lie inside that GFN.
            assert_eq!(
                preparation_offsets(
                    &[1],
                    PAGE_SIZE,
                    PAGE_SIZE,
                    host_page_size - 1,
                    host_page_size
                ),
                vec![0, 1],
            );
        }
        assert!(preparation_offsets(&[0], 0, PAGE_SIZE, u64::MAX, 4096).is_empty());
        assert!(preparation_offsets(&[0], 0, PAGE_SIZE, 0, 8192).is_empty());
    }

    #[test]
    fn preparation_cows_each_selected_actual_host_page_once() {
        let f = Fixture::new();
        let host_page_size = crate::pagemap_anon::host_page_size();
        let mut plan = f.plan();
        // Distinct GFNs in one host page collapse on 16/64 KiB hosts, and the
        // last GFN below targets the second host page despite the shifted GPA.
        plan.gfns = vec![1, 2, host_page_size / PAGE_SIZE + 1];
        plan.gfns.sort_unstable();
        plan.gfns.dedup();
        let mmap = MmapRegion::build(
            Some(FileOffset::new(f.file.try_clone().unwrap(), 0)),
            plan.source.len as usize,
            libc::PROT_READ | libc::PROT_WRITE,
            libc::MAP_PRIVATE,
        )
        .unwrap();
        let region = GuestRegionMmap::new(mmap, GuestAddress(PAGE_SIZE)).unwrap();
        assert_eq!(
            plan.prepare(&region, false, &mut CowFaultSample::default())
                .len(),
            2
        );
        let anon =
            crate::pagemap_anon::get_anon_pages(region.as_ptr() as u64, region.len()).unwrap();
        assert_eq!(anon, vec![true, true]);
        // Every mapped byte and every backing-file byte is unchanged.
        // SAFETY: the region owns this initialized mapping for the entire slice.
        unsafe {
            assert!(
                std::slice::from_raw_parts(region.as_ptr(), region.len() as usize)
                    .iter()
                    .all(|&byte| byte == 0x5a)
            );
        }
        let mut bytes = vec![0; plan.source.len as usize];
        f.file.read_exact_at(&mut bytes, 0).unwrap();
        assert!(bytes.iter().all(|&byte| byte == 0x5a));
        assert_eq!(SourceIdentity::read(&f.file).unwrap(), plan.source);
    }

    fn private_mapping(fixture: &Fixture, length: usize, gpa: u64) -> GuestRegionMmap {
        GuestRegionMmap::new(
            MmapRegion::build(
                Some(FileOffset::new(fixture.file.try_clone().unwrap(), 0)),
                length,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_PRIVATE,
            )
            .unwrap(),
            GuestAddress(gpa),
        )
        .unwrap()
    }

    fn assert_guest_and_file_unchanged(fixture: &Fixture, region: &GuestRegionMmap) {
        // SAFETY: this logical mapping contains initialized bytes from the fixture.
        assert!(
            unsafe { std::slice::from_raw_parts(region.as_ptr(), region.len() as usize) }
                .iter()
                .all(|&byte| byte == 0x5a)
        );
        let mut bytes = vec![0; region.len() as usize];
        fixture.file.read_exact_at(&mut bytes, 0).unwrap();
        assert!(bytes.iter().all(|&byte| byte == 0x5a));
    }

    #[test]
    fn populate_merges_selected_spans_without_cowing_the_hole() {
        let fixture = Fixture::new();
        let page = crate::pagemap_anon::host_page_size() as usize;
        let length = 5 * page;
        fixture.file.set_len(length as u64).unwrap();
        fixture.file.write_all_at(&vec![0x5a; length], 0).unwrap();
        let mut plan = fixture.plan();
        let step = page as u64 / PAGE_SIZE;
        plan.gfns = vec![0, step, 3 * step, 4 * step];
        let region = private_mapping(&fixture, length, 0);
        let mut calls = Vec::new();
        let mut failed = false;
        assert_eq!(
            plan.prepare_with(&region, |addr, len| {
                calls.push((addr as usize - region.as_ptr() as usize, len));
                // SAFETY: use the production syscall on the planner's bounded spans.
                let result = unsafe { libc::madvise(addr, len, 23) };
                failed |= result != 0;
                result
            })
            .len(),
            4
        );
        // Old kernels fall back after the first unsuccessful attempt.
        if failed {
            assert_eq!(calls, vec![(0, 2 * page)]);
        } else {
            assert_eq!(calls, vec![(0, 2 * page), (3 * page, 2 * page)]);
        }
        assert_eq!(
            crate::pagemap_anon::get_anon_pages(region.as_ptr() as u64, region.len()).unwrap(),
            vec![true, true, false, true, true]
        );
        assert_guest_and_file_unchanged(&fixture, &region);
        assert_eq!(SourceIdentity::read(&fixture.file).unwrap(), plan.source);
    }

    #[test]
    fn fault_sample_only_changes_eligible_remaining_singletons() {
        let fixture = Fixture::new();
        let page = crate::pagemap_anon::host_page_size() as usize;
        let step = page as u64 / PAGE_SIZE;
        let singletons = SAMPLE_RUNS + 3;
        let tail = singletons * 2;
        let length = (tail + 2) * page;
        fixture.file.set_len(length as u64).unwrap();
        fixture.file.write_all_at(&vec![0x5a; length], 0).unwrap();
        let mut plan = fixture.plan();
        let selected: Vec<usize> = (0..singletons)
            .map(|i| 2 * i)
            .chain([tail, tail + 1])
            .collect();
        plan.gfns = selected.iter().map(|&i| i as u64 * step).collect();
        let mut expected_private = vec![false; tail + 2];
        for &i in &selected {
            expected_private[i] = true;
        }

        for (single_mapping, readings, expect_delta) in [
            (true, [Some(7), Some(8)], Some(1)),
            (true, [Some(7), Some(7)], Some(0)),
            (true, [Some(7), Some(6)], None),
            (true, [None, Some(8)], None),
            (true, [Some(7), None], None),
            (false, [Some(7), Some(8)], None),
        ] {
            let region = private_mapping(&fixture, length, 0);
            let eligible = single_mapping && page as u64 == PAGE_SIZE;
            let expected = if eligible { expect_delta } else { None };
            let mut sample = CowFaultSample::default();
            let mut reads = 0;
            let mut calls = Vec::new();
            let offsets = plan.prepare_with_fault_sample(
                &region,
                single_mapping,
                &mut sample,
                || {
                    reads += 1;
                    readings[reads - 1]
                },
                |addr, len| {
                    let first = (addr as usize - region.as_ptr() as usize) / page;
                    calls.push((first, len / page));
                    // Model a successful advice on systems with and without kernel support.
                    // SAFETY: the fixture owns this private mapping and every requested span.
                    for offset in (0..len).step_by(page) {
                        unsafe {
                            let p = addr.cast::<u8>().add(offset);
                            std::ptr::write_volatile(p, std::ptr::read_volatile(p));
                        }
                    }
                    0
                },
            );
            let switched = expected == Some(1);
            let native_singletons = if switched { SAMPLE_RUNS } else { singletons };
            let expected_calls: Vec<_> = (0..native_singletons)
                .map(|i| (2 * i, 1))
                .chain([(tail, 2)])
                .collect();
            assert_eq!(calls, expected_calls);
            assert_eq!(reads, if eligible { 2 } else { 0 });
            assert_eq!(sample.major_faults, expected);
            assert_eq!(sample.singleton_pages, singletons - native_singletons);
            assert_eq!(offsets.len(), selected.len());
            assert_eq!(
                crate::pagemap_anon::get_anon_pages(region.as_ptr() as u64, region.len()).unwrap(),
                expected_private
            );
            assert_guest_and_file_unchanged(&fixture, &region);
        }

        // One long native range cannot produce a complete 32-run sample.
        plan.gfns = (0..(SAMPLE_RUNS + 4)).map(|i| i as u64 * step).collect();
        let region = private_mapping(&fixture, length, 0);
        let mut sample = CowFaultSample::default();
        let mut reads = 0;
        let mut calls = 0;
        plan.prepare_with_fault_sample(
            &region,
            true,
            &mut sample,
            || {
                reads += 1;
                Some(7)
            },
            |_, _| {
                calls += 1;
                0
            },
        );
        assert_eq!(calls, 1);
        assert_eq!(reads, usize::from(page as u64 == PAGE_SIZE));
        assert_eq!(sample.major_faults, None);
        assert_eq!(sample.singleton_pages, 0);
    }

    #[test]
    fn partial_eof_page_keeps_the_bounded_byte_touch() {
        let fixture = Fixture::new();
        let page = crate::pagemap_anon::host_page_size() as usize;
        let length = page + PAGE_SIZE as usize - 1;
        fixture.file.set_len(length as u64).unwrap();
        fixture.file.write_all_at(&vec![0x5a; length], 0).unwrap();
        let mut plan = fixture.plan();
        plan.gfns = vec![page as u64 / PAGE_SIZE];
        // The shifted GPA puts a complete selected GFN across the full first
        // host page and the logical mapping's incomplete final host page.
        let region = private_mapping(&fixture, length, 1);
        let mut calls = Vec::new();
        assert_eq!(
            plan.prepare_with(&region, |addr, len| {
                calls.push((addr as usize - region.as_ptr() as usize, len));
                // SAFETY: only the complete first host page may reach this call.
                unsafe { libc::madvise(addr, len, 23) }
            })
            .len(),
            2
        );
        assert_eq!(calls, vec![(0, page)]);
        assert_eq!(
            crate::pagemap_anon::get_anon_pages(region.as_ptr() as u64, region.len()).unwrap(),
            vec![true, true]
        );
        assert_guest_and_file_unchanged(&fixture, &region);
    }

    #[test]
    fn first_populate_failure_disables_remaining_attempts_in_region() {
        let fixture = Fixture::new();
        let page = crate::pagemap_anon::host_page_size() as usize;
        let length = 3 * page;
        fixture.file.set_len(length as u64).unwrap();
        fixture.file.write_all_at(&vec![0x5a; length], 0).unwrap();
        let mut plan = fixture.plan();
        plan.gfns = vec![0, 2 * page as u64 / PAGE_SIZE];
        let region = private_mapping(&fixture, length, 0);
        let mut calls = 0;
        assert_eq!(
            plan.prepare_with(&region, |_, _| {
                calls += 1;
                -1
            }),
            vec![0, 2 * page]
        );
        assert_eq!(calls, 1);
        let second = private_mapping(&fixture, length, 0);
        assert_eq!(
            plan.prepare_with(&second, |_, _| {
                calls += 1;
                -1
            })
            .len(),
            2
        );
        assert_eq!(calls, 2); // Each separate region gets at most one probe.
        for region in [&region, &second] {
            assert_eq!(
                crate::pagemap_anon::get_anon_pages(region.as_ptr() as u64, region.len()).unwrap(),
                vec![true, false, true]
            );
            assert_guest_and_file_unchanged(&fixture, region);
        }
    }

    #[test]
    fn missing_profile_is_disabled() {
        let f = Fixture::new();
        assert!(CowPagePlan::try_load(&f.file).unwrap().is_none());
    }

    #[test]
    fn missing_switch_preserves_existing_enabled_profiles() {
        let f = Fixture::new();
        let mut json = serde_json::to_value(f.plan()).unwrap();
        json.as_object_mut().unwrap().remove("enabled");
        fs::write(sidecar_path(&f.file).unwrap(), json.to_string()).unwrap();
        assert!(CowPagePlan::try_load(&f.file).unwrap().unwrap().enabled);
    }

    #[test]
    fn disabled_switch_skips_source_and_page_validation() {
        let f = Fixture::new();
        // An empty source cannot pass enabled identity validation. Invalid GFN
        // types cannot pass full-plan decoding, but must not matter while off.
        f.file.set_len(0).unwrap();
        fs::write(
            sidecar_path(&f.file).unwrap(),
            br#"{"enabled":false,"gfns":"ignored while disabled"}"#,
        )
        .unwrap();
        assert!(CowPagePlan::try_load(&f.file).unwrap().is_none());
        assert!(CowPagePlan::load(&f.file).is_none());
    }

    #[test]
    fn switching_same_profile_off_and_on_is_observed_at_each_load() {
        let f = Fixture::new();
        let mut plan = f.plan();
        plan.enabled = false;
        f.write_plan(&plan);
        assert!(CowPagePlan::try_load(&f.file).unwrap().is_none());
        plan.enabled = true;
        f.write_plan(&plan);
        let loaded = CowPagePlan::try_load(&f.file).unwrap().unwrap();
        assert_eq!(loaded.gfns, plan.gfns);
        assert_eq!(loaded.source, plan.source);
        assert_eq!(loaded.source_sha256, plan.source_sha256);
        assert!(loaded.fits_ranges(&[(0x4000, 8192)]));
        plan.enabled = false;
        f.write_plan(&plan);
        assert!(CowPagePlan::try_load(&f.file).unwrap().is_none());
    }

    #[test]
    fn invalid_switch_type_is_not_treated_as_enabled() {
        let f = Fixture::new();
        let mut json = serde_json::to_value(f.plan()).unwrap();
        json["enabled"] = serde_json::Value::String("false".into());
        fs::write(sidecar_path(&f.file).unwrap(), json.to_string()).unwrap();
        assert!(CowPagePlan::try_load(&f.file).is_err());
        assert!(CowPagePlan::load(&f.file).is_none());
    }

    #[test]
    fn matching_snapshot_profile_preserves_private_mapping_and_file() {
        let f = Fixture::new();
        f.write_plan(&f.plan());
        let plan = CowPagePlan::try_load(&f.file).unwrap().unwrap();
        assert!(plan.fits_ranges(&[(0x4000, 8192)]));
        assert!(!plan.fits_ranges(&[(0x4000, 4096)]));
        assert!(!plan.fits_ranges(&[(0x4000, plan.source.len + PAGE_SIZE)]));
        assert!(!plan.fits_ranges(&[(0x4000, u64::MAX), (0, 4096)]));
        let mmap = MmapRegion::build(
            Some(FileOffset::new(f.file.try_clone().unwrap(), 0)),
            plan.source.len as usize,
            libc::PROT_READ | libc::PROT_WRITE,
            libc::MAP_PRIVATE,
        )
        .unwrap();
        let region = GuestRegionMmap::new(mmap, GuestAddress(0x4000)).unwrap();
        assert_eq!(
            plan.prepare(&region, false, &mut CowFaultSample::default())
                .len(),
            if crate::pagemap_anon::host_page_size() == PAGE_SIZE {
                2
            } else {
                1
            }
        );
        // SAFETY: the mmap contains 8192 initialized writable private bytes.
        unsafe {
            assert!(std::slice::from_raw_parts(region.as_ptr(), 8192)
                .iter()
                .all(|&b| b == 0x5a));
            std::ptr::write_volatile(region.as_ptr(), 0xa5);
        }
        let mut bytes = vec![0; 8192];
        f.file.read_exact_at(&mut bytes, 0).unwrap();
        assert!(bytes.iter().all(|&b| b == 0x5a));
        assert_eq!(SourceIdentity::read(&f.file).unwrap(), plan.source);
    }

    #[test]
    fn changed_or_other_snapshot_is_rejected() {
        let f = Fixture::new();
        let other = Fixture::new();
        f.write_plan(&other.plan());
        assert!(CowPagePlan::try_load(&f.file).is_err());
        f.write_plan(&f.plan());
        f.file
            .set_len(f.file.metadata().unwrap().len() + PAGE_SIZE)
            .unwrap();
        assert!(CowPagePlan::try_load(&f.file).is_err());
        assert!(CowPagePlan::load(&f.file).is_none());
    }

    #[test]
    fn invalid_lists_formats_and_versions_are_disabled() {
        let f = Fixture::new();
        for gfns in [
            vec![],
            vec![4, 4],
            vec![5, 4],
            vec![u64::MAX],
            (0..4097).collect(),
        ] {
            let mut p = f.plan();
            p.gfns = gfns;
            f.write_plan(&p);
            assert!(CowPagePlan::try_load(&f.file).is_err());
        }
        for (version, page_size) in [(2, 4096), (1, 65536)] {
            let mut p = f.plan();
            p.version = version;
            p.page_size = page_size;
            f.write_plan(&p);
            assert!(CowPagePlan::try_load(&f.file).is_err());
        }
        let mut p = f.plan();
        p.source_sha256 = "invalid".into();
        f.write_plan(&p);
        assert!(CowPagePlan::try_load(&f.file).is_err());
        fs::write(sidecar_path(&f.file).unwrap(), b"not JSON").unwrap();
        assert!(CowPagePlan::load(&f.file).is_none());
        fs::write(
            sidecar_path(&f.file).unwrap(),
            vec![b' '; MAX_PROFILE_BYTES as usize + 1],
        )
        .unwrap();
        assert!(CowPagePlan::load(&f.file).is_none());
    }

    #[test]
    fn profile_symlink_is_not_followed() {
        let f = Fixture::new();
        let other = Fixture::new();
        std::os::unix::fs::symlink(&other.path, sidecar_path(&f.file).unwrap()).unwrap();
        assert!(CowPagePlan::try_load(&f.file).is_err());
    }
    #[test]
    fn profile_fifo_is_rejected_without_waiting_for_a_writer() {
        let f = Fixture::new();
        use std::os::unix::ffi::OsStrExt;
        let name =
            std::ffi::CString::new(sidecar_path(&f.file).unwrap().as_os_str().as_bytes()).unwrap();
        // SAFETY: name is NUL terminated, mode is valid and this path is test-owned.
        assert_eq!(unsafe { libc::mkfifo(name.as_ptr(), 0o600) }, 0);
        assert!(CowPagePlan::try_load(&f.file).is_err());
    }
}
