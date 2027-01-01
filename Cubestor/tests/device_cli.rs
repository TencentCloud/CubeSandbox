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

use std::fs;
use std::io::{Read, Seek, SeekFrom, Write};
use std::net::TcpListener;
use std::os::fd::AsRawFd;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::Arc;
use std::thread;
use std::time::{Duration, Instant};

use cubestor::backend::local::{self, LocalBackend};
use cubestor::frontend::nvme::{nqn_for_export, NvmeConfig, NvmeServer};

#[test]
#[ignore = "requires root and kernel /dev/nvme-fabrics"]
fn nvme_attach_lists_and_detaches_the_namespace() {
    let root = PathBuf::from(format!("/tmp/cubestor-nvme-cli-{}", std::process::id()));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();
    local::create(&root, "disk", 8 * 1024 * 1024, 0, 4096).unwrap();
    local::create(&root, "ro-disk", 8 * 1024 * 1024, 0, 4096).unwrap();
    let backend = LocalBackend::open(&root, false).unwrap();
    let server = NvmeServer::start(
        NvmeConfig {
            listen: "127.0.0.1:0".parse().unwrap(),
            threads: Some(2),
            conn_batch: 4,
            readonly: false,
            io_queues: 2,
            max_io_size: None,
        },
        Arc::new(backend),
    )
    .unwrap();
    let nqn = nqn_for_export("disk").unwrap();
    let _disconnect = Disconnect(nqn);
    let conf = root.join("cubestord.conf");
    fs::write(
        &conf,
        format!(
            "[frontend]\ntype = nvme\nlisten = {}\n\n[backend]\ntype = local\ndir = {}\n",
            server.bound_addr(),
            root.display()
        ),
    )
    .unwrap();

    let attached = cubestorcli(&conf, &["attach", "--name", "disk"]);
    assert!(
        attached.status.success(),
        "attach failed\nstdout:\n{}\nstderr:\n{}",
        String::from_utf8_lossy(&attached.stdout),
        String::from_utf8_lossy(&attached.stderr)
    );
    let text = String::from_utf8(attached.stdout).unwrap();
    let device = parse_device(&text);
    assert!(device.starts_with("/dev/nvme"), "{text}");
    assert!(text.contains("name disk"));
    assert!(text.contains("blocksize 512"));

    let mut disk = fs::OpenOptions::new()
        .read(true)
        .write(true)
        .open(&device)
        .unwrap();
    disk.write_all(&[0x5a; 512]).unwrap();
    disk.sync_all().unwrap();
    disk.seek(SeekFrom::Start(0)).unwrap();
    let mut got = [0u8; 512];
    disk.read_exact(&mut got).unwrap();
    assert_eq!(got, [0x5a; 512]);

    // Test larger R2T write (64 KiB) + write_zeroes (BLKZEROOUT) + flush
    let big_write: Vec<u8> = (0..65536).map(|i| ((i * 7 + 3) & 0xff) as u8).collect();
    disk.seek(SeekFrom::Start(65536)).unwrap();
    disk.write_all(&big_write).unwrap();
    disk.sync_all().unwrap();
    disk.seek(SeekFrom::Start(65536)).unwrap();
    let mut big_read = vec![0u8; 65536];
    disk.read_exact(&mut big_read).unwrap();
    assert_eq!(big_read, big_write);

    // BLKZEROOUT ioctl (0x127f) on [65536, 65536 + 16384)
    const BLKZEROOUT: libc::c_ulong = 0x127f;
    let range: [u64; 2] = [65536, 16384];
    let rc = unsafe { libc::ioctl(disk.as_raw_fd(), BLKZEROOUT, range.as_ptr()) };
    assert_eq!(
        rc,
        0,
        "BLKZEROOUT failed: {}",
        std::io::Error::last_os_error()
    );
    disk.sync_all().unwrap();
    disk.seek(SeekFrom::Start(65536)).unwrap();
    disk.read_exact(&mut big_read).unwrap();
    assert!(big_read[..16384].iter().all(|&b| b == 0));
    assert_eq!(&big_read[16384..], &big_write[16384..]);
    drop(disk);

    let listed = cubestorcli(&conf, &["devices"]);
    let listed_text = String::from_utf8(listed.stdout).unwrap();
    assert!(listed.status.success(), "{listed_text}");
    assert!(listed_text.contains("name disk"), "{listed_text}");

    let listed_volume = cubestorcli(&conf, &["list", "volume"]);
    assert!(
        listed_volume.status.success(),
        "{}",
        String::from_utf8_lossy(&listed_volume.stderr)
    );
    assert!(String::from_utf8_lossy(&listed_volume.stdout).contains("disk"));

    let detached = cubestorcli(&conf, &["detach", "--name", "disk"]);
    assert!(
        detached.status.success(),
        "detach failed\nstdout:\n{}\nstderr:\n{}",
        String::from_utf8_lossy(&detached.stdout),
        String::from_utf8_lossy(&detached.stderr)
    );
    assert!(!Path::new(&format!(
        "/sys/class/block/{}",
        device.trim_start_matches("/dev/")
    ))
    .exists());
    // A repeated selector must not trigger a second writeback or disconnect.
    let _ro_disconnect = Disconnect(nqn_for_export("ro-disk").unwrap());
    let rw = cubestorcli(&conf, &["attach", "--name", "disk"]);
    let ro = cubestorcli(&conf, &["attach", "--name", "ro-disk", "--readonly"]);
    assert!(rw.status.success(), "{rw:?}");
    assert!(ro.status.success(), "{ro:?}");
    let rw = parse_device(&String::from_utf8_lossy(&rw.stdout));
    let ro = parse_device(&String::from_utf8_lossy(&ro.stdout));
    let detached = cubestorcli(
        &conf,
        &["detach", "--device", &rw, "--device", &ro, "--device", &rw],
    );
    assert!(detached.status.success(), "{detached:?}");
    let output = String::from_utf8_lossy(&detached.stdout);
    for path in [&rw, &ro] {
        assert_eq!(output.matches(&format!("detached {path}")).count(), 1);
        assert!(!Path::new("/sys/class/block")
            .join(path.trim_start_matches("/dev/"))
            .exists());
    }
    drop(server);
    let _ = fs::remove_dir_all(&root);
}

