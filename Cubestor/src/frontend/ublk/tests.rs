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

use super::server::{compute_params, open_backend_session};
use super::uapi::{
    UBLK_ATTR_FUA, UBLK_ATTR_READ_ONLY, UBLK_ATTR_VOLATILE_CACHE, UBLK_PARAM_TYPE_DISCARD,
};
use super::worker::select_least_loaded_workers;
use super::{
    force_detach_kernel_device, is_ublk_disk, list_bindings, parse_ublk_dev_id, read_binding,
    remove_binding, remove_binding_if_matches, rpc_attach, rpc_detach_dev, rpc_list, rpc_lookup,
    rpc_lookup_dev, ublk_block_sysfs_ino, write_binding, AttachRequest, UblkBinding, UblkConfig,
    UblkServer,
};
use crate::backend::local::{self, LocalBackend};
use crate::backend::overlay::{
    header_load, header_store, local_header_store, OverlayBackend, OverlayOptions,
    CUBESTOR_G_F_FULL, CUBESTOR_HEADER_SIZE, CUBESTOR_L_F_DELTA, CUBESTOR_L_F_READONLY,
    CUBESTOR_L_F_RECLAIMABLE, CUBESTOR_SYNC_UNSYNCED,
};
use crate::core::{Backend, Error, Extent, IoFlags, Result as CoreResult, Session, SessionInfo};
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

    // Read-only devices must not advertise write-cache, FUA, or discard/write-zeroes.
    let ro = compute_params(
        64 * 1024 * 1024,
        512,
        4096,
        512 * 1024,
        true,
        true,
        true,
        true,
    )
    .unwrap();
    assert_ne!(ro.basic.attrs & UBLK_ATTR_READ_ONLY, 0);
    assert_eq!(ro.basic.attrs & UBLK_ATTR_VOLATILE_CACHE, 0);
    assert_eq!(ro.basic.attrs & UBLK_ATTR_FUA, 0);
    assert_eq!(ro.types & UBLK_PARAM_TYPE_DISCARD, 0);
}

