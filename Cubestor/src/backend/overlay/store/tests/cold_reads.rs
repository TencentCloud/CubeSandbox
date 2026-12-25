// SPDX-License-Identifier: Apache-2.0

//! Concurrency tests at the SharedVolume boundary, using real overlay files.

use super::*;

// Pause *after* the backing store has supplied the bytes. This also
// lets tests race an old read against a new mapping without any sleeps.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum PauseAt {
    Read(u64),
    ReadOnce(u64),
    FailRead(u64),
    Sync,
}

struct PausedVolume {
    volume: Arc<dyn SharedVolume>,
    at: PauseAt,
    once: AtomicBool,
    punches: Arc<AtomicUsize>,
    entered: std::sync::mpsc::Sender<()>,
    resume: Mutex<std::sync::mpsc::Receiver<()>>,
}

impl PausedVolume {
    fn pause(&self, at: PauseAt) -> bool {
        if at == self.at && !self.once.swap(true, Ordering::Relaxed) {
            self.entered.send(()).unwrap();
            lock_unpoison(&self.resume)
                .recv_timeout(std::time::Duration::from_secs(10))
                .expect("release stalled shared I/O");
            return true;
        }
        false
    }
}

impl SharedVolume for PausedVolume {
    fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
        if self.pause(PauseAt::FailRead(offset)) {
            return Err(io::Error::from_raw_os_error(libc::EIO));
        }
        self.volume.read_at(offset, buf)?;
        if self.at == PauseAt::ReadOnce(offset) {
            assert!(self.pause(self.at), "re-read a window within one request");
        } else {
            self.pause(PauseAt::Read(offset));
        }
        Ok(())
    }

    fn write_at(&self, offset: u64, data: &[u8]) -> io::Result<()> {
        self.volume.write_at(offset, data)
    }

    fn get_size(&self) -> io::Result<u64> {
        self.volume.get_size()
    }

    fn sync_data(&self) -> io::Result<()> {
        self.pause(PauseAt::Sync);
        self.volume.sync_data()
    }

    fn can_punch_hole(&self) -> bool {
        self.volume.can_punch_hole()
    }

    fn zero_range(&self, offset: u64, len: u64) -> io::Result<()> {
        self.punches.fetch_add(1, Ordering::Relaxed);
        self.volume.zero_range(offset, len)
    }
}

fn cold_session(tmp: &TempDir) -> Arc<ExportSession> {
    cold_fixture(tmp, false, false)
}

fn cold_fixture(tmp: &TempDir, remap: bool, verify: bool) -> Arc<ExportSession> {
    let flags = if verify { CUBESTOR_G_F_DATA_VERIFY } else { 0 };
    let local = tmp.path().join("local");
    let shared = tmp.path().join("shared");
    fs::create_dir_all(&local).unwrap();
    fs::create_dir_all(&shared).unwrap();
    write_test_image(
        &shared.join("vol"),
        "vol",
        4096,
        8,
        8,
        &[1, 2, 0, 4, 0, 0, 0, 0],
        &[(1, 0x11), (2, 0x22), (4, 0x44)],
        &[],
        flags,
        false,
    );
    write_test_image(
        &local.join("vol"),
        "vol",
        4096,
        8,
        8,
        &[0, 0, 3, 0, 0, 0, 0, 0],
        &[(3, 0x33)],
        &[],
        flags,
        true,
    );
    if remap {
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .open(local.join("vol"))
            .unwrap();
        let fd = file.as_raw_fd();
        let mut info = read_header(fd).unwrap();
        info.local_incompat_features =
            crate::backend::overlay::format::CUBESTOR_L_INCOMPAT_BLOCK_REMAP;
        let mut raw = [0; CUBESTOR_HEADER_SIZE];
        local_header_store(&mut raw, &info);
        pwrite_full(fd, &raw, info.local_header_begin).unwrap();
    }
    open_fixture(&local, &shared, verify)
}

fn open_fixture(local: &Path, shared: &Path, verify: bool) -> Arc<ExportSession> {
    let state = Arc::new(
        CubestorState::new(
            local.to_string_lossy().into_owned(),
            shared.to_string_lossy().into_owned(),
            false,
            fs::File::open(local).unwrap().into(),
            Arc::new(crate::backend::overlay::shared::DirectoryShared::open(shared).unwrap()),
            false,
            1,
            2,
            true,
            0,
        )
        .unwrap(),
    );
    if verify {
        state.set_verify_policy(VerifyPolicy::Fence);
    }
    Arc::new(state.open_session("vol", false).unwrap())
}