#[test]
#[ignore = "requires root and kernel /dev/nvme-fabrics"]
fn nvme_overlay_backend_clone_and_io() {
    let root = PathBuf::from(format!("/tmp/cubestor-nvme-overlay-{}", std::process::id()));
    let _ = fs::remove_dir_all(&root);
    let local = root.join("local");
    let shared = root.join("shared");
    fs::create_dir_all(&local).unwrap();
    fs::create_dir_all(&shared).unwrap();

    let listen = reserve_loopback_port();
    let conf = root.join("cubestord.conf");
    let ctl = root.join("ctl.sock");
    fs::write(
        &conf,
        format!(
            "control-socket = {}\n\n[frontend]\ntype = nvme\nlisten = {listen}\nio-queues = 2\n\n[backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n",
            ctl.display(),
            local.display(),
            shared.display(),
        ),
    )
    .unwrap();

    assert!(
        cubestorcli(&conf, &["create", "--name", "base", "--size", "16M"])
            .status
            .success()
    );
    // Seed baseline data before marking shared: start daemon briefly, write to base, detach, mark-shared, clone
    let mut daemon = spawn_cubestord(&conf, &ctl);
    let nqn_base = nqn_for_export("base").unwrap();
    let _disc_base = Disconnect(nqn_base);
    let out = cubestorcli(&conf, &["attach", "--name", "base"]);
    assert!(out.status.success());
    let base_dev = parse_device(&String::from_utf8_lossy(&out.stdout));
    {
        let mut f = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&base_dev)
            .unwrap();
        f.write_all(&[0x33; 32768]).unwrap();
        f.sync_all().unwrap();
    }
    assert!(cubestorcli(&conf, &["detach", "--name", "base"])
        .status
        .success());

    assert!(cubestorcli(&conf, &["mark-shared", "--name", "base"])
        .status
        .success());
    // Move baseline to shared_dir as overlay workflow expects, or clone into local
    fs::rename(local.join("base"), shared.join("base")).unwrap();
    assert!(cubestorcli(&conf, &["clone", "base", "vm1"])
        .status
        .success());

    let nqn_vm1 = nqn_for_export("vm1").unwrap();
    let _disc_vm1 = Disconnect(nqn_vm1);
    let out = cubestorcli(&conf, &["attach", "--name", "vm1", "--io-queues", "2"]);
    assert!(
        out.status.success(),
        "attach failed: {}",
        String::from_utf8_lossy(&out.stderr)
    );
    let vm_dev = parse_device(&String::from_utf8_lossy(&out.stdout));
    {
        let mut f = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&vm_dev)
            .unwrap();
        let mut head = vec![0u8; 32768];
        f.read_exact(&mut head).unwrap();
        assert!(head.iter().all(|&b| b == 0x33));
        // Overwrite middle 8K on delta
        f.seek(SeekFrom::Start(8192)).unwrap();
        f.write_all(&[0x77; 8192]).unwrap();
        f.sync_all().unwrap();
    }

    let stats = cubestorcli(&conf, &["stats"]);
    assert!(
        stats.status.success(),
        "stats failed: {}",
        String::from_utf8_lossy(&stats.stderr)
    );

    assert!(cubestorcli(&conf, &["detach", "--name", "vm1"])
        .status
        .success());
    stop_cubestord(&mut daemon);

    // Restart cubestord and verify persisted overlay delta + baseline
    let mut daemon2 = spawn_cubestord(&conf, &ctl);
    let out = cubestorcli(&conf, &["attach", "--name", "vm1"]);
    assert!(out.status.success());
    let vm_dev2 = parse_device(&String::from_utf8_lossy(&out.stdout));
    {
        let mut f = fs::OpenOptions::new().read(true).open(&vm_dev2).unwrap();
        let mut head = vec![0u8; 32768];
        f.read_exact(&mut head).unwrap();
        assert!(head[..8192].iter().all(|&b| b == 0x33));
        assert!(head[8192..16384].iter().all(|&b| b == 0x77));
        assert!(head[16384..].iter().all(|&b| b == 0x33));
    }
    assert!(cubestorcli(&conf, &["detach", "--name", "vm1"])
        .status
        .success());
    stop_cubestord(&mut daemon2);
    let _ = fs::remove_dir_all(&root);
}

