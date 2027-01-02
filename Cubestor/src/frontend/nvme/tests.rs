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
use std::io::Read;
use std::net::TcpStream;
use std::os::fd::AsRawFd;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU32, Ordering};
use std::thread;
use std::time::Duration;

use super::controller::{export_from_nqn, nqn_for_export, DISCOVERY_NQN};
use super::server::{NvmeConfig, NvmeServer};
use super::wire::{self, Pdu};
use crate::backend::local::{self, LocalBackend};
use crate::core::{Backend, IoFlags};

static SEQ: AtomicU32 = AtomicU32::new(0);

struct Reply {
    status: u16,
    dw0: u32,
    data: Vec<u8>,
}

#[test]
fn tcp_discovery_and_read_write() {
    let id = SEQ.fetch_add(1, Ordering::Relaxed);
    let root = PathBuf::from(format!("/tmp/cubestor-nvme-{}-{id}", std::process::id()));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();
    let size = 8 * 1024 * 1024;
    local::create(&root, "disk", size, 0, 4096).unwrap();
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
        std::sync::Arc::new(backend),
    )
    .unwrap();
    let addr = server.bound_addr();
    let nqn = nqn_for_export("disk").unwrap();

    let discovery = TcpStream::connect(addr).unwrap();
    arm(&discovery);
    connect_queue(&discovery, DISCOVERY_NQN, 0, 0xffff, 1);
    enable(&discovery, 2);
    let log = get_log(&discovery, 3, 0x70, 0, 4096);
    assert_eq!(u64::from_le_bytes(log[8..16].try_into().unwrap()), 1);
    let advertised = c_str(&log[1024 + 256..1024 + 512]);
    assert_eq!(advertised, nqn);
    assert_eq!(export_from_nqn(&advertised), Some("disk"));
    assert_eq!(get_log(&discovery, 4, 0x70, 1024, 2048), log[1024..3072]);
    assert_eq!(get_log(&discovery, 5, 0x70, 4096, 512), [0; 512]);
    drop(discovery);

    let admin = TcpStream::connect(addr).unwrap();
    arm(&admin);
    let cntlid = connect_queue(&admin, &nqn, 0, 0xffff, 1);
    enable(&admin, 4);
    let id_ctrl = identify(&admin, 5, 1, 0);
    assert_eq!(
        u16::from_le_bytes(id_ctrl[78..80].try_into().unwrap()),
        cntlid
    );
    assert_eq!(id_ctrl[77], 5);
    assert_eq!(u32::from_le_bytes(id_ctrl[516..520].try_into().unwrap()), 1);
    assert_eq!(c_str(&id_ctrl[768..1024]), nqn);
    let id_ns = identify(&admin, 6, 0, 1);
    assert_eq!(
        u64::from_le_bytes(id_ns[0..8].try_into().unwrap()),
        size / 512
    );
    assert_eq!(id_ns[130], 9);
    assert_eq!(get_log(&admin, 7, 0x02, 0, 4096), [0; 4096]);

    let expected_max = crate::frontend::max_io_queues_for(crate::frontend::online_cpus(), 2);
    let expected_zero_based = 1u32.min(u32::from(expected_max.saturating_sub(1)));
    let queues = set_feature(&admin, 7, 0x07, 1);
    assert_eq!(queues & 0xffff, expected_zero_based);

    let io = TcpStream::connect(addr).unwrap();
    arm(&io);
    connect_queue(&io, &nqn, 1, cntlid, 8);

    // Unsupported Admin data-out must not tear down either queue. Pipeline
    // Keep Alive so a partial drain would also desynchronize the next command.
    let mut download = [0u8; 64];
    download[0] = 0x11;
    download[1] = 0x40;
    download[2] = 9;
    download[32..36].copy_from_slice(&8192u32.to_le_bytes());
    download[39] = wire::SGL_IN_CAPSULE;
    download[40..44].copy_from_slice(&2047u32.to_le_bytes());
    let mut keep_alive = [0u8; 64];
    keep_alive[0] = 0x18;
    keep_alive[2] = 10;
    wire::send_capsule_cmd(admin.as_raw_fd(), &download, &[0x55; 8192]).unwrap();
    wire::send_capsule_cmd(admin.as_raw_fd(), &keep_alive, &[]).unwrap();
    assert_eq!(recv(&admin).status, 0x4001);
    assert_eq!(recv(&admin).status, 0);

    let mut inline_data = vec![0xA5u8; 4096];
    inline_data[0] = 0x11;
    inline_data[4095] = 0x22;
    write_inline(&io, 9, 0, &inline_data);

    let mut r2t_data = vec![0x5Au8; 32 * 1024];
    r2t_data[0] = 0x33;
    let last = r2t_data.len() - 1;
    r2t_data[last] = 0x44;
    write_r2t(&io, 10, 8192 / 512, &r2t_data);

    let got = read_lba(&io, 11, 0, 4096);
    assert_eq!(got, inline_data);
    let got = read_lba(&io, 12, 8192 / 512, r2t_data.len());
    assert_eq!(got, r2t_data);
    command(&io, 13, 0, 1, &[], 0, 0);
    drop(io);
    drop(admin);

    drop(server);
    let backend = LocalBackend::open(&root, false).unwrap();
    let session = backend.open("disk", true).unwrap();
    let mut check = vec![0u8; 4096];
    session.pread(&mut check, 0, IoFlags::default()).unwrap();
    assert_eq!(check, inline_data);
    let _ = fs::remove_dir_all(&root);
}