fn while_stalled<T: Send>(
    session: &ExportSession,
    offset: u64,
    read: impl FnOnce() -> T + Send,
    concurrent: impl FnOnce() + Send,
) -> T {
    during_io(session, PauseAt::Read(offset), read, concurrent)
}

fn during_io<T: Send>(
    session: &ExportSession,
    at: PauseAt,
    io: impl FnOnce() -> T + Send,
    concurrent: impl FnOnce() + Send,
) -> T {
    observe_io(session, at, io, concurrent).0
}

fn observe_io<T: Send>(
    session: &ExportSession,
    at: PauseAt,
    io: impl FnOnce() -> T + Send,
    concurrent: impl FnOnce() + Send,
) -> (T, Arc<AtomicUsize>) {
    use std::sync::mpsc;
    use std::time::Duration;
    let punches = Arc::new(AtomicUsize::new(0));
    let (entered, wait) = mpsc::channel();
    let (release, resume) = mpsc::channel();
    {
        let mut img = write_unpoison(&session.img.inner);
        img.shared = Some(Arc::new(PausedVolume {
            volume: img.shared.take().unwrap(),
            at,
            once: AtomicBool::new(false),
            punches: Arc::clone(&punches),
            entered,
            resume: Mutex::new(resume),
        }));
    }
    std::thread::scope(|scope| {
        let slow = scope.spawn(io);
        wait.recv_timeout(Duration::from_secs(5))
            .expect("hit shared I/O");
        let unlocked = session.img.inner.try_write().is_ok();
        let (done, ready) = mpsc::channel();
        let sibling = scope.spawn(move || {
            concurrent();
            let _ = done.send(());
        });
        let finished = ready.recv_timeout(Duration::from_secs(3)).is_ok();
        release.send(()).unwrap();
        sibling.join().unwrap();
        let result = slow.join().unwrap();
        assert!(unlocked, "volume lock held across shared I/O at {at:?}");
        assert!(
            finished,
            "unrelated operation blocked on shared I/O at {at:?}"
        );
        (result, punches)
    })
}

#[test]
fn cold_data_does_not_block_another_copyup() {
    let tmp = TempDir::new("cold-data");
    let s = cold_session(&tmp);
    let data = read_unpoison(&s.img.inner).data_begin;
    while_stalled(
        &s,
        data,
        || {
            let mut buf = [0; 4096];
            s.pread(&mut buf, 0).unwrap();
            assert_eq!(buf, [0x11; 4096]);
        },
        || {
            let mut buf = [0; 4096];
            s.pread(&mut buf, 4096).unwrap();
            assert_eq!(buf, [0x22; 4096]);
            let img = read_unpoison(&s.img.inner);
            assert_eq!(img.local_map_get(1u64).unwrap(), CUBESTOR_FROM_SHARED | 2);
            assert!(img.delta_test(1u64).unwrap());
        },
    );
}

#[test]
fn cold_map_and_alloc_do_not_block_local_io() {
    for alloc in [false, true] {
        let tmp = TempDir::new("cold-meta");
        let s = cold_session(&tmp);
        let offset = {
            let img = read_unpoison(&s.img.inner);
            if alloc {
                img.alloc_bitmap_begin
            } else {
                img.chunk_meta_offset
            }
        };
        while_stalled(
            &s,
            offset,
            || {
                let mut buf = [0; 512];
                s.pread(&mut buf, 512).unwrap();
                assert_eq!(buf, [0x11; 512]);
            },
            || {
                s.pwrite(&[0x99; 4096], 8192).unwrap();
            },
        );
        let img = read_unpoison(&s.img.inner);
        assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_FROM_SHARED | 1);
    }
}

#[test]
fn cold_read_cannot_undo_a_device_write_or_zero() {
    for zero in [false, true] {
        let tmp = TempDir::new("cold-vs-device");
        let s = cold_session(&tmp);
        let data = read_unpoison(&s.img.inner).data_begin;
        let read = || {
            let mut buf = [0; 4096];
            s.pread(&mut buf, 0).unwrap();
            buf
        };
        let raced = while_stalled(&s, data, read, || {
            if zero {
                s.write_zeroes(4096, 0, false, false).unwrap();
            } else {
                s.pwrite(&[0xab; 4096], 0).unwrap();
            }
        });
        let expected = if zero { 0 } else { 0xab };
        assert_eq!(raced, [expected; 4096]);
        assert_eq!(read(), raced);
        let img = read_unpoison(&s.img.inner);
        assert_eq!(img.local_map_get(0u64).unwrap(), 1);
        assert!(img.delta_test(0u64).unwrap());
    }
}