#[test]
fn open_backend_session_keeps_overlay_copy_up_for_readonly_attach_and_recovery() {
    let root = temp_dir("ro-copy-up");
    let local_dir = root.join("local");
    let shared_dir = root.join("shared");
    fs::create_dir_all(&local_dir).unwrap();
    fs::create_dir_all(&shared_dir).unwrap();

    // Populate shared baseline with three distinct 4 KiB pages.
    local::create(&shared_dir, "vol", 64 * 1024, 0, 4096).unwrap();
    {
        let sh = LocalBackend::open(&shared_dir, false).unwrap();
        let s = sh.open("vol", false).unwrap();
        s.pwrite(&[0x11u8; 4096], 0, IoFlags(0)).unwrap();
        s.pwrite(&[0x22u8; 4096], 4096, IoFlags(0)).unwrap();
        s.pwrite(&[0x33u8; 4096], 8192, IoFlags(0)).unwrap();
        s.flush().unwrap();
    }
    // Create thin local overlay image (FULL cleared, no pages cached yet).
    local::create(&local_dir, "vol", 64 * 1024, 0, 4096).unwrap();
    {
        let mut sh_hdr = [0u8; CUBESTOR_HEADER_SIZE];
        OpenOptions::new()
            .read(true)
            .open(shared_dir.join("vol"))
            .unwrap()
            .read_exact(&mut sh_hdr)
            .unwrap();
        let sh_info = header_load(&sh_hdr).unwrap();

        let mut lf = OpenOptions::new()
            .read(true)
            .write(true)
            .open(local_dir.join("vol"))
            .unwrap();
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        lf.read_exact(&mut raw).unwrap();
        let mut info = header_load(&raw).unwrap();
        info.uuid = sh_info.uuid;
        info.global_flags &= !CUBESTOR_G_F_FULL;
        info.local_flags |= CUBESTOR_L_F_DELTA;
        info.sync_state = CUBESTOR_SYNC_UNSYNCED;
        header_store(&mut raw, &info);
        lf.seek(SeekFrom::Start(0)).unwrap();
        lf.write_all(&raw).unwrap();
        let mut lraw = [0u8; CUBESTOR_HEADER_SIZE];
        local_header_store(&mut lraw, &info);
        lf.seek(SeekFrom::Start(info.local_header_begin)).unwrap();
        lf.write_all(&lraw).unwrap();
        lf.sync_all().unwrap();
    }

    let read_local_page = |offset: u64| -> Vec<u8> {
        let lb = LocalBackend::open(&local_dir, true).unwrap();
        let s = lb.open("vol", true).unwrap();
        let mut buf = vec![0u8; 4096];
        s.pread(&mut buf, offset, IoFlags(0)).unwrap();
        buf
    };

    // 1) Initial `attach --readonly` (daemon writable, device readonly):
    //    must keep overlay `shared-cache` copy-up active while marking the device read-only.
    {
        let overlay = OverlayBackend::open_with_options(
            &local_dir,
            &shared_dir,
            OverlayOptions {
                cache_shared: true,
                ..Default::default()
            },
        )
        .unwrap();
        let (session, effective_ro) = open_backend_session(&overlay, "vol", false, true).unwrap();
        assert!(effective_ro);
        let mut buf = vec![0u8; 4096];
        session.pread(&mut buf, 0, IoFlags(0)).unwrap();
        assert_eq!(buf, vec![0x11u8; 4096]);
        // Simulate `attach --readonly --reclaimable` marking local header flags while attached.
        overlay
            .set_local_flags("vol", CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE)
            .unwrap();
        session.flush().unwrap();
    }
    assert_eq!(
        read_local_page(0),
        vec![0x11u8; 4096],
        "read-only attach must copy-up shared page 0 into local"
    );
    assert_eq!(read_local_page(4096), vec![0u8; 4096]);

    // 2) `USER_RECOVERY` after daemon restart (`binding.readonly = true`, local has READONLY):
    //    must still open backend writable so `shared-cache` copy-up keeps working.
    {
        let overlay = OverlayBackend::open_with_options(
            &local_dir,
            &shared_dir,
            OverlayOptions {
                cache_shared: true,
                ..Default::default()
            },
        )
        .unwrap();
        let (session, effective_ro) = open_backend_session(&overlay, "vol", false, true).unwrap();
        assert!(effective_ro);
        assert_eq!(
            session
                .pwrite(&[0x99u8; 4096], 0, IoFlags(0))
                .unwrap_err()
                .errno,
            libc::EROFS
        );
        let mut buf = vec![0u8; 4096];
        session.pread(&mut buf, 4096, IoFlags(0)).unwrap();
        assert_eq!(buf, vec![0x22u8; 4096]);
        session.flush().unwrap();
    }
    assert_eq!(
        read_local_page(4096),
        vec![0x22u8; 4096],
        "USER_RECOVERY of read-only binding must keep copy-up active for page 1"
    );
    assert_eq!(read_local_page(8192), vec![0u8; 4096]);

    // 3) Daemon-level `--readonly` (`daemon_readonly = true`): must NOT copy-up.
    {
        let overlay = OverlayBackend::open_with_options(
            &local_dir,
            &shared_dir,
            OverlayOptions {
                cache_shared: true,
                ..Default::default()
            },
        )
        .unwrap();
        let (session, effective_ro) = open_backend_session(&overlay, "vol", true, true).unwrap();
        assert!(effective_ro);
        let mut buf = vec![0u8; 4096];
        session.pread(&mut buf, 8192, IoFlags(0)).unwrap();
        assert_eq!(buf, vec![0x33u8; 4096]);
    }
    assert_eq!(
        read_local_page(8192),
        vec![0u8; 4096],
        "daemon-level readonly must not copy-up page 2"
    );

    let _ = fs::remove_dir_all(&root);
}

