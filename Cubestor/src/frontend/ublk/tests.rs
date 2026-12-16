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

use std::fs::{self, OpenOptions};
use std::io::{Read, Seek, SeekFrom, Write};
use std::net::TcpListener;
use std::os::fd::AsRawFd;
use std::path::PathBuf;
use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use super::server::compute_params;
use super::worker::select_least_loaded_workers;
use super::{
    force_detach_kernel_device, is_ublk_disk, list_bindings, parse_ublk_dev_id, read_binding,
    remove_binding, remove_binding_if_matches, rpc_attach, rpc_detach_dev, rpc_list, rpc_lookup,
    rpc_lookup_dev, ublk_block_sysfs_ino, write_binding, AttachRequest, UblkBinding, UblkConfig,
    UblkServer,
};
use crate::backend::local::{self, LocalBackend};
use crate::core::Backend;
use crate::ratelimit::RwLimit;

fn temp_dir(tag: &str) -> PathBuf {
    let dir = std::env::temp_dir().join(format!(
        "cubestor-ublk-{tag}-{}-{}",
        std::process::id(),
        SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    fs::create_dir_all(&dir).unwrap();
    dir
}

fn free_loopback_addr() -> std::net::SocketAddr {
    let l = TcpListener::bind("127.0.0.1:0").unwrap();
    l.local_addr().unwrap()
}

fn can_run_kernel_ublk() -> bool {
    // SAFETY: `geteuid` is always safe and read-only.
    let is_root = unsafe { libc::geteuid() } == 0;
    is_root
        && std::path::Path::new(super::uapi::UBLK_CONTROL_DEV).exists()
        && super::ctrl::UblkControl::open().is_ok()
}

#[test]
fn binding_roundtrip_and_name_parsers() {
    assert!(is_ublk_disk("ublkb0"));
    assert!(is_ublk_disk("ublkb2999"));
    assert!(!is_ublk_disk("ublkb"));
    assert!(!is_ublk_disk("ublkc0"));
    assert!(!is_ublk_disk("nbd0"));

    assert_eq!(parse_ublk_dev_id("/dev/ublkb42"), Some(42));
    assert_eq!(parse_ublk_dev_id("ublkb0"), Some(0));
    assert_eq!(parse_ublk_dev_id("/dev/nbd0"), None);

    let dir = temp_dir("bind");
    let b = UblkBinding {
        dev_id: 7,
        listen: "127.0.0.1:10810".to_string(),
        export: "vol-alpha".to_string(),
        readonly: true,
        io_queues: 8,
        queue_depth: 16,
        max_io_bytes: 524288,
        size: 16 * 1024 * 1024,
        blocksize: 4096,
        pid: 1234,
        sysfs_ino: 987654,
    };
    write_binding(&dir, &b).unwrap();
    assert_eq!(read_binding(&dir, 7), Some(b.clone()));
    assert_eq!(list_bindings(&dir), vec![b.clone()]);
    // Conditional removal keeps the file when sysfs_ino does not match.
    remove_binding_if_matches(&dir, 7, 111111);
    assert_eq!(read_binding(&dir, 7), Some(b.clone()));
    remove_binding_if_matches(&dir, 7, 987654);
    assert_eq!(read_binding(&dir, 7), None);

    // Backward-compatible decode of legacy binding files lacking `sysfs_ino`.
    let legacy = "version=1\ndev_id=3\nlisten=127.0.0.1:10810\nexport=old\nreadonly=0\npid=55\n";
    let decoded = UblkBinding::decode(legacy).unwrap();
    assert_eq!(decoded.dev_id, 3);
    assert_eq!(decoded.sysfs_ino, 0);

    let _ = fs::remove_dir_all(&dir);
}

#[test]
fn compute_params_clamps_large_physical_block_size() {
    let p = compute_params(
        64 * 1024 * 1024,
        512,
        1024 * 1024, // 1 MiB cubestor block_size > 512 KiB max_io_bytes
        512 * 1024,
        false,
        true,
        true,
        true,
    )
    .unwrap();
    assert_eq!(1u32 << p.basic.logical_bs_shift, 512);
    assert_eq!(1u32 << p.basic.physical_bs_shift, 512 * 1024);
    assert_eq!(p.discard.discard_granularity, 512 * 1024);
    assert_eq!(p.discard.max_write_zeroes_sectors, 1024);
}

#[test]
fn pick_workers_covers_all_queues_when_fewer_threads_than_queues() {
    // Pure unit test: no `io_uring_setup` syscall so it passes under default
    // Docker seccomp profiles.
    let picked = select_least_loaded_workers(&[0, 0], 0, 8);
    assert_eq!(picked.len(), 8);
    assert!(picked.iter().all(|&idx| idx < 2));
    assert_eq!(picked.iter().filter(|&&idx| idx == 0).count(), 4);
    assert_eq!(picked.iter().filter(|&&idx| idx == 1).count(), 4);

    // Least-loaded workers are chosen first with round-robin tie-breaking.
    let skewed = select_least_loaded_workers(&[5, 1, 3, 1], 2, 3);
    assert_eq!(skewed, vec![3, 1, 2]);
}

#[test]
fn ublk_end_to_end_io_and_restart_recovery() {
    if !can_run_kernel_ublk() {
        eprintln!("skipping kernel ublk test (requires root and /dev/ublk-control)");
        return;
    }

    let root = temp_dir("e2e");
    let vol_dir = root.join("vols");
    let bind_dir = root.join("bindings");
    let unified_dir = root.join("unified");
    fs::create_dir_all(&vol_dir).unwrap();
    fs::create_dir_all(&bind_dir).unwrap();
    fs::create_dir_all(&unified_dir).unwrap();

    local::create(&vol_dir, "disk0", 16 * 1024 * 1024, 0, 4096).unwrap();

    let listen = free_loopback_addr();
    let listen_str = listen.to_string();

    let backend: Arc<dyn Backend> = Arc::new(LocalBackend::open(&vol_dir, true).unwrap());
    let server = UblkServer::start(
        UblkConfig {
            listen,
            threads: Some(8),
            readonly: false,
            io_queues: 4,
            queue_depth: 16,
            bind_dir: bind_dir.clone(),
            bindings_dir: unified_dir.clone(),
            control_endpoint: "127.0.0.1:9100".to_string(),
        },
        backend,
    )
    .unwrap();

    let attached = rpc_attach(
        &listen_str,
        &AttachRequest {
            export: "disk0",
            dev_id: None,
            readonly: false,
            io_queues: Some(4),
            queue_depth: Some(16),
        },
    )
    .unwrap();
    let dev_id = attached.dev_id;
    let dev_path = attached.device.clone();

    // Ensure cleanup even on panic.
    struct Cleanup {
        dev_id: u32,
        bind_dir: PathBuf,
        root: PathBuf,
        active: bool,
    }
    impl Drop for Cleanup {
        fn drop(&mut self) {
            if self.active {
                let _ = force_detach_kernel_device(self.dev_id);
                remove_binding(&self.bind_dir, self.dev_id);
            }
            let _ = fs::remove_dir_all(&self.root);
        }
    }
    let mut cleanup = Cleanup {
        dev_id,
        bind_dir: bind_dir.clone(),
        root: root.clone(),
        active: true,
    };

    assert_eq!(rpc_lookup(&listen_str, "disk0").unwrap(), Some(dev_id));
    assert_eq!(
        rpc_lookup_dev(&listen_str, dev_id).unwrap(),
        Some("disk0".to_string())
    );
    assert_eq!(
        rpc_lookup_dev(&listen_str, dev_id.saturating_add(999)).unwrap(),
        None
    );
    assert_eq!(rpc_list(&listen_str).unwrap().len(), 1);

    // Verify unified `/run/cubestor/bindings/<major>:<minor>` record.
    let (major, minor) =
        crate::bindings::device_major_minor(std::path::Path::new(&dev_path)).unwrap();
    let unified1 = crate::bindings::read_binding(&unified_dir, major, minor).unwrap();
    assert_eq!(unified1.frontend, "ublk");
    assert_eq!(unified1.dev, format!("ublkb{dev_id}"));
    assert_eq!(unified1.export, "disk0");
    assert_eq!(unified1.instance, listen_str);
    assert_eq!(unified1.control, "127.0.0.1:9100");
    assert!(crate::bindings::verify_binding(&unified1));

    // Write + flush + read back through the kernel block device.
    let pattern = vec![0x5Au8; 64 * 1024];
    {
        let mut f = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&dev_path)
            .unwrap();
        f.seek(SeekFrom::Start(4096)).unwrap();
        f.write_all(&pattern).unwrap();
        f.sync_all().unwrap();
        // Drop page cache on the block device so read actually hits ublk.
        // SAFETY: `BLKFLSBUF` takes no pointer argument.
        unsafe {
            libc::ioctl(f.as_raw_fd(), 0x1261);
        }
        let mut readback = vec![0u8; pattern.len()];
        f.seek(SeekFrom::Start(4096)).unwrap();
        f.read_exact(&mut readback).unwrap();
        assert_eq!(readback, pattern);
    }

    // Graceful restart: shutdown server (keeps device QUIESCED), start new server,
    // verify automatic USER_RECOVERY takeover and continued I/O on the same `/dev/ublkbN`.
    server.shutdown();

    let backend2: Arc<dyn Backend> = Arc::new(LocalBackend::open(&vol_dir, true).unwrap());
    let server2 = UblkServer::start(
        UblkConfig {
            listen,
            threads: Some(8),
            readonly: false,
            io_queues: 4,
            queue_depth: 16,
            bind_dir: bind_dir.clone(),
            bindings_dir: unified_dir.clone(),
            control_endpoint: "127.0.0.1:9101".to_string(),
        },
        backend2,
    )
    .unwrap();

    assert_eq!(rpc_lookup(&listen_str, "disk0").unwrap(), Some(dev_id));
    assert_eq!(rpc_list(&listen_str).unwrap().len(), 1);

    let unified2 = crate::bindings::read_binding(&unified_dir, major, minor).unwrap();
    assert_eq!(unified2.gen, unified1.gen);
    assert_eq!(unified2.sysfs_ino, unified1.sysfs_ino);
    assert_eq!(unified2.control, "127.0.0.1:9101");
    assert!(crate::bindings::verify_binding(&unified2));

    let pattern2 = vec![0xA5u8; 32 * 1024];
    {
        let mut f = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&dev_path)
            .unwrap();
        // SAFETY: `BLKFLSBUF` invalidates kernel block device buffers.
        unsafe {
            libc::ioctl(f.as_raw_fd(), 0x1261);
        }
        let mut check1 = vec![0u8; pattern.len()];
        f.seek(SeekFrom::Start(4096)).unwrap();
        f.read_exact(&mut check1).unwrap();
        assert_eq!(check1, pattern);

        f.seek(SeekFrom::Start(128 * 1024)).unwrap();
        f.write_all(&pattern2).unwrap();
        f.sync_all().unwrap();
        // SAFETY: `BLKFLSBUF` invalidates kernel block device buffers.
        unsafe {
            libc::ioctl(f.as_raw_fd(), 0x1261);
        }
        let mut check2 = vec![0u8; pattern2.len()];
        f.seek(SeekFrom::Start(128 * 1024)).unwrap();
        f.read_exact(&mut check2).unwrap();
        assert_eq!(check2, pattern2);
    }

    let detached = rpc_detach_dev(&listen_str, dev_id).unwrap();
    assert_eq!(detached.len(), 1);
    assert_eq!(detached[0].dev_id, dev_id);
    assert_eq!(rpc_lookup(&listen_str, "disk0").unwrap(), None);
    assert_eq!(rpc_lookup_dev(&listen_str, dev_id).unwrap(), None);
    assert_eq!(read_binding(&bind_dir, dev_id), None);
    assert_eq!(
        crate::bindings::read_binding(&unified_dir, major, minor),
        None
    );
    cleanup.active = false;
    server2.shutdown();
}