#[test]
fn cold_read_rechecks_after_a_complete_fallback_cycle() {
    for map in [false, true] {
        let tmp = TempDir::new("cold-fallback");
        let s = cold_session(&tmp);
        // A data read races an in-place shared overwrite. A map read
        // races publication of a brand new block in the same window.
        let page = if map { 5 } else { 0 };
        let offset = {
            let img = read_unpoison(&s.img.inner);
            if map {
                img.chunk_meta_offset
            } else {
                img.data_begin
            }
        };
        let read = || {
            let mut buf = [0; 4096];
            s.pread(&mut buf, page * 4096).unwrap();
            buf
        };
        let raced = while_stalled(&s, offset, read, || {
            s.state.local_available.store(0, Ordering::Relaxed);
            s.pwrite(&[0xb1; 4096], page * 4096).unwrap();
            assert!(read_unpoison(&s.img.inner).shared_fallback);
            s.state.local_available.store(u64::MAX, Ordering::Relaxed);
            s.pwrite(&[0xbb; 4096], 8192).unwrap();
            let img = read_unpoison(&s.img.inner);
            assert!(!img.shared_fallback);
            assert_eq!(img.local_map_get(page).unwrap(), CUBESTOR_ABSENT);
        });
        assert_eq!(raced, [0xb1; 4096]);
        assert_eq!(read(), raced);
        s.flush().unwrap();
        let state = Arc::clone(&s.state);
        drop(s);
        let reopened = state.open_session("vol", false).unwrap();
        let mut bytes = [0; 4096];
        reopened.pread(&mut bytes, page * 4096).unwrap();
        assert_eq!(bytes, raced);
    }
}

#[test]
fn cold_partial_write_only_waits_for_its_own_page() {
    let tmp = TempDir::new("cold-rmw");
    let s = cold_session(&tmp);
    let data = read_unpoison(&s.img.inner).data_begin;
    while_stalled(
        &s,
        data,
        || {
            s.pwrite(&[0xf1; 512], 512).unwrap();
        },
        || {
            let mut other = [0; 4096];
            s.pread(&mut other, 4096).unwrap();
            assert_eq!(other, [0x22; 4096]);
        },
    );
    let mut buf = [0; 4096];
    s.pread(&mut buf, 0).unwrap();
    assert_eq!(buf[..512], [0x11; 512]);
    assert_eq!(buf[512..1024], [0xf1; 512]);
    assert!(buf[1024..].iter().all(|&b| b == 0x11));
}

#[test]
fn verified_read_rejects_stale_crc_without_fencing_a_valid_replacement() {
    for (remap, data) in [(false, false), (true, false), (false, true), (true, true)] {
        let tmp = TempDir::new("cold-crc");
        let s = cold_fixture(&tmp, remap, true);
        let offset = {
            let img = read_unpoison(&s.img.inner);
            assert!(img.shared_data_verify);
            assert_eq!(img.block_remap, remap);
            if data {
                img.data_begin
            } else {
                chunk_crc_begin(img.chunk_meta_offset, img.chunk_blocks, img.block_size)
            }
        };
        let read = || {
            let mut data = [0; 4096];
            s.pread(&mut data, 0).unwrap();
            data
        };
        let got = while_stalled(&s, offset, read, || {
            s.state.local_available.store(0, Ordering::Relaxed);
            s.pwrite(&[0xfe; 4096], 0).unwrap();
            s.state.local_available.store(u64::MAX, Ordering::Relaxed);
            s.pwrite(&[0x77; 4096], 8192).unwrap();
        });
        assert!(got.iter().all(|b| *b == 0xfe));
        assert_eq!(read(), got);
        let img = read_unpoison(&s.img.inner);
        assert!(!img.verify_fenced.load(Ordering::Acquire));
        assert_ne!(img.local_map_get(0u64).unwrap() & CUBESTOR_FROM_SHARED, 0);
    }
}

#[test]
fn corrupt_shared_read_is_fenced_before_copyup() {
    for cache in [0, DEFAULT_SHARED_META_CACHE_BYTES] {
        let tmp = TempDir::new("cold-corrupt");
        let s = cold_fixture(&tmp, true, true);
        s.state.set_shared_meta_cache_bytes(cache);
        poke_mapped_block(&tmp.path().join("shared/vol"), 0, 0xb5);
        let mut data = [0; 4096];
        let err = s.pread(&mut data, 0).unwrap_err();
        assert_eq!(err.errno, libc::EIO);
        let img = read_unpoison(&s.img.inner);
        assert!(img.verify_fenced.load(Ordering::Acquire));
        assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_ABSENT);
        assert!(!img.delta_test(0u64).unwrap());
    }
}