#[test]
fn open_backend_session_falls_back_to_readonly_only_on_eacces_or_erofs() {
    use std::sync::Mutex;

    struct DummySession {
        writable: bool,
        stats: Arc<crate::stats::VolumeStats>,
    }
    impl Session for DummySession {
        fn volume_stats(&self) -> &crate::stats::VolumeStats {
            &self.stats
        }
        fn info(&self) -> SessionInfo {
            SessionInfo {
                virtual_size: 4096,
                min_block: 512,
                preferred_block: 4096,
                max_block: 4096,
                writable: self.writable,
                can_flush: self.writable,
                can_fua: self.writable,
                can_zero: self.writable,
                can_fast_zero: self.writable,
                can_extents: false,
                can_multi_conn: true,
            }
        }
        fn pread(&self, _buf: &mut [u8], _offset: u64, _flags: IoFlags) -> CoreResult<()> {
            Ok(())
        }
        fn pwrite(&self, _buf: &[u8], _offset: u64, _flags: IoFlags) -> CoreResult<()> {
            Ok(())
        }
        fn flush(&self) -> CoreResult<()> {
            Ok(())
        }
        fn flush_cache(&self) -> CoreResult<()> {
            Ok(())
        }
        fn write_zeroes(&self, _offset: u64, _len: u32, _flags: IoFlags) -> CoreResult<()> {
            Ok(())
        }
        fn extents(
            &self,
            _offset: u64,
            _len: u32,
            _flags: IoFlags,
            _out: &mut Vec<Extent>,
        ) -> CoreResult<()> {
            Ok(())
        }
    }

    struct StubBackend {
        rw_err: Option<i32>,
        calls: Mutex<Vec<bool>>,
    }
    impl Backend for StubBackend {
        fn name(&self) -> &'static str {
            "stub"
        }
        fn list_exports(&self) -> CoreResult<Vec<String>> {
            Ok(vec!["vol".to_string()])
        }
        fn open(&self, _export: &str, readonly: bool) -> CoreResult<Arc<dyn Session>> {
            self.calls.lock().unwrap().push(readonly);
            if !readonly {
                if let Some(errno) = self.rw_err {
                    return Err(Error::new(errno, "forced rw open error"));
                }
            }
            Ok(Arc::new(DummySession {
                writable: !readonly,
                stats: crate::stats::volume_stats("stub-vol"),
            }))
        }
        fn shutdown(&self) {}
    }

    for errno in [libc::EACCES, libc::EROFS, libc::EPERM] {
        let stub = StubBackend {
            rw_err: Some(errno),
            calls: Mutex::new(Vec::new()),
        };
        let (session, effective_ro) = open_backend_session(&stub, "vol", false, true).unwrap();
        assert!(effective_ro);
        assert!(!session.info().writable);
        assert_eq!(*stub.calls.lock().unwrap(), vec![false, true]);

        // Read-write device attach must NOT silently downgrade on EACCES/EROFS.
        let stub_rw = StubBackend {
            rw_err: Some(errno),
            calls: Mutex::new(Vec::new()),
        };
        let err = open_backend_session(&stub_rw, "vol", false, false)
            .err()
            .expect("rw attach must fail");
        assert_eq!(err.errno, errno);
        assert_eq!(*stub_rw.calls.lock().unwrap(), vec![false]);
    }

    // Transient EBUSY must propagate without falling back so USER_RECOVERY retries writable open.
    let stub_busy = StubBackend {
        rw_err: Some(libc::EBUSY),
        calls: Mutex::new(Vec::new()),
    };
    let err = open_backend_session(&stub_busy, "vol", false, true)
        .err()
        .expect("EBUSY must propagate");
    assert_eq!(err.errno, libc::EBUSY);
    assert_eq!(*stub_busy.calls.lock().unwrap(), vec![false]);

    // Daemon-level readonly opens readonly directly without attempting writable open.
    let stub_ro_daemon = StubBackend {
        rw_err: Some(libc::EACCES),
        calls: Mutex::new(Vec::new()),
    };
    let (session, effective_ro) =
        open_backend_session(&stub_ro_daemon, "vol", true, false).unwrap();
    assert!(effective_ro);
    assert!(!session.info().writable);
    assert_eq!(*stub_ro_daemon.calls.lock().unwrap(), vec![true]);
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
            max_io_size: None,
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
            max_io_size: None,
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
            max_io_size: None,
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
            max_io_size: None,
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
            max_io_size: None,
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
            max_io_size: None,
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
            max_io_size: None,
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
            max_io_size: None,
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
            max_io_size: None,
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

