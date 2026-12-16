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

//! Backend & Session trait conformance suite.
//!
//! Runs the exact same contract tests across every `Backend` variant (`overlay` with
//! and without `follow`, and `local`) so any future backend
//! plugin can be plugged into `run_conformance_suite` directly.

use std::fs;
use std::os::fd::AsRawFd;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::Arc;

use cubestor::backend::local::{self, LocalBackend};
use cubestor::backend::overlay::format::{CubestorInfo, CUBESTOR_HEADER_SIZE};
use cubestor::backend::overlay::{LocalCacheOptions, LocalCachePolicy, OverlayBackend};
use cubestor::core::{Backend, Extent, IoFlags};
use cubestor::io_util::{fsync_fd, lock_file_try, open_path, pwrite_full, read_header};

static SEQ: AtomicU32 = AtomicU32::new(1);

struct TempDir(PathBuf);

impl TempDir {
    fn new(tag: &str) -> Self {
        let id = SEQ.fetch_add(1, Ordering::Relaxed);
        let p = std::env::temp_dir().join(format!(
            "tmp-cubestor-conf-{}-{tag}-{id}",
            std::process::id()
        ));
        fs::create_dir(&p).unwrap();
        Self(p)
    }
}

impl Drop for TempDir {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

fn create_empty_overlay_vol(dir: &std::path::Path, name: &str, size: u64) {
    let mut info = CubestorInfo::new_empty(size, name, "").unwrap();
    info.block_count = info.nentries;
    let mut hdr = [0u8; CUBESTOR_HEADER_SIZE];
    info.store(&mut hdr);
    let path = dir.join(name);
    let fd = open_path(
        &path,
        libc::O_CREAT | libc::O_EXCL | libc::O_RDWR | libc::O_CLOEXEC,
        0o644,
    )
    .unwrap();
    let end = info.data_begin + (info.block_count as u64) * 4096;
    unsafe {
        assert_eq!(libc::ftruncate(fd.as_raw_fd(), end as libc::off_t), 0);
    }
    pwrite_full(fd.as_raw_fd(), &hdr, 0).unwrap();
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    info.store_local(&mut local);
    pwrite_full(fd.as_raw_fd(), &local, info.local_header_begin).unwrap();
    fsync_fd(fd.as_raw_fd()).unwrap();
}

fn run_conformance_suite(
    label: &str,
    backend: Arc<dyn Backend>,
    export_name: &str,
    locked_file_path: &std::path::Path,
    expect_size: u64,
) {
    let exports = backend.list_exports().expect("list_exports");
    assert!(
        exports.iter().any(|e| e == export_name),
        "[{label}] export {export_name} missing from {exports:?}"
    );

    // 1. Open writable session & verify exclusive flock is held on underlying file
    let s1 = backend.open(export_name, false).expect("open rw s1");
    let info = s1.info();
    assert_eq!(info.virtual_size, expect_size, "[{label}] size");
    assert!(info.writable && info.can_flush && info.can_zero && info.can_extents);

    {
        let probe = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(locked_file_path)
            .unwrap();
        let got_lock = lock_file_try(probe.as_raw_fd()).unwrap();
        assert!(
            !got_lock,
            "[{label}] expected flock(LOCK_EX) held while session open"
        );
    }

    // 2. Multi-session reuse shares the open volume without deadlocking on flock
    let s2 = backend.open(export_name, false).expect("open rw s2");
    assert_eq!(s2.info().virtual_size, expect_size);

    // 3. Aligned write, sub-page write, cross-page write, FUA write
    let page_a = vec![0xA3u8; 4096];
    s1.pwrite(&page_a, 0, IoFlags::default())
        .expect("aligned pwrite");

    let sub = vec![0x5Cu8; 700];
    s1.pwrite(&sub, 4096 + 500, IoFlags(IoFlags::FUA))
        .expect("sub-page FUA pwrite");

    let cross: Vec<u8> = (0..6000).map(|i| ((i * 7 + 3) & 0xff) as u8).collect();
    s2.pwrite(&cross, 12288 + 2048, IoFlags::default())
        .expect("cross-page pwrite");

    // Read back through second session immediately
    let mut rbuf = vec![0u8; 4096];
    s2.pread(&mut rbuf, 0, IoFlags::default()).unwrap();
    assert_eq!(rbuf, page_a, "[{label}] aligned readback");

    s1.pread(&mut rbuf, 4096, IoFlags::default()).unwrap();
    assert!(rbuf[..500].iter().all(|&b| b == 0));
    assert_eq!(&rbuf[500..1200], &sub[..]);
    assert!(rbuf[1200..].iter().all(|&b| b == 0));

    let mut cbuf = vec![0u8; 6000];
    s1.pread(&mut cbuf, 12288 + 2048, IoFlags::default())
        .unwrap();
    assert_eq!(cbuf, cross, "[{label}] cross-page readback");

    // 4. Write zeroes (including NO_HOLE and aligned FAST_ZERO)
    s1.write_zeroes(0, 4096, IoFlags::default())
        .expect("zero page 0");
    s2.pread(&mut rbuf, 0, IoFlags::default()).unwrap();
    assert!(
        rbuf.iter().all(|&b| b == 0),
        "[{label}] zeroed page must read zero"
    );

    s1.pwrite(&vec![0xEEu8; 8192], 24576, IoFlags::default())
        .unwrap();
    s1.write_zeroes(24576, 4096, IoFlags(IoFlags::NO_HOLE))
        .expect("write_zeroes NO_HOLE");
    s1.write_zeroes(28672, 4096, IoFlags(IoFlags::FAST_ZERO))
        .expect("aligned FAST_ZERO");
    let mut zbuf = vec![0u8; 8192];
    s2.pread(&mut zbuf, 24576, IoFlags::default()).unwrap();
    assert!(
        zbuf.iter().all(|&b| b == 0),
        "[{label}] zeroed pages must read zero"
    );

    // 5. Extents enumeration covers requested length completely
    let mut exts: Vec<Extent> = Vec::new();
    s1.extents(0, expect_size as u32, IoFlags::default(), &mut exts)
        .expect("extents full");
    let sum_len: u64 = exts.iter().map(|e| e.length as u64).sum();
    assert_eq!(
        sum_len, expect_size,
        "[{label}] extents sum must equal requested range"
    );

    let mut exts_one: Vec<Extent> = Vec::new();
    s1.extents(
        0,
        expect_size as u32,
        IoFlags(IoFlags::REQ_ONE),
        &mut exts_one,
    )
    .expect("extents REQ_ONE");
    assert!(!exts_one.is_empty());

    // 6. Out-of-bounds read/write rejected cleanly
    assert!(s1
        .pread(&mut rbuf, expect_size - 2048, IoFlags::default())
        .is_err());
    assert!(s1
        .pwrite(&rbuf, expect_size - 2048, IoFlags::default())
        .is_err());

    s1.flush().expect("explicit flush");
    drop(s1);
    drop(s2);

    // 7. After last session closes, flock is released and data persists across reopen
    {
        let probe = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(locked_file_path)
            .unwrap();
        let got_lock = lock_file_try(probe.as_raw_fd()).unwrap();
        assert!(
            got_lock,
            "[{label}] expected flock released after last session drop"
        );
    }

    // 8. Reopen with force_readonly=true rejects mutations while preserving written bytes
    let s_ro = backend
        .open(export_name, true)
        .expect("open force_readonly");
    assert!(!s_ro.info().writable);
    assert!(s_ro.pwrite(&[1, 2, 3, 4], 0, IoFlags::default()).is_err());
    assert!(s_ro.write_zeroes(0, 4096, IoFlags::default()).is_err());
    s_ro.pread(&mut cbuf, 12288 + 2048, IoFlags::default())
        .unwrap();
    assert_eq!(
        cbuf, cross,
        "[{label}] persisted cross-page bytes after reopen"
    );
    drop(s_ro);

    backend.shutdown();
}

#[test]
fn conformance_overlay_with_and_without_follow() {
    for follow in [true, false] {
        let td = TempDir::new(if follow {
            "ovl-follow"
        } else {
            "ovl-no-follow"
        });
        let local = td.0.join("local");
        let shared = td.0.join("shared");
        fs::create_dir_all(&local).unwrap();
        fs::create_dir_all(&shared).unwrap();
        let size = 64 * 1024;
        create_empty_overlay_vol(&shared, "vol1", size);
        create_empty_overlay_vol(&local, "vol1", size);
        let backend = Arc::new(OverlayBackend::open(&local, &shared, follow).unwrap());
        let locked_local = local.join("vol1");
        run_conformance_suite(
            if follow {
                "overlay-follow"
            } else {
                "overlay-no-follow"
            },
            backend,
            "vol1",
            &locked_local,
            size,
        );
    }
}

#[test]
fn conformance_local() {
    let size = 64 * 1024;
    let td = TempDir::new("local");
    local::create(&td.0, "disk.raw", size, 0, 4096).unwrap();
    let backend = Arc::new(LocalBackend::open(&td.0, true).unwrap());
    run_conformance_suite("local", backend, "disk.raw", &td.0.join("disk.raw"), size);
}

#[test]
fn conformance_local_cache_writebehind_override() {
    // Exercise FUA, partial writes, zeroes and last-close under a volume
    // override while the backend default remains writeback.
    let td = TempDir::new("writebehind");
    let size = 64 * 1024;
    let cache = LocalCacheOptions {
        policy: Some(LocalCachePolicy::WriteBehind as u32),
        writebehind_threshold: Some(4096),
    };
    local::create_with_cache(&td.0, "vol", size, 0, 4096, true, cache).unwrap();
    let path = td.0.join("vol");
    let assert_override = || {
        let file = fs::File::open(&path).unwrap();
        let info = read_header(file.as_raw_fd()).unwrap();
        assert_eq!(
            info.local_cache_policy,
            LocalCachePolicy::WriteBehind as u32
        );
        assert_eq!(info.local_cache_writebehind_threshold, 4096);
    };
    assert_override();
    let backend = Arc::new(LocalBackend::open(&td.0, false).unwrap());
    run_conformance_suite("local-writebehind", backend, "vol", &path, size);
    assert_override();
}