#[test]
fn write_and_discard_map_faults_do_not_stall_local_writes() {
    for zero in [false, true] {
        let tmp = TempDir::new("cold-write-target");
        let s = cold_session(&tmp);
        s.state.set_shared_meta_cache_bytes(0);
        let map = read_unpoison(&s.img.inner).chunk_meta_offset;
        while_stalled(
            &s,
            map,
            || {
                if zero {
                    s.write_zeroes(4096, 0, false, false).unwrap();
                } else {
                    s.pwrite(&[0xa7; 4096], 0).unwrap();
                }
            },
            || s.pwrite(&[0x99; 4096], 8192).unwrap(),
        );
        let mut buf = [0; 4096];
        s.pread(&mut buf, 0).unwrap();
        assert_eq!(buf, [if zero { 0 } else { 0xa7 }; 4096]);
        s.pread(&mut buf, 8192).unwrap();
        assert_eq!(buf, [0x99; 4096]);
    }
}

#[test]
fn cold_read_during_fallback_protects_only_the_requested_page() {
    let tmp = TempDir::new("cold-in-fallback");
    let s = cold_fixture(&tmp, true, true);
    s.state.local_available.store(0, Ordering::Relaxed);
    s.pwrite(&[0x99; 4096], 8192).unwrap();
    let data = {
        let img = read_unpoison(&s.img.inner);
        assert!(img.shared_fallback);
        img.data_begin
    };
    while_stalled(
        &s,
        data,
        || {
            let mut buf = [0; 4096];
            s.pread(&mut buf, 0).unwrap();
            assert_eq!(buf, [0x11; 4096]);
        },
        || s.pwrite(&[0xab; 4096], 4096).unwrap(),
    );
    let mut buf = [0; 4096];
    s.pread(&mut buf, 4096).unwrap();
    assert_eq!(buf, [0xab; 4096]);
    assert_eq!(
        read_unpoison(&s.img.inner).local_map_get(0u64).unwrap(),
        CUBESTOR_ABSENT
    );
}

// Sparse image with more than one 4 KiB page in the allocation bitmap.
// V0 is a hole, V1 needs bit 0 on the *second* bitmap page.
fn sparse_session(tmp: &TempDir) -> Arc<ExportSession> {
    let local = tmp.path().join("local");
    let shared = tmp.path().join("shared");
    fs::create_dir_all(&local).unwrap();
    fs::create_dir_all(&shared).unwrap();
    let n = 4096 * 8 + 1;
    let mut map = vec![0; n as usize];
    map[1] = n;
    map[1024] = 4;
    write_test_image(
        &shared.join("vol"),
        "vol",
        4096,
        n,
        n,
        &map,
        &[(n, 0x11), (4, 0x44)],
        &[],
        0,
        false,
    );
    map.fill(0);
    write_test_image(
        &local.join("vol"),
        "vol",
        4096,
        n,
        n,
        &map,
        &[],
        &[],
        0,
        true,
    );
    open_fixture(&local, &shared, false)
}

#[test]
fn allocation_fault_releases_partial_batch_and_rechecks_bitmap() {
    let tmp = TempDir::new("cold-alloc-batch");
    let s = sparse_session(&tmp);
    let second_bitmap = read_unpoison(&s.img.inner).alloc_bitmap_begin + 4096;
    while_stalled(
        &s,
        second_bitmap,
        || {
            s.pwrite(&[0x66; 8192], 0).unwrap();
        },
        || {
            {
                let img = read_unpoison(&s.img.inner);
                assert_eq!(img.alloc_loaded, 1);
                assert!(!img.defer_alloc_mirror);
                assert!(img.deferred_alloc_range.is_none());
                assert_eq!(img.alloc[0] & 1, 0, "unpublished first claim leaked");
                assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_ABSENT);
            }
            s.pwrite(&[0x88; 4096], 8192).unwrap();
        },
    );
    s.flush().unwrap();
    let img = read_unpoison(&s.img.inner);
    assert_eq!(img.alloc_loaded, 2);
    assert_eq!(img.local_map_get(2u64).unwrap(), 1);
    assert_eq!(img.local_map_get(0u64).unwrap(), 2);
    assert_eq!(img.local_map_get(1u64).unwrap(), 4096 * 8 + 1);
    assert_eq!(img.alloc[0] & 0b1011, 0b1011);
    drop(img);
    let mut all = [0; 3 * 4096];
    s.pread(&mut all, 0).unwrap();
    assert!(all[..8192].iter().all(|&x| x == 0x66));
    assert!(all[8192..].iter().all(|&x| x == 0x88));
}