#[test]
fn ublk_kernel_readonly_overlay_copy_up_and_user_recovery() {
    if !can_run_kernel_ublk() {
        eprintln!(
            "skipping kernel ublk overlay copy-up test (requires root and /dev/ublk-control)"
        );
        return;
    }

    let root = temp_dir("ro-overlay-e2e");
    let local_dir = root.join("local");
    let shared_dir = root.join("shared");
    let bind_dir = root.join("bindings");
    let unified_dir = root.join("unified");
    fs::create_dir_all(&local_dir).unwrap();
    fs::create_dir_all(&shared_dir).unwrap();
    fs::create_dir_all(&bind_dir).unwrap();
    fs::create_dir_all(&unified_dir).unwrap();

    // 4 MiB volume; use offset 0 before recovery and offset 2 MiB after recovery
    // so kernel block readahead on offset 0 cannot prefetch the second page.
    const VOL_SIZE: u64 = 4 * 1024 * 1024;
    const OFF_BEFORE: u64 = 0;
    const OFF_AFTER: u64 = 2 * 1024 * 1024;

    local::create(&shared_dir, "ro_overlay", VOL_SIZE, 0, 4096).unwrap();
    {
        let sh = LocalBackend::open(&shared_dir, false).unwrap();
        let s = sh.open("ro_overlay", false).unwrap();
        s.pwrite(&[0x11u8; 4096], OFF_BEFORE, IoFlags(0)).unwrap();
        s.pwrite(&[0x22u8; 4096], OFF_AFTER, IoFlags(0)).unwrap();
        s.flush().unwrap();
    }
    local::create(&local_dir, "ro_overlay", VOL_SIZE, 0, 4096).unwrap();
    {
        let mut sh_hdr = [0u8; CUBESTOR_HEADER_SIZE];
        OpenOptions::new()
            .read(true)
            .open(shared_dir.join("ro_overlay"))
            .unwrap()
            .read_exact(&mut sh_hdr)
            .unwrap();
        let sh_info = header_load(&sh_hdr).unwrap();

        let mut lf = OpenOptions::new()
            .read(true)
            .write(true)
            .open(local_dir.join("ro_overlay"))
            .unwrap();
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        lf.read_exact(&mut raw).unwrap();
        let mut info = header_load(&raw).unwrap();
        info.uuid = sh_info.uuid;
        info.global_flags &= !CUBESTOR_G_F_FULL;
        info.local_flags |= CUBESTOR_L_F_DELTA;
        info.sync_state = CUBESTOR_SYNC_UNSYNCED;
        header_store(&mut raw, &info);
        lf.seek(SeekFrom::Start(0)).unwrap();
        lf.write_all(&raw).unwrap();
        let mut lraw = [0u8; CUBESTOR_HEADER_SIZE];
        local_header_store(&mut lraw, &info);
        lf.seek(SeekFrom::Start(info.local_header_begin)).unwrap();
        lf.write_all(&lraw).unwrap();
        lf.sync_all().unwrap();
    }

    let read_local_page = |offset: u64| -> Vec<u8> {
        let lb = LocalBackend::open(&local_dir, true).unwrap();
        let s = lb.open("ro_overlay", true).unwrap();
        let mut buf = vec![0u8; 4096];
        s.pread(&mut buf, offset, IoFlags(0)).unwrap();
        buf
    };

    let listen = free_loopback_addr();
    let listen_str = listen.to_string();

    struct Cleanup {
        dev_id: Option<u32>,
        bind_dir: PathBuf,
        root: PathBuf,
    }
    impl Drop for Cleanup {
        fn drop(&mut self) {
            if let Some(id) = self.dev_id {
                let _ = force_detach_kernel_device(id);
                remove_binding(&self.bind_dir, id);
            }
            let _ = fs::remove_dir_all(&self.root);
        }
    }
    let mut cleanup = Cleanup {
        dev_id: None,
        bind_dir: bind_dir.clone(),
        root: root.clone(),
    };

    // 1) Start ublk server with overlay `shared-cache = all`, attach read-only,
    //    verify write rejection + READONLY|RECLAIMABLE tagging + copy-up of OFF_BEFORE.
    let overlay1 = Arc::new(
        OverlayBackend::open_with_options(
            &local_dir,
            &shared_dir,
            OverlayOptions {
                cache_shared: true,
                ..Default::default()
            },
        )
        .unwrap(),
    );
    let server1 = UblkServer::start(
        UblkConfig {
            listen,
            threads: Some(4),
            readonly: false,
            io_queues: 2,
            queue_depth: 16,
            max_io_size: None,
            bind_dir: bind_dir.clone(),
            bindings_dir: unified_dir.clone(),
            control_endpoint: String::new(),
        },
        Arc::clone(&overlay1) as Arc<dyn Backend>,
    )
    .unwrap();

    let attached = rpc_attach(
        &listen_str,
        &AttachRequest {
            export: "ro_overlay",
            dev_id: None,
            readonly: true,
            io_queues: Some(2),
            queue_depth: Some(16),
        },
    )
    .unwrap();
    cleanup.dev_id = Some(attached.dev_id);
    assert!(attached.readonly);
    let ro_sysfs = fs::read_to_string(format!("/sys/block/ublkb{}/ro", attached.dev_id)).unwrap();
    assert_eq!(ro_sysfs.trim(), "1");

    // Kernel must reject writes on the read-only ublk device.
    assert!(OpenOptions::new()
        .write(true)
        .open(&attached.device)
        .and_then(|mut f| f.write_all(&[0x99u8; 4096]))
        .is_err());

    // Mark READONLY | RECLAIMABLE while attached, matching `attach --readonly --reclaimable`.
    overlay1
        .set_local_flags(
            "ro_overlay",
            CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE,
        )
        .unwrap();

    // Read OFF_BEFORE through /dev/ublkbN.
    {
        let mut f = OpenOptions::new()
            .read(true)
            .open(&attached.device)
            .unwrap();
        let mut buf = vec![0u8; 4096];
        f.seek(SeekFrom::Start(OFF_BEFORE)).unwrap();
        f.read_exact(&mut buf).unwrap();
        assert_eq!(buf, vec![0x11u8; 4096]);
    }

    // Quiesce via daemon shutdown and verify OFF_BEFORE copied up while OFF_AFTER did not.
    server1.shutdown();
    drop(overlay1);
    assert_eq!(
        read_local_page(OFF_BEFORE),
        vec![0x11u8; 4096],
        "initial kernel ublk --readonly attach must copy-up OFF_BEFORE into local"
    );
    assert_eq!(
        read_local_page(OFF_AFTER),
        vec![0u8; 4096],
        "OFF_AFTER must not be cached before USER_RECOVERY"
    );

    // 2) Restart ublk server to trigger real kernel USER_RECOVERY on the read-only binding,
    //    then read OFF_AFTER through the recovered /dev/ublkbN and verify copy-up still works.
    let overlay2 = Arc::new(
        OverlayBackend::open_with_options(
            &local_dir,
            &shared_dir,
            OverlayOptions {
                cache_shared: true,
                ..Default::default()
            },
        )
        .unwrap(),
    );
    let server2 = UblkServer::start(
        UblkConfig {
            listen,
            threads: Some(4),
            readonly: false,
            io_queues: 2,
            queue_depth: 16,
            max_io_size: None,
            bind_dir: bind_dir.clone(),
            bindings_dir: unified_dir.clone(),
            control_endpoint: String::new(),
        },
        Arc::clone(&overlay2) as Arc<dyn Backend>,
    )
    .unwrap();
    assert_eq!(
        rpc_lookup(&listen_str, "ro_overlay").unwrap(),
        Some(attached.dev_id)
    );
    assert!(OpenOptions::new()
        .write(true)
        .open(&attached.device)
        .and_then(|mut f| f.write_all(&[0x99u8; 4096]))
        .is_err());

    {
        let mut f = OpenOptions::new()
            .read(true)
            .open(&attached.device)
            .unwrap();
        let mut buf = vec![0u8; 4096];
        f.seek(SeekFrom::Start(OFF_AFTER)).unwrap();
        f.read_exact(&mut buf).unwrap();
        assert_eq!(buf, vec![0x22u8; 4096]);
    }

    rpc_detach_dev(&listen_str, attached.dev_id).unwrap();
    cleanup.dev_id = None;
    server2.shutdown();
    drop(overlay2);

    assert_eq!(
        read_local_page(OFF_AFTER),
        vec![0x22u8; 4096],
        "recovered kernel ublk read-only device must still copy-up OFF_AFTER into local"
    );
}