#[test]
fn control_progress_with_blocked_io_and_fragmented_control_frames() {
    let id = SEQ.fetch_add(1, Ordering::Relaxed);
    let root =
        std::env::temp_dir().join(format!("cubestor-nvme-split-{}-{id}", std::process::id()));
    fs::create_dir(&root).unwrap();
    local::create(&root, "disk", 1024 * 1024, 0, 4096).unwrap();
    let server = NvmeServer::start(
        NvmeConfig {
            listen: "127.0.0.1:0".parse().unwrap(),
            threads: Some(1),
            conn_batch: 1,
            readonly: false,
            io_queues: 1,
            max_io_size: None,
        },
        std::sync::Arc::new(LocalBackend::open(&root, false).unwrap()),
    )
    .unwrap();
    let open = || {
        let s = TcpStream::connect(server.bound_addr()).unwrap();
        arm(&s);
        s
    };
    let admin = open();
    let nqn = nqn_for_export("disk").unwrap();
    let cntlid = connect_queue(&admin, &nqn, 0, 0xffff, 1);
    enable(&admin, 2);
    let io = open();
    connect_queue(&io, &nqn, 1, cntlid, 4);
    // Block the sole inline I/O worker inside read_exact.
    wire::send_all(io.as_raw_fd(), &[wire::CAPSULE_CMD, 0, 72]).unwrap();

    let mut slow = Vec::new();
    let mut keepalive = [0u8; 72];
    keepalive[..8].copy_from_slice(&[wire::CAPSULE_CMD, 0, 72, 0, 72, 0, 0, 0]);
    keepalive[8] = 0x18;
    for i in 0..8 {
        let s = open();
        connect_queue(&s, DISCOVERY_NQN, 0, 0xffff, 1);
        enable(&s, 2);
        let split = 3 + i * 8;
        wire::send_all(s.as_raw_fd(), &keepalive[..split]).unwrap();
        slow.push((s, split));
    }
    let mut partial = Vec::new();
    for _ in 0..8 {
        let s = open();
        wire::send_all(s.as_raw_fd(), &[wire::ICREQ, 0, 128, 0]).unwrap();
        partial.push(s);
    }
    let next = open();
    connect_queue(&next, DISCOVERY_NQN, 0, 0xffff, 1);
    enable(&next, 2);
    assert_eq!(identify(&admin, 5, 1, 0).len(), 4096);
    for (s, split) in slow {
        wire::send_all(s.as_raw_fd(), &keepalive[split..]).unwrap();
        assert_eq!(recv(&s).status, 0);
    }
    drop(admin);
    let mut io = io;
    assert_eq!(io.read(&mut [0]).unwrap(), 0);
    server.shutdown();
    local::delete(&root, "disk").unwrap();
    fs::remove_dir_all(root).unwrap();
}

#[test]
fn stalled_flush_and_fua_do_not_block_admin_or_complete_early() {
    use crate::core::{Extent, Result, Session, SessionInfo};
    use std::sync::{mpsc, Arc, Mutex};

    struct GatedBackend {
        local: LocalBackend,
        entered: mpsc::Sender<()>,
        resume: Arc<Mutex<mpsc::Receiver<()>>>,
    }
    struct GatedSession {
        inner: Arc<dyn Session>,
        entered: mpsc::Sender<()>,
        resume: Arc<Mutex<mpsc::Receiver<()>>>,
    }
    impl Backend for GatedBackend {
        fn name(&self) -> &'static str {
            "gated"
        }
        fn list_exports(&self) -> Result<Vec<String>> {
            self.local.list_exports()
        }
        fn open(&self, name: &str, ro: bool) -> Result<Arc<dyn Session>> {
            Ok(Arc::new(GatedSession {
                inner: self.local.open(name, ro)?,
                entered: self.entered.clone(),
                resume: self.resume.clone(),
            }))
        }
        fn shutdown(&self) {
            self.local.shutdown();
        }
    }
    impl GatedSession {
        fn wait(&self) {
            self.entered.send(()).unwrap();
            self.resume
                .lock()
                .unwrap()
                .recv_timeout(Duration::from_secs(8))
                .unwrap();
        }
    }
    impl Session for GatedSession {
        fn info(&self) -> SessionInfo {
            self.inner.info()
        }
        fn volume_stats(&self) -> &crate::stats::VolumeStats {
            self.inner.volume_stats()
        }
        fn pread(&self, buf: &mut [u8], off: u64, flags: IoFlags) -> Result<()> {
            self.inner.pread(buf, off, flags)
        }
        fn pwrite(&self, buf: &[u8], off: u64, flags: IoFlags) -> Result<()> {
            assert!(flags.contains(IoFlags::FUA));
            self.wait();
            self.inner.pwrite(buf, off, flags)
        }
        fn flush(&self) -> Result<()> {
            self.wait();
            self.inner.flush()
        }
        fn flush_cache(&self) -> Result<()> {
            self.inner.flush_cache()
        }
        fn write_zeroes(&self, off: u64, len: u32, flags: IoFlags) -> Result<()> {
            self.inner.write_zeroes(off, len, flags)
        }
        fn extents(&self, off: u64, len: u32, flags: IoFlags, out: &mut Vec<Extent>) -> Result<()> {
            self.inner.extents(off, len, flags, out)
        }
    }

    let id = SEQ.fetch_add(1, Ordering::Relaxed);
    let root = std::env::temp_dir().join(format!("cubestor-nvme-sync-{}-{id}", std::process::id()));
    fs::create_dir(&root).unwrap();
    for name in ["busy", "other"] {
        local::create(&root, name, 1024 * 1024, 0, 4096).unwrap();
    }
    let (entered, blocked) = mpsc::channel();
    let (release, resume) = mpsc::channel();
    let server = NvmeServer::start(
        NvmeConfig {
            listen: "127.0.0.1:0".parse().unwrap(),
            threads: Some(1),
            conn_batch: 1,
            readonly: false,
            io_queues: 1,
            max_io_size: None,
        },
        Arc::new(GatedBackend {
            local: LocalBackend::open(&root, false).unwrap(),
            entered,
            resume: Arc::new(Mutex::new(resume)),
        }),
    )
    .unwrap();
    let open = || {
        let s = TcpStream::connect(server.bound_addr()).unwrap();
        arm(&s);
        s
    };
    let admin = open();
    let nqn = nqn_for_export("busy").unwrap();
    let id = connect_queue(&admin, &nqn, 0, 0xffff, 1);
    enable(&admin, 2);
    let io = open();
    connect_queue(&io, &nqn, 1, id, 4);
    let other = open();
    for op in [0u8, 1] {
        let mut sqe = [0u8; 64];
        sqe[0] = op;
        sqe[1] = 0x40;
        sqe[2] = 5 + op;
        sqe[4] = 1;
        if op == 1 {
            sqe[32..36].copy_from_slice(&4096u32.to_le_bytes());
            sqe[39] = wire::SGL_IN_CAPSULE;
            sqe[48..52].copy_from_slice(&(7u32 | (1 << 30)).to_le_bytes());
        }
        wire::send_capsule_cmd(
            io.as_raw_fd(),
            &sqe,
            if op == 1 { &[42; 4096] } else { &[] },
        )
        .unwrap();
        blocked.recv_timeout(Duration::from_secs(3)).unwrap();
        if op == 0 {
            connect_queue(&other, &nqn_for_export("other").unwrap(), 0, 0xffff, 1);
            enable(&other, 2);
        }
        identify(&other, 4, 0, 1);
        command(&admin, 7, 0x18, 0, &[], 0, 0);
        io.set_nonblocking(true).unwrap();
        assert_eq!(
            io.peek(&mut [0]).unwrap_err().kind(),
            std::io::ErrorKind::WouldBlock
        );
        io.set_nonblocking(false).unwrap();
        release.send(()).unwrap();
        assert_eq!(recv(&io).status, 0);
    }
    assert_eq!(rw(&io, 8, 0x02, 0, &[0; 4096], false).data, [42; 4096]);
    server.shutdown();
    fs::remove_dir_all(root).unwrap();
}