#[test]
fn different_shared_map_windows_load_concurrently() {
    let tmp = TempDir::new("cold-windows");
    let s = sparse_session(&tmp);
    s.state.set_shared_meta_cache_bytes(4096);
    let offset = read_unpoison(&s.img.inner).chunk_meta_offset;
    while_stalled(
        &s,
        offset,
        || {
            let mut buf = [0; 4096];
            s.pread(&mut buf, 4096).unwrap();
            assert_eq!(buf, [0x11; 4096]);
        },
        || {
            let mut buf = [0; 4096];
            s.pread(&mut buf, 1024 * 4096).unwrap();
            assert_eq!(buf, [0x44; 4096]);
        },
    );
    assert!(s.state.shared_meta_cache_used_bytes() <= 4096);
}

#[test]
fn allocation_fault_discards_bitmap_after_fallback_allocates_a_new_slot() {
    let tmp = TempDir::new("cold-alloc-epoch");
    let s = cold_session(&tmp);
    let offset = read_unpoison(&s.img.inner).alloc_bitmap_begin;
    while_stalled(
        &s,
        offset,
        || {
            let mut buf = [0; 4096];
            s.pread(&mut buf, 0).unwrap();
            assert_eq!(buf, [0x11; 4096]);
        },
        || {
            s.state.local_available.store(0, Ordering::Relaxed);
            s.pwrite(&[0xcc; 4096], 5 * 4096).unwrap();
            s.state.local_available.store(u64::MAX, Ordering::Relaxed);
            s.pwrite(&[0x88; 4096], 2 * 4096).unwrap();
        },
    );
    s.pwrite(&[0x5a; 4096], 6 * 4096).unwrap();
    let mut got = [0; 8192];
    s.pread(&mut got, 5 * 4096).unwrap();
    assert!(got[..4096].iter().all(|&x| x == 0xcc));
    assert!(got[4096..].iter().all(|&x| x == 0x5a));
    let img = read_unpoison(&s.img.inner);
    assert_ne!(
        img.shared_map_get(5u64).unwrap(),
        img.local_map_get(6u64).unwrap()
    );
}

#[test]
fn verified_local_read_cannot_observe_a_half_committed_overwrite() {
    let tmp = TempDir::new("verified-overwrite");
    let s = cold_fixture(&tmp, false, true);
    let ro = s.state.open_session("vol", true).unwrap();
    let page = 2;
    let off = page as u64 * 4096;
    {
        let _read = ro.lock_read_pages(off, 4096, VerifyPolicy::Fence);
        assert!(ro.img.page_locks[page].try_write().is_err());
        assert!(ro.img.page_locks[page + 1].try_write().is_ok());
    }
    let start = std::sync::Barrier::new(2);
    std::thread::scope(|scope| {
        scope.spawn(|| {
            start.wait();
            for val in 1..=128 {
                s.pwrite(&[val; 4096], off).unwrap();
            }
        });
        start.wait();
        for _ in 0..128 {
            let mut data = [0; 4096];
            ro.pread(&mut data, off).unwrap();
            assert!(data.iter().all(|&v| v == data[0]));
        }
    });
    assert!(!read_unpoison(&s.img.inner)
        .verify_fenced
        .load(Ordering::Acquire));
}

#[test]
fn cold_extent_query_does_not_block_local_write() {
    let tmp = TempDir::new("cold-extents");
    let s = cold_session(&tmp);
    let map = read_unpoison(&s.img.inner).chunk_meta_offset;
    while_stalled(
        &s,
        map,
        || {
            let mut out = Vec::new();
            s.collect_extents(5 * 4096, 0, false, &mut out).unwrap();
            assert_eq!(out, vec![(4 * 4096, 0), (4096, EXTENT_HOLE | EXTENT_ZERO)]);
        },
        || s.pwrite(&[0x66; 4096], 8192).unwrap(),
    );
}

#[test]
fn shared_flush_preserves_dirty_state_for_a_concurrent_write() {
    let tmp = TempDir::new("cold-flush");
    let s = cold_session(&tmp);
    s.state.local_available.store(0, Ordering::Relaxed);
    s.pwrite(&[0x66; 4096], 0).unwrap();
    during_io(
        &s,
        PauseAt::Sync,
        || s.flush().unwrap(),
        || {
            s.pwrite(&[0x77; 4096], 4096).unwrap();
        },
    );
    assert!(read_unpoison(&s.img.inner).shared_data_dirty);
    s.flush().unwrap();
    assert!(!read_unpoison(&s.img.inner).shared_data_dirty);
}