#[test]
#[ignore = "requires root and kernel /dev/nvme-fabrics"]
fn nvme_inflight_raw_and_mmap_io_recovers_across_cubestord_restarts() {
    let root = PathBuf::from(format!("/tmp/cubestor-nvme-restart-{}", std::process::id()));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();

    let vol_size: usize = 32 * 1024 * 1024; // 32 MiB
    local::create(&root, "recover", vol_size as u64, 0, 4096).unwrap();

    // Seed deterministic background pattern so untouched pages/blocks can also be verified
    {
        let backend = LocalBackend::open(&root, false).unwrap();
        let session = cubestor::core::Backend::open(&backend, "recover", false).unwrap();
        let mut page = [0u8; 4096];
        for idx in 0..(vol_size / 4096) {
            fill_pattern(&mut page, idx as u64, 1);
            session
                .pwrite(
                    &page,
                    (idx * 4096) as u64,
                    cubestor::core::IoFlags::default(),
                )
                .unwrap();
        }
        session.flush().unwrap();
    }

    let listen = reserve_loopback_port();
    let conf = root.join("cubestord.conf");
    let ctl = root.join("ctl.sock");
    fs::write(
        &conf,
        format!(
            "threads = 4\ncontrol-socket = {}\n\n[frontend]\ntype = nvme\nlisten = {listen}\nio-queues = 4\n\n[backend]\ntype = local\ndir = {}\n",
            ctl.display(),
            root.display(),
        ),
    )
    .unwrap();

    let mut daemon = spawn_cubestord(&conf, &ctl);
    let nqn = nqn_for_export("recover").unwrap();
    let _disconnect = Disconnect(nqn);

    // Connect with reconnect-delay=1s and ctrl-loss-tmo=60s so kernel recovers promptly
    let attached = cubestorcli(
        &conf,
        &[
            "attach",
            "--name",
            "recover",
            "--reconnect-delay",
            "1",
            "--ctrl-loss-tmo",
            "60",
            "--io-queues",
            "4",
        ],
    );
    assert!(
        attached.status.success(),
        "attach failed\nstdout:\n{}\nstderr:\n{}",
        String::from_utf8_lossy(&attached.stdout),
        String::from_utf8_lossy(&attached.stderr)
    );
    let orig_device = parse_device(&String::from_utf8_lossy(&attached.stdout));

    // Partition volume into two disjoint 16 MiB regions:
    //   [0, 16 MiB): O_DIRECT raw pread/pwrite worker (bypasses page cache, direct blk-mq inflight)
    //   [16 MiB, 32 MiB): MAP_SHARED mmap worker (page faults, dirty page writeback, msync(MS_SYNC), MADV_DONTNEED re-faults)
    let raw_region_bytes = 16 * 1024 * 1024usize;
    let mmap_offset = raw_region_bytes;
    let mmap_len = 16 * 1024 * 1024usize;

    let stop = Arc::new(AtomicBool::new(false));
    let raw_ops = Arc::new(AtomicU64::new(0));
    let mmap_ops = Arc::new(AtomicU64::new(0));

    let dev_raw = orig_device.clone();
    let stop_raw = Arc::clone(&stop);
    let raw_ops_cl = Arc::clone(&raw_ops);
    let raw_handle = thread::spawn(move || -> Vec<u64> {
        let cpath = std::ffi::CString::new(dev_raw.as_str()).unwrap();
        let fd = unsafe {
            libc::open(
                cpath.as_ptr(),
                libc::O_RDWR | libc::O_DIRECT | libc::O_CLOEXEC,
            )
        };
        assert!(
            fd >= 0,
            "open O_DIRECT {dev_raw} failed: {}",
            std::io::Error::last_os_error()
        );
        let blocks = raw_region_bytes / 4096;
        // Track latest generation written to each 4K slot
        let mut gens = vec![1u64; blocks];
        let mut wbuf_16k = Aligned4k::new(16384); // 16 KiB inline write
        let mut rbuf_16k = Aligned4k::new(16384);
        let mut wbuf_64k = Aligned4k::new(65536); // 64 KiB R2T write
        let mut rbuf_64k = Aligned4k::new(65536);
        let mut step = 0u64;
        while !stop_raw.load(Ordering::Acquire) {
            let gen = step + 2;
            let use_64k = step % 4 == 3;
            let nblocks = if use_64k { 16 } else { 4 };
            let base_blk = ((step as usize) * 13) % (blocks - nblocks);
            let wbuf = if use_64k {
                &mut wbuf_64k
            } else {
                &mut wbuf_16k
            };
            for sub in 0..nblocks {
                fill_pattern(
                    &mut wbuf.as_mut_slice()[sub * 4096..(sub + 1) * 4096],
                    (base_blk + sub) as u64,
                    gen,
                );
            }
            let off = (base_blk * 4096) as libc::off_t;
            let nw = unsafe { libc::pwrite(fd, wbuf.as_ptr().cast(), wbuf.len(), off) };
            assert_eq!(
                nw,
                wbuf.len() as isize,
                "O_DIRECT pwrite ({} B) failed at step {step}: {}",
                wbuf.len(),
                std::io::Error::last_os_error()
            );
            for sub in 0..nblocks {
                gens[base_blk + sub] = gen;
            }

            // Read back another slot and verify exact content
            let check_blk = ((step as usize) * 29) % (blocks - nblocks);
            let rbuf = if use_64k {
                &mut rbuf_64k
            } else {
                &mut rbuf_16k
            };
            let nr = unsafe {
                libc::pread(
                    fd,
                    rbuf.as_mut_ptr().cast(),
                    rbuf.len(),
                    (check_blk * 4096) as libc::off_t,
                )
            };
            assert_eq!(
                nr,
                rbuf.len() as isize,
                "O_DIRECT pread ({} B) failed at step {step}: {}",
                rbuf.len(),
                std::io::Error::last_os_error()
            );
            let mut expected = [0u8; 4096];
            for sub in 0..nblocks {
                let blk_idx = check_blk + sub;
                fill_pattern(&mut expected, blk_idx as u64, gens[blk_idx]);
                assert_eq!(
                    &rbuf.as_slice()[sub * 4096..(sub + 1) * 4096],
                    &expected[..],
                    "O_DIRECT read mismatch at block {blk_idx} step {step}"
                );
            }
            step += 1;
            raw_ops_cl.store(step, Ordering::Release);
        }
        unsafe { libc::close(fd) };
        gens
    });

    // Also run a second O_DIRECT 64 KiB R2T reader/writer on a dedicated slice of raw region?
    // Wait: let's keep single writer per region so `gens` has deterministic ground truth,
    // and alternate 4K/16K/64K sizes inside raw_handle! Let's keep 16K + add a 64K write every 4th step.

    let dev_mmap = orig_device.clone();
    let stop_mmap = Arc::clone(&stop);
    let mmap_ops_cl = Arc::clone(&mmap_ops);
    let mmap_handle = thread::spawn(move || -> Vec<u64> {
        let file = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&dev_mmap)
            .unwrap();
        let ptr = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                mmap_len,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_SHARED,
                file.as_raw_fd(),
                mmap_offset as libc::off_t,
            )
        };
        assert_ne!(
            ptr,
            libc::MAP_FAILED,
            "mmap failed: {}",
            std::io::Error::last_os_error()
        );
        unsafe {
            libc::madvise(ptr, mmap_len, libc::MADV_RANDOM);
        }
        let pages = mmap_len / 4096;
        let base_page_id = mmap_offset / 4096;
        let mut gens = vec![1u64; pages];
        let mut step = 0u64;
        let mut expected = [0u8; 4096];

        while !stop_mmap.load(Ordering::Acquire) {
            let gen = step + 2;
            let pg = ((step as usize) * 17) % pages;
            let page_addr = unsafe { (ptr as *mut u8).add(pg * 4096) };

            // Evict a previously written page from page cache so reading it triggers a real NVMe read fault!
            let fault_pg = ((step as usize) * 31) % pages;
            let fault_addr = unsafe { (ptr as *mut u8).add(fault_pg * 4096) };
            let rc = unsafe { libc::madvise(fault_addr.cast(), 4096, libc::MADV_DONTNEED) };
            assert_eq!(rc, 0, "madvise MADV_DONTNEED failed");

            // Fault-in read across NVMe (blocks in page fault handler during cubestord restart!)
            // Disable readahead (MADV_RANDOM) so page faults do NOT issue speculative REQ_RAHEAD
            // reads which carry REQ_FAILFAST_DEV; demand faults must block & recover cleanly.
            let fault_slice = unsafe { std::slice::from_raw_parts(fault_addr, 4096) };
            fill_pattern(
                &mut expected,
                (base_page_id + fault_pg) as u64,
                gens[fault_pg],
            );
            assert_eq!(
                fault_slice,
                &expected[..],
                "mmap fault-in read mismatch at page {fault_pg} step {step}"
            );

            // Dirty write through mmap + synchronous msync (flushes dirty page via NVMe write + flush)
            let mut tmp = [0u8; 4096];
            fill_pattern(&mut tmp, (base_page_id + pg) as u64, gen);
            unsafe {
                std::ptr::copy_nonoverlapping(tmp.as_ptr(), page_addr, 4096);
            }
            let mrc = unsafe { libc::msync(page_addr.cast(), 4096, libc::MS_SYNC) };
            assert_eq!(
                mrc,
                0,
                "msync MS_SYNC failed at page {pg} step {step}: {}",
                std::io::Error::last_os_error()
            );
            gens[pg] = gen;

            step += 1;
            mmap_ops_cl.store(step, Ordering::Release);
        }

        let mrc = unsafe { libc::msync(ptr, mmap_len, libc::MS_SYNC) };
        assert_eq!(mrc, 0, "final msync failed");
        unsafe { libc::munmap(ptr, mmap_len) };
        gens
    });

    // Wait until both workers are actively issuing I/O
    wait_until(Duration::from_secs(5), || {
        raw_ops.load(Ordering::Acquire) >= 20 && mmap_ops.load(Ordering::Acquire) >= 20
    });

    // Cycle 1: Graceful SIGTERM restart while raw O_DIRECT and mmap fault/msync are in flight
    let raw_before_1 = raw_ops.load(Ordering::Acquire);
    let mmap_before_1 = mmap_ops.load(Ordering::Acquire);
    stop_cubestord(&mut daemon);
    // Keep cubestord down for 2.5s (> reconnect-delay=1s) so at least one reconnect attempt fails
    // while both O_DIRECT pread/pwrite and mmap page-fault/msync threads are blocked in kernel!
    thread::sleep(Duration::from_millis(2500));
    daemon = spawn_cubestord(&conf, &ctl);

    wait_until(Duration::from_secs(15), || {
        raw_ops.load(Ordering::Acquire) >= raw_before_1 + 30
            && mmap_ops.load(Ordering::Acquire) >= mmap_before_1 + 30
    });

    // Verify device node name did NOT change after reconnect
    let devs_after_1 = cubestorcli(&conf, &["devices"]);
    let devs_text_1 = String::from_utf8_lossy(&devs_after_1.stdout);
    assert!(
        devs_text_1.contains(orig_device.trim_start_matches("/dev/")),
        "device name changed after graceful restart: expected {orig_device}, got:\n{devs_text_1}"
    );

    // Cycle 2: Abrupt SIGKILL crash restart while raw O_DIRECT and mmap fault/msync are in flight
    let raw_before_2 = raw_ops.load(Ordering::Acquire);
    let mmap_before_2 = mmap_ops.load(Ordering::Acquire);
    let _ = daemon.kill();
    let _ = daemon.wait();
    thread::sleep(Duration::from_millis(2500));
    daemon = spawn_cubestord(&conf, &ctl);

    wait_until(Duration::from_secs(15), || {
        raw_ops.load(Ordering::Acquire) >= raw_before_2 + 30
            && mmap_ops.load(Ordering::Acquire) >= mmap_before_2 + 30
    });

    stop.store(true, Ordering::Release);
    let raw_gens = raw_handle.join().expect("raw I/O thread panicked");
    let mmap_gens = mmap_handle.join().expect("mmap I/O thread panicked");

    // Verify device node name STILL matches original
    let devs_after_2 = cubestorcli(&conf, &["devices"]);
    let devs_text_2 = String::from_utf8_lossy(&devs_after_2.stdout);
    assert!(
        devs_text_2.contains(orig_device.trim_start_matches("/dev/")),
        "device name changed after SIGKILL restart: expected {orig_device}, got:\n{devs_text_2}"
    );

    // Detach so kernel flushes and closes controller, then verify every 4 KiB page from disk
    let detached = cubestorcli(&conf, &["detach", "--name", "recover"]);
    assert!(
        detached.status.success(),
        "detach failed: {}",
        String::from_utf8_lossy(&detached.stderr)
    );
    stop_cubestord(&mut daemon);

    let backend = LocalBackend::open(&root, false).unwrap();
    let session = cubestor::core::Backend::open(&backend, "recover", true).unwrap();
    let mut got = [0u8; 4096];
    let mut expected = [0u8; 4096];
    for (idx, &gen) in raw_gens.iter().enumerate() {
        session
            .pread(
                &mut got,
                (idx * 4096) as u64,
                cubestor::core::IoFlags::default(),
            )
            .unwrap();
        fill_pattern(&mut expected, idx as u64, gen);
        assert_eq!(got, expected, "persisted raw block {idx} mismatch");
    }
    let base_page_id = mmap_offset / 4096;
    for (idx, &gen) in mmap_gens.iter().enumerate() {
        let abs_idx = base_page_id + idx;
        session
            .pread(
                &mut got,
                (abs_idx * 4096) as u64,
                cubestor::core::IoFlags::default(),
            )
            .unwrap();
        fill_pattern(&mut expected, abs_idx as u64, gen);
        assert_eq!(got, expected, "persisted mmap page {idx} mismatch");
    }

    let _ = fs::remove_dir_all(&root);
}