#[test]
fn unknown_subsystem_is_rejected() {
    let id = SEQ.fetch_add(1, Ordering::Relaxed);
    let root = PathBuf::from(format!(
        "/tmp/cubestor-nvme-miss-{}-{id}",
        std::process::id()
    ));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();
    let backend = LocalBackend::open(&root, false).unwrap();
    let server = NvmeServer::start(
        NvmeConfig {
            listen: "127.0.0.1:0".parse().unwrap(),
            threads: Some(1),
            conn_batch: 1,
            readonly: false,
            io_queues: 1,
            max_io_size: None,
        },
        std::sync::Arc::new(backend),
    )
    .unwrap();
    let sock = TcpStream::connect(server.bound_addr()).unwrap();
    arm(&sock);
    wire::send_icreq(sock.as_raw_fd(), 0).unwrap();
    assert!(matches!(
        wire::read_pdu(sock.as_raw_fd()).unwrap(),
        Pdu::IcResp { .. }
    ));
    let reply = connect_raw(&sock, "nqn.2026-11.io.cubestor:missing", 0, 0xffff, 1, 0);
    assert_ne!(reply.status, 0);
    drop(sock);
    drop(server);
    let _ = fs::remove_dir_all(&root);
}

#[test]
fn icreq_digest_is_rejected() {
    let id = SEQ.fetch_add(1, Ordering::Relaxed);
    let root = PathBuf::from(format!(
        "/tmp/cubestor-nvme-digest-{}-{id}",
        std::process::id()
    ));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();
    let backend = LocalBackend::open(&root, false).unwrap();
    let server = NvmeServer::start(
        NvmeConfig {
            listen: "127.0.0.1:0".parse().unwrap(),
            threads: Some(1),
            conn_batch: 1,
            readonly: false,
            io_queues: 1,
            max_io_size: None,
        },
        std::sync::Arc::new(backend),
    )
    .unwrap();
    let sock = TcpStream::connect(server.bound_addr()).unwrap();
    arm(&sock);
    wire::send_icreq(sock.as_raw_fd(), 0x3).unwrap();
    assert!(
        wire::read_pdu(sock.as_raw_fd()).is_err(),
        "ICReq digest must be rejected"
    );
    drop(sock);
    drop(server);
    let _ = fs::remove_dir_all(&root);
}

#[test]
fn keep_alive_timeout_releases_the_volume() {
    let id = SEQ.fetch_add(1, Ordering::Relaxed);
    let root = PathBuf::from(format!(
        "/tmp/cubestor-nvme-kato-{}-{id}",
        std::process::id()
    ));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();
    local::create(&root, "disk", 1024 * 1024, 0, 4096).unwrap();
    let backend = LocalBackend::open(&root, false).unwrap();
    let server = NvmeServer::start(
        NvmeConfig {
            listen: "127.0.0.1:0".parse().unwrap(),
            threads: Some(1),
            conn_batch: 1,
            readonly: false,
            io_queues: 1,
            max_io_size: None,
        },
        std::sync::Arc::new(backend),
    )
    .unwrap();
    let addr = server.bound_addr();
    let nqn = nqn_for_export("disk").unwrap();
    let mut admin = TcpStream::connect(addr).unwrap();
    arm(&admin);
    wire::send_icreq(admin.as_raw_fd(), 0).unwrap();
    assert!(matches!(
        wire::read_pdu(admin.as_raw_fd()).unwrap(),
        Pdu::IcResp { .. }
    ));
    let reply = connect_raw(&admin, &nqn, 0, 0xffff, 1, 1_000);
    assert_eq!(reply.status, 0, "connect status {:#x}", reply.status);
    let cntlid = reply.dw0 as u16;
    enable(&admin, 4);
    let mut io = TcpStream::connect(addr).unwrap();
    arm(&io);
    connect_queue(&io, &nqn, 1, cntlid, 8);

    thread::sleep(Duration::from_millis(400));
    let _ = identify(&admin, 10, 1, 0);
    thread::sleep(Duration::from_millis(400));
    let _ = identify(&admin, 12, 1, 0);
    thread::sleep(Duration::from_millis(2_200));
    assert!(connection_closed(&mut admin));
    assert!(connection_closed(&mut io));
    let mut released = false;
    for _ in 0..20 {
        if local::delete(&root, "disk").is_ok() {
            released = true;
            break;
        }
        thread::sleep(Duration::from_millis(50));
    }
    assert!(released, "volume lock released after keep-alive timeout");
    drop(server);
    let _ = fs::remove_dir_all(&root);
}