#[test]
fn failed_cold_io_does_not_publish_a_mapping_or_fence_the_retry() {
    for stage in ["map", "data", "crc", "alloc"] {
        let tmp = TempDir::new("cold-read-failure");
        let s = cold_fixture(&tmp, false, true);
        let offset = {
            let img = read_unpoison(&s.img.inner);
            match stage {
                "map" => img.chunk_meta_offset,
                "data" => img.data_begin,
                "crc" => chunk_crc_begin(img.chunk_meta_offset, img.chunk_blocks, img.block_size),
                "alloc" => img.alloc_bitmap_begin,
                _ => unreachable!(),
            }
        };
        let err = during_io(
            &s,
            PauseAt::FailRead(offset),
            || s.pread(&mut [0; 4096], 0).unwrap_err(),
            || s.pwrite(&[0xb3; 4096], 8192).unwrap(),
        );
        assert_eq!(err.errno, libc::EIO);
        {
            let img = read_unpoison(&s.img.inner);
            assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_ABSENT);
            assert!(!img.delta_test(0u64).unwrap());
            assert!(!img.verify_fenced.load(Ordering::Acquire));
        }
        let mut buf = [0; 4096];
        s.pread(&mut buf, 0).unwrap();
        assert_eq!(buf, [0x11; 4096]);
        let img = read_unpoison(&s.img.inner);
        assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_FROM_SHARED | 1);
    }
}

#[test]
fn failed_allocation_mirror_unwinds_claims_before_bitmap_retry() {
    let tmp = TempDir::new("cold-mirror-retry");
    let s = sparse_session(&tmp);
    // Page 0 needs a fresh block, page 1 will fault on the second bitmap
    // page. Leave metadata reads available but force the batch flush to fail.
    let real_fd = {
        let mut img = write_unpoison(&s.img.inner);
        img.ensure_alloc_blk(0, 1).unwrap();
        let read_only = fs::File::open(tmp.path().join("local/vol")).unwrap();
        img.meta = None;
        std::mem::replace(&mut img.local_fd, Arc::new(read_only.into()))
    };
    let err = s.pwrite(&[0x81; 8192], 0).unwrap_err();
    assert_eq!(err.errno, libc::EBADF);
    assert!(err.message.contains("write metadata"), "{err}");
    {
        let mut img = write_unpoison(&s.img.inner);
        img.local_fd = real_fd;
        img.attach_local_meta().unwrap();
        assert!(!img.defer_alloc_mirror);
        assert!(img.deferred_alloc_range.is_none());
        assert_eq!(img.alloc_loaded, 1);
        assert_eq!(img.alloc[0] & 1, 0);
        assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_ABSENT);
    }
    s.pwrite(&[0x81; 8192], 0).unwrap();
    let mut data = [0; 8192];
    s.pread(&mut data, 0).unwrap();
    assert_eq!(data, [0x81; 8192]);
}

#[test]
fn failed_second_bitmap_read_rolls_back_the_whole_batch() {
    let tmp = TempDir::new("cold-claim-failure");
    let s = sparse_session(&tmp);
    let second = read_unpoison(&s.img.inner).alloc_bitmap_begin + 4096;
    let err = during_io(
        &s,
        PauseAt::FailRead(second),
        || s.pwrite(&[0x71; 8192], 0).unwrap_err(),
        || s.flush().unwrap(),
    );
    assert_eq!(err.errno, libc::EIO);
    {
        let img = read_unpoison(&s.img.inner);
        assert_eq!(img.alloc_loaded, 1);
        assert_eq!(img.alloc[0] & 1, 0);
        assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_ABSENT);
        assert_eq!(img.local_map_get(1u64).unwrap(), CUBESTOR_ABSENT);
    }
    s.pwrite(&[0x71; 8192], 0).unwrap();
    let mut data = [0; 8192];
    s.pread(&mut data, 0).unwrap();
    assert!(data.iter().all(|&x| x == 0x71));
    let img = read_unpoison(&s.img.inner);
    assert_eq!(img.alloc_loaded, 2);
    assert_eq!(img.local_map_get(0u64).unwrap(), 1);
}