#[test]
fn ublk_deferred_ratelimit_and_detach_drain() {
    if !can_run_kernel_ublk() {
        eprintln!("skipping kernel ublk ratelimit test (requires root and /dev/ublk-control)");
        return;
    }

    let root = temp_dir("ratelimit");
    let vol_dir = root.join("vols");
    let bind_dir = root.join("bindings");
    fs::create_dir_all(&vol_dir).unwrap();
    fs::create_dir_all(&bind_dir).unwrap();
    local::create(&vol_dir, "throttled", 8 * 1024 * 1024, 0, 4096).unwrap();

    let listen = free_loopback_addr();
    let listen_str = listen.to_string();
    let vol_limit = RwLimit::new(0, 0, 20, 0);
    let backend: Arc<dyn Backend> = Arc::new(
        LocalBackend::open_with_limits(&vol_dir, true, vol_limit, RwLimit::unlimited()).unwrap(),
    );
    let server = UblkServer::start(
        UblkConfig {
            listen,
            threads: Some(4),
            readonly: false,
            io_queues: 2,
            queue_depth: 16,
            bind_dir: bind_dir.clone(),
            bindings_dir: root.join("unified"),
            control_endpoint: String::new(),
        },
        backend,
    )
    .unwrap();

    let attached = rpc_attach(
        &listen_str,
        &AttachRequest {
            export: "throttled",
            dev_id: None,
            readonly: false,
            io_queues: Some(2),
            queue_depth: Some(16),
        },
    )
    .unwrap();
    let dev_id = attached.dev_id;

    struct Cleanup {
        dev_id: u32,
        bind_dir: PathBuf,
        root: PathBuf,
        active: bool,
    }
    impl Drop for Cleanup {
        fn drop(&mut self) {
            if self.active {
                let _ = force_detach_kernel_device(self.dev_id);
                remove_binding(&self.bind_dir, self.dev_id);
            }
            let _ = fs::remove_dir_all(&self.root);
        }
    }
    let mut cleanup = Cleanup {
        dev_id,
        bind_dir: bind_dir.clone(),
        root: root.clone(),
        active: true,
    };

    {
        let mut f = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&attached.device)
            .unwrap();
        let block = [0x33u8; 4096];
        for i in 0..25u64 {
            f.seek(SeekFrom::Start(i * 4096)).unwrap();
            f.write_all(&block).unwrap();
            f.sync_data().unwrap();
        }
    }

    let detached = rpc_detach_dev(&listen_str, dev_id).unwrap();
    assert_eq!(detached.len(), 1);
    cleanup.active = false;
    server.shutdown();
}