#[test]
fn max_io_size_updates_mdts_icresp_and_allows_large_transfers() {
    let make_dir = |tag: &str| {
        let id = SEQ.fetch_add(1, Ordering::Relaxed);
        let root = PathBuf::from(format!("/tmp/cubestor-{tag}-{}-{id}", std::process::id()));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();
        root
    };

    // Reject non-power-of-two / out-of-range max_io_size at server start.
    let bad_root = make_dir("nvme-max-io-bad");
    local::create(&bad_root, "disk", 64 * 1024, 0, 4096).unwrap();
    let bad_backend = LocalBackend::open(&bad_root, false).unwrap();
    assert!(NvmeServer::start(
        NvmeConfig {
            listen: "127.0.0.1:0".parse().unwrap(),
            threads: Some(1),
            conn_batch: 1,
            readonly: false,
            io_queues: 1,
            max_io_size: Some(192 * 1024),
        },
        std::sync::Arc::new(bad_backend),
    )
    .is_err());
    let _ = fs::remove_dir_all(&bad_root);

    for (max_io, want_mdts) in [(512 * 1024u32, 7u8), (1024 * 1024u32, 8u8)] {
        let root = make_dir(&format!("nvme-max-io-{max_io}"));
        local::create(&root, "disk", 4 * 1024 * 1024, 0, 4096).unwrap();
        let backend = LocalBackend::open(&root, false).unwrap();
        let server = NvmeServer::start(
            NvmeConfig {
                listen: "127.0.0.1:0".parse().unwrap(),
                threads: Some(2),
                conn_batch: 2,
                readonly: false,
                io_queues: 2,
                max_io_size: Some(max_io),
            },
            std::sync::Arc::new(backend),
        )
        .unwrap();
        let addr = server.bound_addr();
        let nqn = nqn_for_export("disk").unwrap();

        let admin = TcpStream::connect(addr).unwrap();
        arm(&admin);
        wire::send_icreq(admin.as_raw_fd(), 0).unwrap();
        match wire::read_pdu_with_max(admin.as_raw_fd(), max_io as usize).unwrap() {
            Pdu::IcResp { digest, maxdata } => {
                assert_eq!(digest, 0);
                assert_eq!(maxdata, max_io);
            }
            other => panic!("unexpected {other:?}"),
        }
        let reply = connect_raw(&admin, &nqn, 0, 0xffff, 1, 0);
        assert_eq!(reply.status, 0);
        let cntlid = reply.dw0 as u16;
        enable(&admin, 2);
        let ctrl_id = identify(&admin, 4, 1, 0);
        assert_eq!(ctrl_id[77], want_mdts, "MDTS for max_io={max_io}");

        let io = TcpStream::connect(addr).unwrap();
        arm(&io);
        let _ = connect_queue(&io, &nqn, 1, cntlid, 5);

        // Full max_io_size R2T write + C2H read roundtrip (> 128 KiB default).
        let payload: Vec<u8> = (0..max_io as usize)
            .map(|i| ((i / 4096) as u8).wrapping_mul(31).wrapping_add(7))
            .collect();
        let nlb = (max_io / 512) - 1;
        let mut sqe = [0u8; 64];
        sqe[0] = 0x01;
        sqe[1] = 0x40;
        sqe[2..4].copy_from_slice(&10u16.to_le_bytes());
        sqe[4..8].copy_from_slice(&1u32.to_le_bytes());
        sqe[32..36].copy_from_slice(&max_io.to_le_bytes());
        sqe[39] = wire::SGL_TRANSPORT;
        sqe[48..52].copy_from_slice(&nlb.to_le_bytes());
        wire::send_capsule_cmd(io.as_raw_fd(), &sqe, &[]).unwrap();
        match wire::read_pdu_with_max(io.as_raw_fd(), max_io as usize).unwrap() {
            Pdu::R2t {
                cid: 10,
                ttag,
                offset: 0,
                length,
            } => {
                assert_eq!(length, max_io);
                wire::send_h2c(io.as_raw_fd(), 10, ttag, 0, &payload, true).unwrap();
            }
            other => panic!("expected R2T, got {other:?}"),
        }
        let wreply = recv_with_max(&io, max_io as usize);
        assert_eq!(wreply.status, 0, "large write status {:#x}", wreply.status);

        // Read back the full max_io_size in one NVMe Read command.
        let mut rsqe = [0u8; 64];
        rsqe[0] = 0x02;
        rsqe[1] = 0x40;
        rsqe[2..4].copy_from_slice(&11u16.to_le_bytes());
        rsqe[4..8].copy_from_slice(&1u32.to_le_bytes());
        rsqe[32..36].copy_from_slice(&max_io.to_le_bytes());
        rsqe[39] = wire::SGL_TRANSPORT;
        rsqe[48..52].copy_from_slice(&nlb.to_le_bytes());
        wire::send_capsule_cmd(io.as_raw_fd(), &rsqe, &[]).unwrap();
        let rreply = recv_with_max(&io, max_io as usize);
        assert_eq!(rreply.status, 0, "large read status {:#x}", rreply.status);
        assert_eq!(rreply.data, payload);

        drop(io);
        drop(admin);
        drop(server);
        let _ = fs::remove_dir_all(&root);
    }

    // Verify a request larger than configured max_io_size (64 KiB) is rejected,
    // while discovery Get Log Page (> 64 KiB) still succeeds.
    let small_root = make_dir("nvme-max-io-64k");
    local::create(&small_root, "disk", 512 * 1024, 0, 4096).unwrap();
    let small_backend = LocalBackend::open(&small_root, false).unwrap();
    let server = NvmeServer::start(
        NvmeConfig {
            listen: "127.0.0.1:0".parse().unwrap(),
            threads: Some(1),
            conn_batch: 1,
            readonly: false,
            io_queues: 1,
            max_io_size: Some(64 * 1024),
        },
        std::sync::Arc::new(small_backend),
    )
    .unwrap();
    let addr = server.bound_addr();
    let nqn = nqn_for_export("disk").unwrap();
    let admin = TcpStream::connect(addr).unwrap();
    arm(&admin);
    let cntlid = connect_queue(&admin, &nqn, 0, 0xffff, 1);
    enable(&admin, 2);
    assert_eq!(identify(&admin, 3, 1, 0)[77], 4); // 2^4 * 4 KiB = 64 KiB
    let io = TcpStream::connect(addr).unwrap();
    arm(&io);
    let _ = connect_queue(&io, &nqn, 1, cntlid, 4);
    let over = rw(&io, 5, 0x02, 0, &vec![0u8; 128 * 1024], false);
    assert_ne!(
        over.status, 0,
        "128 KiB read must fail when max_io_size=64 KiB"
    );
    // Discovery log > 64 KiB (e.g. 96 KiB request) must still succeed.
    let disc = TcpStream::connect(addr).unwrap();
    arm(&disc);
    let _ = connect_queue(&disc, DISCOVERY_NQN, 0, 0xffff, 1);
    enable(&disc, 2);
    let mut gsqe = [0u8; 64];
    gsqe[0] = 0x02; // Get Log Page
    gsqe[1] = 0x40;
    gsqe[2..4].copy_from_slice(&3u16.to_le_bytes());
    let log_len = 96 * 1024u32;
    gsqe[32..36].copy_from_slice(&log_len.to_le_bytes());
    gsqe[39] = wire::SGL_TRANSPORT;
    let numd = (log_len / 4) - 1;
    let cdw10 = 0x70u32 | ((numd & 0xffff) << 16);
    let cdw11 = numd >> 16;
    gsqe[40..44].copy_from_slice(&cdw10.to_le_bytes());
    gsqe[44..48].copy_from_slice(&cdw11.to_le_bytes());
    wire::send_capsule_cmd(disc.as_raw_fd(), &gsqe, &[]).unwrap();
    let greply = recv(&disc);
    assert_eq!(
        greply.status, 0,
        "96 KiB discovery Get Log Page must succeed even when max_io_size=64 KiB"
    );
    drop(disc);
    drop(io);
    drop(admin);
    drop(server);
    let _ = fs::remove_dir_all(&small_root);
}