#[test]
fn later_io_error_cannot_hide_an_earlier_fatal_checksum_mismatch() {
    let tmp = TempDir::new("cold-crc-first-error");
    let s = cold_fixture(&tmp, true, true);
    s.state.set_shared_meta_cache_bytes(0);
    poke_mapped_block(&tmp.path().join("shared/vol"), 0, 0xb5);
    let (entered, observed) = std::sync::mpsc::channel();
    let (release, resume) = std::sync::mpsc::channel();
    release.send(()).unwrap();
    {
        let mut img = write_unpoison(&s.img.inner);
        let second_crc =
            chunk_crc_begin(img.chunk_meta_offset, img.chunk_blocks, img.block_size) + 4;
        img.shared = Some(Arc::new(PausedVolume {
            volume: img.shared.take().unwrap(),
            at: PauseAt::FailRead(second_crc),
            once: AtomicBool::new(false),
            punches: Arc::new(AtomicUsize::new(0)),
            entered,
            resume: Mutex::new(resume),
        }));
    }
    let err = s.pread(&mut [0; 8192], 0).unwrap_err();
    assert_eq!(err.errno, libc::EIO);
    let img = read_unpoison(&s.img.inner);
    assert!(
        img.verify_fenced.load(Ordering::Acquire),
        "first CRC mismatch was lost"
    );
    assert!(
        observed.try_recv().is_err(),
        "read past a fatal CRC mismatch"
    );
    assert_eq!(img.local_map_get(0u64).unwrap(), CUBESTOR_ABSENT);
}

#[test]
fn fallback_discard_avoids_punching_through_a_buffered_shared_read() {
    for verify in [false, true] {
        let tmp = TempDir::new("cold-discard");
        let s = cold_fixture(&tmp, false, verify);
        let off = read_unpoison(&s.img.inner).data_begin;
        let read = || {
            let mut bytes = [1; 4096];
            s.pread(&mut bytes, 0).unwrap();
            bytes
        };
        let (bytes, punches) = observe_io(&s, PauseAt::Read(off), read, || {
            // The read started before FALLBACK and still owns a shared
            // snapshot. Waiting for the old request here would deadlock.
            s.state.local_available.store(0, Ordering::Relaxed);
            s.write_zeroes(4096, 0, false, false).unwrap();
        });
        assert_eq!(punches.load(Ordering::Relaxed), 0);
        assert_eq!(bytes, [0; 4096]);
        assert_eq!(read(), bytes);

        // Once the read is gone, ordinary sparse discards are still used.
        s.pwrite(&[0x24; 4096], 0).unwrap();
        s.write_zeroes(4096, 0, false, false).unwrap();
        assert_eq!(punches.load(Ordering::Relaxed), 1);
        assert_eq!(read(), bytes);
    }
}

#[test]
fn zero_batch_bitmap_failure_keeps_verified_local_data() {
    for no_hole in [false, true] {
        let tmp = TempDir::new("zero-bitmap-fault");
        let s = cold_fixture(&tmp, false, true);
        // Page 2 is local. Page 3 needs its shared allocation bitmap.
        let bitmap = {
            let mut img = write_unpoison(&s.img.inner);
            img.enter_shared_fallback().unwrap();
            img.exit_shared_fallback().unwrap();
            assert_eq!(img.alloc_loaded, 0);
            img.alloc_bitmap_begin
        };
        let err = during_io(
            &s,
            PauseAt::FailRead(bitmap),
            || s.write_zeroes(8192, 8192, false, no_hole).unwrap_err(),
            || s.flush().unwrap(),
        );
        assert_eq!(err.errno, libc::EIO);
        let mut bytes = [0; 4096];
        s.pread(&mut bytes, 8192).unwrap();
        assert_eq!(bytes, [0x33; 4096]);
        {
            let img = read_unpoison(&s.img.inner);
            assert!(!img.verify_fenced.load(Ordering::Acquire));
            assert!(!img.delta_test(2u64).unwrap());
            assert_eq!(img.local_map_get(3u64).unwrap(), CUBESTOR_ABSENT);
        }
        s.write_zeroes(8192, 8192, false, no_hole).unwrap();
        let mut both = [1; 8192];
        s.pread(&mut both, 8192).unwrap();
        assert_eq!(both, [0; 8192]);
    }
}

#[test]
fn fallback_discard_keeps_sparse_holes_during_sync_and_unrelated_reads() {
    for sync in [true, false] {
        let tmp = TempDir::new("sparse-fallback");
        let s = cold_fixture(&tmp, false, true);
        s.state.local_available.store(0, Ordering::Relaxed);
        s.pwrite(&[0x91; 4096], 0).unwrap();
        let at = if sync {
            PauseAt::Sync
        } else {
            PauseAt::Read(read_unpoison(&s.img.inner).data_begin)
        };
        let (_, punches) = observe_io(
            &s,
            at,
            || {
                if sync {
                    s.flush().unwrap();
                } else {
                    let mut buf = [0; 4096];
                    s.pread(&mut buf, 0).unwrap();
                    assert_eq!(buf, [0x91; 4096]);
                }
            },
            || s.write_zeroes(4096, 4096, false, false).unwrap(),
        );
        assert_eq!(punches.load(Ordering::Relaxed), 1, "{at:?}");
        let mut bytes = [1; 4096];
        s.pread(&mut bytes, 4096).unwrap();
        assert_eq!(bytes, [0; 4096]);
    }
}