#[test]
fn ublk_readonly_write_zeroes_multi_disk_recovery_and_offline_escape() {
    if !can_run_kernel_ublk() {
        eprintln!("skipping kernel ublk multi-disk test (requires root and /dev/ublk-control)");
        return;
    }

    let root = temp_dir("multi");
    let vol_dir = root.join("vols");
    let bind_dir = root.join("bindings");
    fs::create_dir_all(&vol_dir).unwrap();
    fs::create_dir_all(&bind_dir).unwrap();

    const DISKS: usize = 6;
    for i in 0..DISKS {
        local::create(&vol_dir, &format!("vol{i}"), 8 * 1024 * 1024, 0, 4096).unwrap();
    }
    local::create(&vol_dir, "ro_vol", 4 * 1024 * 1024, 0, 4096).unwrap();

    let listen = free_loopback_addr();
    let listen_str = listen.to_string();

    let backend: Arc<dyn Backend> = Arc::new(LocalBackend::open(&vol_dir, true).unwrap());
    let server = UblkServer::start(
        UblkConfig {
            listen,
            threads: Some(8),
            readonly: false,
            io_queues: 4,
            queue_depth: 16,
            bind_dir: bind_dir.clone(),
            bindings_dir: root.join("unified"),
            control_endpoint: String::new(),
        },
        backend,
    )
    .unwrap();

    struct MultiCleanup {
        dev_ids: Vec<u32>,
        bind_dir: PathBuf,
        root: PathBuf,
    }
    impl Drop for MultiCleanup {
        fn drop(&mut self) {
            for &id in &self.dev_ids {
                let _ = force_detach_kernel_device(id);
                remove_binding(&self.bind_dir, id);
            }
            let _ = fs::remove_dir_all(&self.root);
        }
    }
    let mut cleanup = MultiCleanup {
        dev_ids: Vec::new(),
        bind_dir: bind_dir.clone(),
        root: root.clone(),
    };

    // Verify readonly device is marked read-only by the kernel and rejects writes.
    let ro = rpc_attach(
        &listen_str,
        &AttachRequest {
            export: "ro_vol",
            dev_id: None,
            readonly: true,
            io_queues: Some(2),
            queue_depth: Some(16),
        },
    )
    .unwrap();
    cleanup.dev_ids.push(ro.dev_id);
    assert!(ro.readonly);
    let ro_sysfs = fs::read_to_string(format!("/sys/block/ublkb{}/ro", ro.dev_id)).unwrap();
    assert_eq!(ro_sysfs.trim(), "1");
    {
        let write_res = OpenOptions::new()
            .write(true)
            .open(&ro.device)
            .and_then(|mut f| {
                f.write_all(&[0x42u8; 4096])?;
                f.sync_all()
            });
        assert!(
            write_res.is_err(),
            "write to read-only ublk device must fail"
        );
    }
    rpc_detach_dev(&listen_str, ro.dev_id).unwrap();
    cleanup.dev_ids.retain(|&id| id != ro.dev_id);

    // Attach 6 disks, write distinct patterns, verify BLKZEROOUT on disk 0.
    let mut attached = Vec::new();
    for i in 0..DISKS {
        let rep = rpc_attach(
            &listen_str,
            &AttachRequest {
                export: &format!("vol{i}"),
                dev_id: None,
                readonly: false,
                io_queues: Some(4),
                queue_depth: Some(16),
            },
        )
        .unwrap();
        cleanup.dev_ids.push(rep.dev_id);
        let mut f = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&rep.device)
            .unwrap();
        let pat = vec![(0x10 + i) as u8; 16 * 1024];
        f.seek(SeekFrom::Start(0)).unwrap();
        f.write_all(&pat).unwrap();
        f.sync_all().unwrap();
        if i == 0 {
            // BLKZEROOUT = _IO(0x12, 127) = 0x127f, arg = [offset: u64, len: u64]
            let range: [u64; 2] = [4096, 8192];
            // SAFETY: `BLKZEROOUT` reads a 2-element `[u64; 2]` byte range.
            let rc = unsafe { libc::ioctl(f.as_raw_fd(), 0x127f, range.as_ptr()) };
            assert_eq!(
                rc,
                0,
                "BLKZEROOUT failed: {}",
                std::io::Error::last_os_error()
            );
            // SAFETY: `BLKFLSBUF` flushes device buffers.
            unsafe {
                libc::ioctl(f.as_raw_fd(), 0x1261);
            }
            let mut verify = vec![0xffu8; 16 * 1024];
            f.seek(SeekFrom::Start(0)).unwrap();
            f.read_exact(&mut verify).unwrap();
            assert!(verify[..4096].iter().all(|&b| b == 0x10));
            assert!(verify[4096..12288].iter().all(|&b| b == 0));
            assert!(verify[12288..].iter().all(|&b| b == 0x10));
        }
        attached.push(rep);
    }

    // Restart daemon and verify parallel USER_RECOVERY of all 6 disks.
    server.shutdown();

    let backend2: Arc<dyn Backend> = Arc::new(LocalBackend::open(&vol_dir, true).unwrap());
    let server2 = UblkServer::start(
        UblkConfig {
            listen,
            threads: Some(8),
            readonly: false,
            io_queues: 4,
            queue_depth: 16,
            bind_dir: bind_dir.clone(),
            bindings_dir: root.join("unified"),
            control_endpoint: String::new(),
        },
        backend2,
    )
    .unwrap();

    assert_eq!(rpc_list(&listen_str).unwrap().len(), DISKS);
    for (i, rep) in attached.iter().enumerate() {
        let mut f = OpenOptions::new().read(true).open(&rep.device).unwrap();
        // SAFETY: `BLKFLSBUF` invalidates page cache.
        unsafe {
            libc::ioctl(f.as_raw_fd(), 0x1261);
        }
        let mut buf = vec![0u8; 16 * 1024];
        f.seek(SeekFrom::Start(0)).unwrap();
        f.read_exact(&mut buf).unwrap();
        if i == 0 {
            assert!(buf[..4096].iter().all(|&b| b == 0x10));
            assert!(buf[4096..12288].iter().all(|&b| b == 0));
            assert!(buf[12288..].iter().all(|&b| b == 0x10));
        } else {
            assert!(buf.iter().all(|&b| b == (0x10 + i) as u8));
        }
    }

    // Detach first 5 online, leave the 6th QUIESCED after shutdown and verify
    // offline escape-hatch `force_detach_kernel_device` cleans it up cleanly.
    for rep in &attached[..DISKS - 1] {
        rpc_detach_dev(&listen_str, rep.dev_id).unwrap();
        cleanup.dev_ids.retain(|&id| id != rep.dev_id);
    }
    let last = attached.last().unwrap();
    server2.shutdown();

    force_detach_kernel_device(last.dev_id).unwrap();
    remove_binding(&bind_dir, last.dev_id);
    cleanup.dev_ids.clear();
    assert!(!std::path::Path::new(&last.device).exists());
}