#[test]
fn admin_disconnect_during_concurrent_io_connects_releases_volume_lock() {
    let id = SEQ.fetch_add(1, Ordering::Relaxed);
    let root = PathBuf::from(format!(
        "/tmp/cubestor-nvme-admin-race-{}-{id}",
        std::process::id()
    ));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();
    local::create(&root, "disk", 1024 * 1024, 0, 4096).unwrap();
    let backend = LocalBackend::open(&root, false).unwrap();
    let server = NvmeServer::start(
        NvmeConfig {
            listen: "127.0.0.1:0".parse().unwrap(),
            threads: Some(2),
            conn_batch: 4,
            readonly: false,
            io_queues: 4,
            max_io_size: None,
        },
        std::sync::Arc::new(backend),
    )
    .unwrap();
    let addr = server.bound_addr();
    let nqn = nqn_for_export("disk").unwrap();

    let mut admin = TcpStream::connect(addr).unwrap();
    arm(&admin);
    let mut cntlid = connect_queue(&admin, &nqn, 0, 0xffff, 1);

    for _round in 0..8 {
        enable(&admin, 2);

        let barrier = std::sync::Arc::new(std::sync::Barrier::new(5));
        let mut handles = Vec::with_capacity(4);
        for qid in 1..=4u16 {
            let nqn_c = nqn.clone();
            let barrier_c = std::sync::Arc::clone(&barrier);
            handles.push(thread::spawn(move || {
                let sock = TcpStream::connect(addr).unwrap();
                arm(&sock);
                wire::send_icreq(sock.as_raw_fd(), 0).unwrap();
                let _ = wire::read_pdu(sock.as_raw_fd());
                barrier_c.wait();
                // Send Connect concurrently with Admin disconnect; either succeeds
                // transiently or fails cleanly as the controller tears down.
                let mut sqe = [0u8; 64];
                sqe[0] = 0x7f;
                sqe[1] = 0x40;
                sqe[2..4].copy_from_slice(&(10 + qid).to_le_bytes());
                sqe[4] = 0x01;
                sqe[32..36].copy_from_slice(&1024u32.to_le_bytes());
                sqe[39] = wire::SGL_IN_CAPSULE;
                sqe[42..44].copy_from_slice(&qid.to_le_bytes());
                sqe[44..46].copy_from_slice(&31u16.to_le_bytes());
                sqe[46] = 1 << 2;
                let mut data = vec![0u8; 1024];
                data[16..18].copy_from_slice(&cntlid.to_le_bytes());
                put_str(&mut data[256..512], &nqn_c);
                put_str(
                    &mut data[512..768],
                    "nqn.2014-08.org.nvmexpress:uuid:cubestor-test",
                );
                let _ = wire::send_capsule_cmd(sock.as_raw_fd(), &sqe, &data);
                let _ = wire::read_pdu(sock.as_raw_fd());
                sock
            }));
        }

        barrier.wait();
        drop(admin);
        let io_socks: Vec<TcpStream> = handles.into_iter().map(|h| h.join().unwrap()).collect();

        // Exclusive volume lock must be released quickly so a new Admin client can remount.
        let mut next_admin = None;
        for _ in 0..40 {
            let probe = TcpStream::connect(addr).unwrap();
            arm(&probe);
            wire::send_icreq(probe.as_raw_fd(), 0).unwrap();
            if matches!(wire::read_pdu(probe.as_raw_fd()), Ok(Pdu::IcResp { .. })) {
                let reply = connect_raw(&probe, &nqn, 0, 0xffff, 1, 0);
                if reply.status == 0 {
                    next_admin = Some((probe, reply.dw0 as u16));
                    break;
                }
            }
            drop(probe);
            thread::sleep(Duration::from_millis(25));
        }
        let (probe, next_cntlid) = next_admin
            .expect("volume lock must be released after Admin disconnect so client can remount");
        drop(io_socks);
        admin = probe;
        cntlid = next_cntlid;
    }
    drop(admin);

    server.shutdown();
    local::delete(&root, "disk").expect("volume lock must be released after shutdown");
    let _ = fs::remove_dir_all(&root);
}

#[test]
fn server_shutdown_releases_active_volume_lock() {
    let id = SEQ.fetch_add(1, Ordering::Relaxed);
    let root = PathBuf::from(format!(
        "/tmp/cubestor-nvme-shutdown-lock-{}-{id}",
        std::process::id()
    ));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();
    local::create(&root, "disk", 1024 * 1024, 0, 4096).unwrap();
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
        std::sync::Arc::new(backend),
    )
    .unwrap();
    let addr = server.bound_addr();
    let nqn = nqn_for_export("disk").unwrap();

    let admin = TcpStream::connect(addr).unwrap();
    arm(&admin);
    let cntlid = connect_queue(&admin, &nqn, 0, 0xffff, 1);
    enable(&admin, 2);
    let io = TcpStream::connect(addr).unwrap();
    arm(&io);
    let _ = connect_queue(&io, &nqn, 1, cntlid, 5);

    // Shut down the server while client sockets are still open.
    server.shutdown();
    local::delete(&root, "disk")
        .expect("volume lock must be completely released after NvmeServer::shutdown");
    drop(io);
    drop(admin);
    let _ = fs::remove_dir_all(&root);
}