#[test]
fn fallback_read_reuses_crc_window_across_unrelated_write() {
    for during_fill in [false, true] {
        let tmp = TempDir::new("fallback-window");
        let s = cold_fixture(&tmp, false, true);
        s.state.local_available.store(0, Ordering::Relaxed);
        let (data, crc, key, volume) = {
            let mut img = write_unpoison(&s.img.inner);
            img.enter_shared_fallback().unwrap();
            (
                img.data_begin,
                chunk_crc_begin(img.chunk_meta_offset, img.chunk_blocks, img.block_size),
                img.meta_word(0, 0, META_KIND_SHARED_CRC).0,
                img.shared.clone(),
            )
        };
        // Both reads need the same CRC window. Another stripe updates
        // its own CRC just before or during the window read.
        let at = if during_fill {
            PauseAt::ReadOnce(crc)
        } else {
            PauseAt::Read(data)
        };
        let mut bytes = [0; 8192];
        during_io(
            &s,
            at,
            || s.pread(&mut bytes, 0).unwrap(),
            || s.pwrite(&[0x57; 4096], 3 * 4096).unwrap(),
        );
        assert_eq!(bytes[..4096], [0x11; 4096]);
        assert_eq!(bytes[4096..], [0x22; 4096]);
        assert_eq!(s.state.shared_meta_cache.has_page(key), !during_fill);
        // The next request must fetch the new CRC after a racing fill.
        write_unpoison(&s.img.inner).shared = volume;
        s.pread(&mut bytes[..4096], 3 * 4096).unwrap();
        assert_eq!(bytes[..4096], [0x57; 4096]);
    }
}

#[test]
fn cached_extent_does_not_wait_for_a_fallback_stripe() {
    let tmp = TempDir::new("warm-extent");
    let s = cold_session(&tmp);
    write_unpoison(&s.img.inner)
        .enter_shared_fallback()
        .unwrap();
    let query = || {
        let mut out = Vec::new();
        s.collect_extents(5 * 4096, 0, false, &mut out).unwrap();
        assert_eq!(out, vec![(4 * 4096, 0), (4096, EXTENT_HOLE | EXTENT_ZERO)]);
    };
    query();
    std::thread::scope(|scope| {
        let held = lock_page(&s.img.page_locks, 0);
        let (sent, done) = std::sync::mpsc::channel();
        scope.spawn(move || {
            query();
            let _ = sent.send(());
        });
        let r = done.recv_timeout(std::time::Duration::from_secs(3));
        drop(held);
        r.expect("warm extent lookup should use the cached map under inner");
    });
}

#[test]
fn zero_commit_keeps_local_crc_if_bitmap_is_evicted_during_io() {
    let tmp = TempDir::new("zero-commit-reload");
    let s = cold_fixture(&tmp, false, true);
    // Simulate a complete FALLBACK cycle between the physical zero
    // and metadata publication. The second page is still on SHARE.
    let bitmap = {
        let mut img = write_unpoison(&s.img.inner);
        img.ensure_alloc_blk(0, 4).unwrap();
        pwrite_block(
            img.local_fd.as_raw_fd(),
            img.data_begin,
            3,
            4096,
            &[0; 4096],
        )
        .unwrap();
        img.enter_shared_fallback().unwrap();
        img.exit_shared_fallback().unwrap();
        assert_eq!(img.alloc_loaded, 0);
        img.alloc_bitmap_begin
    };
    let err = during_io(
        &s,
        PauseAt::FailRead(bitmap),
        || {
            s.commit_zeroed_owned_blocks(&[(3, 4, true), (2, 3, false)], true)
                .unwrap_err()
        },
        || s.flush().unwrap(),
    );
    assert_eq!(err.errno, libc::EIO);
    let mut bytes = [1; 8192];
    s.pread(&mut bytes, 8192).unwrap();
    assert_eq!(bytes[..4096], [0; 4096]);
    assert_eq!(bytes[4096..], [0x44; 4096]);
    let img = read_unpoison(&s.img.inner);
    assert!(img.delta_test(2u64).unwrap());
    assert!(!img.verify_fenced.load(Ordering::Acquire));
}