#[test]
fn ublk_max_io_size_config_validation_and_kernel_max_sectors() {
    let root = temp_dir("ublk-max-io");
    local::create(&root, "disk", 4 * 1024 * 1024, 0, 4096).unwrap();
    let backend: Arc<dyn Backend> = Arc::new(LocalBackend::open(&root, false).unwrap());
    let listen: std::net::SocketAddr = "127.0.0.1:0".parse().unwrap();

    // Invalid max_io_size must be rejected before touching /dev/ublk-control.
    let err = UblkServer::start(
        UblkConfig {
            listen,
            threads: Some(1),
            readonly: false,
            io_queues: 1,
            queue_depth: 16,
            max_io_size: Some(192 * 1024),
            bind_dir: root.join("bind"),
            bindings_dir: root.join("unified"),
            control_endpoint: String::new(),
        },
        Arc::clone(&backend),
    )
    .err()
    .expect("non-power-of-two max_io_size must fail");
    assert_eq!(err.errno, libc::EINVAL);

    if !can_run_kernel_ublk() {
        let _ = fs::remove_dir_all(&root);
        return;
    }

    struct MaxIoCleanup {
        dev_id: Option<u32>,
        bind_dir: PathBuf,
        root: PathBuf,
    }
    impl Drop for MaxIoCleanup {
        fn drop(&mut self) {
            if let Some(id) = self.dev_id {
                let _ = force_detach_kernel_device(id);
                remove_binding(&self.bind_dir, id);
            }
            let _ = fs::remove_dir_all(&self.root);
        }
    }
    let mut cleanup = MaxIoCleanup {
        dev_id: None,
        bind_dir: root.clone(),
        root: root.clone(),
    };

    for max_io in [64 * 1024u32, 256 * 1024u32, 1024 * 1024u32] {
        let bind_dir = root.join(format!("bind-{max_io}"));
        let unified_dir = root.join(format!("unified-{max_io}"));
        cleanup.bind_dir = bind_dir.clone();
        let server = UblkServer::start(
            UblkConfig {
                listen,
                threads: Some(2),
                readonly: false,
                io_queues: 2,
                queue_depth: 16,
                max_io_size: Some(max_io),
                bind_dir,
                bindings_dir: unified_dir,
                control_endpoint: String::new(),
            },
            Arc::clone(&backend),
        )
        .unwrap();
        let listen_str = server.bound_addr().to_string();
        let attached = rpc_attach(
            &listen_str,
            &AttachRequest {
                export: "disk",
                dev_id: None,
                readonly: false,
                io_queues: Some(2),
                queue_depth: Some(16),
            },
        )
        .unwrap();
        cleanup.dev_id = Some(attached.dev_id);
        let max_hw_kb: u32 = fs::read_to_string(format!(
            "/sys/block/ublkb{}/queue/max_hw_sectors_kb",
            attached.dev_id
        ))
        .unwrap()
        .trim()
        .parse()
        .unwrap();
        assert_eq!(
            max_hw_kb,
            max_io / 1024,
            "ublk max_hw_sectors_kb should match max_io_size={max_io}"
        );

        // Verify a 1 MiB write+read works on the kernel block device even when
        // max_io_size is 64 KiB (kernel splits cleanly to max_hw_sectors_kb).
        let io_len = 1024 * 1024usize;
        let payload: Vec<u8> = (0..io_len)
            .map(|i| ((i / 4096) as u8).wrapping_mul(13).wrapping_add(5))
            .collect();
        {
            let mut f = OpenOptions::new()
                .read(true)
                .write(true)
                .open(&attached.device)
                .unwrap();
            f.write_all(&payload).unwrap();
            f.sync_all().unwrap();
            f.seek(SeekFrom::Start(0)).unwrap();
            let mut got = vec![0u8; io_len];
            f.read_exact(&mut got).unwrap();
            assert_eq!(got, payload);
        }

        rpc_detach_dev(&listen_str, attached.dev_id).unwrap();
        cleanup.dev_id = None;
        server.shutdown();
    }
}