#[test]
fn multi_chunk_h2c_write_and_c2h_read_roundtrip() {
    let id = SEQ.fetch_add(1, Ordering::Relaxed);
    let root = PathBuf::from(format!(
        "/tmp/cubestor-nvme-multichunk-{}-{id}",
        std::process::id()
    ));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();
    local::create(&root, "disk", 1024 * 1024, 0, 4096).unwrap();
    let backend = LocalBackend::open(&root, false).unwrap();
    let server = NvmeServer::start(
        NvmeConfig {
            listen: "127.0.0.1:0".parse().unwrap(),
            threads: Some(2),
            conn_batch: 4,
            readonly: false,
            io_queues: 2,
            max_io_size: Some(64 * 1024),
        },
        std::sync::Arc::new(backend),
    )
    .unwrap();
    let addr = server.bound_addr();
    let nqn = nqn_for_export("disk").unwrap();

    let admin = TcpStream::connect(addr).unwrap();
    arm(&admin);
    let cntlid = connect_queue(&admin, &nqn, 0, 0xffff, 1);
    enable(&admin, 2);

    let io = TcpStream::connect(addr).unwrap();
    arm(&io);
    let _ = connect_queue(&io, &nqn, 1, cntlid, 3);

    // Send a 64 KiB R2T write split across 3 H2C PDUs (16 KiB + 24 KiB + 24 KiB).
    let payload: Vec<u8> = (0..64 * 1024)
        .map(|i| ((i / 512) as u8).wrapping_mul(17).wrapping_add(3))
        .collect();
    let nlb = (payload.len() as u32 / 512) - 1;
    let mut sqe = [0u8; 64];
    sqe[0] = 0x01;
    sqe[1] = 0x40;
    sqe[2..4].copy_from_slice(&20u16.to_le_bytes());
    sqe[4..8].copy_from_slice(&1u32.to_le_bytes());
    sqe[32..36].copy_from_slice(&(payload.len() as u32).to_le_bytes());
    sqe[39] = wire::SGL_TRANSPORT;
    sqe[48..52].copy_from_slice(&nlb.to_le_bytes());
    wire::send_capsule_cmd(io.as_raw_fd(), &sqe, &[]).unwrap();
    match wire::read_pdu(io.as_raw_fd()).unwrap() {
        Pdu::R2t {
            cid: 20,
            ttag,
            offset: 0,
            length,
        } => {
            assert_eq!(length as usize, payload.len());
            wire::send_h2c(io.as_raw_fd(), 20, ttag, 0, &payload[..16 * 1024], false).unwrap();
            wire::send_h2c(
                io.as_raw_fd(),
                20,
                ttag,
                16 * 1024,
                &payload[16 * 1024..40 * 1024],
                false,
            )
            .unwrap();
            wire::send_h2c(
                io.as_raw_fd(),
                20,
                ttag,
                40 * 1024,
                &payload[40 * 1024..],
                true,
            )
            .unwrap();
        }
        other => panic!("expected R2T, got {other:?}"),
    }
    let wreply = recv(&io);
    assert_eq!(wreply.status, 0);

    // Read back the 64 KiB and verify byte-for-byte integrity.
    let got = read_lba(&io, 21, 0, payload.len());
    assert_eq!(got, payload);

    // Multi-chunk C2H read completion: 128 KiB discovery Get Log Page with max_io_size=64 KiB
    // produces 2 C2H PDUs (64 KiB last=false + 64 KiB last=true) followed by CapsuleResp.
    let disc = TcpStream::connect(addr).unwrap();
    arm(&disc);
    let _ = connect_queue(&disc, DISCOVERY_NQN, 0, 0xffff, 1);
    enable(&disc, 2);
    let log_len = 128 * 1024u32;
    let mut gsqe = [0u8; 64];
    gsqe[0] = 0x02;
    gsqe[1] = 0x40;
    gsqe[2..4].copy_from_slice(&30u16.to_le_bytes());
    gsqe[32..36].copy_from_slice(&log_len.to_le_bytes());
    gsqe[39] = wire::SGL_TRANSPORT;
    let numd = (log_len / 4) - 1;
    gsqe[40..44].copy_from_slice(&(0x70u32 | ((numd & 0xffff) << 16)).to_le_bytes());
    gsqe[44..48].copy_from_slice(&(numd >> 16).to_le_bytes());
    wire::send_capsule_cmd(disc.as_raw_fd(), &gsqe, &[]).unwrap();

    match wire::read_pdu(disc.as_raw_fd()).unwrap() {
        Pdu::C2h {
            cid: 30,
            offset: 0,
            last: false,
            data,
        } => assert_eq!(data.len(), 64 * 1024),
        other => panic!("expected first C2H chunk, got {other:?}"),
    }
    match wire::read_pdu(disc.as_raw_fd()).unwrap() {
        Pdu::C2h {
            cid: 30,
            offset: 65536,
            last: true,
            data,
        } => assert_eq!(data.len(), 64 * 1024),
        other => panic!("expected second C2H chunk, got {other:?}"),
    }
    match wire::read_pdu(disc.as_raw_fd()).unwrap() {
        Pdu::CapsuleResp { cqe } => {
            let status = u16::from_le_bytes([cqe[14], cqe[15]]) >> 1;
            assert_eq!(status, 0);
        }
        other => panic!("expected CapsuleResp, got {other:?}"),
    }

    drop(disc);
    drop(io);
    drop(admin);
    drop(server);
    let _ = fs::remove_dir_all(&root);
}

fn connection_closed(stream: &mut TcpStream) -> bool {
    stream
        .set_read_timeout(Some(Duration::from_millis(200)))
        .unwrap();
    let mut buf = [0u8; 8];
    match stream.read(&mut buf) {
        Ok(0) | Err(_) => true,
        Ok(_) => false,
    }
}

fn arm(stream: &TcpStream) {
    stream
        .set_read_timeout(Some(Duration::from_secs(3)))
        .unwrap();
    stream
        .set_write_timeout(Some(Duration::from_secs(3)))
        .unwrap();
}

fn connect_queue(stream: &TcpStream, nqn: &str, qid: u16, cntlid: u16, cid: u16) -> u16 {
    wire::send_icreq(stream.as_raw_fd(), 0).unwrap();
    match wire::read_pdu(stream.as_raw_fd()).unwrap() {
        Pdu::IcResp { digest, maxdata } => {
            assert_eq!(digest, 0);
            assert!(maxdata >= 4096);
        }
        other => panic!("unexpected {other:?}"),
    }
    let reply = connect_raw(stream, nqn, qid, cntlid, cid, 0);
    assert_eq!(
        reply.status, 0,
        "connect qid {qid} status {:#x}",
        reply.status
    );
    reply.dw0 as u16
}