#[test]
fn ublk_recovery_fewer_threads_and_stale_sysfs_ino_guard() {
    if !can_run_kernel_ublk() {
        eprintln!("skipping kernel ublk fewer-threads recovery test");
        return;
    }

    let root = temp_dir("fewer-threads");
    let vol_dir = root.join("vols");
    let bind_dir = root.join("bindings");
    let unified_dir = root.join("unified");
    fs::create_dir_all(&vol_dir).unwrap();
    fs::create_dir_all(&bind_dir).unwrap();
    fs::create_dir_all(&unified_dir).unwrap();

    local::create(&vol_dir, "disk0", 16 * 1024 * 1024, 0, 4096).unwrap();
    local::create(&vol_dir, "disk1", 16 * 1024 * 1024, 0, 4096).unwrap();

    let listen = free_loopback_addr();
    let listen_str = listen.to_string();

    let backend: Arc<dyn Backend> = Arc::new(LocalBackend::open(&vol_dir, true).unwrap());
    let server = UblkServer::start(
        UblkConfig {
            listen,
            threads: Some(8),
            readonly: false,
            io_queues: 4,
            queue_depth: 16,
            bind_dir: bind_dir.clone(),
            bindings_dir: unified_dir.clone(),
            control_endpoint: String::new(),
        },
        backend,
    )
    .unwrap();

    let attached = rpc_attach(
        &listen_str,
        &AttachRequest {
            export: "disk0",
            dev_id: None,
            readonly: false,
            io_queues: Some(4),
            queue_depth: Some(16),
        },
    )
    .unwrap();
    let dev_id = attached.dev_id;

    struct Cleanup {
        dev_id: u32,
        bind_dir: PathBuf,
        root: PathBuf,
        active: bool,
    }
    impl Drop for Cleanup {
        fn drop(&mut self) {
            if self.active {
                let _ = force_detach_kernel_device(self.dev_id);
                remove_binding(&self.bind_dir, self.dev_id);
            }
            let _ = fs::remove_dir_all(&self.root);
        }
    }
    let mut cleanup = Cleanup {
        dev_id,
        bind_dir: bind_dir.clone(),
        root: root.clone(),
        active: true,
    };

    let binding = read_binding(&bind_dir, dev_id).unwrap();
    assert_ne!(binding.sysfs_ino, 0);
    assert_eq!(ublk_block_sysfs_ino(dev_id), Some(binding.sysfs_ino));

    let payload = vec![0x7Cu8; 32 * 1024];
    {
        let mut f = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&attached.device)
            .unwrap();
        f.seek(SeekFrom::Start(0)).unwrap();
        f.write_all(&payload).unwrap();
        f.sync_all().unwrap();
    }

    // Restart with ONLY 2 worker threads for a 4-queue device.
    server.shutdown();

    let backend2: Arc<dyn Backend> = Arc::new(LocalBackend::open(&vol_dir, true).unwrap());
    let server2 = UblkServer::start(
        UblkConfig {
            listen,
            threads: Some(2),
            readonly: false,
            io_queues: 4,
            queue_depth: 16,
            bind_dir: bind_dir.clone(),
            bindings_dir: unified_dir.clone(),
            control_endpoint: String::new(),
        },
        backend2,
    )
    .unwrap();

    assert_eq!(rpc_lookup(&listen_str, "disk0").unwrap(), Some(dev_id));
    {
        let mut f = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&attached.device)
            .unwrap();
        // SAFETY: `BLKFLSBUF` invalidates kernel page cache.
        unsafe {
            libc::ioctl(f.as_raw_fd(), 0x1261);
        }
        let mut check = vec![0u8; payload.len()];
        f.seek(SeekFrom::Start(0)).unwrap();
        f.read_exact(&mut check).unwrap();
        assert_eq!(check, payload);
    }

    // Verify stale sysfs_ino guard: restart with a tampered sysfs_ino in a separate
    // bind dir pointing at our QUIESCED dev_id and confirm the server refuses to hijack it.
    server2.shutdown();
    let fake_bind_dir = root.join("fake-bindings");
    fs::create_dir_all(&fake_bind_dir).unwrap();
    let mut tampered = read_binding(&bind_dir, dev_id).unwrap();
    tampered.export = "disk1".to_string();
    tampered.sysfs_ino = tampered.sysfs_ino.wrapping_add(1);
    write_binding(&fake_bind_dir, &tampered).unwrap();

    let backend3: Arc<dyn Backend> = Arc::new(LocalBackend::open(&vol_dir, true).unwrap());
    let server3 = UblkServer::start(
        UblkConfig {
            listen,
            threads: Some(2),
            readonly: false,
            io_queues: 4,
            queue_depth: 16,
            bind_dir: fake_bind_dir.clone(),
            bindings_dir: root.join("fake-unified"),
            control_endpoint: String::new(),
        },
        backend3,
    )
    .unwrap();
    assert_eq!(rpc_list(&listen_str).unwrap().len(), 0);
    assert_eq!(read_binding(&fake_bind_dir, dev_id), None);
    server3.shutdown();

    // Now recover legitimately from `bind_dir` and detach cleanly.
    let backend4: Arc<dyn Backend> = Arc::new(LocalBackend::open(&vol_dir, true).unwrap());
    let server4 = UblkServer::start(
        UblkConfig {
            listen,
            threads: Some(2),
            readonly: false,
            io_queues: 4,
            queue_depth: 16,
            bind_dir: bind_dir.clone(),
            bindings_dir: unified_dir.clone(),
            control_endpoint: String::new(),
        },
        backend4,
    )
    .unwrap();
    assert_eq!(rpc_lookup(&listen_str, "disk0").unwrap(), Some(dev_id));
    rpc_detach_dev(&listen_str, dev_id).unwrap();
    cleanup.active = false;
    server4.shutdown();
}