struct Aligned4k {
    ptr: *mut u8,
    len: usize,
}

unsafe impl Send for Aligned4k {}

impl Aligned4k {
    fn new(len: usize) -> Self {
        let mut raw: *mut libc::c_void = std::ptr::null_mut();
        let rc = unsafe { libc::posix_memalign(&mut raw, 4096, len) };
        assert_eq!(rc, 0, "posix_memalign failed");
        unsafe { std::ptr::write_bytes(raw as *mut u8, 0, len) };
        Self {
            ptr: raw as *mut u8,
            len,
        }
    }

    fn as_ptr(&self) -> *const u8 {
        self.ptr
    }

    fn as_mut_ptr(&mut self) -> *mut u8 {
        self.ptr
    }

    fn len(&self) -> usize {
        self.len
    }

    fn as_slice(&self) -> &[u8] {
        unsafe { std::slice::from_raw_parts(self.ptr, self.len) }
    }

    fn as_mut_slice(&mut self) -> &mut [u8] {
        unsafe { std::slice::from_raw_parts_mut(self.ptr, self.len) }
    }
}

impl Drop for Aligned4k {
    fn drop(&mut self) {
        unsafe { libc::free(self.ptr.cast()) };
    }
}

fn fill_pattern(buf: &mut [u8], block_id: u64, gen: u64) {
    let mut state = block_id
        .wrapping_mul(0x9E37_79B9_7F4A_7C15)
        .wrapping_add(gen.wrapping_mul(0xBF58_476D_1CE4_E5B9));
    for chunk in buf.chunks_exact_mut(8) {
        state ^= state >> 30;
        state = state.wrapping_mul(0xBF58_476D_1CE4_E5B9);
        state ^= state >> 27;
        state = state.wrapping_mul(0x94D0_49BB_1331_11EB);
        state ^= state >> 31;
        chunk.copy_from_slice(&state.to_le_bytes());
    }
    buf[0..8].copy_from_slice(&block_id.to_le_bytes());
    buf[8..16].copy_from_slice(&gen.to_le_bytes());
}

fn parse_device(stdout: &str) -> String {
    stdout
        .lines()
        .find_map(|line| line.strip_prefix("device "))
        .unwrap_or_else(|| panic!("no device in:\n{stdout}"))
        .to_string()
}

fn reserve_loopback_port() -> String {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    listener.local_addr().unwrap().to_string()
}

fn spawn_cubestord(conf: &Path, ctl: &Path) -> Child {
    let _ = fs::remove_file(ctl);
    let mut child = Command::new(env!("CARGO_BIN_EXE_cubestord"))
        .arg("--multi-instance")
        .arg("-c")
        .arg(conf)
        .stdout(Stdio::null())
        .stderr(Stdio::inherit())
        .spawn()
        .expect("spawn cubestord");
    let deadline = Instant::now() + Duration::from_secs(5);
    while Instant::now() < deadline {
        if let Ok(Some(status)) = child.try_wait() {
            panic!("cubestord exited early with {status}");
        }
        if ctl.exists() {
            return child;
        }
        thread::sleep(Duration::from_millis(25));
    }
    let _ = child.kill();
    let _ = child.wait();
    panic!("cubestord control socket {} did not appear", ctl.display());
}

fn stop_cubestord(child: &mut Child) {
    unsafe {
        libc::kill(child.id() as libc::pid_t, libc::SIGTERM);
    }
    let deadline = Instant::now() + Duration::from_secs(5);
    while Instant::now() < deadline {
        if let Ok(Some(_)) = child.try_wait() {
            return;
        }
        thread::sleep(Duration::from_millis(25));
    }
    let _ = child.kill();
    let _ = child.wait();
}

fn wait_until<F: Fn() -> bool>(timeout: Duration, cond: F) {
    let deadline = Instant::now() + timeout;
    while Instant::now() < deadline {
        if cond() {
            return;
        }
        thread::sleep(Duration::from_millis(50));
    }
    panic!("condition timed out after {timeout:?}");
}

struct Disconnect(String);

impl Drop for Disconnect {
    fn drop(&mut self) {
        let Ok(entries) = fs::read_dir("/sys/class/nvme") else {
            return;
        };
        for entry in entries.flatten() {
            let dir = entry.path();
            if fs::read_to_string(dir.join("subsysnqn"))
                .map(|raw| raw.trim() == self.0)
                .unwrap_or(false)
            {
                let _ = fs::write(dir.join("delete_controller"), b"1");
            }
        }
    }
}

fn cubestorcli(config: &Path, args: &[&str]) -> std::process::Output {
    let mut cmd = Command::new(env!("CARGO_BIN_EXE_cubestorcli"));
    cmd.arg("-c").arg(config);
    cmd.args(args);
    cmd.output().expect("run cubestorcli")
}