fn connect_raw(
    stream: &TcpStream,
    nqn: &str,
    qid: u16,
    cntlid: u16,
    cid: u16,
    kato_ms: u32,
) -> Reply {
    let mut sqe = [0u8; 64];
    sqe[0] = 0x7f;
    sqe[1] = 0x40;
    sqe[2..4].copy_from_slice(&cid.to_le_bytes());
    sqe[4] = 0x01;
    sqe[32..36].copy_from_slice(&1024u32.to_le_bytes());
    sqe[39] = wire::SGL_IN_CAPSULE;
    sqe[42..44].copy_from_slice(&qid.to_le_bytes());
    sqe[44..46].copy_from_slice(&31u16.to_le_bytes());
    sqe[46] = 1 << 2;
    sqe[48..52].copy_from_slice(&kato_ms.to_le_bytes());
    let mut data = vec![0u8; 1024];
    data[16..18].copy_from_slice(&cntlid.to_le_bytes());
    put_str(&mut data[256..512], nqn);
    put_str(
        &mut data[512..768],
        "nqn.2014-08.org.nvmexpress:uuid:cubestor-test",
    );
    wire::send_capsule_cmd(stream.as_raw_fd(), &sqe, &data).unwrap();
    recv(stream)
}

fn enable(stream: &TcpStream, cid: u16) {
    let cc = 1u32 | (6 << 16) | (4 << 20);
    property(stream, cid, 0x00, 0x14, cc);
    let csts = property(stream, cid + 1, 0x04, 0x1c, 0);
    assert_eq!(csts.dw0 & 1, 1);
}

fn property(stream: &TcpStream, cid: u16, fctype: u8, offset: u32, value: u32) -> Reply {
    let mut sqe = [0u8; 64];
    sqe[0] = 0x7f;
    sqe[1] = 0x40;
    sqe[2..4].copy_from_slice(&cid.to_le_bytes());
    sqe[4] = fctype;
    sqe[44..48].copy_from_slice(&offset.to_le_bytes());
    sqe[48..52].copy_from_slice(&value.to_le_bytes());
    wire::send_capsule_cmd(stream.as_raw_fd(), &sqe, &[]).unwrap();
    let reply = recv(stream);
    assert_eq!(
        reply.status, 0,
        "property {fctype:#x} status {:#x}",
        reply.status
    );
    reply
}

fn identify(stream: &TcpStream, cid: u16, cns: u8, nsid: u32) -> Vec<u8> {
    let reply = command(stream, cid, 0x06, nsid, &[], u32::from(cns), 0);
    assert_eq!(reply.data.len(), 4096);
    reply.data
}

fn get_log(stream: &TcpStream, cid: u16, lid: u8, offset: u64, len: usize) -> Vec<u8> {
    let numd = (len / 4) as u32 - 1;
    let mut sqe = [0u8; 64];
    sqe[0] = 0x02;
    sqe[1] = 0x40;
    sqe[2..4].copy_from_slice(&cid.to_le_bytes());
    sqe[32..36].copy_from_slice(&(len as u32).to_le_bytes());
    sqe[39] = wire::SGL_TRANSPORT;
    sqe[40..44].copy_from_slice(&(u32::from(lid) | (numd << 16)).to_le_bytes());
    sqe[48..52].copy_from_slice(&(offset as u32).to_le_bytes());
    sqe[52..56].copy_from_slice(&((offset >> 32) as u32).to_le_bytes());
    wire::send_capsule_cmd(stream.as_raw_fd(), &sqe, &[]).unwrap();
    let reply = recv(stream);
    assert_eq!(reply.status, 0, "get log status {:#x}", reply.status);
    assert_eq!(reply.data.len(), len);
    reply.data
}

fn set_feature(stream: &TcpStream, cid: u16, fid: u8, value: u32) -> u32 {
    let reply = command(stream, cid, 0x09, 0, &[], u32::from(fid), value);
    reply.dw0
}

fn write_inline(stream: &TcpStream, cid: u16, slba: u64, data: &[u8]) {
    let reply = rw(stream, cid, 0x01, slba, data, true);
    assert_eq!(reply.status, 0, "inline write {:#x}", reply.status);
}

fn write_r2t(stream: &TcpStream, cid: u16, slba: u64, data: &[u8]) {
    let nlb = (data.len() as u32 / 512) - 1;
    let mut sqe = [0u8; 64];
    sqe[0] = 0x01;
    sqe[1] = 0x40;
    sqe[2..4].copy_from_slice(&cid.to_le_bytes());
    sqe[4..8].copy_from_slice(&1u32.to_le_bytes());
    sqe[32..36].copy_from_slice(&(data.len() as u32).to_le_bytes());
    sqe[39] = wire::SGL_TRANSPORT;
    sqe[40..44].copy_from_slice(&(slba as u32).to_le_bytes());
    sqe[44..48].copy_from_slice(&((slba >> 32) as u32).to_le_bytes());
    sqe[48..52].copy_from_slice(&nlb.to_le_bytes());
    wire::send_capsule_cmd(stream.as_raw_fd(), &sqe, &[]).unwrap();
    match wire::read_pdu(stream.as_raw_fd()).unwrap() {
        Pdu::R2t {
            cid: got,
            ttag,
            offset,
            length,
        } => {
            assert_eq!(got, cid);
            assert_eq!(offset, 0);
            assert_eq!(length as usize, data.len());
            wire::send_h2c(stream.as_raw_fd(), cid, ttag, 0, data, true).unwrap();
        }
        other => panic!("expected R2T, got {other:?}"),
    }
    let reply = recv(stream);
    assert_eq!(reply.status, 0, "r2t write {:#x}", reply.status);
}

fn read_lba(stream: &TcpStream, cid: u16, slba: u64, len: usize) -> Vec<u8> {
    let reply = rw(stream, cid, 0x02, slba, &vec![0u8; len], false);
    assert_eq!(reply.status, 0, "read {:#x}", reply.status);
    assert_eq!(reply.data.len(), len);
    reply.data
}