#[test]
#[ignore = "requires root and kernel /dev/nvme-fabrics"]
fn nvme_max_io_size_updates_kernel_max_hw_sectors_and_writearound_io() {
    for (cfg_val, want_kb) in [("64K", 64u32), ("512K", 512u32), ("1M", 1024u32)] {
        let root = PathBuf::from(format!(
            "/tmp/cubestor-nvme-maxio-{cfg_val}-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();
        let vol = format!("maxio-{cfg_val}");
        local::create(&root, &vol, 8 * 1024 * 1024, 0, 4096).unwrap();

        let listen = reserve_loopback_port();
        let ctl = root.join("cubestord.ctl");
        let conf = root.join("cubestord.conf");
        fs::write(
            &conf,
            format!(
                "[common]\nthreads = 2\ncontrol-socket = {}\n\n\
                 [frontend]\ntype = nvme\nlisten = {listen}\nio-queues = 2\nmax-io-size = {cfg_val}\n\n\
                 [backend]\ntype = local\ndir = {}\nlocal-cache-policy = writearound\n",
                ctl.display(),
                root.display()
            ),
        )
        .unwrap();

        let nqn = nqn_for_export(&vol).unwrap();
        let _disconnect = Disconnect(nqn);
        let mut daemon = spawn_cubestord(&conf, &ctl);

        let attach = cubestorcli(&conf, &["attach", "--name", &vol]);
        assert!(
            attach.status.success(),
            "attach failed: {}",
            String::from_utf8_lossy(&attach.stderr)
        );
        let dev = parse_device(&String::from_utf8_lossy(&attach.stdout));
        let dev_name = Path::new(&dev).file_name().unwrap().to_str().unwrap();
        let max_hw_kb: u32 =
            fs::read_to_string(format!("/sys/block/{dev_name}/queue/max_hw_sectors_kb"))
                .unwrap()
                .trim()
                .parse()
                .unwrap();
        assert_eq!(
            max_hw_kb, want_kb,
            "NVMe max_hw_sectors_kb mismatch for max-io-size={cfg_val}"
        );

        let bytes = 1024 * 1024usize;
        let payload: Vec<u8> = (0..bytes)
            .map(|i| ((i / 4096) as u8).wrapping_mul(29).wrapping_add(11))
            .collect();
        {
            let mut f = fs::OpenOptions::new()
                .read(true)
                .write(true)
                .open(&dev)
                .unwrap();
            f.write_all(&payload).unwrap();
            f.sync_all().unwrap();
            f.seek(SeekFrom::Start(0)).unwrap();
            let mut got = vec![0u8; bytes];
            f.read_exact(&mut got).unwrap();
            assert_eq!(got, payload);
        }

        let detach = cubestorcli(&conf, &["detach", "--name", &vol]);
        assert!(
            detach.status.success(),
            "detach failed: {}",
            String::from_utf8_lossy(&detach.stderr)
        );
        stop_cubestord(&mut daemon);
        let _ = fs::remove_dir_all(&root);
    }
}

#[test]
#[ignore = "requires root and kernel /dev/nbdN"]
fn nbd_max_io_size_updates_kernel_max_sectors_and_writearound_io() {
    struct NbdCleanup {
        conf: PathBuf,
        vol: String,
        attached: bool,
        daemon: std::process::Child,
        root: PathBuf,
    }
    impl Drop for NbdCleanup {
        fn drop(&mut self) {
            if self.attached {
                let _ = cubestorcli(&self.conf, &["detach", "--name", &self.vol]);
            }
            stop_cubestord(&mut self.daemon);
            let _ = fs::remove_dir_all(&self.root);
        }
    }

    for (cfg_val, want_kb) in [("64K", 64u32), ("512K", 512u32), ("1M", 1024u32)] {
        let root = PathBuf::from(format!(
            "/tmp/cubestor-nbd-maxio-{cfg_val}-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();
        let vol = format!("nbd-maxio-{cfg_val}");
        local::create(&root, &vol, 8 * 1024 * 1024, 0, 4096).unwrap();

        let listen = reserve_loopback_port();
        let ctl = root.join("cubestord.ctl");
        let conf = root.join("cubestord.conf");
        fs::write(
            &conf,
            format!(
                "[common]\nthreads = 2\ncontrol-socket = {}\n\n\
                 [frontend]\ntype = nbd\nlisten = {listen}\nmax-io-size = {cfg_val}\n\n\
                 [backend]\ntype = local\ndir = {}\nlocal-cache-policy = writearound\n",
                ctl.display(),
                root.display()
            ),
        )
        .unwrap();

        let mut guard = NbdCleanup {
            conf: conf.clone(),
            vol: vol.clone(),
            attached: false,
            daemon: spawn_cubestord(&conf, &ctl),
            root: root.clone(),
        };

        let attach = cubestorcli(&conf, &["attach", "--name", &vol]);
        assert!(
            attach.status.success(),
            "nbd attach failed: {}",
            String::from_utf8_lossy(&attach.stderr)
        );
        guard.attached = true;
        let dev = parse_device(&String::from_utf8_lossy(&attach.stdout));
        let dev_name = Path::new(&dev).file_name().unwrap().to_str().unwrap();
        let max_sectors_kb: u32 =
            fs::read_to_string(format!("/sys/block/{dev_name}/queue/max_sectors_kb"))
                .unwrap()
                .trim()
                .parse()
                .unwrap();
        assert_eq!(
            max_sectors_kb, want_kb,
            "NBD max_sectors_kb mismatch for max-io-size={cfg_val}"
        );

        let bytes = 1024 * 1024usize;
        let payload: Vec<u8> = (0..bytes)
            .map(|i| ((i / 4096) as u8).wrapping_mul(37).wrapping_add(19))
            .collect();
        {
            let mut f = fs::OpenOptions::new()
                .read(true)
                .write(true)
                .open(&dev)
                .unwrap();
            f.write_all(&payload).unwrap();
            f.sync_all().unwrap();
            f.seek(SeekFrom::Start(0)).unwrap();
            let mut got = vec![0u8; bytes];
            f.read_exact(&mut got).unwrap();
            assert_eq!(got, payload);
        }

        let detach = cubestorcli(&conf, &["detach", "--name", &vol]);
        assert!(
            detach.status.success(),
            "nbd detach failed: {}",
            String::from_utf8_lossy(&detach.stderr)
        );
        guard.attached = false;
        drop(guard);
    }
}

fn read_prom_gauge(metrics_addr: &str, metric: &str) -> u64 {
    let mut stream = std::net::TcpStream::connect(metrics_addr).expect("connect metrics");
    stream
        .set_read_timeout(Some(Duration::from_secs(3)))
        .unwrap();
    stream
        .write_all(b"GET /metrics HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
        .unwrap();
    let mut resp = String::new();
    stream.read_to_string(&mut resp).unwrap();
    for line in resp.lines() {
        if let Some(rest) = line.strip_prefix(metric) {
            if let Some(val) = rest.strip_prefix(' ') {
                return val.trim().parse::<u64>().unwrap();
            }
        }
    }
    panic!("metric {metric} not found in:\n{resp}");
}

fn wait_prom_gauge(metrics_addr: &str, metric: &str, want: u64, timeout: Duration) -> u64 {
    let deadline = Instant::now() + timeout;
    loop {
        let cur = read_prom_gauge(metrics_addr, metric);
        if cur == want || Instant::now() >= deadline {
            return cur;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
}

fn wait_nvme_queue_count(vol: &str, want: u16, timeout: Duration) -> u16 {
    let target_nqn = nqn_for_export(vol).expect("valid nvme nqn");
    let deadline = Instant::now() + timeout;
    let mut last = None;
    loop {
        let cur = fs::read_dir("/sys/class/nvme")
            .ok()
            .into_iter()
            .flatten()
            .flatten()
            .find_map(|entry| {
                let dir = entry.path();
                let subsys = fs::read_to_string(dir.join("subsysnqn")).ok()?;
                if subsys.trim() != target_nqn {
                    return None;
                }
                fs::read_to_string(dir.join("queue_count"))
                    .ok()?
                    .trim()
                    .parse::<u16>()
                    .ok()
            });
        if cur == Some(want) {
            return want;
        }
        if cur.is_some() {
            last = cur;
        }
        if Instant::now() >= deadline {
            return last.expect("find nvme controller queue_count by subsysnqn");
        }
        std::thread::sleep(Duration::from_millis(20));
    }
}

struct TestAttachCleanup {
    conf: PathBuf,
    vol: String,
    attached: bool,
    ro_dev: Option<String>,
    daemon: std::process::Child,
    root: PathBuf,
}

impl Drop for TestAttachCleanup {
    fn drop(&mut self) {
        if self.attached {
            let _ = cubestorcli(&self.conf, &["detach", "--name", &self.vol]);
        }
        if let Some(ref dev) = self.ro_dev {
            if let Ok(f) = fs::OpenOptions::new().read(true).open(dev) {
                let rw: libc::c_int = 0;
                unsafe {
                    libc::ioctl(std::os::fd::AsRawFd::as_raw_fd(&f), 0x125d, &rw);
                }
            }
        }
        stop_cubestord(&mut self.daemon);
        let _ = fs::remove_dir_all(&self.root);
    }
}

#[test]
#[ignore = "requires root and kernel /dev/nbdN"]
fn nbd_readonly_does_not_leak_across_device_reuse() {
    use std::os::unix::fs::OpenOptionsExt;

    let vol = format!("nbd-reuse-{}", std::process::id());
    let other = format!("{vol}-other");
    let root = std::env::temp_dir().join(format!("cubestor-{vol}"));
    fs::create_dir(&root).unwrap();
    for name in [&vol, &other] {
        local::create(&root, name, 1 << 20, 0, 4096).unwrap();
    }
    let conf = root.join("cubestord.conf");
    let ctl = root.join("cubestord.ctl");
    fs::write(
        &conf,
        format!(
            "[common]\ncontrol-socket = {}\nmetrics-listen = off\nlog-level = warn\n\
             [frontend]\ntype = nbd\nlisten = {}\n\
             [backend]\ntype = local\ndir = {}\n",
            ctl.display(),
            reserve_loopback_port(),
            root.display()
        ),
    )
    .unwrap();
    let mut guard = TestAttachCleanup {
        conf: conf.clone(),
        vol: vol.clone(),
        attached: false,
        ro_dev: None,
        daemon: spawn_cubestord(&conf, &ctl),
        root,
    };
    // Prefer a high idle slot so parallel auto-assigned attaches won't take
    // the device between our detach and the next explicit attach.
    let disk = (0..256)
        .rev()
        .map(|i| format!("nbd{i}"))
        .find(|disk| {
            let sys = Path::new("/sys/block").join(disk);
            fs::read_to_string(sys.join("size")).is_ok_and(|s| s.trim() == "0")
                && !sys.join("pid").exists()
        })
        .expect("free NBD device");
    let dev = format!("/dev/{disk}");
    let mut buf = Aligned4k::new(4096);
    buf.as_mut_slice().fill(0x5a);
    // Reuse the exact kernel device with both the same and a different volume.
    for (name, readonly) in [(&vol, true), (&vol, false), (&vol, true), (&other, false)] {
        let mut args = vec!["attach", "--name", name.as_str(), "--device", &dev];
        if readonly {
            args.push("--readonly");
        }
        let out = cubestorcli(&conf, &args);
        assert!(out.status.success(), "{args:?}: {out:?}");
        guard.vol.clone_from(name);
        guard.attached = true;
        let stdout = String::from_utf8_lossy(&out.stdout);
        let expected = if readonly {
            "readonly yes"
        } else {
            "readonly no"
        };
        assert!(stdout.lines().any(|line| line == expected), "{stdout}");
        assert_eq!(parse_device(&stdout), dev);
        let ro = fs::read_to_string(format!("/sys/block/{disk}/ro")).unwrap();
        assert_eq!(ro.trim(), if readonly { "1" } else { "0" }, "{stdout}");
        let write = fs::OpenOptions::new()
            .write(true)
            .custom_flags(libc::O_DIRECT)
            .open(&dev)
            .and_then(|mut f| f.write_all(buf.as_slice()));
        if readonly {
            let err = write.expect_err("read-only NBD mapping accepted a write");
            assert!(
                matches!(
                    err.raw_os_error(),
                    Some(libc::EPERM | libc::EACCES | libc::EROFS)
                ),
                "{dev}: {err}"
            );
        } else {
            write.unwrap();
        }
        let out = cubestorcli(&conf, &["detach", "--device", &dev]);
        assert!(out.status.success(), "{out:?}");
        guard.attached = false;
    }
}

#[test]
#[ignore = "requires root and kernel nbd, nvme-fabrics, and ublk_drv"]
fn detach_writes_back_without_flushing_across_frontends() {
    for frontend in ["nbd", "nvme", "ublk"] {
        let vol = format!("detach-{frontend}-{}", std::process::id());
        let root = std::env::temp_dir().join(format!("cubestor-{vol}"));
        fs::create_dir(&root).unwrap();
        local::create(&root, &vol, 1 << 20, 0, 4096).unwrap();
        let conf = root.join("cubestord.conf");
        let ctl = root.join("cubestord.ctl");
        let metrics = reserve_loopback_port();
        fs::write(
            &conf,
            format!(
                "[common]\ncontrol-socket = {}\nmetrics = true\nmetrics-listen = {metrics}\nlog-level = warn\n\
                 [frontend]\ntype = {frontend}\nlisten = {}\nio-queues = 1\n\
                 [backend]\ntype = local\ndir = {}\n",
                ctl.display(),
                reserve_loopback_port(),
                root.display()
            ),
        )
        .unwrap();
        let mut guard = TestAttachCleanup {
            conf: conf.clone(),
            vol: vol.clone(),
            attached: false,
            ro_dev: None,
            daemon: spawn_cubestord(&conf, &ctl),
            root,
        };
        let ok = |args: &[&str]| {
            let out = cubestorcli(&conf, args);
            assert!(out.status.success(), "{frontend} {args:?}: {out:?}");
            String::from_utf8(out.stdout).unwrap()
        };
        let flushes = || read_prom_gauge(&metrics, "cubestor_backend_ops_total{op=\"flush\"}");
        let dev = parse_device(&ok(&["attach", "--name", &vol]));
        guard.attached = true;
        // Positive control: explicit flush must reach the backend on this kernel.
        let before = flushes();
        ok(&["flush", "--device", &dev]);
        assert!(flushes() > before, "{frontend}: missing explicit flush");

        let mut file = fs::OpenOptions::new().write(true).open(&dev).unwrap();
        file.write_all(&[0xa5; 4096]).unwrap();
        drop(file);
        let before = flushes();
        ok(&["detach", "--name", &vol]);
        guard.attached = false;
        assert_eq!(flushes(), before, "{frontend}: detach issued FLUSH");

        let ro = parse_device(&ok(&["attach", "--name", &vol, "--readonly"]));
        guard.attached = true;
        let mut buf = [0; 4096];
        fs::File::open(&ro).unwrap().read_exact(&mut buf).unwrap();
        assert_eq!(buf, [0xa5; 4096], "{frontend}: lost buffered write");
        let before = flushes();
        ok(&["detach", "--device", &ro]);
        guard.attached = false;
        assert_eq!(
            flushes(),
            before,
            "{frontend}: read-only detach issued FLUSH"
        );
    }
}

#[test]
#[ignore = "requires root and kernel nbd, nvme-fabrics, and ublk_drv"]
fn cubestor_export_rejects_writable_but_allows_readonly_attachments() {
    for frontend in ["nbd", "nvme", "ublk"] {
        let vol = format!("export-{frontend}-{}", std::process::id());
        let root = std::env::temp_dir().join(format!("cubestor-{vol}"));
        fs::create_dir(&root).unwrap();
        local::create(&root, &vol, 1 << 20, 0, 4096).unwrap();
        let conf = root.join("cubestord.conf");
        let ctl = root.join("cubestord.ctl");
        fs::write(
            &conf,
            format!(
                "[common]\ncontrol-socket = {}\nmetrics-listen = off\nlog-level = warn\n\
                 [frontend]\ntype = {frontend}\nlisten = {}\nio-queues = 1\n\
                 [backend]\ntype = local\ndir = {}\n",
                ctl.display(),
                reserve_loopback_port(),
                root.display()
            ),
        )
        .unwrap();
        let mut guard = TestAttachCleanup {
            conf: conf.clone(),
            vol: vol.clone(),
            attached: false,
            ro_dev: None,
            daemon: spawn_cubestord(&conf, &ctl),
            root: root.clone(),
        };
        let dest = root.join("out.vol");
        let export = [
            "export",
            "--format",
            "cubestor",
            &vol,
            dest.to_str().unwrap(),
        ];
        let ok = |args: &[&str]| {
            let out = cubestorcli(&conf, args);
            assert!(out.status.success(), "{frontend} {args:?}: {out:?}");
            out
        };
        ok(&["attach", "--name", &vol]);
        guard.attached = true;
        let mut args = vec!["--error-format=json"];
        args.extend(export);
        let out = cubestorcli(&conf, &args);
        assert_eq!(out.status.code(), Some(libc::EBUSY), "{frontend}: {out:?}");
        assert!(String::from_utf8_lossy(&out.stderr).contains("\"code\":\"VOLUME_MAPPED\""));
        assert!(!dest.exists());
        ok(&["export", &vol, root.join("recovery.raw").to_str().unwrap()]);
        // A different local directory may contain an unrelated volume with the same name.
        let other = root.join("other");
        fs::create_dir(&other).unwrap();
        local::create(&other, &vol, 1 << 20, 0, 4096).unwrap();
        ok(&[
            "export",
            "--format",
            "cubestor",
            "--dir",
            other.to_str().unwrap(),
            &vol,
            root.join("other.vol").to_str().unwrap(),
        ]);
        ok(&["detach", "--name", &vol]);
        guard.attached = false;

        let ro = ok(&["attach", "--name", &vol, "--readonly"]);
        guard.attached = true;
        if frontend == "nbd" {
            guard.ro_dev = Some(parse_device(&String::from_utf8_lossy(&ro.stdout)));
            // The first mapping is read-only; a second mapping still blocks export.
            let rw = ok(&["attach", "--name", &vol]);
            let rw_dev = parse_device(&String::from_utf8_lossy(&rw.stdout));
            let mixed = cubestorcli(&conf, &export);
            ok(&["detach", "--device", &rw_dev]);
            assert_eq!(mixed.status.code(), Some(libc::EBUSY), "{mixed:?}");
            assert!(!dest.exists());
        }
        ok(&export);
        assert!(dest.is_file());
    }
}

#[test]
#[ignore = "requires root and kernel nbd, nvme-fabrics, and ublk_drv"]
fn unified_io_queues_default_override_and_thread_cap_across_nbd_nvme_and_ublk() {
    let cpus = cubestor::frontend::online_cpus();

    // 1. NBD: default 4, CLI override 6 (A2), thread cap 2, and --readonly --reclaimable multi-conn.
    for (label, threads, cli_queues, want_raw) in [
        ("default", 8usize, None, 4u16),
        ("override", 8usize, Some("6"), 6u16),
        ("thread-cap", 2usize, Some("6"), 2u16),
    ] {
        let root = PathBuf::from(format!(
            "/tmp/cubestor-nbd-ioq-{label}-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();
        let vol = format!("nbd-ioq-{label}");
        local::create(&root, &vol, 4 * 1024 * 1024, 0, 4096).unwrap();

        let listen = reserve_loopback_port();
        let metrics = reserve_loopback_port();
        let ctl = root.join("cubestord.ctl");
        let conf = root.join("cubestord.conf");
        fs::write(
            &conf,
            format!(
                "[common]\nthreads = {threads}\ncontrol-socket = {}\nmetrics-listen = {metrics}\n\n\
                 [frontend]\ntype = nbd\nlisten = {listen}\n\n\
                 [backend]\ntype = local\ndir = {}\n",
                ctl.display(),
                root.display()
            ),
        )
        .unwrap();

        let mut guard = TestAttachCleanup {
            conf: conf.clone(),
            vol: vol.clone(),
            attached: false,
            ro_dev: None,
            daemon: spawn_cubestord(&conf, &ctl),
            root: root.clone(),
        };
        let mut args = vec!["attach", "--name", vol.as_str()];
        if let Some(q) = cli_queues {
            args.extend(["--io-queues", q]);
        }
        let attach = cubestorcli(&conf, &args);
        assert!(
            attach.status.success(),
            "nbd attach ({label}) failed: {}",
            String::from_utf8_lossy(&attach.stderr)
        );
        guard.attached = true;
        let dev = parse_device(&String::from_utf8_lossy(&attach.stdout));
        let want_conns = want_raw.min(cubestor::frontend::max_io_queues_for(cpus, threads)) as u64;
        let cur_conns = wait_prom_gauge(
            &metrics,
            "cubestor_nbd_connections_current",
            want_conns,
            Duration::from_secs(2),
        );
        assert_eq!(
            cur_conns, want_conns,
            "NBD ({label}) connection count mismatch"
        );

        let payload = vec![0x5Au8; 64 * 1024];
        {
            let mut f = fs::OpenOptions::new()
                .read(true)
                .write(true)
                .open(&dev)
                .unwrap();
            f.write_all(&payload).unwrap();
            f.sync_all().unwrap();
            f.seek(SeekFrom::Start(0)).unwrap();
            let mut got = vec![0u8; payload.len()];
            f.read_exact(&mut got).unwrap();
            assert_eq!(got, payload);
        }

        let detach = cubestorcli(&conf, &["detach", "--name", &vol]);
        assert!(
            detach.status.success(),
            "nbd detach ({label}) failed: {}",
            String::from_utf8_lossy(&detach.stderr)
        );
        guard.attached = false;
        drop(guard);
    }

    // NBD --readonly --reclaimable with default multi-conn on overlay.
    {
        let root = PathBuf::from(format!("/tmp/cubestor-nbd-reclaim-{}", std::process::id()));
        let _ = fs::remove_dir_all(&root);
        let local_dir = root.join("local");
        let shared_dir = root.join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();
        let listen = reserve_loopback_port();
        let metrics = reserve_loopback_port();
        let ctl = root.join("cubestord.ctl");
        let conf = root.join("cubestord.conf");
        fs::write(
            &conf,
            format!(
                "[common]\nthreads = 8\ncontrol-socket = {}\nmetrics-listen = {metrics}\n\n\
                 [frontend]\ntype = nbd\nlisten = {listen}\n\n\
                 [backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n",
                ctl.display(),
                local_dir.display(),
                shared_dir.display()
            ),
        )
        .unwrap();
        assert!(
            cubestorcli(&conf, &["create", "--name", "rovol", "--size", "2M"])
                .status
                .success()
        );
        assert!(cubestorcli(&conf, &["sync", "--name", "rovol"])
            .status
            .success());
        fs::remove_file(local_dir.join("rovol")).unwrap();

        let mut guard = TestAttachCleanup {
            conf: conf.clone(),
            vol: "rovol".to_string(),
            attached: false,
            ro_dev: None,
            daemon: spawn_cubestord(&conf, &ctl),
            root: root.clone(),
        };
        let attach = cubestorcli(
            &conf,
            &["attach", "--name", "rovol", "--readonly", "--reclaimable"],
        );
        assert!(
            attach.status.success(),
            "nbd ro reclaimable attach failed: {}",
            String::from_utf8_lossy(&attach.stderr)
        );
        guard.attached = true;
        guard.ro_dev = Some(parse_device(&String::from_utf8_lossy(&attach.stdout)));
        let want_conns = 4u16.min(cubestor::frontend::max_io_queues_for(cpus, 8)) as u64;
        assert_eq!(
            wait_prom_gauge(
                &metrics,
                "cubestor_nbd_connections_current",
                want_conns,
                Duration::from_secs(2),
            ),
            want_conns
        );
        let info = cubestorcli(&conf, &["info", "--name", "rovol"]);
        assert!(info.status.success());
        let info_out = String::from_utf8_lossy(&info.stdout);
        assert!(info_out.contains("readonly"), "{info_out}");
        assert!(info_out.contains("reclaimable"), "{info_out}");
        assert!(cubestorcli(&conf, &["detach", "--name", "rovol"])
            .status
            .success());
        guard.attached = false;
        drop(guard);
    }

    // 2. NVMe: default 4, CLI override 6 (A2), and thread cap 2.
    for (label, threads, cli_queues, want_raw) in [
        ("default", 8usize, None, 4u16),
        ("override", 8usize, Some("6"), 6u16),
        ("thread-cap", 2usize, Some("6"), 2u16),
    ] {
        let root = PathBuf::from(format!(
            "/tmp/cubestor-nvme-ioq-{label}-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();
        let vol = format!("nvme-ioq-{label}");
        local::create(&root, &vol, 4 * 1024 * 1024, 0, 4096).unwrap();

        let listen = reserve_loopback_port();
        let ctl = root.join("cubestord.ctl");
        let conf = root.join("cubestord.conf");
        fs::write(
            &conf,
            format!(
                "[common]\nthreads = {threads}\ncontrol-socket = {}\n\n\
                 [frontend]\ntype = nvme\nlisten = {listen}\n\n\
                 [backend]\ntype = local\ndir = {}\n",
                ctl.display(),
                root.display()
            ),
        )
        .unwrap();

        let nqn = nqn_for_export(&vol).unwrap();
        let _disconnect = Disconnect(nqn);
        let mut daemon = spawn_cubestord(&conf, &ctl);

        let mut args = vec!["attach", "--name", vol.as_str()];
        if let Some(q) = cli_queues {
            args.extend(["--io-queues", q]);
        }
        let attach = cubestorcli(&conf, &args);
        assert!(
            attach.status.success(),
            "nvme attach ({label}) failed: {}",
            String::from_utf8_lossy(&attach.stderr)
        );
        let want_io_queues = want_raw.min(cubestor::frontend::max_io_queues_for(cpus, threads));
        // /sys/class/nvme/nvmeX/queue_count includes the 1 admin queue.
        let queue_count = wait_nvme_queue_count(&vol, want_io_queues + 1, Duration::from_secs(2));
        assert_eq!(
            queue_count,
            want_io_queues + 1,
            "NVMe ({label}) queue_count mismatch"
        );

        assert!(cubestorcli(&conf, &["detach", "--name", &vol])
            .status
            .success());
        stop_cubestord(&mut daemon);
        let _ = fs::remove_dir_all(&root);
    }

    // 3. ublk: default 4, CLI override 6 (A2), and thread cap 2.
    for (label, threads, cli_queues, want_raw) in [
        ("default", 8usize, None, 4u16),
        ("override", 8usize, Some("6"), 6u16),
        ("thread-cap", 2usize, Some("6"), 2u16),
    ] {
        let root = PathBuf::from(format!(
            "/tmp/cubestor-ublk-ioq-{label}-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();
        let vol = format!("ublk-ioq-{label}");
        local::create(&root, &vol, 4 * 1024 * 1024, 0, 4096).unwrap();

        let listen = reserve_loopback_port();
        let ctl = root.join("cubestord.ctl");
        let conf = root.join("cubestord.conf");
        fs::write(
            &conf,
            format!(
                "[common]\nthreads = {threads}\ncontrol-socket = {}\n\n\
                 [frontend]\ntype = ublk\nlisten = {listen}\n\n\
                 [backend]\ntype = local\ndir = {}\n",
                ctl.display(),
                root.display()
            ),
        )
        .unwrap();

        let mut daemon = spawn_cubestord(&conf, &ctl);
        let mut args = vec!["attach", "--name", vol.as_str()];
        if let Some(q) = cli_queues {
            args.extend(["--io-queues", q]);
        }
        let attach = cubestorcli(&conf, &args);
        assert!(
            attach.status.success(),
            "ublk attach ({label}) failed: {}",
            String::from_utf8_lossy(&attach.stderr)
        );
        let dev = parse_device(&String::from_utf8_lossy(&attach.stdout));
        let dev_name = Path::new(&dev).file_name().unwrap().to_str().unwrap();
        let mq_count = fs::read_dir(format!("/sys/block/{dev_name}/mq"))
            .unwrap()
            .count() as u16;
        let want_io_queues = want_raw.min(cubestor::frontend::max_io_queues_for(cpus, threads));
        assert_eq!(
            mq_count, want_io_queues,
            "ublk ({label}) /sys/block/{dev_name}/mq count mismatch"
        );

        assert!(cubestorcli(&conf, &["detach", "--name", &vol])
            .status
            .success());
        stop_cubestord(&mut daemon);
        let _ = fs::remove_dir_all(&root);
    }
}

fn serve_mock_nbd_go(
    mut stream: std::net::TcpStream,
    size: u64,
    eflags: u16,
    min_block: u32,
    max_block: Option<u32>,
) {
    use cubestor::frontend::nbd::protocol::{
        NBD_FLAG_FIXED_NEWSTYLE, NBD_FLAG_NO_ZEROES, NBD_INFO_BLOCK_SIZE, NBD_INFO_EXPORT,
        NBD_MAGIC, NBD_NEW_VERSION, NBD_OPT_GO, NBD_REP_ACK, NBD_REP_INFO, NBD_REP_MAGIC,
    };

    let mut init = [0u8; 18];
    init[0..8].copy_from_slice(&NBD_MAGIC.to_be_bytes());
    init[8..16].copy_from_slice(&NBD_NEW_VERSION.to_be_bytes());
    let gflags = NBD_FLAG_FIXED_NEWSTYLE | NBD_FLAG_NO_ZEROES;
    init[16..18].copy_from_slice(&gflags.to_be_bytes());
    stream.write_all(&init).unwrap();

    let mut cflags = [0u8; 4];
    stream.read_exact(&mut cflags).unwrap();

    let mut opt_hdr = [0u8; 16];
    stream.read_exact(&mut opt_hdr).unwrap();
    let opt = u32::from_be_bytes(opt_hdr[8..12].try_into().unwrap());
    let len = u32::from_be_bytes(opt_hdr[12..16].try_into().unwrap()) as usize;
    assert_eq!(opt, NBD_OPT_GO);
    let mut payload = vec![0u8; len];
    if len > 0 {
        stream.read_exact(&mut payload).unwrap();
    }

    let send_reply = |s: &mut std::net::TcpStream, reply: u32, body: &[u8]| {
        let mut hdr = [0u8; 20];
        hdr[0..8].copy_from_slice(&NBD_REP_MAGIC.to_be_bytes());
        hdr[8..12].copy_from_slice(&NBD_OPT_GO.to_be_bytes());
        hdr[12..16].copy_from_slice(&reply.to_be_bytes());
        hdr[16..20].copy_from_slice(&(body.len() as u32).to_be_bytes());
        s.write_all(&hdr).unwrap();
        if !body.is_empty() {
            s.write_all(body).unwrap();
        }
    };

    let mut info_export = [0u8; 12];
    info_export[0..2].copy_from_slice(&NBD_INFO_EXPORT.to_be_bytes());
    info_export[2..10].copy_from_slice(&size.to_be_bytes());
    info_export[10..12].copy_from_slice(&eflags.to_be_bytes());
    send_reply(&mut stream, NBD_REP_INFO, &info_export);

    if let Some(max_io) = max_block {
        let mut info_bs = [0u8; 14];
        info_bs[0..2].copy_from_slice(&NBD_INFO_BLOCK_SIZE.to_be_bytes());
        info_bs[2..6].copy_from_slice(&min_block.to_be_bytes());
        info_bs[6..10].copy_from_slice(&min_block.to_be_bytes());
        info_bs[10..14].copy_from_slice(&max_io.to_be_bytes());
        send_reply(&mut stream, NBD_REP_INFO, &info_bs);
    }

    send_reply(&mut stream, NBD_REP_ACK, &[]);
}

#[test]
fn nbd_multi_conn_rejects_inconsistent_eflags_and_max_block() {
    use cubestor::frontend::nbd::protocol::{
        NBD_FLAG_CAN_MULTI_CONN, NBD_FLAG_HAS_FLAGS, NBD_FLAG_SEND_FLUSH,
    };

    if cubestor::frontend::online_cpus() < 2 {
        eprintln!("skipping multi-conn inconsistency test on 1-CPU host");
        return;
    }

    let base_flags = NBD_FLAG_HAS_FLAGS | NBD_FLAG_CAN_MULTI_CONN | NBD_FLAG_SEND_FLUSH;
    let cases = [
        (
            "drop-multi-conn",
            NBD_FLAG_HAS_FLAGS | NBD_FLAG_SEND_FLUSH,
            Some(1024 * 1024u32),
        ),
        (
            "drop-send-flush",
            NBD_FLAG_HAS_FLAGS | NBD_FLAG_CAN_MULTI_CONN,
            Some(1024 * 1024u32),
        ),
        ("smaller-max-block", base_flags, Some(128 * 1024u32)),
        ("missing-max-block", base_flags, None),
    ];

    for (label, second_flags, second_max_block) in cases {
        let root = PathBuf::from(format!(
            "/tmp/cubestor-nbd-mismatch-{label}-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let server = thread::spawn(move || {
            let (s1, _) = listener.accept().unwrap();
            serve_mock_nbd_go(s1, 4 * 1024 * 1024, base_flags, 4096, Some(1024 * 1024));
            let (s2, _) = listener.accept().unwrap();
            serve_mock_nbd_go(s2, 4 * 1024 * 1024, second_flags, 4096, second_max_block);
        });

        let conf = root.join("cubestord.conf");
        fs::write(
            &conf,
            format!(
                "[common]\nthreads = 8\n\n\
                 [frontend]\ntype = nbd\nlisten = {addr}\n\n\
                 [backend]\ntype = local\ndir = {}\n",
                root.display()
            ),
        )
        .unwrap();

        let out = cubestorcli(&conf, &["attach", "--name", "disk", "--io-queues", "2"]);
        server.join().unwrap();
        let _ = fs::remove_dir_all(&root);

        assert!(
            !out.status.success(),
            "case '{label}' unexpectedly succeeded: {}",
            String::from_utf8_lossy(&out.stdout)
        );
        let stderr = String::from_utf8_lossy(&out.stderr);
        assert!(
            stderr.contains("nbd multi-connection handshake returned inconsistent export metadata"),
            "case '{label}' unexpected stderr: {stderr}"
        );
    }
}