fn rw(stream: &TcpStream, cid: u16, opcode: u8, slba: u64, data: &[u8], inline: bool) -> Reply {
    let nlb = (data.len() as u32 / 512) - 1;
    let mut sqe = [0u8; 64];
    sqe[0] = opcode;
    sqe[1] = 0x40;
    sqe[2..4].copy_from_slice(&cid.to_le_bytes());
    sqe[4..8].copy_from_slice(&1u32.to_le_bytes());
    sqe[32..36].copy_from_slice(&(data.len() as u32).to_le_bytes());
    sqe[39] = if inline {
        wire::SGL_IN_CAPSULE
    } else {
        wire::SGL_TRANSPORT
    };
    sqe[40..44].copy_from_slice(&(slba as u32).to_le_bytes());
    sqe[44..48].copy_from_slice(&((slba >> 32) as u32).to_le_bytes());
    sqe[48..52].copy_from_slice(&nlb.to_le_bytes());
    let payload = if inline { data } else { &[][..] };
    wire::send_capsule_cmd(stream.as_raw_fd(), &sqe, payload).unwrap();
    recv(stream)
}

fn command(
    stream: &TcpStream,
    cid: u16,
    opcode: u8,
    nsid: u32,
    data: &[u8],
    cdw10: u32,
    cdw11: u32,
) -> Reply {
    let mut sqe = [0u8; 64];
    sqe[0] = opcode;
    sqe[1] = 0x40;
    sqe[2..4].copy_from_slice(&cid.to_le_bytes());
    sqe[4..8].copy_from_slice(&nsid.to_le_bytes());
    if opcode == 0x06 {
        sqe[32..36].copy_from_slice(&4096u32.to_le_bytes());
        sqe[39] = wire::SGL_TRANSPORT;
    }
    sqe[40..44].copy_from_slice(&cdw10.to_le_bytes());
    sqe[44..48].copy_from_slice(&cdw11.to_le_bytes());
    wire::send_capsule_cmd(stream.as_raw_fd(), &sqe, data).unwrap();
    let reply = recv(stream);
    assert_eq!(
        reply.status, 0,
        "opcode {opcode:#x} status {:#x}",
        reply.status
    );
    reply
}

fn recv(stream: &TcpStream) -> Reply {
    recv_with_max(stream, wire::MAX_TRANSFER)
}

fn recv_with_max(stream: &TcpStream, max_transfer: usize) -> Reply {
    let mut data = Vec::new();
    loop {
        match wire::read_pdu_with_max(stream.as_raw_fd(), max_transfer) {
            Ok(Pdu::C2h { data: chunk, .. }) => data.extend_from_slice(&chunk),
            Ok(Pdu::CapsuleResp { cqe }) => {
                return Reply {
                    status: u16::from_le_bytes([cqe[14], cqe[15]]) >> 1,
                    dw0: u32::from_le_bytes(cqe[0..4].try_into().unwrap()),
                    data,
                };
            }
            Ok(other) => panic!("unexpected pdu {other:?}"),
            Err(err) => panic!("recv failed: {err}"),
        }
    }
}

fn put_str(dst: &mut [u8], src: &str) {
    dst.fill(0);
    let n = src.len().min(dst.len() - 1);
    dst[..n].copy_from_slice(&src.as_bytes()[..n]);
}

fn c_str(raw: &[u8]) -> String {
    let end = raw.iter().position(|&b| b == 0).unwrap_or(raw.len());
    String::from_utf8_lossy(&raw[..end]).into_owned()
}

#[test]
fn nvme_set_queues_caps_to_min_online_cpus_and_worker_threads() {
    let id = SEQ.fetch_add(1, Ordering::Relaxed);
    let root = PathBuf::from(format!(
        "/tmp/cubestor-nvme-qcap-{}-{id}",
        std::process::id()
    ));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();
    local::create(&root, "disk", 1024 * 1024, 0, 4096).unwrap();
    let backend = LocalBackend::open(&root, false).unwrap();
    let threads = 2usize;
    let server = NvmeServer::start(
        NvmeConfig {
            listen: "127.0.0.1:0".parse().unwrap(),
            threads: Some(threads),
            conn_batch: 4,
            readonly: false,
            // Configured default is 1, while runtime cap is min(online_cpus, threads).
            io_queues: 1,
            max_io_size: None,
        },
        std::sync::Arc::new(backend),
    )
    .unwrap();
    let addr = server.bound_addr();
    let nqn = nqn_for_export("disk").unwrap();

    let admin = TcpStream::connect(addr).unwrap();
    arm(&admin);
    let cntlid = connect_queue(&admin, &nqn, 0, 0xffff, 1);
    enable(&admin, 2);

    let expected_max =
        crate::frontend::max_io_queues_for(crate::frontend::online_cpus(), threads) as u32;
    // Requesting far more queues than worker threads is capped to min(online_cpus, threads).
    let granted_hi = set_feature(&admin, 3, 0x07, 15);
    assert_eq!((granted_hi & 0xffff) + 1, expected_max);
    // Requesting 1 queue succeeds and is returned by Get Features.
    let granted_lo = set_feature(&admin, 4, 0x07, 0);
    assert_eq!(granted_lo & 0xffff, 0);
    // Re-raise up to expected_max (exceeding cfg.io_queues=1 when online_cpus >= 2) and connect.
    let granted_again = set_feature(&admin, 5, 0x07, expected_max - 1);
    assert_eq!((granted_again & 0xffff) + 1, expected_max);

    let mut io_conns = Vec::new();
    for qid in 1..=(expected_max as u16) {
        let io = TcpStream::connect(addr).unwrap();
        arm(&io);
        connect_queue(&io, &nqn, qid, cntlid, 10 + qid);
        io_conns.push(io);
    }
    // Connecting beyond the granted queue count must fail.
    let extra = TcpStream::connect(addr).unwrap();
    arm(&extra);
    wire::send_icreq(extra.as_raw_fd(), 0).unwrap();
    assert!(matches!(
        wire::read_pdu(extra.as_raw_fd()).unwrap(),
        Pdu::IcResp { .. }
    ));
    let reply = connect_raw(&extra, &nqn, (expected_max as u16) + 1, cntlid, 99, 0);
    assert_ne!(reply.status, 0);

    drop(extra);
    drop(io_conns);
    drop(admin);
    drop(server);
    let _ = fs::remove_dir_all(&root);
}
