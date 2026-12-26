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

//! Integration tests for `cubestord` and `cubestorcli`.

use std::cell::RefCell;
use std::fs;
use std::io::{Read, Write};
use std::net::{TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::Arc;
use std::thread;
use std::time::{Duration, Instant};

use cubestor::backend::overlay::format::{
    alloc_page_count, chunk_alloc_bitmap_begin, chunk_data_begin, chunk_meta_begin, cubestor_block,
    cubestor_is_block, volume_image_len, CubestorInfo as CubestorHeader, CUBESTOR_ABSENT,
    CUBESTOR_BLOCK_SIZE, CUBESTOR_DATA_ALIGNMENT, CUBESTOR_FROM_SHARED, CUBESTOR_G_F_FULL,
    CUBESTOR_G_F_JOURNAL, CUBESTOR_HEADER_SIZE, CUBESTOR_L_F_DELTA, CUBESTOR_L_F_FALLBACK,
    CUBESTOR_L_F_FOLLOW, CUBESTOR_L_INCOMPAT_BLOCK_REMAP, CUBESTOR_METADATA_ALIGNMENT,
    CUBESTOR_OFF_ENDIAN, CUBESTOR_OFF_MAGIC, CUBESTOR_ZERO, EXTENT_HOLE, EXTENT_ZERO,
};
use cubestor::backend::overlay::OverlayBackend;
use cubestor::config;
use cubestor::frontend::nbd::protocol::*;
use cubestor::frontend::nbd::{NbdConfig, NbdServer};

static TEST_SEQ: AtomicU32 = AtomicU32::new(0);

struct TestEnv {
    root: PathBuf,
    local: PathBuf,
    shared: PathBuf,
    /// May change when `start_server` retries after EADDRINUSE.
    listen: RefCell<String>,
}

impl TestEnv {
    fn new(tag: &str) -> Self {
        let id = TEST_SEQ.fetch_add(1, Ordering::Relaxed);
        let root =
            std::env::temp_dir().join(format!("cubestor-ut-{}-{}-{}", std::process::id(), tag, id));
        let _ = fs::remove_dir_all(&root);
        let local = root.join("local");
        let shared = root.join("shared");
        fs::create_dir_all(&local).unwrap();
        fs::create_dir_all(&shared).unwrap();
        Self {
            root,
            local,
            shared,
            listen: RefCell::new(Self::ephemeral_listen()),
        }
    }

    fn ephemeral_listen() -> String {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let listen = listener.local_addr().unwrap().to_string();
        drop(listener);
        listen
    }

    fn listen(&self) -> String {
        self.listen.borrow().clone()
    }

    fn start_server(&self, follow_enabled: bool, readonly: bool) -> NbdServer {
        // Port is reserved with bind(0)+drop, so parallel tests (or a quick
        // restart) can steal it. Retry with a fresh ephemeral port on EADDRINUSE.
        for attempt in 0..64 {
            let backend = OverlayBackend::open(&self.local, &self.shared, follow_enabled)
                .expect("open overlay");
            let addr = self.listen();
            match NbdServer::start(
                NbdConfig {
                    listen: addr.parse().unwrap(),
                    threads: Some(8),
                    conn_batch: 4,
                    readonly,
                    max_io_size: None,
                },
                Arc::new(backend),
            ) {
                Ok(server) => return server,
                Err(err) if err.errno == libc::EADDRINUSE => {
                    *self.listen.borrow_mut() = Self::ephemeral_listen();
                    thread::sleep(Duration::from_millis(2 + attempt as u64));
                }
                Err(err) => panic!("start server: {err:?}"),
            }
        }
        panic!("start server: exhausted EADDRINUSE retries");
    }
}

impl Drop for TestEnv {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.root);
    }
}

fn cli_bin() -> PathBuf {
    PathBuf::from(env!("CARGO_BIN_EXE_cubestorcli"))
}

fn srv_bin() -> PathBuf {
    PathBuf::from(env!("CARGO_BIN_EXE_cubestord"))
}

fn run_cli(args: &[&str]) -> (i32, String, String) {
    let out = Command::new(cli_bin())
        .args(args)
        .output()
        .expect("spawn cubestorcli");
    (
        out.status.code().unwrap_or(-1),
        String::from_utf8_lossy(&out.stdout).into_owned(),
        String::from_utf8_lossy(&out.stderr).into_owned(),
    )
}

struct NbdTestClient {
    sock: TcpStream,
    size: u64,
    eflags: u16,
    structured: bool,
}

impl NbdTestClient {
    fn connect(addr: &str, export: &str, structured: bool) -> Self {
        let mut sock = TcpStream::connect(addr).unwrap();
        let mut init = [0u8; 18];
        sock.read_exact(&mut init).unwrap();
        assert_eq!(
            u64::from_be_bytes(init[0..8].try_into().unwrap()),
            NBD_MAGIC
        );
        let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
        sock.write_all(&cflags.to_be_bytes()).unwrap();

        if structured {
            Self::send_opt(&mut sock, NBD_OPT_STRUCTURED_REPLY, &[]);
            let (rep, _) = Self::recv_opt(&mut sock);
            assert_eq!(rep, NBD_REP_ACK);

            let ctx = b"base:allocation";
            let nb = export.as_bytes();
            let mut m = Vec::new();
            m.extend_from_slice(&(nb.len() as u32).to_be_bytes());
            m.extend_from_slice(nb);
            m.extend_from_slice(&1u32.to_be_bytes());
            m.extend_from_slice(&(ctx.len() as u32).to_be_bytes());
            m.extend_from_slice(ctx);
            Self::send_opt(&mut sock, NBD_OPT_SET_META_CONTEXT, &m);
            loop {
                let (r, _) = Self::recv_opt(&mut sock);
                if r == NBD_REP_ACK {
                    break;
                }
                assert_eq!(r & 0x8000_0000, 0);
            }
        }

        let nb = export.as_bytes();
        let mut go = Vec::new();
        go.extend_from_slice(&(nb.len() as u32).to_be_bytes());
        go.extend_from_slice(nb);
        go.extend_from_slice(&0u16.to_be_bytes());
        Self::send_opt(&mut sock, NBD_OPT_GO, &go);

        let mut size = 0;
        let mut eflags = 0;
        loop {
            let (rep, body) = Self::recv_opt(&mut sock);
            if rep == NBD_REP_ACK {
                break;
            }
            assert_eq!(rep & 0x8000_0000, 0, "GO failed: {rep:#x}");
            if rep == NBD_REP_INFO && body.len() >= 12 {
                let info = u16::from_be_bytes([body[0], body[1]]);
                if info == NBD_INFO_EXPORT {
                    size = u64::from_be_bytes(body[2..10].try_into().unwrap());
                    eflags = u16::from_be_bytes([body[10], body[11]]);
                }
            }
        }

        Self {
            sock,
            size,
            eflags,
            structured,
        }
    }

    fn send_opt(sock: &mut TcpStream, opt: u32, data: &[u8]) {
        let mut hdr = [0u8; 16];
        hdr[0..8].copy_from_slice(&NBD_NEW_VERSION.to_be_bytes());
        hdr[8..12].copy_from_slice(&opt.to_be_bytes());
        hdr[12..16].copy_from_slice(&(data.len() as u32).to_be_bytes());
        sock.write_all(&hdr).unwrap();
        if !data.is_empty() {
            sock.write_all(data).unwrap();
        }
    }

    fn recv_opt(sock: &mut TcpStream) -> (u32, Vec<u8>) {
        let mut hdr = [0u8; 20];
        sock.read_exact(&mut hdr).unwrap();
        assert_eq!(
            u64::from_be_bytes(hdr[0..8].try_into().unwrap()),
            NBD_REP_MAGIC
        );
        let rep = u32::from_be_bytes(hdr[12..16].try_into().unwrap());
        let len = u32::from_be_bytes(hdr[16..20].try_into().unwrap()) as usize;
        let mut body = vec![0u8; len];
        if len > 0 {
            sock.read_exact(&mut body).unwrap();
        }
        (rep, body)
    }

    fn pwrite(&mut self, offset: u64, data: &[u8], flags: u16) -> u32 {
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[4..6].copy_from_slice(&flags.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_WRITE.to_be_bytes());
        req[8..16].copy_from_slice(&42u64.to_be_bytes());
        req[16..24].copy_from_slice(&offset.to_be_bytes());
        req[24..28].copy_from_slice(&(data.len() as u32).to_be_bytes());
        self.sock.write_all(&req).unwrap();
        self.sock.write_all(data).unwrap();
        self.recv_simple_err(42)
    }

    fn pread(&mut self, offset: u64, count: u32) -> Result<Vec<u8>, u32> {
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[4..6].copy_from_slice(&0u16.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_READ.to_be_bytes());
        req[8..16].copy_from_slice(&99u64.to_be_bytes());
        req[16..24].copy_from_slice(&offset.to_be_bytes());
        req[24..28].copy_from_slice(&count.to_be_bytes());
        self.sock.write_all(&req).unwrap();

        if !self.structured {
            let err = self.recv_simple_err(99);
            if err != 0 {
                return Err(err);
            }
            let mut buf = vec![0u8; count as usize];
            self.sock.read_exact(&mut buf).unwrap();
            Ok(buf)
        } else {
            let mut out = vec![0u8; count as usize];
            loop {
                let mut sh = [0u8; 20];
                self.sock.read_exact(&mut sh).unwrap();
                assert_eq!(
                    u32::from_be_bytes(sh[0..4].try_into().unwrap()),
                    NBD_STRUCTURED_REPLY_MAGIC
                );
                let rflags = u16::from_be_bytes([sh[4], sh[5]]);
                let rtype = u16::from_be_bytes([sh[6], sh[7]]);
                let len = u32::from_be_bytes(sh[16..20].try_into().unwrap()) as usize;
                let mut body = vec![0u8; len];
                self.sock.read_exact(&mut body).unwrap();
                if (rtype & 0x8000) != 0 {
                    return Err(u32::from_be_bytes(body[0..4].try_into().unwrap()));
                }
                if rtype == NBD_REPLY_TYPE_OFFSET_DATA {
                    let at = u64::from_be_bytes(body[0..8].try_into().unwrap());
                    let rel = (at - offset) as usize;
                    out[rel..rel + (len - 8)].copy_from_slice(&body[8..]);
                }
                if (rflags & NBD_REPLY_FLAG_DONE) != 0 {
                    break;
                }
            }
            Ok(out)
        }
    }

    fn cmd_nodata(&mut self, cmd: u16, offset: u64, count: u32, flags: u16) -> u32 {
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[4..6].copy_from_slice(&flags.to_be_bytes());
        req[6..8].copy_from_slice(&cmd.to_be_bytes());
        req[8..16].copy_from_slice(&77u64.to_be_bytes());
        req[16..24].copy_from_slice(&offset.to_be_bytes());
        req[24..28].copy_from_slice(&count.to_be_bytes());
        self.sock.write_all(&req).unwrap();
        self.recv_simple_err(77)
    }

    fn block_status(
        &mut self,
        offset: u64,
        count: u32,
        flags: u16,
    ) -> Result<Vec<(u32, u32)>, u32> {
        assert!(self.structured);
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[4..6].copy_from_slice(&flags.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_BLOCK_STATUS.to_be_bytes());
        req[8..16].copy_from_slice(&88u64.to_be_bytes());
        req[16..24].copy_from_slice(&offset.to_be_bytes());
        req[24..28].copy_from_slice(&count.to_be_bytes());
        self.sock.write_all(&req).unwrap();

        let mut extents = Vec::new();
        loop {
            let mut sh = [0u8; 20];
            self.sock.read_exact(&mut sh).unwrap();
            assert_eq!(
                u32::from_be_bytes(sh[0..4].try_into().unwrap()),
                NBD_STRUCTURED_REPLY_MAGIC
            );
            let rflags = u16::from_be_bytes([sh[4], sh[5]]);
            let rtype = u16::from_be_bytes([sh[6], sh[7]]);
            let cookie = u64::from_be_bytes(sh[8..16].try_into().unwrap());
            assert_eq!(cookie, 88);
            let len = u32::from_be_bytes(sh[16..20].try_into().unwrap()) as usize;
            let mut body = vec![0u8; len];
            self.sock.read_exact(&mut body).unwrap();
            if (rtype & 0x8000) != 0 {
                return Err(u32::from_be_bytes(body[0..4].try_into().unwrap()));
            }
            if rtype == NBD_REPLY_TYPE_BLOCK_STATUS {
                let mut pos = 4usize;
                while pos + 8 <= body.len() {
                    let elen = u32::from_be_bytes(body[pos..pos + 4].try_into().unwrap());
                    let eflags = u32::from_be_bytes(body[pos + 4..pos + 8].try_into().unwrap());
                    extents.push((elen, eflags));
                    pos += 8;
                }
            }
            if (rflags & NBD_REPLY_FLAG_DONE) != 0 {
                break;
            }
        }
        Ok(extents)
    }

    fn recv_simple_err(&mut self, want_cookie: u64) -> u32 {
        let mut rep = [0u8; 16];
        self.sock.read_exact(&mut rep).unwrap();
        assert_eq!(
            u32::from_be_bytes(rep[0..4].try_into().unwrap()),
            NBD_SIMPLE_REPLY_MAGIC
        );
        let err = u32::from_be_bytes(rep[4..8].try_into().unwrap());
        let cookie = u64::from_be_bytes(rep[8..16].try_into().unwrap());
        assert_eq!(cookie, want_cookie);
        err
    }

    fn disconnect(mut self) {
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_DISC.to_be_bytes());
        let _ = self.sock.write_all(&req);
    }

    fn go_status(addr: &str, export: &str) -> u32 {
        let mut sock = TcpStream::connect(addr).unwrap();
        let mut init = [0u8; 18];
        sock.read_exact(&mut init).unwrap();
        let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
        sock.write_all(&cflags.to_be_bytes()).unwrap();
        let nb = export.as_bytes();
        let mut go = Vec::new();
        go.extend_from_slice(&(nb.len() as u32).to_be_bytes());
        go.extend_from_slice(nb);
        go.extend_from_slice(&0u16.to_be_bytes());
        Self::send_opt(&mut sock, NBD_OPT_GO, &go);
        loop {
            let (rep, _) = Self::recv_opt(&mut sock);
            if rep == NBD_REP_ACK || (rep & 0x8000_0000) != 0 {
                return rep;
            }
        }
    }
}

#[test]
fn test_overlay_create_writes_local_and_keeps_shared_when_local_exists() {
    let env = TestEnv::new("create-pair");
    let shared = env.shared.to_str().unwrap();
    let local = env.local.to_str().unwrap();
    fs::write(env.local.join("fresh"), b"stale-local").unwrap();

    let (rc, out, err) = run_cli(&[
        "create",
        "--size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "fresh",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("and "));
    assert!(env.shared.join("fresh").is_file());
    assert!(env.local.join("fresh").metadata().unwrap().len() > 4);
    let shared_hdr = fs::read(env.shared.join("fresh")).unwrap();
    let shared_raw: [u8; CUBESTOR_HEADER_SIZE] =
        shared_hdr[..CUBESTOR_HEADER_SIZE].try_into().unwrap();
    let shared_info = CubestorHeader::load(&shared_raw).unwrap();
    let local_info = image_header(&env.local.join("fresh"));
    assert_eq!(shared_info.uuid, [0u8; 16]);
    assert_ne!(local_info.uuid, [0u8; 16]);
    assert_eq!(local_info.base_uuid, [0u8; 16]);

    let srv = env.start_server(true, false);
    let mut c = NbdTestClient::connect(&env.listen(), "fresh", false);
    assert_eq!(c.size, 8192);
    let page = c.pread(0, 4096).unwrap();
    assert_eq!(page, vec![0u8; 4096]);
    c.disconnect();
    srv.shutdown();

    fs::write(env.local.join("fresh"), b"keep-me").unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "fresh",
    ]);
    assert_ne!(rc, 0, "create replaced an existing shared volume");
    assert!(err.contains("already exists"), "{err}");
    assert_eq!(fs::read(env.local.join("fresh")).unwrap(), b"keep-me");
}

#[test]
fn test_create_journal_size_is_included_in_data_begin() {
    let env = TestEnv::new("create-journal");
    let shared = env.shared.to_str().unwrap();
    let local = env.local.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "4096",
        "--journal-size",
        "1000",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "bad",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("multiple of 4096"), "{err}");

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "4096",
        "--journal-size",
        "65536",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(
        err.contains("journal recording is not implemented"),
        "{err}"
    );
    let local_info = image_header(&env.local.join("vol"));
    let shared_hdr = fs::read(env.shared.join("vol")).unwrap();
    let shared_raw: [u8; CUBESTOR_HEADER_SIZE] =
        shared_hdr[..CUBESTOR_HEADER_SIZE].try_into().unwrap();
    let shared_info = CubestorHeader::load(&shared_raw).unwrap();
    assert_eq!(local_info.journal_size, 65536);
    assert_eq!(
        local_info.global_flags & CUBESTOR_G_F_JOURNAL,
        CUBESTOR_G_F_JOURNAL
    );
    assert_eq!(local_info.local_flags, 0);
    assert_eq!(shared_info.journal_size, 65536);
    assert_eq!(
        shared_info.global_flags & CUBESTOR_G_F_JOURNAL,
        CUBESTOR_G_F_JOURNAL
    );
    assert_eq!(local_info.data_begin, shared_info.data_begin);
    assert!(local_info.data_begin > 65536);
    assert_eq!(local_info.data_begin % (64 * 1024), 0);
}

#[test]
fn test_create_records_configured_block_size() {
    let env = TestEnv::new("block-size");
    let shared = env.shared.to_str().unwrap();
    let local = env.local.to_str().unwrap();

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "4096",
        "--block-size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "bad",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("multiple"), "{err}");

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "16384",
        "--block-size",
        "3000",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "bad",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("block size"), "{err}");

    let (rc, out, err) = run_cli(&[
        "create",
        "--size",
        "16384",
        "--block-size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "wide",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("block_size 8192"), "{out}");

    let shared_info = image_header(&env.shared.join("wide"));
    let local_info = image_header(&env.local.join("wide"));
    assert_eq!(shared_info.block_size, 8192);
    assert_eq!(local_info.block_size, 8192);
    assert_eq!(shared_info.virtual_size / shared_info.block_size as u64, 2);
    assert_eq!(shared_info.chunk_count, 1);
    assert_eq!(shared_info.nentries, shared_info.chunk_blocks);
    assert_eq!(shared_info.data_begin % 8192, 0);
    assert_eq!(
        shared_info.data_begin % CUBESTOR_DATA_ALIGNMENT,
        0,
        "data must be 64 KiB aligned"
    );
    assert_eq!(
        shared_info.alloc_bitmap_begin % CUBESTOR_METADATA_ALIGNMENT,
        0
    );
    assert_eq!(
        shared_info.local_header_begin % CUBESTOR_METADATA_ALIGNMENT,
        0
    );
    assert_eq!(shared_info.bitmap_begin % CUBESTOR_METADATA_ALIGNMENT, 0);
    assert_eq!(local_info.data_begin, shared_info.data_begin);

    let srv = env.start_server(true, false);
    let mut c = NbdTestClient::connect(&env.listen(), "wide", false);
    assert_eq!(c.size, 16384);
    let mut page = vec![0u8; 8192];
    page[..4].copy_from_slice(b"wide");
    assert_eq!(c.pwrite(0, &page, 0), 0);
    assert_eq!(c.pwrite(100, b"xy", 0), 0);
    page[100..102].copy_from_slice(b"xy");
    assert_eq!(c.pread(0, 8192).unwrap(), page);
    c.disconnect();
    srv.shutdown();

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "wide",
    ]);
    assert_eq!(rc, 0, "{err}");
    let synced = image_header(&env.shared.join("wide"));
    assert_eq!(synced.block_size, 8192);
    assert_ne!(synced.block_count, 0);
}

#[test]
fn test_prepare_accepts_shared_without_clean() {
    let env = TestEnv::new("prepare-dirty");
    let shared = env.shared.to_str().unwrap();
    let local = env.local.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    fs::remove_file(env.local.join("vol")).unwrap();
    let info = image_header(&env.shared.join("vol"));

    let (rc, out, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("prepared "), "{out}");
    let prepared = image_header(&env.local.join("vol"));
    assert_ne!(prepared.uuid, [0u8; 16]);
    assert_eq!(info.uuid, [0u8; 16]);
    assert_eq!(prepared.global_flags & CUBESTOR_G_F_FULL, 0);
}

#[test]
fn test_open_rebuilds_unmapped_local_when_uuid_differs() {
    let env = TestEnv::new("rebuild-local");
    let shared = env.shared.to_str().unwrap();
    let local = env.local.to_str().unwrap();
    let decoy = env.root.join("decoy");
    fs::create_dir(&decoy).unwrap();
    let decoy_s = decoy.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        decoy_s,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    let other = env.root.join("other");
    fs::create_dir(&other).unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "8192",
        "--dir",
        local,
        "--local-dir",
        other.to_str().unwrap(),
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let shared_raw = fs::read(env.shared.join("vol")).unwrap();
    let local_before = fs::read(env.local.join("vol")).unwrap();
    let shared_info =
        CubestorHeader::load(shared_raw[..CUBESTOR_HEADER_SIZE].try_into().unwrap()).unwrap();
    let local_info =
        CubestorHeader::load(local_before[..CUBESTOR_HEADER_SIZE].try_into().unwrap()).unwrap();
    assert!(!local_info.local_header_present);
    assert_eq!(shared_info.uuid, [0u8; 16]);

    let srv = env.start_server(true, false);
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
    assert_eq!(c.pread(0, 4096).unwrap(), vec![0u8; 4096]);
    c.disconnect();
    srv.shutdown();

    let rebuilt = image_header(&env.local.join("vol"));
    assert_ne!(rebuilt.uuid, [0u8; 16]);
    assert_eq!(rebuilt.base_uuid, [0u8; 16]);
    assert_eq!(rebuilt.name_str(), "vol");
    assert_eq!(rebuilt.priority, shared_info.priority);
}

#[test]
fn test_create_rw_zero_sync_clone_follow_and_delete() {
    let env = TestEnv::new("lifecycle");
    let (rc, out, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--dir",
        env.shared.to_str().unwrap(),
        "--local-dir",
        env.local.to_str().unwrap(),
        "--name",
        "basevol",
    ]);
    assert_eq!(rc, 0, "stderr={err}");
    assert!(out.contains("created ") && out.contains("name basevol"));

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--dir",
        env.shared.to_str().unwrap(),
        "--local-dir",
        env.local.to_str().unwrap(),
        "--name",
        "emptyvol",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, out, err) = run_cli(&[
        "--debug",
        "sync",
        "--local-dir",
        env.local.to_str().unwrap(),
        "--shared-dir",
        env.shared.to_str().unwrap(),
        "--name",
        "emptyvol",
    ]);
    assert_eq!(rc, 0, "sync failed: {err}");
    assert!(out.contains("synced "), "{out}");
    assert!(err.contains("cubestorcli: timing"), "{err}");
    let local_raw = fs::read(env.local.join("emptyvol")).unwrap();
    let shared_raw = fs::read(env.shared.join("emptyvol")).unwrap();
    let local_h =
        CubestorHeader::load(local_raw[..CUBESTOR_HEADER_SIZE].try_into().unwrap()).unwrap();
    let shared_h =
        CubestorHeader::load(shared_raw[..CUBESTOR_HEADER_SIZE].try_into().unwrap()).unwrap();
    assert_ne!(local_h.global_flags & CUBESTOR_G_F_FULL, 0);
    assert_ne!(shared_h.global_flags & CUBESTOR_G_F_FULL, 0);
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        env.local.to_str().unwrap(),
        "--shared-dir",
        env.shared.to_str().unwrap(),
        "--name",
        "emptyvol",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("already synced"), "{err}");
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        env.local.to_str().unwrap(),
        "--shared-dir",
        env.shared.to_str().unwrap(),
        "emptyvol",
        "emptyclone",
    ]);
    assert_eq!(rc, 0, "clone failed: {err}");
    let clone_local = fs::read(env.local.join("emptyclone")).unwrap();
    let clone_shared = fs::read(env.shared.join("emptyclone")).unwrap();
    let clone_local_h =
        CubestorHeader::load(clone_local[..CUBESTOR_HEADER_SIZE].try_into().unwrap()).unwrap();
    let clone_shared_h =
        CubestorHeader::load(clone_shared[..CUBESTOR_HEADER_SIZE].try_into().unwrap()).unwrap();
    assert_ne!(clone_local_h.global_flags & CUBESTOR_G_F_FULL, 0);
    assert_ne!(clone_shared_h.global_flags & CUBESTOR_G_F_FULL, 0);
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        env.local.to_str().unwrap(),
        "--shared-dir",
        env.shared.to_str().unwrap(),
        "--name",
        "emptyclone",
    ]);
    assert_eq!(rc, 0, "clone sync failed: {err}");
    let clone_shared = fs::read(env.shared.join("emptyclone")).unwrap();
    let clone_shared_h =
        CubestorHeader::load(clone_shared[..CUBESTOR_HEADER_SIZE].try_into().unwrap()).unwrap();
    assert_ne!(clone_shared_h.global_flags & CUBESTOR_G_F_FULL, 0);
    let (rc, _, err) = run_cli(&[
        "delete",
        "--dir",
        env.shared.to_str().unwrap(),
        "--local-dir",
        env.local.to_str().unwrap(),
        "--name",
        "emptyvol",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, _, err) = run_cli(&[
        "delete",
        "--dir",
        env.shared.to_str().unwrap(),
        "--local-dir",
        env.local.to_str().unwrap(),
        "--name",
        "emptyclone",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv = env.start_server(true, false);

    // Sub-page writes, write_zeroes, flush
    {
        let mut c = NbdTestClient::connect(&env.listen(), "basevol", true);
        assert_eq!(c.size, 1024 * 1024);
        assert_eq!(c.eflags & NBD_FLAG_READ_ONLY, 0);

        let pat_a = vec![0xA5u8; 4096];
        let pat_b = vec![0x5Au8; 1500];
        assert_eq!(c.pwrite(0, &pat_a, 0), 0);
        assert_eq!(c.pwrite(8192 + 300, &pat_b, NBD_CMD_FLAG_FUA), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_WRITE_ZEROES, 16384, 4096, 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_WRITE_ZEROES, 20480, 4096, 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);

        assert_eq!(c.pread(0, 4096).unwrap(), pat_a);
        let p2 = c.pread(8192, 4096).unwrap();
        assert!(p2[..300].iter().all(|&b| b == 0));
        assert_eq!(&p2[300..1800], &pat_b[..]);
        assert!(p2[1800..].iter().all(|&b| b == 0));
        c.disconnect();
    }

    // Both files already have the same block_count and length. Sync publishes local blocks.
    let c_live = NbdTestClient::connect(&env.listen(), "basevol", false);
    let (rc, out, err) = run_cli(&[
        "sync",
        "--local-dir",
        env.local.to_str().unwrap(),
        "--shared-dir",
        env.shared.to_str().unwrap(),
        "--name",
        "basevol",
    ]);
    assert_eq!(rc, 0, "sync failed: {err}");
    assert!(out.contains("synced "), "{out}");
    drop(c_live);

    // Clone basevol -> clone1 (inherits follow!)
    let (rc, _out, err) = run_cli(&[
        "clone",
        "--local-dir",
        env.local.to_str().unwrap(),
        "--shared-dir",
        env.shared.to_str().unwrap(),
        "--follow",
        "true",
        "basevol",
        "clone1",
    ]);
    assert_eq!(rc, 0, "clone failed: {err}");

    let h = image_header(&env.local.join("clone1"));
    assert_ne!(h.local_flags & CUBESTOR_L_F_FOLLOW, 0);
    assert_ne!(h.global_flags & CUBESTOR_G_F_FULL, 0);
    assert_eq!(h.base_name_str(), "basevol");
    let shared_h = image_header(&env.shared.join("clone1"));
    assert_ne!(shared_h.global_flags & CUBESTOR_G_F_FULL, 0);
    assert_eq!(shared_h.local_flags & CUBESTOR_L_F_FOLLOW, 0);

    // Read unmodified page 0 from clone1 (served from basevol), modify page 0,
    // then delete basevol while clone1 is open -> fallback to clone1's own local copy!
    {
        let mut c1 = NbdTestClient::connect(&env.listen(), "clone1", true);
        assert_eq!(c1.pread(0, 4096).unwrap(), vec![0xA5u8; 4096]);
        assert_eq!(c1.pwrite(0, &[0xCCu8; 4096], NBD_CMD_FLAG_FUA), 0);
        assert_eq!(c1.pread(0, 4096).unwrap(), vec![0xCCu8; 4096]);

        // Delete basevol from local & shared while clone1 is still open
        let (rc, _, err) = run_cli(&[
            "delete",
            "--dir",
            env.shared.to_str().unwrap(),
            "--local-dir",
            env.local.to_str().unwrap(),
            "--name",
            "basevol",
        ]);
        assert_eq!(rc, 0, "delete basevol failed: {err}");

        // Page 2 (8192) was never modified on clone1 -> falls back cleanly to clone1's own copy!
        let p2 = c1.pread(8192, 4096).unwrap();
        assert_eq!(&p2[300..1800], &vec![0x5Au8; 1500][..]);
        c1.disconnect();
    }

    // Check, list, export
    let (rc, out, err) = run_cli(&[
        "list",
        "volume",
        "--shared-dir",
        env.shared.to_str().unwrap(),
        "--local-dir",
        env.local.to_str().unwrap(),
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(out.trim(), format!("clone1 size {}", 1024 * 1024));

    let exported = env.root.join("exported.raw");
    let (rc, out, err) = run_cli(&[
        "export",
        "--local-dir",
        env.local.to_str().unwrap(),
        "--shared-dir",
        env.shared.to_str().unwrap(),
        "clone1",
        exported.to_str().unwrap(),
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("exported clone1 ->"));
    let dumped = fs::read(&exported).unwrap();
    assert_eq!(&dumped[0..4096], &[0xCCu8; 4096]);
    assert_eq!(&dumped[8192 + 300..8192 + 1800], &[0x5Au8; 1500]);

    srv.shutdown();
}

#[test]
fn test_clone_from_shared_without_local_then_prepare() {
    let env = TestEnv::new("shared-only-clone");
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--dir",
        env.shared.to_str().unwrap(),
        "--local-dir",
        env.local.to_str().unwrap(),
        "--name",
        "source",
    ]);
    assert_eq!(rc, 0, "create failed: {err}");

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        env.local.to_str().unwrap(),
        "--shared-dir",
        env.shared.to_str().unwrap(),
        "--name",
        "source",
    ]);
    assert_eq!(rc, 0, "sync failed: {err}");
    fs::remove_file(env.local.join("source")).unwrap();

    let (rc, out, err) = run_cli(&[
        "clone",
        "--local-dir",
        env.local.to_str().unwrap(),
        "--shared-dir",
        env.shared.to_str().unwrap(),
        "source",
        "clone",
    ]);
    assert_eq!(rc, 0, "shared-only clone failed: {err}");
    assert!(out.contains("cloned ") && out.contains("/shared/source -> "));
    assert!(!env.local.join("clone").exists());
    assert!(env.shared.join("clone").is_file());

    let shared_raw = fs::read(env.shared.join("clone")).unwrap();
    let shared_h =
        CubestorHeader::load(shared_raw[..CUBESTOR_HEADER_SIZE].try_into().unwrap()).unwrap();
    assert_ne!(shared_h.global_flags & CUBESTOR_G_F_FULL, 0);

    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        env.local.to_str().unwrap(),
        "--shared-dir",
        env.shared.to_str().unwrap(),
        "--name",
        "clone",
    ]);
    assert_eq!(rc, 0, "prepare failed: {err}");
    assert!(env.local.join("clone").is_file());
    assert_ne!(
        image_header(&env.local.join("clone")).local_flags & CUBESTOR_L_F_DELTA,
        0
    );

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        env.local.to_str().unwrap(),
        "--shared-dir",
        env.shared.to_str().unwrap(),
        "--name",
        "clone",
    ]);
    assert_eq!(rc, 0, "prepared clone sync failed: {err}");
}

fn local_cache_config(env: &TestEnv, backend: &str) -> PathBuf {
    let dirs = match backend {
        "local" => format!("dir = {}", env.local.display()),
        "overlay" => format!(
            "local-dir = {}\nshared-dir = {}",
            env.local.display(),
            env.shared.display()
        ),
        "grpc" => format!(
            "local-dir = {}\nshared-plugin-grpc = {}",
            env.local.display(),
            cubestor_shared_fs_grpc::spawn(&env.shared).unwrap()
        ),
        _ => unreachable!(),
    };
    let backend = if backend == "grpc" {
        "overlay"
    } else {
        backend
    };
    let path = env.root.join("cubestord.conf");
    fs::write(
        &path,
        format!(
            "[backend]\ntype = {backend}\n{dirs}\n\
             local-cache-policy = writearound\nlocal-cache-writebehind-threshold = 512K\n"
        ),
    )
    .unwrap();
    path
}

fn cache_cli_ok(conf: &str, args: &[&str]) -> String {
    let mut cmd = vec!["--config", conf];
    cmd.extend_from_slice(args);
    let (rc, out, err) = run_cli(&cmd);
    assert_eq!(rc, 0, "{cmd:?}: {err}");
    out
}

fn cache_cli_err(conf: &str, args: &[&str], expected: &str) {
    let mut cmd = vec!["--config", conf];
    cmd.extend_from_slice(args);
    let (rc, _, err) = run_cli(&cmd);
    assert_ne!(rc, 0, "{cmd:?}");
    assert!(err.contains(expected), "{cmd:?}: {err}");
}

// A shared image has no local header at all, distinct from a local (inherit, 0).
fn assert_cache_header(path: &Path, global: (u32, u32), local: Option<(u32, u32)>) {
    let info = image_header(path);
    assert_eq!(
        (
            info.global_cache_policy,
            info.global_cache_writebehind_threshold
        ),
        global,
        "global cache: {path:?}"
    );
    assert_eq!(info.local_header_present, local.is_some(), "{path:?}");
    assert_eq!(
        (
            info.local_cache_policy,
            info.local_cache_writebehind_threshold
        ),
        local.unwrap_or_default(),
        "local cache: {path:?}"
    );
}

fn assert_cache_info(section: &str, global: (u32, u32), local: (u32, u32)) {
    for (prefix, (policy, threshold)) in [("global", global), ("local", local)] {
        let mode = ["inherit", "writeback", "writebehind", "writearound"][policy as usize];
        for line in [
            format!("{prefix}_cache_policy {mode}"),
            format!("{prefix}_cache_writebehind_threshold {threshold}"),
        ] {
            assert!(
                section.lines().any(|s| s == line),
                "missing {line}: {section}"
            );
        }
    }
}

#[test]
fn test_local_cache_create_import_clone_and_info() {
    for backend in ["overlay", "grpc", "local"] {
        let env = TestEnv::new("cache-create");
        let conf = local_cache_config(&env, backend);
        let conf = conf.to_str().unwrap();
        let ok = |args: &[&str]| cache_cli_ok(conf, args);
        let check = |name: &str, policy: u32, threshold: u32| {
            let template = (policy, threshold);
            assert_cache_header(&env.local.join(name), template, Some(template));
            let out = ok(&["info", "--name", name]);
            let local = if backend != "local" {
                assert_cache_header(&env.shared.join(name), template, None);
                let (local, shared) = out.split_once("layer shared\n").unwrap();
                assert_cache_info(shared, template, (0, 0));
                local
            } else {
                out.as_str()
            };
            assert_cache_info(local, template, template);
        };

        // Daemon defaults are not volume overrides, even with --config.
        ok(&["create", "--size", "4K", "--name", "plain"]);
        check("plain", 0, 0);
        ok(&["clone", "plain", "plaincopy"]);
        check("plaincopy", 0, 0);
        ok(&[
            "create",
            "--size",
            "4K",
            "--name",
            "base",
            "--local-cache-policy",
            "writebehind",
            "--local-cache-writebehind-threshold=4K",
        ]);
        check("base", 2, 4096);
        ok(&["resize", "--name", "base", "--size", "8K"]);
        check("base", 2, 4096);
        // Even a FULL Cubestor import creates a new image, not a clone.
        let source = env.local.join("base");
        assert_ne!(image_header(&source).global_flags & CUBESTOR_G_F_FULL, 0);
        ok(&[
            "import",
            "--file",
            source.to_str().unwrap(),
            "--name",
            "fresh",
        ]);
        check("fresh", 0, 0);
        ok(&[
            "import",
            "--file",
            source.to_str().unwrap(),
            "--name",
            "freshpolicy",
            "--local-cache-policy=writeback",
        ]);
        check("freshpolicy", 1, 0);

        let raw = env.root.join("disk.raw");
        fs::write(&raw, [7u8; 4096]).unwrap();
        let raw = raw.to_str().unwrap();
        ok(&["import", "--file", raw, "--name", "plainimport"]);
        check("plainimport", 0, 0);
        ok(&[
            "import",
            "--file",
            raw,
            "--name",
            "imported",
            "--local-cache-policy=writeback",
            "--local-cache-writebehind-threshold",
            "8M",
        ]);
        check("imported", 1, 8 * 1024 * 1024);

        // Omission copies each stored field; explicit inherit or zero clears only that field.
        ok(&["clone", "base", "copy"]);
        check("copy", 2, 4096);
        ok(&["clone", "base", "policy", "--local-cache-policy=inherit"]);
        check("policy", 0, 4096);
        ok(&[
            "clone",
            "base",
            "threshold",
            "--local-cache-writebehind-threshold",
            "0",
        ]);
        check("threshold", 2, 0);
        ok(&[
            "clone",
            "base",
            "both",
            "--local-cache-policy",
            "writearound",
            "--local-cache-writebehind-threshold=12K",
        ]);
        check("both", 3, 12288);
        check("base", 2, 4096);
    }
}

#[test]
fn test_local_cache_shared_only_import_then_prepare() {
    let env = TestEnv::new("cache-shared-import");
    let raw = env.root.join("disk.raw");
    fs::write(&raw, [7u8; 4096]).unwrap();
    let (rc, _, err) = run_cli(&[
        "import",
        "--file",
        raw.to_str().unwrap(),
        "--dir",
        env.shared.to_str().unwrap(),
        "--name",
        "imported",
        "--local-cache-policy=writebehind",
        "--local-cache-writebehind-threshold=32K",
    ]);
    assert_eq!(rc, 0, "{err}");
    let template = (2, 32768);
    let local = env.local.join("imported");
    assert!(!local.exists());
    assert_cache_header(&env.shared.join("imported"), template, None);
    let conf = local_cache_config(&env, "overlay");
    cache_cli_ok(conf.to_str().unwrap(), &["prepare", "--name", "imported"]);
    assert_cache_header(&local, template, Some(template));

    // A second node can select its own daemon policy without changing the
    // first node's copy or the shared template. The threshold stays independent.
    let other = env.root.join("other-node");
    fs::create_dir(&other).unwrap();
    let other_conf = env.root.join("other.conf");
    fs::write(&other_conf, format!(
        "[backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\nlocal-cache-policy = writeback\n",
        other.display(), env.shared.display()
    )).unwrap();
    cache_cli_ok(
        other_conf.to_str().unwrap(),
        &[
            "prepare",
            "--name",
            "imported",
            "--local-cache-policy=inherit",
        ],
    );
    assert_cache_header(&other.join("imported"), template, Some((0, 32768)));
    assert_cache_header(&local, template, Some(template));
    assert_cache_header(&env.shared.join("imported"), template, None);
}

#[test]
fn test_local_cache_overlay_sync_shared_only_clone_and_prepare() {
    let env = TestEnv::new("cache-prepare");
    let conf = local_cache_config(&env, "overlay");
    check_cache_materialization(&env, conf.to_str().unwrap());
}

#[test]
fn test_local_cache_plugin_sync_shared_only_clone_and_prepare() {
    // Exercise the SharedStore clone and staged prepare paths via gRPC.
    let env = TestEnv::new("cache-prepare-grpc");
    let conf = local_cache_config(&env, "grpc");
    check_cache_materialization(&env, conf.to_str().unwrap());
}

fn check_cache_materialization(env: &TestEnv, conf: &str) {
    let ok = |args: &[&str]| cache_cli_ok(conf, args);
    ok(&[
        "create",
        "--size",
        "4K",
        "--name",
        "source",
        "--local-cache-policy=writebehind",
        "--local-cache-writebehind-threshold",
        "16K",
    ]);
    ok(&["sync", "--name", "source"]);
    let template = (2, 16384);
    assert_cache_header(&env.local.join("source"), template, Some(template));
    assert_cache_header(&env.shared.join("source"), template, None);
    ok(&[
        "clone",
        "source",
        "withlocal",
        "--follow",
        "true",
        "--local-cache-policy=inherit",
    ]);
    assert_cache_header(&env.local.join("withlocal"), (0, 16384), Some((0, 16384)));
    assert_cache_header(&env.shared.join("withlocal"), (0, 16384), None);
    fs::remove_file(env.local.join("source")).unwrap();

    // A shared-only clone stores its own template before any local image exists.
    for (name, flag, expected) in [
        ("policy", "--local-cache-policy=writeback", (1, 16384)),
        (
            "threshold",
            "--local-cache-writebehind-threshold=4K",
            (2, 4096),
        ),
        ("inherit", "--local-cache-policy=inherit", (0, 16384)),
        ("zero", "--local-cache-writebehind-threshold=0", (2, 0)),
    ] {
        ok(&["clone", "source", name, flag]);
        let local = env.local.join(name);
        assert!(!local.exists());
        assert_cache_header(&env.shared.join(name), expected, None);
        ok(&["prepare", "--name", name]);
        assert_cache_header(&local, expected, Some(expected));
    }
    let child = env.local.join("child");
    ok(&["clone", "source", "child"]);
    assert!(!env.local.join("source").exists());
    assert!(!child.exists());
    assert_cache_header(&env.shared.join("child"), template, None);
    // Only omitted fields fall back to Global, including when the other field
    // explicitly requests the daemon default.
    for (flag, expected) in [
        ("--local-cache-policy=inherit", (0, 16384)),
        ("--local-cache-writebehind-threshold=0", (2, 0)),
        ("--local-cache-policy=writeback", (1, 16384)),
        ("--local-cache-writebehind-threshold=4K", (2, 4096)),
    ] {
        ok(&["prepare", "--name", "child", flag]);
        assert_cache_header(&child, template, Some(expected));
        fs::remove_file(&child).unwrap();
    }
    ok(&[
        "prepare",
        "--name",
        "child",
        "--local-cache-policy",
        "writeback",
        "--local-cache-writebehind-threshold=64K",
    ]);
    assert_cache_header(&child, template, Some((1, 65536)));
    let out = ok(&["info", "--name", "child"]);
    let (local, shared) = out.split_once("layer shared\n").unwrap();
    assert_cache_info(local, template, (1, 65536));
    assert_cache_info(shared, template, (0, 0));
    let original = fs::read(&child).unwrap();
    ok(&["prepare", "--name", "child"]);
    ok(&[
        "prepare",
        "--name",
        "child",
        "--local-cache-policy=writeback",
    ]);
    ok(&[
        "prepare",
        "--name",
        "child",
        "--local-cache-writebehind-threshold=65536",
    ]);
    for (flag, requested, stored) in [
        (
            "--local-cache-policy=writearound",
            "writearound",
            "writeback",
        ),
        ("--local-cache-writebehind-threshold=4K", "4096", "65536"),
        (
            "--local-cache-policy=writebehind",
            "writebehind",
            "writeback",
        ),
        ("--local-cache-writebehind-threshold=16K", "16384", "65536"),
        ("--local-cache-policy=inherit", "inherit", "writeback"),
        ("--local-cache-writebehind-threshold=0", "0", "65536"),
    ] {
        let (rc, _, err) = run_cli(&["--config", conf, "prepare", "--name", "child", flag]);
        assert_ne!(rc, 0, "{flag}");
        assert!(
            err.contains(flag.split_once('=').unwrap().0)
                && err.contains(&format!("requested {requested}, stored {stored}")),
            "{err}"
        );
        assert_eq!(fs::read(&child).unwrap(), original);
    }
    ok(&["sync", "--name", "child"]);
    assert_cache_header(&child, template, Some((1, 65536)));
    assert_cache_header(&env.shared.join("child"), template, None);

    // A parent's node-specific overrides must not follow its descendants.
    ok(&["clone", "child", "grandchild"]);
    assert_cache_header(&env.local.join("grandchild"), template, Some(template));
    assert_cache_header(&env.shared.join("grandchild"), template, None);
    ok(&["clone", "child", "partial", "--local-cache-policy=inherit"]);
    assert_cache_header(&env.local.join("partial"), (0, 16384), Some((0, 16384)));
    assert_cache_header(&env.shared.join("partial"), (0, 16384), None);

    fs::remove_file(&child).unwrap();
    ok(&["prepare", "--name", "child"]);
    assert_cache_header(&child, template, Some(template));
    fs::remove_file(&child).unwrap();
    ok(&[
        "prepare",
        "--name",
        "child",
        "--local-cache-policy=inherit",
        "--local-cache-writebehind-threshold=0",
    ]);
    // Matching daemon defaults are not a match for stored inheritance.
    for flag in [
        "--local-cache-policy=writearound",
        "--local-cache-writebehind-threshold=512K",
    ] {
        cache_cli_err(conf, &["prepare", "--name", "child", flag], "stored");
    }
    assert_cache_header(&child, template, Some((0, 0)));
    ok(&[
        "prepare",
        "--name",
        "source",
        "--local-cache-policy=writearound",
        "--local-cache-writebehind-threshold",
        "8192",
    ]);
    let source = env.local.join("source");
    assert_cache_header(&source, template, Some((3, 8192)));

    // A published image with a short local header must not be replaced by
    // prepare, even when a complete shared baseline is available.
    let offset = image_header(&source).local_header_begin as usize;
    let mut bytes = fs::read(&source).unwrap();
    let truncated = &bytes[..offset + CUBESTOR_HEADER_SIZE - 1];
    assert!(cubestor::backend::overlay::format::load_image_bytes(truncated).is_err());
    fs::write(&source, truncated).unwrap();
    cache_cli_err(conf, &["prepare", "--name", "source"], "read local header");
    assert_eq!(fs::read(&source).unwrap(), truncated);

    // A fully readable zero page, in contrast, is an absent local header.
    bytes[offset..offset + CUBESTOR_HEADER_SIZE].fill(0);
    fs::write(&source, bytes).unwrap();
    ok(&["prepare", "--name", "source"]);
    assert_cache_header(&source, template, Some(template));
}

#[test]
fn test_policy_flags_prepare_requires_requested_bits() {
    for backend in ["overlay", "grpc"] {
        let env = TestEnv::new("flags-prepare");
        let conf = local_cache_config(&env, backend);
        let conf = conf.to_str().unwrap();
        let ok = |args: &[&str]| cache_cli_ok(conf, args);
        let path = env.local.join("vol");
        ok(&["create", "--name", "vol", "--size", "64K"]);
        ok(&["sync", "--name", "vol"]);
        fs::remove_file(&path).unwrap();
        ok(&["prepare", "--name", "vol"]);
        let both = ["prepare", "--name", "vol", "--readonly", "--reclaimable"];
        let ro = ["prepare", "--name", "vol", "--readonly"];
        let original = fs::read(&path).unwrap();
        cache_cli_err(conf, &ro, "--readonly conflict");
        cache_cli_err(conf, &both, "--readonly conflict");
        assert_eq!(fs::read(&path).unwrap(), original);

        ok(&["set-local-flags", "--name", "vol", "--readonly"]);
        let readonly = fs::read(&path).unwrap();
        ok(&ro);
        cache_cli_err(conf, &both, "--reclaimable conflict");
        assert_eq!(fs::read(&path).unwrap(), readonly);
        ok(&[
            "set-local-flags",
            "--file",
            path.to_str().unwrap(),
            "--reclaimable",
        ]);
        let tagged = fs::read(&path).unwrap();
        ok(&both);
        ok(&ro);
        ok(&["prepare", "--name", "vol"]);
        assert_eq!(fs::read(&path).unwrap(), tagged);
    }
}

#[test]
fn test_policy_flags_standalone_check_preserves_overlay() {
    use cubestor::core::IoFlags;
    use cubestor::Backend;

    let env = TestEnv::new("flags-check");
    let conf = local_cache_config(&env, "overlay");
    let conf = conf.to_str().unwrap();
    let ok = |args: &[&str]| cache_cli_ok(conf, args);
    let raw = env.root.join("raw");
    fs::write(&raw, [7; 4096]).unwrap();
    ok(&[
        "import",
        "--file",
        raw.to_str().unwrap(),
        "--name",
        "imported",
    ]);
    ok(&["create", "--size", "64K", "--name", "synced"]);
    ok(&["sync", "--name", "synced"]);
    ok(&["create", "--size", "64K", "--name", "cache"]);
    ok(&["sync", "--name", "cache"]);
    fs::remove_file(env.local.join("cache")).unwrap();
    ok(&["prepare", "--name", "cache", "--readonly", "--reclaimable"]);
    for name in ["imported", "synced", "cache"] {
        let path = env.local.join(name);
        let original = fs::read(&path).unwrap();
        let file = path.to_str().unwrap();
        let dir = env.local.to_str().unwrap();
        for args in [
            &["check", "--file", file][..],
            &["check", "--dir", dir, "--name", name],
            &["check", "--fix", "--file", file],
            &["check", "--fix", "--dir", dir, "--name", name],
        ] {
            let (rc, out, err) = run_cli(args);
            assert_eq!(rc, 0, "{args:?}: {out} {err}");
            assert!(out.contains("status clean"), "{out}");
        }
        assert_eq!(fs::read(&path).unwrap(), original);
    }
    ok(&[
        "clear-local-flags",
        "--name",
        "synced",
        "--readonly",
        "--reclaimable",
    ]);
    {
        let backend = OverlayBackend::open(&env.local, &env.shared, false).unwrap();
        let session = backend.open("synced", false).unwrap();
        assert!(!session.info().writable);
        let err = session
            .pwrite(&[1; 4096], 0, IoFlags::default())
            .unwrap_err();
        assert_eq!(err.errno, libc::EROFS);
    }
    let report = ok(&["reclaim", "--level", "0"]);
    for (name, reason) in [("synced", "synced"), ("cache", "reclaimable")] {
        assert!(
            report
                .lines()
                .any(|line| line.contains(&format!("name={name} "))
                    && line.contains(&format!("reason={reason}"))),
            "{report}"
        );
    }
}

#[test]
fn test_policy_flags_local_and_ambiguous_paths() {
    use cubestor::backend::overlay::format::{
        CUBESTOR_LOCAL_OFF_FLAGS, CUBESTOR_L_F_READONLY, CUBESTOR_L_F_RECLAIMABLE,
    };
    let env = TestEnv::new("flags-local");
    let conf = local_cache_config(&env, "local");
    let conf = conf.to_str().unwrap();
    let path = env.local.join("vol");
    let file = path.to_str().unwrap();
    cache_cli_ok(conf, &["create", "--name", "vol", "--size", "64K"]);
    let original = fs::read(&path).unwrap();
    for flag in ["--readonly", "--reclaimable"] {
        cache_cli_err(conf, &["prepare", "--name", "vol", flag], "local prepare");
        let (rc, _, err) = run_cli(&["local", "prepare", "--name", "vol", flag]);
        assert_ne!(rc, 0, "{flag}");
        assert!(err.contains(flag), "{err}");
    }
    let set = [
        "set-local-flags",
        "--file",
        file,
        "--readonly",
        "--reclaimable",
    ];
    cache_cli_err(conf, &set, "overlay");
    for args in [
        &set[..],
        &[
            "set-local-flags",
            "--dir",
            env.local.to_str().unwrap(),
            "--name",
            "vol",
            "--readonly",
            "--reclaimable",
        ],
    ] {
        let (rc, _, err) = run_cli(args);
        assert_ne!(rc, 0);
        assert!(err.contains("overlay"), "{err}");
    }
    assert_eq!(fs::read(&path).unwrap(), original);

    // Even without backend context, RECLAIMABLE alone must be repaired.
    let mut inconsistent = original.clone();
    let off = image_header(&path).local_header_begin as usize + CUBESTOR_LOCAL_OFF_FLAGS;
    inconsistent[off..off + 8].copy_from_slice(&CUBESTOR_L_F_RECLAIMABLE.to_le_bytes());
    fs::write(&path, inconsistent).unwrap();
    let (rc, out, err) = run_cli(&["check", "--fix", "--file", file]);
    assert_eq!(rc, 0, "{out} {err}");
    assert!(out.contains("RECLAIMABLE without READONLY"), "{out}");
    assert_eq!(image_header(&path).local_flags, 0);

    // The same local header can occur in either backend. Only an explicit
    // local check may remove RECLAIMABLE from an otherwise valid pair.
    for check in [&["local", "check"][..], &["--config", conf, "check"]] {
        let (rc, _, err) = run_cli(&[&["overlay"][..], &set].concat());
        assert_eq!(rc, 0, "{err}");
        let flags = image_header(&path).local_flags;
        assert_ne!(flags & CUBESTOR_L_F_RECLAIMABLE, 0);
        let (rc, out, _) = run_cli(&[check, &["--file", file]].concat());
        assert_eq!(rc, 1, "{out}");
        assert!(out.contains("invalid on local-backend"), "{out}");
        let (rc, out, err) = run_cli(&[check, &["--fix", "--file", file]].concat());
        assert_eq!(rc, 0, "{out} {err}");
        assert_eq!(image_header(&path).local_flags, CUBESTOR_L_F_READONLY);
    }
}

#[test]
fn test_local_cache_local_prepare_distinguishes_values_from_options() {
    let env = TestEnv::new("cache-local-prepare");
    let conf = local_cache_config(&env, "local");
    let conf = conf.to_str().unwrap();
    cache_cli_ok(conf, &["prepare", "--name", "--local-cache-test"]);
    for flag in [
        "--local-block-remap",
        "--local-block-remap=true",
        "--local-block-remap=false",
    ] {
        cache_cli_ok(conf, &["prepare", "--name", "vol", flag]);
        cache_cli_ok(conf, &["local", "prepare", flag, "--name", "vol"]);
    }
    cache_cli_ok(
        conf,
        &["prepare", "--local-block-remap", "false", "--name", "vol"],
    );
    assert!(!env.local.join("vol").exists());
    cache_cli_err(
        conf,
        &["prepare", "--local-block-remap=bad"],
        "invalid boolean",
    );
    for flag in [
        "--local-cache-policy=writebehind",
        "--local-cache-policy=inherit",
        "--local-cache-writebehind-threshold=0",
    ] {
        cache_cli_err(
            conf,
            &[
                "prepare",
                "--name",
                "--local-cache-test",
                "--local-block-remap",
                flag,
            ],
            "local-cache",
        );
    }
    cache_cli_err(
        conf,
        &["prepare", "--name", "vol", "--unknown"],
        "unknown option",
    );
    cache_cli_err(conf, &["prepare", "--name"], "needs a value");
}

#[test]
fn test_local_cache_invalid_options_leave_no_images() {
    for backend in ["overlay", "local"] {
        let env = TestEnv::new("cache-invalid");
        let conf = local_cache_config(&env, backend);
        let conf = conf.to_str().unwrap();
        let reject = |args: &[&str]| {
            cache_cli_err(conf, args, "local-cache");
            assert!(!env.local.join("bad").exists());
            assert!(!env.shared.join("bad").exists());
        };
        for flag in [
            "--local-cache-policy=invalid",
            "--local-cache-policy=writethrough",
            "--local-cache-writebehind-threshold=1K",
            "--local-cache-writebehind-threshold=4097",
            "--local-cache-writebehind-threshold=9M",
            "--local-cache-writebehind-threshold=4G",
        ] {
            reject(&["create", "--size", "4K", "--name", "bad", flag]);
        }
        let raw = env.root.join("disk.raw");
        fs::write(&raw, [7u8; 4096]).unwrap();
        reject(&[
            "import",
            "--file",
            raw.to_str().unwrap(),
            "--name",
            "bad",
            "--local-cache-policy",
            "invalid",
        ]);
        cache_cli_ok(conf, &["create", "--size", "4K", "--name", "base"]);
        let misaligned = "--local-cache-writebehind-threshold=5K";
        reject(&["clone", "base", "bad", misaligned]);
        assert_cache_header(&env.local.join("base"), (0, 0), Some((0, 0)));
        if backend == "overlay" {
            cache_cli_ok(conf, &["sync", "--name", "base"]);
            fs::remove_file(env.local.join("base")).unwrap();
            reject(&["prepare", "--name", "base", misaligned]);
            assert!(!env.local.join("base").exists());
            assert_cache_header(&env.shared.join("base"), (0, 0), None);
        }
    }
    for flag in [
        "--local-cache-policy=writeback",
        "--local-cache-writebehind-threshold=4K",
    ] {
        let (rc, _, err) = run_cli(&["--frontend", "nbd", "attach", flag]);
        assert_ne!(rc, 0);
        assert!(
            err.contains("unknown option") && err.contains(flag),
            "{err}"
        );
    }
}

#[test]
fn test_local_cache_writearound_rejects_small_blocks_before_creation() {
    use cubestor::backend::overlay::format::{
        CUBESTOR_LOCAL_OFF_CACHE_POLICY, CUBESTOR_OFF_CACHE_POLICY,
    };

    for backend in ["local", "overlay", "grpc"] {
        let env = TestEnv::new("cache-small-blocks");
        let conf = local_cache_config(&env, backend);
        let conf = conf.to_str().unwrap();
        let ok = |args: &[&str]| cache_cli_ok(conf, args);
        let reject = |args: &[&str]| {
            cache_cli_err(conf, args, "writearound requires");
            assert!(!env.local.join("bad").exists());
            assert!(!env.shared.join("bad").exists());
        };
        let around = "--local-cache-policy=writearound";
        reject(&[
            "create",
            "--name",
            "bad",
            "--size",
            "4K",
            "--block-size",
            "512",
            around,
        ]);

        // The configured daemon default is writearound, but inheritance stays unresolved.
        ok(&[
            "create",
            "--name",
            "base",
            "--size",
            "4K",
            "--block-size",
            "512",
        ]);
        let base = env.local.join("base");
        assert_cache_header(&base, (0, 0), Some((0, 0)));
        reject(&[
            "import",
            "--file",
            base.to_str().unwrap(),
            "--name",
            "bad",
            around,
        ]);
        reject(&["clone", "base", "bad", around]);

        // Only Global supplies the clone default, even if Local is compatible.
        let patch_global = |path: &Path| {
            let mut image = fs::read(path).unwrap();
            image[CUBESTOR_OFF_CACHE_POLICY..CUBESTOR_OFF_CACHE_POLICY + 4]
                .copy_from_slice(&3u32.to_ne_bytes());
            fs::write(path, image).unwrap();
        };
        patch_global(&base);
        if backend != "local" {
            patch_global(&env.shared.join("base"));
        }
        reject(&["clone", "base", "bad"]);
        ok(&["clone", "base", "reset", "--local-cache-policy=inherit"]);
        assert_cache_header(&env.local.join("reset"), (0, 0), Some((0, 0)));
        if backend == "local" {
            continue;
        }

        // A ready layer still validates its own stored policy.
        let mut image = fs::read(&base).unwrap();
        let policy =
            image_header(&base).local_header_begin as usize + CUBESTOR_LOCAL_OFF_CACHE_POLICY;
        image[policy..policy + 4].copy_from_slice(&3u32.to_ne_bytes());
        fs::write(&base, &image).unwrap();
        reject(&["prepare", "--name", "base"]);
        assert_eq!(fs::read(&base).unwrap(), image);
        fs::remove_file(&base).unwrap();

        // With no local parent the same invalid template must fail before publication.
        reject(&["clone", "base", "bad"]);
        reject(&["prepare", "--name", "base"]);
        assert!(!base.exists());
        fs::write(&base, [0u8; CUBESTOR_HEADER_SIZE]).unwrap();
        reject(&["prepare", "--name", "base", around]);
        assert_eq!(fs::read(&base).unwrap(), [0u8; CUBESTOR_HEADER_SIZE]);
        ok(&["prepare", "--name", "base", "--local-cache-policy=inherit"]);
        assert_cache_header(&base, (3, 0), Some((0, 0)));
        ok(&["prepare", "--name", "base"]);
    }
}

#[test]
fn test_local_cache_sync_rejects_short_shared_header_before_publish() {
    for backend in ["overlay", "grpc"] {
        let env = TestEnv::new("cache-sync-short");
        let conf = local_cache_config(&env, backend);
        let conf = conf.to_str().unwrap();
        cache_cli_ok(
            conf,
            &[
                "create",
                "--name",
                "base",
                "--size",
                "4K",
                "--local-cache-policy=writebehind",
            ],
        );
        let local = env.local.join("base");
        let shared = env.shared.join("base");
        let end = image_header(&shared).local_header_begin + CUBESTOR_HEADER_SIZE as u64;
        fs::OpenOptions::new()
            .write(true)
            .open(&shared)
            .unwrap()
            .set_len(end - 1)
            .unwrap();
        let before = (fs::read(&local).unwrap(), fs::read(&shared).unwrap());
        cache_cli_err(conf, &["sync", "--name", "base"], "read local header");
        assert_eq!(fs::read(&local).unwrap(), before.0);
        assert_eq!(fs::read(&shared).unwrap(), before.1);
    }
}

#[test]
fn test_local_cache_plugin_publishes_repairs_only_after_successful_check() {
    let env = TestEnv::new("cache-fix-grpc");
    let conf = local_cache_config(&env, "grpc");
    let conf = conf.to_str().unwrap();
    cache_cli_ok(conf, &["create", "--name", "base", "--size", "4K"]);
    let shared = env.shared.join("base");
    let local = env.local.join("base");
    let original = fs::read(&shared).unwrap();
    let mut local_bytes = fs::read(&local).unwrap();
    // A valid but misplaced local page is repairable on the shared side.
    let off = image_header(&shared).local_header_begin as usize;
    let page = off..off + CUBESTOR_HEADER_SIZE;
    let mut misplaced = original.clone();
    misplaced[page.clone()].copy_from_slice(&local_bytes[page]);
    fs::write(&shared, &misplaced).unwrap();

    local_bytes[CUBESTOR_OFF_MAGIC] ^= 1;
    fs::write(&local, &local_bytes).unwrap();
    let (rc, out, err) = run_cli(&["--config", conf, "check", "--fix", "--name", "base"]);
    assert_eq!(rc, 2, "{out} {err}");
    assert_eq!(fs::read(&shared).unwrap(), misplaced);

    local_bytes[CUBESTOR_OFF_MAGIC] ^= 1;
    fs::write(&local, local_bytes).unwrap();
    cache_cli_ok(conf, &["check", "--fix", "--name", "base"]);
    assert_eq!(fs::read(&shared).unwrap(), original);
}

#[test]
fn test_local_cache_plugin_rejects_invalid_shared_layout_before_staging() {
    let env = TestEnv::new("cache-invalid-grpc");
    let conf = local_cache_config(&env, "grpc");
    let conf = conf.to_str().unwrap();
    cache_cli_ok(conf, &["create", "--name", "base", "--size", "4K"]);
    let path = env.shared.join("base");
    let dest = env.root.join("export.raw");
    let offset = image_header(&path).local_header_begin as usize;
    let mut bytes = fs::read(&path).unwrap();
    bytes[offset] = 1; // Nonempty local page with an invalid header size.
    fs::write(&path, &bytes).unwrap();
    let reason = "unsupported cubestor local header size";
    for args in [
        &["diff", "--layer", "base"][..],
        &["export", "base", dest.to_str().unwrap()],
    ] {
        cache_cli_err(conf, args, reason);
    }
    assert!(!dest.exists());
    for args in [
        &["check", "--name", "base"][..],
        &["check", "--fix", "--name", "base"],
    ] {
        let mut cmd = vec!["--config", conf];
        cmd.extend_from_slice(args);
        let (rc, out, err) = run_cli(&cmd);
        assert_eq!(rc, 2, "{cmd:?}: {out} {err}");
        assert!(out.contains(reason), "{out}");
        assert_eq!(fs::read(&path).unwrap(), bytes);
    }
    fs::remove_file(env.local.join("base")).unwrap();
    cache_cli_err(conf, &["prepare", "--name", "base"], reason);
    assert!(!env.local.join("base").exists());
}

#[test]
fn test_local_cache_short_shared_header_is_not_an_absent_header() {
    let env = TestEnv::new("cache-short-grpc");
    let conf = local_cache_config(&env, "grpc");
    let conf = conf.to_str().unwrap();
    cache_cli_ok(conf, &["create", "--name", "base", "--size", "4K"]);
    fs::remove_file(env.local.join("base")).unwrap();
    let path = env.shared.join("base");
    let info = image_header(&path);
    // A sparse but fully readable zero page is valid.
    cache_cli_ok(conf, &["info", "--name", "base"]);
    let len = info.local_header_begin + CUBESTOR_HEADER_SIZE as u64 - 1;
    fs::File::options()
        .write(true)
        .open(&path)
        .unwrap()
        .set_len(len)
        .unwrap();
    let file = path.to_str().unwrap();
    for args in [
        &["info", "--name", "base"][..],
        &["info", "--size", "--name", "base"],
        &["clone", "base", "copy"],
        &["prepare", "--name", "base"],
        &["check", "--fix", "--file", file],
        &["diff", file, file],
    ] {
        cache_cli_err(conf, args, "read local header");
    }
    assert_eq!(fs::metadata(&path).unwrap().len(), len);
    assert!(!env.local.join("base").exists());
    assert!(!env.shared.join("copy").exists());
}

#[test]
fn test_priority_type_reclaim_and_prepare() {
    let env = TestEnv::new("priority-reclaim");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let create = |name: &str, extra: &[&str]| {
        let mut args = vec![
            "create",
            "--size",
            "4096",
            "--dir",
            shared,
            "--local-dir",
            local,
            "--name",
            name,
        ];
        args.extend_from_slice(extra);
        run_cli(&args)
    };
    let sync = |name: &str| {
        run_cli(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            name,
        ])
    };

    let (rc, _, err) = create(
        "source",
        &[
            "--type",
            "snapshot",
            "--local-cache-policy",
            "writebehind",
            "--local-cache-writebehind-threshold",
            "256K",
        ],
    );
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_header(&env.local.join("source")).priority, 10);
    assert_eq!(image_header(&env.shared.join("source")).priority, 0);
    let (rc, _, err) = sync("source");
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_header(&env.shared.join("source")).priority, 10);
    let template = (2, 256 * 1024);
    fs::remove_file(env.local.join("source")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "source",
        "--local-cache-policy=writeback",
        "--local-cache-writebehind-threshold=0",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, _, err) = sync("source");
    assert_eq!(rc, 0, "{err}");
    assert_cache_header(&env.shared.join("source"), template, None);

    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--type",
        "template",
        "source",
        "clonevol",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_header(&env.local.join("clonevol")).priority, 30);
    assert_eq!(image_header(&env.shared.join("clonevol")).priority, 10);
    let (rc, _, err) = sync("clonevol");
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_header(&env.shared.join("clonevol")).priority, 30);

    let raw = env.root.join("raw.img");
    fs::write(&raw, vec![7u8; 4096]).unwrap();
    let (rc, _, err) = run_cli(&[
        "import",
        "--file",
        raw.to_str().unwrap(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "imported",
        "--type",
        "checkpoint",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_header(&env.local.join("imported")).priority, 20);
    assert_eq!(image_header(&env.shared.join("imported")).priority, 20);
    // Overlay import sets CUBESTOR_L_F_RECLAIMABLE | CUBESTOR_L_F_READONLY on the local layer.
    assert_eq!(
        image_header(&env.local.join("imported")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        cubestor::backend::overlay::format::CUBESTOR_L_F_RECLAIMABLE
            | cubestor::backend::overlay::format::CUBESTOR_L_F_READONLY
    );
    fs::remove_file(env.local.join("imported")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "imported",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_header(&env.local.join("imported")).priority, 20);
    // Plain prepare does NOT set CUBESTOR_L_F_RECLAIMABLE or CUBESTOR_L_F_READONLY.
    assert_eq!(
        image_header(&env.local.join("imported")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        0
    );

    // Preparing from a non-FULL shared volume does NOT set CUBESTOR_L_F_RECLAIMABLE.
    let (rc, _, err) = create("nonfull", &["--type", "image"]);
    assert_eq!(rc, 0, "{err}");
    fs::remove_file(env.local.join("nonfull")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "nonfull",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(
        image_header(&env.local.join("nonfull")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_L_F_RECLAIMABLE,
        0
    );

    // A clone never inherits the parent's policy flags. Even a read-only
    // child may have private data until its own sync publishes it.
    assert_eq!(
        image_header(&env.local.join("source")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        cubestor::backend::overlay::format::CUBESTOR_L_F_RECLAIMABLE
            | cubestor::backend::overlay::format::CUBESTOR_L_F_READONLY
    );
    assert_eq!(
        image_header(&env.local.join("clonevol")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        cubestor::backend::overlay::format::CUBESTOR_L_F_RECLAIMABLE
            | cubestor::backend::overlay::format::CUBESTOR_L_F_READONLY
    );
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "clonevol",
        "child-writable",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(
        image_header(&env.local.join("child-writable")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        0
    );
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--readonly",
        "clonevol",
        "child-ro",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(
        image_header(&env.local.join("child-ro")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        cubestor::backend::overlay::format::CUBESTOR_L_F_READONLY
    );
    // Clean up the child so only expected volumes remain for reclaim checks below.
    let (rc, _, err) = run_cli(&[
        "delete",
        "--local-dir",
        local,
        "--dir",
        shared,
        "--name",
        "child-ro",
    ]);
    assert_eq!(rc, 0, "{err}");

    for readonly in [true, false] {
        let mut args = vec!["clone", "--local-dir", local, "--shared-dir", shared];
        if readonly {
            args.push("--readonly");
        }
        args.extend(["--reclaimable", "clonevol", "child-bad-reclaim"]);
        let (rc, _, err) = run_cli(&args);
        assert_ne!(rc, 0, "{args:?} must fail");
        assert!(err.contains("unknown option '--reclaimable'"), "{err}");
        assert!(!env.local.join("child-bad-reclaim").exists());
        assert!(!env.shared.join("child-bad-reclaim").exists());
    }

    let (rc, _, err) = run_cli(&[
        "set-local-flags",
        "--local-dir",
        local,
        "--name",
        "imported",
        "--reclaimable",
    ]);
    assert_ne!(
        rc, 0,
        "set-local-flags --reclaimable on a writable volume must fail"
    );
    assert!(err.contains("--reclaimable requires READONLY"), "{err}");

    let (rc, _, err) = run_cli(&[
        "set-local-flags",
        "--local-dir",
        local,
        "--name",
        "imported",
        "--readonly",
        "--reclaimable",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(
        image_header(&env.local.join("imported")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        cubestor::backend::overlay::format::CUBESTOR_L_F_READONLY
            | cubestor::backend::overlay::format::CUBESTOR_L_F_RECLAIMABLE
    );
    let (rc, _, err) = run_cli(&[
        "clear-local-flags",
        "--local-dir",
        local,
        "--name",
        "imported",
        "--readonly",
    ]);
    assert_ne!(
        rc, 0,
        "clear-local-flags --readonly while RECLAIMABLE is set must fail"
    );
    assert!(
        err.contains("cannot clear --readonly while RECLAIMABLE is set"),
        "{err}"
    );
    let (rc, _, err) = run_cli(&[
        "clear-local-flags",
        "--local-dir",
        local,
        "--name",
        "imported",
        "--reclaimable",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(
        image_header(&env.local.join("imported")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        cubestor::backend::overlay::format::CUBESTOR_L_F_READONLY
    );
    let (rc, _, err) = run_cli(&[
        "set-local-flags",
        "--local-dir",
        local,
        "--name",
        "imported",
        "--reclaimable",
    ]);
    assert_eq!(
        rc, 0,
        "set-local-flags --reclaimable succeeds when volume already has READONLY: {err}"
    );
    let (rc, _, err) = run_cli(&[
        "clear-local-flags",
        "--local-dir",
        local,
        "--name",
        "imported",
        "--readonly",
        "--reclaimable",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(
        image_header(&env.local.join("imported")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        0
    );
    let (rc, _, err) = run_cli(&[
        "clear-local-flags",
        "--local-dir",
        local,
        "--name",
        "imported",
    ]);
    assert_ne!(rc, 0, "clear-local-flags must require at least one flag");
    assert!(
        err.contains("--readonly or --reclaimable"),
        "unexpected error: {err}"
    );
    let (rc, _, err) = run_cli(&[
        "set-local-flags",
        "--local-dir",
        local,
        "--name",
        "imported",
        "--follow",
    ]);
    assert_ne!(
        rc, 0,
        "set-local-flags must reject internal flag '--follow'"
    );
    assert!(err.contains("unknown option"), "{err}");

    // Image-typed volumes carry CUBESTOR_L_F_RECLAIMABLE | CUBESTOR_L_F_READONLY
    // after import; when re-prepared on another node with `--readonly --reclaimable`,
    // the local cache rejects writes (EROFS), reports writable=false to frontends,
    // keeps shared-cache copy-up active, and is eligible for level-2 reclaim even
    // while UNSYNCED.
    let (rc, _, err) = run_cli(&[
        "import",
        "--file",
        raw.to_str().unwrap(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "osimage",
        "--type",
        "image",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_header(&env.local.join("osimage")).priority, 40);
    assert_eq!(
        image_header(&env.local.join("osimage")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        cubestor::backend::overlay::format::CUBESTOR_L_F_RECLAIMABLE
            | cubestor::backend::overlay::format::CUBESTOR_L_F_READONLY
    );
    fs::remove_file(env.local.join("osimage")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "osimage",
        "--reclaimable",
    ]);
    assert_ne!(rc, 0, "prepare --reclaimable without --readonly must fail");
    assert!(err.contains("--reclaimable requires --readonly"), "{err}");
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "osimage",
        "--readonly",
        "--reclaimable",
    ]);
    assert_eq!(rc, 0, "{err}");
    let prepared_img = image_header(&env.local.join("osimage"));
    assert_eq!(prepared_img.priority, 40);
    assert_eq!(
        prepared_img.sync_state,
        cubestor::backend::overlay::format::CUBESTOR_SYNC_UNSYNCED
    );
    assert_eq!(
        prepared_img.local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        cubestor::backend::overlay::format::CUBESTOR_L_F_READONLY
            | cubestor::backend::overlay::format::CUBESTOR_L_F_RECLAIMABLE
    );
    let (rc, info_out, err) = run_cli(&["info", "--dir", local, "--name", "osimage"]);
    assert_eq!(rc, 0, "{err}");
    assert!(
        info_out.contains("local_flags delta reclaimable readonly"),
        "expected reclaimable readonly flags in info output:\n{info_out}"
    );

    // On a READONLY + RECLAIMABLE volume opened with force_readonly=false:
    // - shared-cache read copy-up runs and preserves READONLY | RECLAIMABLE;
    // - device writes (pwrite / write_zeroes) are rejected with EROFS.
    // On a writable RECLAIMABLE volume (`imported`), the first device write
    // clears CUBESTOR_L_F_RECLAIMABLE so unpublished writes are never reclaimed.
    {
        use cubestor::core::IoFlags;
        use cubestor::Backend as _;
        let backend = cubestor::backend::overlay::OverlayBackend::open_with_fallback(
            &env.local,
            &env.shared,
            false,
            0,
            0,
            true,
        )
        .unwrap();
        let ro_cache_session = backend.open("osimage", false).unwrap();
        assert!(
            !ro_cache_session.info().writable,
            "READONLY volume must report writable=false to frontends while keeping shared-cache active"
        );
        let mut buf = [0u8; 4096];
        ro_cache_session
            .pread(&mut buf, 0, IoFlags::default())
            .unwrap();
        assert_eq!(buf, [7u8; 4096]);
        let write_err = ro_cache_session
            .pwrite(&[0xAAu8; 4096], 0, IoFlags::default())
            .expect_err("readonly volume must reject pwrite");
        assert_eq!(write_err.errno, libc::EROFS, "{write_err:?}");
        let zero_err = ro_cache_session
            .write_zeroes(0, 4096, IoFlags::default())
            .expect_err("readonly volume must reject write_zeroes");
        assert_eq!(zero_err.errno, libc::EROFS, "{zero_err:?}");
        ro_cache_session.flush().unwrap();
        drop(ro_cache_session);

        let rw_session = backend.open("imported", false).unwrap();
        let data = [0x5Au8; 4096];
        rw_session.pwrite(&data, 0, IoFlags::default()).unwrap();
        rw_session.flush().unwrap();
        drop(rw_session);
    }
    let osimage_after_read = image_header(&env.local.join("osimage"));
    assert!(
        osimage_after_read.last_copyup_time > 0,
        "shared-cache read copy-up must run on readonly volume"
    );
    assert_eq!(
        osimage_after_read.local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        cubestor::backend::overlay::format::CUBESTOR_L_F_READONLY
            | cubestor::backend::overlay::format::CUBESTOR_L_F_RECLAIMABLE,
        "shared-cache read copy-up must preserve READONLY | RECLAIMABLE"
    );
    assert_eq!(
        image_header(&env.local.join("imported")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_L_F_RECLAIMABLE,
        0,
        "first device write must clear CUBESTOR_L_F_RECLAIMABLE"
    );

    // `resize` rejects READONLY volumes and succeeds on writable volumes.
    let (rc, _, err) = run_cli(&[
        "resize",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "osimage",
        "--size",
        "8M",
    ]);
    assert_ne!(rc, 0, "resize must reject READONLY volume");
    assert!(
        err.contains("readonly volume cannot be resized"),
        "unexpected resize error: {err}"
    );
    let (rc, _, err) = run_cli(&[
        "resize",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "child-writable",
        "--size",
        "8M",
    ]);
    assert_eq!(rc, 0, "{err}");
    let resized_child = image_header(&env.local.join("child-writable"));
    assert_eq!(resized_child.virtual_size, 8 * 1024 * 1024);
    assert_eq!(
        resized_child.local_flags & cubestor::backend::overlay::format::CUBESTOR_L_F_RECLAIMABLE,
        0,
        "writable resized volume must not carry CUBESTOR_L_F_RECLAIMABLE"
    );

    let (rc, dry_out, err) = run_cli(&[
        "reclaim",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--level",
        "0",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(
        dry_out.contains("name=osimage") && dry_out.contains("reason=reclaimable"),
        "prepared image should be a level-2 reclaim candidate:\n{dry_out}"
    );
    assert!(
        !dry_out.contains("name=imported "),
        "written prepared volume must not be reclaimed after RECLAIMABLE is cleared:\n{dry_out}"
    );
    assert!(
        !dry_out.contains("name=nonfull "),
        "prepared non-FULL volume must not be reclaimed:\n{dry_out}"
    );
    assert!(
        !dry_out.contains("name=child-writable "),
        "writable clone without reclaim/sync must not be reclaimed:\n{dry_out}"
    );

    let (rc, _, err) = create("badvol", &["--priority", "1", "--type", "template"]);
    assert_ne!(rc, 0);
    assert!(
        err.contains("--priority and --type are mutually exclusive"),
        "{err}"
    );
    assert!(!env.local.join("badvol").exists());
    assert!(!env.shared.join("badvol").exists());

    let (rc, _, err) = create("orphanlow", &["--priority", "0"]);
    assert_eq!(rc, 0, "{err}");
    let (rc, _, err) = create("orphanhigh", &["--priority", "9"]);
    assert_eq!(rc, 0, "{err}");
    fs::remove_file(env.shared.join("orphanlow")).unwrap();
    fs::remove_file(env.shared.join("orphanhigh")).unwrap();
    let (rc, out, err) = run_cli(&[
        "reclaim",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--level",
        "0",
    ]);
    assert_eq!(rc, 0, "{err}");
    let low_pos = out.find("name=orphanlow").expect("low orphan candidate");
    let high_pos = out.find("name=orphanhigh").expect("high orphan candidate");
    assert!(low_pos < high_pos, "{out}");
    assert!(env.local.join("orphanlow").exists());
    let (rc, out, err) = run_cli(&[
        "reclaim",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--level",
        "1",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("action=delete"), "{out}");
    assert!(!env.local.join("orphanlow").exists());
    assert!(!env.local.join("orphanhigh").exists());
    assert_cache_header(&env.local.join("source"), template, Some((1, 0)));

    let available =
        cubestor::backend::overlay::reclaim::filesystem_available_bytes(&env.local).unwrap();
    let low_mib = (available / (1024 * 1024) + 2).to_string();
    let high_mib = (available / (1024 * 1024) + 3).to_string();
    let (rc, out, err) = run_cli(&[
        "reclaim",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--level",
        "2",
        "--reclaim-low",
        &low_mib,
        "--reclaim-high",
        &high_mib,
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("name=source"), "{out}");
    assert!(out.contains("name=osimage"), "{out}");
    assert!(!env.local.join("source").exists());
    assert!(env.shared.join("source").exists());
    assert!(!env.local.join("osimage").exists());
    assert!(env.shared.join("osimage").exists());
    assert!(env.local.join("imported").exists());
    assert!(env.local.join("nonfull").exists());
    assert!(env.local.join("child-writable").exists());
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "source",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_header(&env.local.join("source")).priority, 10);
    assert_cache_header(&env.local.join("source"), template, Some(template));
    assert_eq!(
        image_header(&env.local.join("source")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        0
    );
}

#[test]
fn test_daemon_reclaim_thread_waits_for_lock_and_stops() {
    use cubestor::backend::overlay::reclaim::ReclaimSettings;
    use cubestor::io_util::{lock_file_ex, open_path};
    use cubestor::Backend as _;
    use std::os::fd::AsRawFd;

    let env = TestEnv::new("daemon-reclaim");
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "4096",
        "--dir",
        env.shared.to_str().unwrap(),
        "--local-dir",
        env.local.to_str().unwrap(),
        "--name",
        "orphan",
    ]);
    assert_eq!(rc, 0, "{err}");
    fs::remove_file(env.shared.join("orphan")).unwrap();
    let locked = open_path(
        &env.local.join("orphan"),
        libc::O_RDONLY | libc::O_CLOEXEC,
        0,
    )
    .unwrap();
    lock_file_ex(locked.as_raw_fd()).unwrap();

    let settings = ReclaimSettings {
        level: 1,
        low_bytes: None,
        high_bytes: None,
        interval_secs: 1,
    };
    let backend = OverlayBackend::open_with_reclaim(
        &env.local,
        &env.shared,
        true,
        0,
        0,
        false,
        cubestor::ratelimit::RwLimit::unlimited(),
        cubestor::ratelimit::RwLimit::unlimited(),
        cubestor::ratelimit::RwLimit::unlimited(),
        settings,
    )
    .unwrap();
    thread::sleep(Duration::from_millis(1300));
    assert!(env.local.join("orphan").exists());
    drop(locked);
    thread::sleep(Duration::from_millis(1300));
    assert!(!env.local.join("orphan").exists());
    let started = Instant::now();
    backend.shutdown();
    assert!(started.elapsed() < Duration::from_secs(3));
}

#[test]
fn test_reclaim_level_two_stops_at_high_watermark_and_lock_busy() {
    use cubestor::io_util::{lock_file_ex, open_path};
    use std::os::fd::AsRawFd;

    let env = TestEnv::new("reclaim-high");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let raw = env.root.join("raw.img");
    fs::write(&raw, vec![3u8; 32 * 1024 * 1024]).unwrap();
    for (name, priority) in [("first", "0"), ("second", "9")] {
        let (rc, _, err) = run_cli(&[
            "import",
            "--file",
            raw.to_str().unwrap(),
            "--dir",
            shared,
            "--local-dir",
            local,
            "--name",
            name,
            "--priority",
            priority,
        ]);
        assert_eq!(rc, 0, "{err}");
    }

    let lock_fd = open_path(
        &env.local.join(".reclaim.lock"),
        libc::O_RDWR | libc::O_CREAT | libc::O_CLOEXEC,
        0o600,
    )
    .unwrap();
    lock_file_ex(lock_fd.as_raw_fd()).unwrap();
    let (rc, _, err) = run_cli(&[
        "reclaim",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--level",
        "1",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("reclaim is already running"), "{err}");
    assert!(env.local.join("first").exists());
    drop(lock_fd);

    let available =
        cubestor::backend::overlay::reclaim::filesystem_available_bytes(&env.local).unwrap();
    let mib = 1024 * 1024;
    let low_mib = (available / mib + 12).to_string();
    let high_mib = (available / mib + 24).to_string();
    let (rc, out, err) = run_cli(&[
        "reclaim",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--level",
        "2",
        "--reclaim-low",
        &low_mib,
        "--reclaim-high",
        &high_mib,
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(!env.local.join("first").exists(), "{out}");
    assert!(env.local.join("second").exists(), "{out}");
    assert!(out.contains("high-watermark-reached"), "{out}");
}

#[test]
fn test_local_backend_priority_and_reclaim_rejected() {
    let env = TestEnv::new("local-priority");
    let dir = env.root.join("files");
    fs::create_dir_all(&dir).unwrap();
    let cfg = env.root.join("cubestord.conf");
    fs::write(
        &cfg,
        format!(
            "[frontend]\ntype = nbd\nlisten = {}\n\n[backend]\ntype = local\ndir = {}\n",
            env.listen(),
            dir.display()
        ),
    )
    .unwrap();
    let cfg = cfg.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "--config", cfg, "create", "--name", "filevol", "--size", "4096", "--type", "template",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_header(&dir.join("filevol")).priority, 30);
    let (rc, _, err) = run_cli(&[
        "--config",
        cfg,
        "clone",
        "filevol",
        "fileclone",
        "--priority",
        "9",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_header(&dir.join("fileclone")).priority, 9);
    let (rc, _, err) = run_cli(&["--config", cfg, "reclaim", "--level", "0"]);
    assert_ne!(rc, 0);
    assert!(
        err.contains("only supported by the overlay backend"),
        "{err}"
    );

    // Local backend supports `--readonly` on clone/set/clear-local-flags and
    // rejects `--reclaimable` because local volumes cannot be reclaimed.
    let (rc, _, err) = run_cli(&["--config", cfg, "clone", "filevol", "filero", "--readonly"]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(
        image_header(&dir.join("filero")).local_flags
            & cubestor::backend::overlay::format::CUBESTOR_USER_LOCAL_FLAG_MASK,
        cubestor::backend::overlay::format::CUBESTOR_L_F_READONLY
    );
    let (rc, _, err) = run_cli(&[
        "--config",
        cfg,
        "clone",
        "filevol",
        "filereclaim",
        "--reclaimable",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("unknown option '--reclaimable'"), "{err}");
    let (rc, _, err) = run_cli(&[
        "--config",
        cfg,
        "set-local-flags",
        "--name",
        "filevol",
        "--reclaimable",
    ]);
    assert_ne!(rc, 0);
    assert!(
        err.contains("reclaimable is only supported by the overlay backend"),
        "{err}"
    );
    let (rc, _, err) = run_cli(&[
        "--config", cfg, "resize", "--name", "filero", "--size", "8192",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("readonly volume cannot be resized"), "{err}");
    let (rc, _, err) = run_cli(&[
        "--config",
        cfg,
        "clear-local-flags",
        "--name",
        "filero",
        "--readonly",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, _, err) = run_cli(&[
        "--config", cfg, "resize", "--name", "filero", "--size", "8192",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_header(&dir.join("filero")).virtual_size, 8192);
    assert!(dir.join("filevol").exists());
}

#[test]
fn test_high_concurrency_pipelined_rw_and_malformed_clients() {
    let env = TestEnv::new("concurrency");
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "4M",
        "--dir",
        env.shared.to_str().unwrap(),
        "--local-dir",
        env.local.to_str().unwrap(),
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv = env.start_server(true, false);

    // Blast malformed / truncated connections concurrently to verify stability
    for kind in 0..5 {
        let mut s = TcpStream::connect(env.listen().as_str()).unwrap();
        let mut init = [0u8; 18];
        let _ = s.read_exact(&mut init);
        match kind {
            0 => {} // immediate EOF
            1 => {
                let _ = s.write_all(&0xdead_beefu32.to_be_bytes());
            }
            2 => {
                let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
                let _ = s.write_all(&cflags.to_be_bytes());
                let _ = s.write_all(&[0xffu8; 16]); // bad option magic
            }
            _ => {
                let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
                let _ = c.sock.write_all(&[0x11u8; 28]); // bad request magic in transmission
            }
        }
    }

    // 8 threads concurrently writing distinct pages and reading across shared RwLock
    let sock_arc = Arc::new(env.listen());
    let mut handles = Vec::new();
    for tid in 0..8u8 {
        let sp = Arc::clone(&sock_arc);
        handles.push(thread::spawn(move || {
            let mut c = NbdTestClient::connect(&sp, "vol", true);
            for step in 0..32u64 {
                let page_idx = (tid as u64) * 64 + step;
                let off = page_idx * (CUBESTOR_BLOCK_SIZE as u64);
                let val = tid.wrapping_mul(17).wrapping_add(step as u8);
                let buf = vec![val; CUBESTOR_BLOCK_SIZE as usize];
                assert_eq!(c.pwrite(off, &buf, 0), 0);
                let got = c.pread(off, CUBESTOR_BLOCK_SIZE).unwrap();
                assert_eq!(got, buf);
            }
            assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
            c.disconnect();
        }));
    }
    for h in handles {
        h.join().unwrap();
    }

    // Pipelined multi-request burst on a single socket followed immediately by NBD_CMD_DISC
    // (verifies pool.rs drains in-flight requests cleanly before closing on ClientDone!)
    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        let nreqs = 16u64;
        let mut send_buf = Vec::new();
        for k in 0..nreqs {
            let mut req = [0u8; 28];
            req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
            req[6..8].copy_from_slice(&NBD_CMD_READ.to_be_bytes());
            req[8..16].copy_from_slice(&(1000 + k).to_be_bytes());
            req[16..24].copy_from_slice(&(k * 4096).to_be_bytes());
            req[24..28].copy_from_slice(&4096u32.to_be_bytes());
            send_buf.extend_from_slice(&req);
        }
        let mut disc = [0u8; 28];
        disc[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        disc[6..8].copy_from_slice(&NBD_CMD_DISC.to_be_bytes());
        send_buf.extend_from_slice(&disc);
        c.sock.write_all(&send_buf).unwrap();

        for _ in 0..nreqs {
            let mut hdr = [0u8; 16];
            c.sock.read_exact(&mut hdr).unwrap();
            assert_eq!(
                u32::from_be_bytes(hdr[0..4].try_into().unwrap()),
                NBD_SIMPLE_REPLY_MAGIC
            );
            assert_eq!(u32::from_be_bytes(hdr[4..8].try_into().unwrap()), 0);
            let mut payload = [0u8; 4096];
            c.sock.read_exact(&mut payload).unwrap();
        }
    }

    let raw_hdr = fs::read(env.local.join("vol")).unwrap();
    let h = CubestorHeader::load(raw_hdr[..CUBESTOR_HEADER_SIZE].try_into().unwrap()).unwrap();
    assert_ne!(h.global_flags & CUBESTOR_G_F_FULL, 0);

    srv.shutdown();
}

/// Kernel NBD attach binds /dev/nbdN, `devices` reports plugin/name, mmap+flush
/// persist through the page cache, and detach fences the export.
#[test]
#[ignore = "requires root and free kernel /dev/nbd200..500"]
fn test_kernel_nbd_attach_mmap_devices_and_detach_fence() {
    let env = TestEnv::new("kattach");
    let config = env.root.join("attach.conf");
    fs::write(&config, format!(
        "[frontend]\ntype = nbd\nlisten = {}\n[backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n",
        env.listen(), env.local.display(), env.shared.display()
    )).unwrap();
    let conf = config.to_str().unwrap();
    cache_cli_ok(
        conf,
        &[
            "create",
            "--size",
            "2M",
            "--name",
            "kvol",
            "--local-cache-policy=writebehind",
            "--local-cache-writebehind-threshold=16K",
        ],
    );
    cache_cli_ok(conf, &["sync", "--name", "kvol"]);
    // Force attach to materialize the published template, without a manual prepare.
    fs::remove_file(env.local.join("kvol")).unwrap();

    let mut child = Command::new(srv_bin())
        .args([
            "--frontend",
            "nbd",
            "--multi-instance",
            "--listen",
            env.listen().as_str(),
            "-t",
            "8",
            "--backend",
            "overlay",
            &format!("--local-dir={}", env.local.display()),
            &format!("--shared-dir={}", env.shared.display()),
        ])
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .expect("spawn cubestord");

    for _ in 0..100 {
        if TcpStream::connect(env.listen().as_str()).is_ok() {
            break;
        }
        thread::sleep(Duration::from_millis(20));
    }
    assert!(
        TcpStream::connect(env.listen().as_str()).is_ok(),
        "cubestord did not listen"
    );

    // Pick a high free /dev/nbdN (200..500) so we never touch low devices
    let mut chosen_dev: Option<String> = None;
    for idx in 200..500 {
        let sz_path = format!("/sys/block/nbd{idx}/size");
        let pid_path = format!("/sys/block/nbd{idx}/pid");
        if let Ok(s) = fs::read_to_string(&sz_path) {
            if s.trim() == "0" && !Path::new(&pid_path).exists() {
                chosen_dev = Some(format!("/dev/nbd{idx}"));
                break;
            }
        }
    }
    let dev = chosen_dev.expect("find free /dev/nbdN in 200..500");

    let (rc, out, err) = run_cli(&[
        "--config",
        conf,
        "--frontend",
        "nbd",
        "attach",
        "--listen",
        env.listen().as_str(),
        "--device",
        &dev,
        "--name",
        "kvol",
    ]);
    assert_eq!(rc, 0, "attach failed: {err}");
    assert!(out.contains(&format!("device {dev}")));
    assert!(out.contains("pid -"), "{out}");

    // `devices` must identify this cubestord and report `plugin cubestor name kvol`.
    // Default frontend is NVMe; ask for NBD listing explicitly.
    let (rc, devs_out, err) = run_cli(&["--frontend", "nbd", "devices"]);
    assert_eq!(rc, 0, "devices failed: {err}");
    let dev_short = dev.trim_start_matches("/dev/");
    assert!(
        devs_out.contains(&format!(
            "{dev_short} size {} plugin cubestor name kvol",
            2 * 1024 * 1024
        )),
        "unexpected devices output:\n{devs_out}"
    );

    // Buffered device write stays dirty until --light pushes it into the backend page cache.
    {
        let mut f = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&dev)
            .unwrap();
        f.write_all(&[0x5Au8; 4096]).unwrap();
        f.flush().unwrap();
    }
    let (rc, _, err) = run_cli(&["flush", "--device", &dev, "--light"]);
    assert_eq!(rc, 0, "flush --light failed: {err}");
    assert_eq!(image_page(&env.local.join("kvol"), 0), vec![0x5Au8; 4096]);

    // MAP_SHARED mmap write + msync on the kernel block device
    {
        let f = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .open(&dev)
            .unwrap();
        let len = 8192usize;
        let ptr = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                len,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_SHARED,
                std::os::fd::AsRawFd::as_raw_fd(&f),
                0,
            )
        };
        assert_ne!(ptr, libc::MAP_FAILED);
        unsafe {
            std::ptr::write_bytes(ptr as *mut u8, 0x7E, len);
            assert_eq!(libc::msync(ptr, len, libc::MS_SYNC), 0);
            libc::munmap(ptr, len);
        }
    }

    // Flush via the kernel device, then detach. DetachFence must release the cubestord export.
    let (rc, _, err) = run_cli(&["flush", "--device", &dev]);
    assert_eq!(rc, 0, "flush --device failed: {err}");

    let (rc, out, err) = run_cli(&["detach", "--device", &dev]);
    assert_eq!(rc, 0, "detach failed: {err}");
    assert!(out.contains(&format!("detached {dev}")));

    unsafe { libc::kill(child.id() as i32, libc::SIGTERM) };
    let status = child.wait().unwrap();
    assert!(status.success());
    assert_cache_header(&env.local.join("kvol"), (2, 16384), Some((2, 16384)));
}

#[test]
fn test_local_backend_config_clone_and_lock() {
    let id = TEST_SEQ.fetch_add(1, Ordering::Relaxed);
    let root =
        std::env::temp_dir().join(format!("tmp-cubestor-local-{}-{}", std::process::id(), id));
    let _ = fs::remove_dir_all(&root);
    fs::create_dir_all(&root).unwrap();
    let dir = root.join("files");
    fs::create_dir_all(&dir).unwrap();
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let sock = listener.local_addr().unwrap().to_string();
    drop(listener);
    let cfg = root.join("cubestord.conf");
    fs::write(
        &cfg,
        format!(
            "[common]\nthreads = 4\n\n[frontend]\ntype = nbd\nlisten = {sock}\n\n[backend]\ntype = local\ndir = {}\n",
            dir.display()
        ),
    )
    .unwrap();

    let (rc, _, err) = run_cli(&[
        "--config",
        cfg.to_str().unwrap(),
        "local",
        "create",
        "--name",
        "disk.img",
        "--size",
        "1M",
    ]);
    assert_eq!(rc, 0, "{err}");

    let (loaded, _) = config::load(&[
        "cubestord".into(),
        "--config".into(),
        cfg.display().to_string(),
        "--readonly".into(),
    ])
    .expect("config");
    match loaded.backend {
        cubestor::config::BackendConfig::Local { .. } => {}
        other => panic!("expected local backend, got {other:?}"),
    }
    assert!(loaded.common.readonly);

    let mut child = Command::new(srv_bin())
        .args([
            "--multi-instance",
            "--config",
            cfg.to_str().unwrap(),
            "--threads",
            "2",
        ])
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
    let ready = std::time::Instant::now();
    while TcpStream::connect(&sock).is_err() {
        if ready.elapsed() > Duration::from_secs(5) {
            panic!("cubestord did not listen");
        }
        thread::sleep(Duration::from_millis(20));
    }

    let mut client = NbdTestClient::connect(&sock, "disk.img", false);
    let buf = client.pread(0, 4096).expect("read");
    assert!(buf.iter().all(|b| *b == 0));

    let (rc, _, err) = run_cli(&[
        "local",
        "clone",
        "--dir",
        dir.to_str().unwrap(),
        "disk.img",
        "disk-clone.img",
    ]);
    assert_eq!(rc, 0, "online clone failed: {err}");

    drop(client);
    unsafe { libc::kill(child.id() as i32, libc::SIGTERM) };
    let _ = child.wait();

    let (rc, out, err) = run_cli(&["local", "list", "volume", "--dir", dir.to_str().unwrap()]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("disk-clone.img"));
    let _ = fs::remove_dir_all(&root);
}

#[test]
fn test_follow_rejects_different_base_block_indexes() {
    use cubestor::backend::overlay::format::{
        cubestor_block, cubestor_is_block, encode_u32s, new_volume_uuid, CUBESTOR_ABSENT,
        CUBESTOR_FROM_SHARED, CUBESTOR_ZERO,
    };

    let env = TestEnv::new("follow-cross-node");
    let vsize = 16 * 1024u64; // 4 pages
    let base_uuid = new_volume_uuid().unwrap();
    let child_uuid = new_volume_uuid().unwrap();

    let write_img = |path: &Path, info: &CubestorHeader, map: &[u32], blocks: &[[u8; 4096]]| {
        let total = volume_image_len(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            info.chunk_count,
        ) as usize;
        let mut raw = vec![0u8; total];
        let mut hdr = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut hdr);
        raw[..CUBESTOR_HEADER_SIZE].copy_from_slice(&hdr);
        let mut local_hdr = [0u8; CUBESTOR_HEADER_SIZE];
        info.store_local(&mut local_hdr);
        let local_off = info.local_header_begin as usize;
        raw[local_off..local_off + CUBESTOR_HEADER_SIZE].copy_from_slice(&local_hdr);
        let per_chunk = info.nentries as usize;
        for chunk in 0..info.chunk_count.max(1) as usize {
            let start = chunk * per_chunk;
            let meta = chunk_meta_begin(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                chunk as u32,
            );
            let mut entries = vec![CUBESTOR_ABSENT; per_chunk];
            if start < map.len() {
                entries[..(map.len() - start).min(per_chunk)]
                    .copy_from_slice(&map[start..(map.len() - start).min(per_chunk) + start]);
            }
            encode_u32s(
                &mut raw[meta as usize..meta as usize + per_chunk * 4],
                &entries,
            );
            for &ent in &entries {
                if cubestor_is_block(ent) {
                    let blk = cubestor_block(ent);
                    let bit = (blk - 1) as usize;
                    let off = chunk_alloc_bitmap_begin(meta, info.nentries, info.block_size)
                        as usize
                        + bit / 8;
                    raw[off] |= 1u8 << (bit % 8);
                }
            }
        }
        for (i, blk) in blocks.iter().enumerate() {
            let off = chunk_data_begin(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                0,
            ) as usize
                + i * (info.block_size as usize);
            raw[off..off + CUBESTOR_BLOCK_SIZE as usize].copy_from_slice(blk);
        }
        fs::write(path, &raw).unwrap();
    };

    // Node B's local/base has different block indexes: block 1 stores page 1 (0xBB),
    // block 2 stores page 0 (0xAA), page 2 is ABSENT, page 3 is ZERO.
    let mut base_local = CubestorHeader::new_empty(vsize, "base", "").unwrap();
    base_local.uuid = base_uuid;
    base_local.block_count = 2;
    base_local.global_flags = CUBESTOR_G_F_FULL;
    write_img(
        &env.local.join("base"),
        &base_local,
        &[2 | CUBESTOR_FROM_SHARED, 1, CUBESTOR_ABSENT, CUBESTOR_ZERO],
        &[[0xBBu8; 4096], [0xAAu8; 4096]],
    );

    // Child has Node A's block numbering: page 0 -> blk 1, page 1 -> blk 2, page 2 -> blk 3,
    // page 3 -> ZERO, delta bitmap cleared, FOLLOW set. Since the indexes differ,
    // reads must fall back to the child's own local blocks.
    let mut child_shared = CubestorHeader::new_empty(vsize, "child", "base").unwrap();
    child_shared.uuid = child_uuid;
    child_shared.base_uuid = base_uuid;
    child_shared.block_count = 3;
    child_shared.local_flags = CUBESTOR_L_F_FOLLOW;
    write_img(
        &env.shared.join("child"),
        &child_shared,
        &[1, 2, 3, CUBESTOR_ZERO],
        &[[0xAAu8; 4096], [0xBBu8; 4096], [0xCCu8; 4096]],
    );

    let mut child_local = child_shared.clone();
    child_local.global_flags = CUBESTOR_G_F_FULL;
    child_local.local_flags = CUBESTOR_L_F_FOLLOW;
    // Poison blk 1 & blk 2 in local/child so we also prove pages 0 & 1 actually came from local/base,
    // while blk 3 holds 0xCC to verify fallback when base_map[2] == ABSENT.
    write_img(
        &env.local.join("child"),
        &child_local,
        &[1, 2, 3, CUBESTOR_ZERO],
        &[[0xEEu8; 4096], [0xFFu8; 4096], [0xCCu8; 4096]],
    );

    // Also create coldChild on shared only (local/coldChild absent on Node B -> map starts ABSENT).
    let mut cold_shared = child_shared.clone();
    cold_shared.uuid = new_volume_uuid().unwrap();
    cubestor::backend::overlay::format::set_name(&mut cold_shared.name, "cold");
    write_img(
        &env.shared.join("cold"),
        &cold_shared,
        &[1, 2, 3, CUBESTOR_ZERO],
        &[[0xAAu8; 4096], [0xBBu8; 4096], [0xCCu8; 4096]],
    );

    // Same block index: FOLLOW may read base; a volume without FOLLOW keeps its own block.
    let base2_uuid = new_volume_uuid().unwrap();
    let mut base2 = CubestorHeader::new_empty(vsize, "base2", "").unwrap();
    base2.uuid = base2_uuid;
    base2.block_count = 1;
    base2.global_flags = CUBESTOR_G_F_FULL;
    write_img(
        &env.local.join("base2"),
        &base2,
        &[1, CUBESTOR_ABSENT, CUBESTOR_ABSENT, CUBESTOR_ABSENT],
        &[[0x11u8; 4096]],
    );
    let mut followed = CubestorHeader::new_empty(vsize, "followed", "base2").unwrap();
    followed.uuid = new_volume_uuid().unwrap();
    followed.base_uuid = base2_uuid;
    followed.block_count = 1;
    followed.local_flags = CUBESTOR_L_F_FOLLOW;
    write_img(
        &env.shared.join("followed"),
        &followed,
        &[1, CUBESTOR_ABSENT, CUBESTOR_ABSENT, CUBESTOR_ABSENT],
        &[[0x22u8; 4096]],
    );
    write_img(
        &env.local.join("followed"),
        &followed,
        &[1, CUBESTOR_ABSENT, CUBESTOR_ABSENT, CUBESTOR_ABSENT],
        &[[0x22u8; 4096]],
    );
    let mut plain = followed.clone();
    plain.uuid = new_volume_uuid().unwrap();
    cubestor::backend::overlay::format::set_name(&mut plain.name, "plain");
    plain.global_flags = CUBESTOR_G_F_FULL;
    plain.local_flags = 0;
    write_img(
        &env.shared.join("plain"),
        &plain,
        &[1, CUBESTOR_ABSENT, CUBESTOR_ABSENT, CUBESTOR_ABSENT],
        &[[0x33u8; 4096]],
    );
    write_img(
        &env.local.join("plain"),
        &plain,
        &[1, CUBESTOR_ABSENT, CUBESTOR_ABSENT, CUBESTOR_ABSENT],
        &[[0x33u8; 4096]],
    );

    let full_uuid = new_volume_uuid().unwrap();
    let mut full_local = CubestorHeader::new_empty(vsize, "fullhole", "").unwrap();
    full_local.uuid = full_uuid;
    full_local.global_flags = CUBESTOR_G_F_FULL;
    write_img(
        &env.local.join("fullhole"),
        &full_local,
        &[
            CUBESTOR_ABSENT,
            CUBESTOR_ABSENT,
            CUBESTOR_ABSENT,
            CUBESTOR_ABSENT,
        ],
        &[],
    );
    let mut full_shared = full_local.clone();
    full_shared.global_flags = 0;
    full_shared.block_count = 1;
    write_img(
        &env.shared.join("fullhole"),
        &full_shared,
        &[1, CUBESTOR_ABSENT, CUBESTOR_ABSENT, CUBESTOR_ABSENT],
        &[[0xABu8; 4096]],
    );

    let srv = env.start_server(true, false);

    {
        let mut c = NbdTestClient::connect(&env.listen(), "child", true);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0xEEu8; 4096]);
        assert_eq!(c.pread(4096, 4096).unwrap(), vec![0xFFu8; 4096]);
        assert_eq!(c.pread(8192, 4096).unwrap(), vec![0xCCu8; 4096]);
        assert_eq!(c.pread(12288, 4096).unwrap(), vec![0u8; 4096]);
        c.disconnect();
    }
    {
        let mut c = NbdTestClient::connect(&env.listen(), "followed", true);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0x11u8; 4096]);
        c.disconnect();
    }
    {
        let mut c = NbdTestClient::connect(&env.listen(), "plain", true);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0x33u8; 4096]);
        c.disconnect();
    }
    {
        let mut c = NbdTestClient::connect(&env.listen(), "fullhole", true);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0u8; 4096]);
        c.disconnect();
    }

    {
        let (rc, _, err) = run_cli(&[
            "prepare",
            "--local-dir",
            env.local.to_str().unwrap(),
            "--shared-dir",
            env.shared.to_str().unwrap(),
            "--name",
            "cold",
        ]);
        assert_eq!(rc, 0, "{err}");
        let mut c = NbdTestClient::connect(&env.listen(), "cold", false);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0xAAu8; 4096]);
        assert_eq!(c.pread(4096, 4096).unwrap(), vec![0xBBu8; 4096]);
        // ABSENT pages do not use follow; read-only access falls back to shared/cold.
        let cold_raw = fs::read(env.local.join("cold")).unwrap();
        let cold_hdr =
            CubestorHeader::load(cold_raw[..CUBESTOR_HEADER_SIZE].try_into().unwrap()).unwrap();
        assert_eq!(cold_hdr.block_count, cold_hdr.chunk_blocks);

        // Page 2 is ABSENT in local/base -> falls back to shared/cold cleanly.
        assert_eq!(c.pread(8192, 4096).unwrap(), vec![0xCCu8; 4096]);
        c.disconnect();
    }

    srv.shutdown();
}

fn overwrite_page_bytes(path: &Path, page: u32, byte: u8) {
    let mut raw = fs::read(path).unwrap();
    let info = CubestorHeader::load(raw[..CUBESTOR_HEADER_SIZE].try_into().unwrap()).unwrap();
    let blk = cubestor_block(map_entry(&raw, &info, page));
    assert!(blk > 0, "{path:?} page {page} has no block");
    let chunk = page / info.chunk_blocks;
    let off = chunk_data_begin(
        info.chunk_meta_offset,
        info.chunk_meta_bytes,
        info.chunk_blocks,
        info.block_size,
        chunk,
    ) as usize
        + (blk as usize - 1) * (info.block_size as usize);
    let end = off + info.block_size as usize;
    raw[off..end].fill(byte);
    fs::write(path, raw).unwrap();
}

#[test]
fn test_delta_clone_syncs_only_blocks_modified_after_clone() {
    let env = TestEnv::new("delta-clone");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "16384",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv = env.start_server(true, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "base", false);
        assert_eq!(c.pwrite(0, &[0x11; 4096], 0), 0);
        c.disconnect();
    }
    srv.shutdown();

    // Shared is not FULL yet, so the cloned local must not carry Delta.
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "base",
        "early",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(
        image_header(&env.local.join("early")).local_flags & CUBESTOR_L_F_DELTA,
        0
    );
    let (rc, _, err) = run_cli(&[
        "delete",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "early",
    ]);
    assert_eq!(rc, 0, "{err}");

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_ne!(
        image_header(&env.shared.join("base")).global_flags & CUBESTOR_G_F_FULL,
        0
    );

    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "base",
        "child",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_ne!(
        image_header(&env.local.join("child")).local_flags & CUBESTOR_L_F_DELTA,
        0
    );
    assert_eq!(
        image_header(&env.shared.join("child")).local_flags & CUBESTOR_L_F_DELTA,
        0
    );

    // Poison the inherited shared block. A delta sync must leave it untouched.
    overwrite_page_bytes(&env.shared.join("child"), 0, 0xEE);

    let srv = env.start_server(true, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "child", false);
        assert_eq!(c.pwrite(4096, &[0x33; 4096], 0), 0);
        c.disconnect();
    }
    srv.shutdown();

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "child",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_page(&env.shared.join("child"), 0), vec![0xEEu8; 4096]);
    assert_eq!(image_page(&env.shared.join("child"), 1), vec![0x33u8; 4096]);
    let synced_shared = image_header(&env.shared.join("child"));
    assert_ne!(synced_shared.global_flags & CUBESTOR_G_F_FULL, 0);
    assert_eq!(synced_shared.local_flags & CUBESTOR_L_F_DELTA, 0);
    assert_ne!(
        image_header(&env.local.join("child")).local_flags & CUBESTOR_L_F_DELTA,
        0
    );
}

fn image_header(path: &Path) -> CubestorHeader {
    let raw = fs::read(path).unwrap();
    cubestor::backend::overlay::format::load_image_bytes(&raw).unwrap()
}

fn map_entry(raw: &[u8], _info: &CubestorHeader, page: u32) -> u32 {
    let info = _info;
    let chunk = page / info.chunk_blocks;
    let within = page % info.chunk_blocks;
    let off = chunk_meta_begin(
        info.chunk_meta_offset,
        info.chunk_meta_bytes,
        info.chunk_blocks,
        info.block_size,
        chunk,
    ) as usize
        + within as usize * 4;
    let bytes: [u8; 4] = raw[off..off + 4].try_into().unwrap();
    u32::from_ne_bytes(bytes)
}

fn image_page(path: &Path, page: u32) -> Vec<u8> {
    let raw = fs::read(path).unwrap();
    let info = CubestorHeader::load(raw[..CUBESTOR_HEADER_SIZE].try_into().unwrap()).unwrap();
    let blk = cubestor_block(map_entry(&raw, &info, page));
    assert!(blk > 0, "{path:?} page {page} has no block");
    let chunk = page / info.chunk_blocks;
    let off = chunk_data_begin(
        info.chunk_meta_offset,
        info.chunk_meta_bytes,
        info.chunk_blocks,
        info.block_size,
        chunk,
    ) as usize
        + (blk as usize - 1) * (info.block_size as usize);
    raw[off..off + 4096].to_vec()
}

fn wait_child(mut child: Child, timeout: Duration) -> (Option<i32>, String, String) {
    let start = Instant::now();
    loop {
        match child.try_wait() {
            Ok(Some(status)) => {
                let mut out = String::new();
                let mut err = String::new();
                if let Some(mut stdout) = child.stdout.take() {
                    let _ = stdout.read_to_string(&mut out);
                }
                if let Some(mut stderr) = child.stderr.take() {
                    let _ = stderr.read_to_string(&mut err);
                }
                return (status.code(), out, err);
            }
            Ok(None) if start.elapsed() > timeout => {
                let _ = child.kill();
                let _ = child.wait();
                return (None, String::new(), String::new());
            }
            _ => thread::sleep(Duration::from_millis(20)),
        }
    }
}

fn wait_until(timeout: Duration, mut ready: impl FnMut() -> bool) -> bool {
    let start = Instant::now();
    while start.elapsed() < timeout {
        if ready() {
            return true;
        }
        thread::sleep(Duration::from_millis(20));
    }
    ready()
}

/// A shared block stays reserved when another node prepares a fresh local and writes elsewhere.
#[test]
fn test_regression_shared_block_is_not_reused() {
    let env = TestEnv::new("block-reserve");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "16384",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "m",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv = env.start_server(true, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "m", false);
        assert_eq!(c.pwrite(0, &[0x11; 4096], 0), 0);
        c.disconnect();
    }
    srv.shutdown();

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "m",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "m",
        "c",
    ]);
    assert_eq!(rc, 0, "{err}");
    fs::remove_file(env.local.join("c")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "c",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv = env.start_server(true, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "c", false);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0x11; 4096]);
        assert_eq!(c.pwrite(4096, &[0x22; 4096], 0), 0);
        c.disconnect();
    }
    srv.shutdown();

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "c",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, _, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "c",
    ]);
    assert_eq!(rc, 0, "{err}");

    let shared_c = env.shared.join("c");
    let raw = fs::read(&shared_c).unwrap();
    let info = image_header(&shared_c);
    let page0 = cubestor_block(map_entry(&raw, &info, 0));
    let page1 = cubestor_block(map_entry(&raw, &info, 1));
    assert_ne!(page0, page1, "page 1 reused the shared block of page 0");
    assert_eq!(image_page(&shared_c, 0), vec![0x11; 4096]);
    assert_eq!(image_page(&shared_c, 1), vec![0x22; 4096]);
}

/// ENOSPC must not leave the delta bit set for a page whose write never landed.
#[test]
fn test_regression_failed_write_keeps_delta_clear() {
    let env = TestEnv::new("delta-rollback");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let path = env.local.join("vol");
    let mut info = image_header(&path);
    info.alloc_loaded_pages = alloc_page_count(info.nentries, info.block_size) as u32;
    let mut raw = fs::read(&path).unwrap();
    let start = info.alloc_bitmap_begin as usize;
    let end = info.bitmap_begin as usize;
    raw[start..end].fill(0xff);
    let mut local_hdr = [0u8; CUBESTOR_HEADER_SIZE];
    info.store_local(&mut local_hdr);
    let local_off = info.local_header_begin as usize;
    raw[local_off..local_off + CUBESTOR_HEADER_SIZE].copy_from_slice(&local_hdr);
    fs::write(&path, &raw).unwrap();

    let srv = env.start_server(false, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        assert_eq!(c.pwrite(0, &[0xAB; 4096], 0), NBD_ENOSPC);
        c.disconnect();
    }
    srv.shutdown();

    let raw = fs::read(&path).unwrap();
    let info = image_header(&path);
    assert_eq!(
        map_entry(&raw, &info, 0),
        0,
        "failed write published a map entry"
    );
    assert_eq!(
        raw[info.bitmap_begin as usize] & 1,
        0,
        "failed write persisted the delta bit"
    );
}

#[test]
fn test_flush_publishes_metadata_into_page_cache() {
    let env = TestEnv::new("flush-cache");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "65536",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    let path = env.local.join("vol");
    let srv = env.start_server(false, false);
    let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
    let before = fs::read(&path).unwrap();
    let info = image_header(&path);
    assert_eq!(map_entry(&before, &info, 0), 0);

    assert_eq!(c.pwrite(0, &[0x11u8; 4096], 0), 0);
    let written = fs::read(&path).unwrap();
    let written_ent = map_entry(&written, &info, 0);
    assert!(
        cubestor_is_block(written_ent),
        "mapped metadata is visible before flush, entry {written_ent:#x}"
    );
    assert_ne!(written[info.bitmap_begin as usize] & 1, 0);

    assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
    let flushed = fs::read(&path).unwrap();
    let ent = map_entry(&flushed, &info, 0);
    assert!(
        cubestor_is_block(ent),
        "map entry {ent:#x} was not published"
    );
    let blk = cubestor_block(ent);
    let abit = (blk - 1) as usize;
    let alloc_off = info.alloc_bitmap_begin as usize + abit / 8;
    assert_ne!(
        flushed[alloc_off] & (1u8 << (abit % 8)),
        0,
        "allocation bit was not published"
    );
    assert_ne!(flushed[info.bitmap_begin as usize] & 1, 0);
    assert_eq!(image_page(&path, 0), vec![0x11u8; 4096]);

    c.disconnect();
    srv.shutdown();
}

/// A crash before the header leaves an unpublished local, and a bad byte-order mark is not rebuilt.
#[test]
fn test_regression_prepare_crash_and_corrupt_header() {
    let env = TestEnv::new("prepare-crash");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    let srv = env.start_server(false, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        assert_eq!(c.pwrite(0, &[0x44; 4096], 0), 0);
        c.disconnect();
    }
    srv.shutdown();
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    fs::remove_file(env.local.join("vol")).unwrap();

    let shared_info = image_header(&env.shared.join("vol"));
    let shared_raw = fs::read(env.shared.join("vol")).unwrap();
    let alloc =
        &shared_raw[shared_info.alloc_bitmap_begin as usize..shared_info.bitmap_begin as usize];
    assert!(alloc.iter().any(|&b| b != 0));
    let shared_delta =
        &shared_raw[shared_info.bitmap_begin as usize..shared_info.data_begin as usize];
    assert!(
        shared_delta.iter().all(|&b| b == 0),
        "shared delta bitmap must remain clear"
    );

    let crashed = Command::new(cli_bin())
        .args([
            "prepare",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "vol",
        ])
        .env("CUBESTOR_CRASH_AT", "prepare-before-header")
        .output()
        .unwrap();
    assert_eq!(crashed.status.code(), Some(99));
    let partial = fs::read(env.local.join("vol")).unwrap();
    assert_ne!(
        &partial[CUBESTOR_OFF_MAGIC..CUBESTOR_OFF_MAGIC + 8],
        b"CUBESTOR"
    );
    assert!(
        partial[shared_info.alloc_bitmap_begin as usize..shared_info.bitmap_begin as usize]
            .iter()
            .all(|&b| b == 0),
        "prepare must not copy the allocation bitmap before publishing the header"
    );

    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    let prepared = fs::read(env.local.join("vol")).unwrap();
    let info = image_header(&env.local.join("vol"));
    assert_ne!(info.uuid, [0u8; 16]);
    assert_eq!(shared_info.uuid, [0u8; 16]);
    assert_eq!(info.global_flags & CUBESTOR_G_F_FULL, 0);
    assert_eq!(map_entry(&prepared, &info, 0), 0);
    assert_eq!(info.incompat_features, 0);
    assert_eq!(info.local_compat_features, 0);
    assert_eq!(
        info.local_incompat_features,
        CUBESTOR_L_INCOMPAT_BLOCK_REMAP
    );
    assert_eq!(info.alloc_loaded_pages, 0);
    assert!(
        prepared[info.alloc_bitmap_begin as usize..info.bitmap_begin as usize]
            .iter()
            .all(|&b| b == 0),
        "prepared local allocation bitmap stays unloaded"
    );
    let local_delta = &prepared[info.bitmap_begin as usize..info.data_begin as usize];
    assert!(
        local_delta.iter().all(|&b| b == 0),
        "prepared local delta bitmap must start clear"
    );

    let mut corrupt = prepared.clone();
    corrupt[CUBESTOR_OFF_ENDIAN] ^= 0xff;
    fs::write(env.local.join("vol"), &corrupt).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("byte order"), "{err}");
    assert_eq!(fs::read(env.local.join("vol")).unwrap(), corrupt);
}

/// Opening an export must not create or rebuild a missing local file.
#[test]
fn test_regression_open_does_not_create_local() {
    let env = TestEnv::new("no-create");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    fs::remove_file(env.local.join("vol")).unwrap();

    let srv = env.start_server(true, false);
    assert_eq!(
        NbdTestClient::go_status(&env.listen(), "vol"),
        NBD_REP_ERR_UNKNOWN
    );
    assert!(!env.local.join("vol").exists());
    srv.shutdown();
}

/// A second daemon must leave a live listener and pidfile lock alone.
#[test]
fn test_regression_second_daemon_refuses_live_instance() {
    let env = TestEnv::new("one-daemon");
    let files = env.root.join("files");
    fs::create_dir_all(&files).unwrap();
    let pidfile = env.root.join("cubestord.pid");
    let log_file = env.root.join("cubestord.log");
    let other = {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        drop(listener);
        addr
    };
    let fourth = {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        drop(listener);
        addr
    };

    let daemon = Command::new(srv_bin())
        .args([
            "--frontend",
            "nbd",
            "--listen",
            env.listen().as_str(),
            "--backend",
            "local",
            "--dir",
            files.to_str().unwrap(),
            "--pidfile",
            pidfile.to_str().unwrap(),
            "--log-file",
            log_file.to_str().unwrap(),
        ])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
    assert!(
        wait_until(Duration::from_secs(5), || {
            TcpStream::connect(env.listen().as_str()).is_ok()
        }),
        "daemon did not listen"
    );

    let second = Command::new(srv_bin())
        .args([
            "--frontend",
            "nbd",
            "--listen",
            other.as_str(),
            "--backend",
            "local",
            "--dir",
            files.to_str().unwrap(),
            "--pidfile",
            env.root.join("other.pid").to_str().unwrap(),
        ])
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    let (code, _, err) = wait_child(second, Duration::from_secs(3));
    assert_eq!(code, Some(1), "second daemon stayed up");
    assert!(err.contains("already running"), "{err}");
    assert!(
        TcpStream::connect(other.as_str()).is_err(),
        "rejected daemon still listens"
    );
    assert!(
        TcpStream::connect(env.listen().as_str()).is_ok(),
        "live listener was removed"
    );

    let third = Command::new(srv_bin())
        .args([
            "--frontend",
            "nbd",
            "--multi-instance",
            "--listen",
            env.listen().as_str(),
            "--backend",
            "local",
            "--dir",
            files.to_str().unwrap(),
            "--pidfile",
            env.root.join("same-listen.pid").to_str().unwrap(),
        ])
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    let (code, _, err) = wait_child(third, Duration::from_secs(3));
    assert_eq!(code, Some(1), "duplicate listen stayed up");
    assert!(err.contains("already in use"), "{err}");

    let fourth_child = Command::new(srv_bin())
        .args([
            "--frontend",
            "nbd",
            "--multi-instance",
            "--listen",
            fourth.as_str(),
            "--backend",
            "local",
            "--dir",
            files.to_str().unwrap(),
            "--pidfile",
            pidfile.to_str().unwrap(),
        ])
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    let (code, _, err) = wait_child(fourth_child, Duration::from_secs(3));
    assert_eq!(code, Some(1), "pidfile lock did not stop the second daemon");
    assert!(err.contains("already locked"), "{err}");
    assert!(
        TcpStream::connect(fourth.as_str()).is_err(),
        "rejected daemon still listens"
    );

    let pid: i32 = fs::read_to_string(&pidfile)
        .unwrap()
        .trim()
        .parse()
        .unwrap();
    let log_fds = || {
        let mut n = 0;
        let dir = PathBuf::from(format!("/proc/{pid}/fd"));
        for ent in fs::read_dir(&dir).unwrap() {
            let ent = ent.unwrap();
            if fs::read_link(ent.path()).ok().as_deref() == Some(log_file.as_path()) {
                n += 1;
            }
        }
        n
    };
    assert_eq!(log_fds(), 1, "log file is not held open");
    assert_eq!(unsafe { libc::kill(pid, libc::SIGUSR1) }, 0);
    assert!(wait_until(Duration::from_secs(2), || {
        fs::read_to_string(&log_file)
            .unwrap_or_default()
            .contains("metrics")
    }));
    assert_eq!(log_fds(), 1, "logging reopened the log file");
    let log = fs::read_to_string(&log_file).unwrap();
    assert!(log.contains("listening nbd tcp"), "{log}");

    assert_eq!(unsafe { libc::kill(pid, libc::SIGKILL) }, 0);
    let _ = wait_child(daemon, Duration::from_secs(5));

    let restarted = Command::new(srv_bin())
        .args([
            "--frontend",
            "nbd",
            "--listen",
            env.listen().as_str(),
            "--backend",
            "local",
            "--dir",
            files.to_str().unwrap(),
            "--pidfile",
            pidfile.to_str().unwrap(),
            "--log-file",
            log_file.to_str().unwrap(),
        ])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .unwrap();
    let restarted_pid = restarted.id() as i32;
    assert!(
        wait_until(Duration::from_secs(5), || {
            TcpStream::connect(env.listen().as_str()).is_ok()
                && fs::read_to_string(&pidfile)
                    .ok()
                    .and_then(|s| s.trim().parse::<i32>().ok())
                    == Some(restarted_pid)
        }),
        "daemon could not restart immediately after SIGKILL"
    );
    assert_eq!(unsafe { libc::kill(restarted_pid, libc::SIGTERM) }, 0);
    let (code, _, _) = wait_child(restarted, Duration::from_secs(5));
    assert_eq!(code, Some(0));
}

#[test]
fn test_import_sparse_batches_verify_reblock_and_export() {
    use cubestor::backend::overlay::format::{
        chunk_crc_begin, crc32c, load_crc32c, CUBESTOR_L_F_READONLY, CUBESTOR_L_F_RECLAIMABLE,
    };
    let bs = 4096;
    let mut raw = vec![0; 1030 * bs];
    // A leading hole, a dense run crossing 4 MiB, and holes in the short tail.
    for page in 1..1026 {
        raw[page * bs..(page + 1) * bs].fill((page % 251 + 1) as u8);
    }
    raw[1028 * bs + 17] = 42;
    for backend in ["overlay", "grpc"] {
        let env = TestEnv::new("import-batches");
        let conf = local_cache_config(&env, backend);
        let ok = |args: &[&str]| cache_cli_ok(conf.to_str().unwrap(), args);
        let source = env.root.join("source.raw");
        fs::write(&source, &raw).unwrap();
        let out = ok(&[
            "import",
            "--file",
            source.to_str().unwrap(),
            "--name",
            "vol",
            "--verify",
        ]);
        assert!(out.contains("blocks 1026"), "{out}");
        let local = env.local.join("vol");
        let shared = env.shared.join("vol");
        let info = image_header(&local);
        let flags = CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE;
        assert_eq!(info.local_flags & flags, flags);
        assert!(info.data_verify());
        assert!(!image_header(&shared).local_header_present);
        let bytes = fs::read(&local).unwrap();
        let start = info.chunk_meta_offset as usize;
        assert_eq!(&bytes[start..], &fs::read(&shared).unwrap()[start..]);
        assert_eq!(map_entry(&bytes, &info, 1024), 1024);
        assert_eq!(map_entry(&bytes, &info, 1027), CUBESTOR_ABSENT);
        assert_eq!(map_entry(&bytes, &info, 1028), 1026);
        let crc =
            chunk_crc_begin(info.chunk_meta_offset, info.chunk_blocks, info.block_size) as usize;
        for page in [0, 1, 1023, 1024, 1027, 1028, 1029] {
            assert_eq!(
                load_crc32c(&bytes[crc + page * 4..]),
                crc32c(&raw[page * bs..(page + 1) * bs])
            );
        }
        ok(&["check", "--name", "vol"]);
        ok(&["diff", "--layer", "vol"]);
        // Force reads from the shared baseline, including through gRPC.
        fs::remove_file(&local).unwrap();
        ok(&["prepare", "--name", "vol"]);
        let exported = env.root.join("exported.raw");
        let out = ok(&["export", "vol", exported.to_str().unwrap()]);
        assert!(out.contains(&format!("data {}", 1026 * bs)), "{out}");
        assert!(fs::read(exported).unwrap() == raw);
        let flat = env.root.join("flat");
        ok(&[
            "export",
            "--format",
            "cubestor",
            "vol",
            flat.to_str().unwrap(),
        ]);
        assert!(image_header(&flat).data_verify());
        ok(&[
            "import",
            "--file",
            flat.to_str().unwrap(),
            "--block-size",
            "8192",
            "--name",
            "wide",
        ]);
        ok(&[
            "diff",
            source.to_str().unwrap(),
            env.local.join("wide").to_str().unwrap(),
        ]);
        let wide = env.root.join("wide.raw");
        ok(&["export", "wide", wide.to_str().unwrap()]);
        assert!(fs::read(wide).unwrap() == raw);
    }
}

#[test]
fn test_import_concurrent_nodes_publish_one_complete_image() {
    for backend in ["overlay", "grpc"] {
        let env = TestEnv::new("import-race");
        let conf = local_cache_config(&env, backend);
        let mut children = Vec::new();
        let mut locals = Vec::new();
        let size = 5 * 1024 * 1024;
        // Independent node-local directories, one shared namespace, distinct data.
        for node in 1..=4u8 {
            let local = env.root.join(format!("node-{node}"));
            fs::create_dir(&local).unwrap();
            let raw = env.root.join(format!("{node}.raw"));
            fs::write(&raw, vec![node; size]).unwrap();
            locals.push((local, raw));
        }
        for (local, raw) in &locals {
            children.push(
                Command::new(cli_bin())
                    .arg("-c")
                    .arg(&conf)
                    .args([
                        "--quiet",
                        "--error-format=json",
                        "import",
                        "--name",
                        "vol",
                        "--file",
                    ])
                    .arg(raw)
                    .arg("--local-dir")
                    .arg(local)
                    .arg("--node-id")
                    .arg(local.file_name().unwrap())
                    .stderr(Stdio::piped())
                    .spawn()
                    .unwrap(),
            );
        }
        let mut winners = Vec::new();
        for (i, child) in children.into_iter().enumerate() {
            let output = child.wait_with_output().unwrap();
            if output.status.success() {
                winners.push(i);
            } else {
                let msg = String::from_utf8(output.stderr).unwrap();
                assert_eq!(output.status.code(), Some(libc::EEXIST), "{msg}");
                assert_eq!(msg.lines().count(), 1);
                assert!(msg.contains("\"code\":\"VOLUME_ALREADY_EXISTS\""), "{msg}");
                assert!(msg.contains("\"command\":\"import\""), "{msg}");
            }
        }
        assert_eq!(winners.len(), 1, "{backend}: {winners:?}");
        let winner = winners[0];
        let shared = env.shared.join("vol");
        assert_eq!(fs::read_dir(&env.shared).unwrap().count(), 1);
        assert_ne!(image_header(&shared).global_flags & CUBESTOR_G_F_FULL, 0);
        for (i, (local, _)) in locals.iter().enumerate() {
            assert_eq!(
                fs::read_dir(local).unwrap().count(),
                usize::from(i == winner)
            );
        }
        let (local, raw) = &locals[winner];
        let local = local.join("vol");
        assert_eq!(image_header(&local).name_str(), "vol");
        for path in [&local, &shared] {
            let (rc, _, err) = run_cli(&["diff", raw.to_str().unwrap(), path.to_str().unwrap()]);
            assert_eq!(rc, 0, "{backend}: {err}");
        }
    }
}

#[test]
fn test_import_crash_leaves_only_private_stages_until_published() {
    for backend in ["overlay", "grpc"] {
        for point in [
            "import-after-create",
            "import-before-publish",
            "import-after-shared",
        ] {
            let env = TestEnv::new("import-crash");
            let conf = local_cache_config(&env, backend);
            let conf = conf.to_str().unwrap();
            let raw = env.root.join("input");
            fs::write(&raw, [42u8; 4096]).unwrap();
            let args = ["import", "--name", "vol", "--file", raw.to_str().unwrap()];
            let mut cmd = Command::new(cli_bin());
            cmd.args(["-c", conf])
                .args(args)
                .env("CUBESTOR_CRASH_AT", point);
            let node = if point == "import-after-create" {
                "unknown"
            } else {
                cmd.args(["--node-id", "worker-01"]);
                "worker-01"
            };
            let out = cmd.output().unwrap();
            assert_eq!(out.status.code(), Some(99), "{out:?}");
            let names = |dir: &Path| {
                fs::read_dir(dir)
                    .unwrap()
                    .map(|e| e.unwrap().file_name().into_string().unwrap())
                    .collect::<Vec<_>>()
            };
            let stages = names(&env.local);
            assert_eq!(stages.len(), 1);
            let tmp = &stages[0];
            let uuid = tmp
                .strip_prefix(".import.")
                .unwrap()
                .strip_suffix(&format!(".{node}"))
                .unwrap();
            assert_eq!(uuid.len(), 32);
            assert!(uuid.bytes().all(|b| b.is_ascii_hexdigit()));
            assert!(!cache_cli_ok(conf, &["list", "volume"]).contains(".import."));
            cache_cli_err(conf, &["check", "--name", tmp], "invalid file name");
            if point == "import-after-shared" {
                assert_eq!(names(&env.shared), ["vol"]);
                assert_eq!(image_page(&env.shared.join("vol"), 0), [42; 4096]);
                cache_cli_err(conf, &args, "already exists");
                cache_cli_err(
                    conf,
                    &["prepare", "--name", "vol", "--name", tmp],
                    "invalid file name",
                );
                assert!(!env.local.join("vol").exists());
                cache_cli_ok(conf, &["prepare", "--name", "vol"]);
            } else {
                assert_eq!(names(&env.shared), stages);
                if point == "import-before-publish" {
                    assert_eq!(image_header(&env.local.join(tmp)).name_str(), "vol");
                    // A complete private image must be rejected before plugin staging.
                    let scratch = env.root.join("scratch");
                    fs::create_dir(&scratch).unwrap();
                    let out = Command::new(cli_bin())
                        .args(["-c", conf, "prepare", "--name", tmp])
                        .env("TMPDIR", &scratch)
                        .output()
                        .unwrap();
                    assert_eq!(out.status.code(), Some(libc::EINVAL), "{out:?}");
                    assert!(String::from_utf8_lossy(&out.stderr).contains("invalid file name"));
                    assert!(names(&scratch).is_empty(), "{backend} left staging files");
                }
                // A crashed upload cannot block a retry or be removed by it.
                cache_cli_ok(conf, &args);
                assert!(env.shared.join(tmp).exists());
            }
            assert!(env.local.join(tmp).exists());
            assert_eq!(image_header(&env.local.join("vol")).name_str(), "vol");
        }
    }
}

#[test]
fn test_import_preflight_preserves_existing_files_and_rejects_reserved_names() {
    let env = TestEnv::new("import-preflight");
    let raw = env.root.join("input");
    fs::write(&raw, [1; 4096]).unwrap();
    let import = |name: &str, node: &str| {
        Command::new(cli_bin())
            .args(["--quiet", "--error-format=json", "import", "--file"])
            .arg(&raw)
            .arg("--shared-dir")
            .arg(&env.shared)
            .arg("--local-dir")
            .arg(&env.local)
            .args(["--name", name, "--node-id", node])
            // Any attempt to stage before preflight would exit with code 99.
            .env("CUBESTOR_CRASH_AT", "import-after-create")
            .output()
            .unwrap()
    };
    for (name, node) in [
        (".import.private", "ok"),
        ("vol", ""),
        ("vol", "../node"),
        ("vol", &"a".repeat(215)),
    ] {
        let out = import(name, node);
        assert_eq!(out.status.code(), Some(libc::EINVAL), "{out:?}");
    }
    assert_eq!(fs::read_dir(&env.local).unwrap().count(), 0);
    assert_eq!(fs::read_dir(&env.shared).unwrap().count(), 0);
    for (dir, code) in [
        (&env.local, "ALREADY_EXISTS"),
        (&env.shared, "VOLUME_ALREADY_EXISTS"),
    ] {
        let path = dir.join("vol");
        fs::write(&path, b"partial").unwrap();
        let out = import("vol", "a.b_c-1");
        assert_eq!(out.status.code(), Some(libc::EEXIST), "{out:?}");
        let msg = String::from_utf8(out.stderr).unwrap();
        assert!(msg.contains(&format!("\"code\":\"{code}\"")), "{msg}");
        assert_eq!(fs::read(&path).unwrap(), b"partial");
    }
}

#[test]
fn test_diff_and_export_reject_unaligned_shared_size() {
    for backend in ["overlay", "grpc"] {
        let env = TestEnv::new("unaligned-shared");
        let conf = local_cache_config(&env, backend);
        let conf = conf.to_str().unwrap();
        cache_cli_ok(conf, &["create", "--size", "4K", "--name", "vol"]);
        let shared = env.shared.join("vol");
        let mut info = image_header(&shared);
        info.virtual_size += 1;
        let mut bytes = fs::read(&shared).unwrap();
        info.store((&mut bytes[..CUBESTOR_HEADER_SIZE]).try_into().unwrap());
        fs::write(&shared, bytes).unwrap();

        let dest = env.root.join("out.raw");
        for args in [
            ["diff", "--layer", "vol"],
            ["export", "vol", dest.to_str().unwrap()],
        ] {
            let mut cmd = vec!["-c", conf, "--error-format=json"];
            cmd.extend(args);
            let (rc, _, err) = run_cli(&cmd);
            assert_eq!(rc, libc::EIO, "{backend} {args:?}: {err}");
            assert!(err.contains("\"code\":\"VOLUME_CORRUPT\""), "{err}");
            assert!(err.contains("virtual size is not block aligned"), "{err}");
        }
        assert!(!dest.exists());
    }
}

#[test]
fn test_import_and_export_rollback_only_new_files() {
    for backend in ["overlay", "grpc"] {
        let env = TestEnv::new("import-rollback");
        let conf = local_cache_config(&env, backend);
        let conf = conf.to_str().unwrap();
        let source = env.root.join("source.raw");
        fs::write(&source, [42u8; 4096]).unwrap();
        let import = [
            "import",
            "--file",
            source.to_str().unwrap(),
            "--name",
            "vol",
        ];
        let local = env.local.join("vol");
        let shared = env.shared.join("vol");
        fs::write(&local, b"keep").unwrap();
        cache_cli_err(conf, &import, "already exists");
        assert_eq!(fs::read(&local).unwrap(), b"keep");
        assert!(!shared.exists());
        fs::remove_file(&local).unwrap();
        cache_cli_ok(conf, &import);
        cache_cli_err(conf, &import, "already exists");
        assert!(shared.exists() && local.exists());
        // Keep a valid FULL header but point the first entry past the chunk.
        let mut bytes = fs::read(&local).unwrap();
        let info = image_header(&local);
        let pos = info.chunk_meta_offset as usize;
        bytes[pos..pos + 4].copy_from_slice(&(info.block_count + 1).to_ne_bytes());
        fs::write(&local, bytes).unwrap();
        cache_cli_err(
            conf,
            &["import", "--file", local.to_str().unwrap(), "--name", "bad"],
            "outside the file",
        );
        assert!(!env.local.join("bad").exists());
        assert!(!env.shared.join("bad").exists());
        assert_eq!(fs::read_dir(&env.local).unwrap().count(), 1);
        assert_eq!(fs::read_dir(&env.shared).unwrap().count(), 1);
        let dest = env.root.join("bad.out");
        for format in ["raw", "cubestor"] {
            cache_cli_err(
                conf,
                &["export", "--format", format, "vol", dest.to_str().unwrap()],
                "outside the file",
            );
            assert!(!dest.exists());
        }
        // A partial final page must not panic or leave a truncated output.
        let mut bytes = fs::read(&local).unwrap();
        let mut corrupt = info;
        corrupt.virtual_size -= 1;
        corrupt.store((&mut bytes[..CUBESTOR_HEADER_SIZE]).try_into().unwrap());
        fs::write(&local, bytes).unwrap();
        cache_cli_err(
            conf,
            &["export", "vol", dest.to_str().unwrap()],
            "not block aligned",
        );
        assert!(!dest.exists());
    }
}

#[test]
fn test_import_plain_file_round_trips_through_export() {
    let env = TestEnv::new("import-plain");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let mut plain = vec![0u8; 12288];
    plain[..4096].fill(0xAB);
    plain[4096 + 10] = 0x7E;
    let raw_path = env.root.join("plain.img");
    fs::write(&raw_path, &plain).unwrap();

    let (rc, out, err) = run_cli(&[
        "import",
        "--file",
        raw_path.to_str().unwrap(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("blocks 2"), "{out}");
    let local_info = image_header(&env.local.join("vol"));
    let shared_info = image_header(&env.shared.join("vol"));
    assert_ne!(local_info.uuid, [0u8; 16]);
    assert_eq!(shared_info.uuid, [0u8; 16]);
    assert_ne!(shared_info.global_flags & CUBESTOR_G_F_FULL, 0);
    assert_eq!(image_page(&env.shared.join("vol"), 0), vec![0xAB; 4096]);
    let mut page1 = vec![0u8; 4096];
    page1[10] = 0x7E;
    assert_eq!(image_page(&env.shared.join("vol"), 1), page1);
    let shared_raw = fs::read(env.shared.join("vol")).unwrap();
    assert_eq!(map_entry(&shared_raw, &shared_info, 2), 0);

    let (rc, _, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv = env.start_server(false, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        assert_eq!(c.pread(0, 4096).unwrap(), plain[..4096]);
        assert_eq!(c.pread(4096, 4096).unwrap(), plain[4096..8192]);
        assert_eq!(c.pread(8192, 4096).unwrap(), vec![0u8; 4096]);
        c.disconnect();
    }
    let exported = env.root.join("roundtrip.raw");
    let (rc, out, err) = run_cli(&[
        "export",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "vol",
        exported.to_str().unwrap(),
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("exported vol ->"));
    assert_eq!(fs::read(&exported).unwrap(), plain);
    srv.shutdown();

    let files = env.root.join("files");
    fs::create_dir_all(&files).unwrap();
    let (rc, out, err) = run_cli(&[
        "local",
        "import",
        "--file",
        raw_path.to_str().unwrap(),
        "--dir",
        files.to_str().unwrap(),
        "--name",
        "disk",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("blocks 2"), "{out}");
    assert_eq!(image_page(&files.join("disk"), 0), vec![0xAB; 4096]);

    let bad = env.root.join("bad.img");
    fs::write(&bad, vec![1u8; 100]).unwrap();
    let (rc, _, err) = run_cli(&[
        "import",
        "--file",
        bad.to_str().unwrap(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "bad",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("multiple of"), "{err}");
    assert!(!env.shared.join("bad").exists());
}

#[test]
fn test_import_cubestor_volume_and_export_cubestor_format() {
    let env = TestEnv::new("import-cubestor");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let mut plain = vec![0u8; 12288];
    plain[..4096].fill(0xCD);
    plain[8192 + 3] = 0x11;
    let raw_path = env.root.join("seed.raw");
    fs::write(&raw_path, &plain).unwrap();

    let (rc, _, err) = run_cli(&[
        "import",
        "--file",
        raw_path.to_str().unwrap(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "src",
    ]);
    assert_eq!(rc, 0, "{err}");

    let (rc, out, err) = run_cli(&[
        "import",
        "--file",
        env.shared.join("src").to_str().unwrap(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "copy",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("blocks 2"), "{out}");
    assert_eq!(image_page(&env.shared.join("copy"), 0), vec![0xCD; 4096]);
    let mut page2 = vec![0u8; 4096];
    page2[3] = 0x11;
    assert_eq!(image_page(&env.shared.join("copy"), 2), page2);

    let cubestor_out = env.root.join("flat.vol");
    let (rc, out, err) = run_cli(&[
        "export",
        "--format",
        "cubestor",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "src",
        cubestor_out.to_str().unwrap(),
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("blocks 2"), "{out}");
    let hdr = image_header(&cubestor_out);
    assert_ne!(hdr.global_flags & CUBESTOR_G_F_FULL, 0);
    assert_eq!(hdr.virtual_size, 12288);
    assert_eq!(image_page(&cubestor_out, 0), vec![0xCD; 4096]);
    assert_eq!(image_page(&cubestor_out, 2), page2);

    let files = env.root.join("files");
    fs::create_dir_all(&files).unwrap();
    let (rc, out, err) = run_cli(&[
        "local",
        "import",
        "--file",
        cubestor_out.to_str().unwrap(),
        "--dir",
        files.to_str().unwrap(),
        "--name",
        "fromflat",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("blocks 2"), "{out}");
    assert_eq!(image_page(&files.join("fromflat"), 0), vec![0xCD; 4096]);
}

fn stats_column(out: &str, section: &str, name: &str, column: usize) -> u64 {
    let rest = out
        .split(&format!("{section}  "))
        .nth(1)
        .unwrap_or_else(|| panic!("missing {section} section:\n{out}"));
    let block = rest.split("\n\n").next().unwrap_or(rest);
    for line in block.lines() {
        let mut cols = line.split_whitespace();
        if cols.next() != Some(name) {
            continue;
        }
        let value = cols
            .nth(column - 1)
            .unwrap_or_else(|| panic!("short row {line}"));
        return value
            .parse()
            .unwrap_or_else(|_| panic!("bad number {value} in {line}"));
    }
    panic!("missing {name} in {section}:\n{out}");
}

#[test]
fn test_stats_reads_live_counters() {
    let env = TestEnv::new("stats");
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "8192",
        "--dir",
        env.shared.to_str().unwrap(),
        "--local-dir",
        env.local.to_str().unwrap(),
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let (rc, _, err) = run_cli(&[
        "stats",
        "--watch",
        "0",
        "--unix",
        "/tmp/unused-cubestor.ctl",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("stats interval"), "{err}");

    let conf = env.root.join("cubestord.conf");
    let ctl = env.root.join("cubestord.ctl");
    fs::write(
        &conf,
        format!(
            "[common]\nmetrics = true\nthreads = 4\ncontrol-socket = {}\n\n\
             [frontend]\ntype = nbd\nlisten = {}\n\n\
             [backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n",
            ctl.display(),
            env.listen(),
            env.local.display(),
            env.shared.display()
        ),
    )
    .unwrap();
    let mut child = Command::new(srv_bin())
        .args(["--multi-instance", "--config", conf.to_str().unwrap()])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .expect("spawn cubestord");
    for _ in 0..100 {
        if ctl.exists() {
            break;
        }
        thread::sleep(Duration::from_millis(20));
    }
    assert!(ctl.exists(), "control socket did not appear");

    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", true);
        assert_eq!(c.pwrite(0, &[0x5Au8; 4096], 0), 0);
        c.disconnect();
    }

    let ctl_s = ctl.to_str().unwrap();
    let (rc, out, err) = run_cli(&["stats", "--unix", ctl_s]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("global"), "{out}");
    assert!(out.contains("frontend"), "{out}");
    assert!(out.contains("backend"), "{out}");
    assert!(stats_column(&out, "frontend", "vol", 2) >= 1, "{out}");
    assert!(stats_column(&out, "backend", "vol", 2) >= 1, "{out}");

    let (rc, out, err) = run_cli(&["stats", "--unix", ctl_s, "--export", "vol"]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("vol"), "{out}");
    assert!(!out.contains("global"), "{out}");

    let (rc, _, err) = run_cli(&["stats", "--unix", ctl_s, "--export", "missing"]);
    assert_ne!(rc, 0);
    assert!(err.contains("no such export"), "{err}");

    unsafe { libc::kill(child.id() as i32, libc::SIGTERM) };
    let _ = child.wait();
}

#[test]
fn test_stats_perf_worker_stage_breakdown_and_runtime_toggle() {
    let env = TestEnv::new("stats-perf");
    let local_s = env.local.to_str().unwrap();
    let shared_s = env.shared.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "16384",
        "--dir",
        shared_s,
        "--local-dir",
        local_s,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Populate a page in shared and recreate a fresh local overlay so a read
    // triggers both `shared` read and `copyup` (with shared-cache = all).
    let raw = env.root.join("seed.raw");
    let mut seed = vec![0u8; 16384];
    seed[0..4096].fill(0xA5);
    fs::write(&raw, &seed).unwrap();
    let (rc, _, err) = run_cli(&[
        "import",
        "--file",
        raw.to_str().unwrap(),
        "--name",
        "cold",
        "--local-dir",
        local_s,
        "--shared-dir",
        shared_s,
    ]);
    assert_eq!(rc, 0, "{err}");
    fs::remove_file(env.local.join("cold")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local_s,
        "--shared-dir",
        shared_s,
        "--name",
        "cold",
    ]);
    assert_eq!(rc, 0, "{err}");

    let conf = env.root.join("cubestord.conf");
    let ctl = env.root.join("cubestord.ctl");
    fs::write(
        &conf,
        format!(
            "[common]\nmetrics = true\nthreads = 2\ncontrol-socket = {}\n\n\
             [frontend]\ntype = nbd\nlisten = {}\n\n\
             [backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\nshared-cache = all\n",
            ctl.display(),
            env.listen(),
            env.local.display(),
            env.shared.display()
        ),
    )
    .unwrap();
    let mut child = Command::new(srv_bin())
        .args(["--multi-instance", "--config", conf.to_str().unwrap()])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .expect("spawn cubestord");
    for _ in 0..100 {
        if ctl.exists() {
            break;
        }
        thread::sleep(Duration::from_millis(20));
    }
    assert!(ctl.exists(), "control socket did not appear");
    let ctl_s = ctl.to_str().unwrap();

    // Perf is off by default; --perf still prints legend, workers, and OFF note.
    let (rc, out, err) = run_cli(&["stats", "--unix", ctl_s, "--perf"]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("Perf latency (us): p50/p90/p99"), "{out}");
    assert!(out.contains("perf collection is OFF"), "{out}");
    assert!(out.contains("nbd-w0"), "{out}");
    assert!(out.contains("nbd-w1"), "{out}");
    assert!(out.contains("ALL"), "{out}");

    // Enable perf dynamically at runtime.
    let (rc, out, err) = run_cli(&["stats", "--unix", ctl_s, "--perf-on"]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("perf enabled"), "{out}");

    // Run write + flush on `vol`, and cold shared read (triggers shared + copyup) on `cold`.
    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", true);
        assert_eq!(c.pwrite(0, &[0x5Au8; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        let data = c.pread(0, 4096).unwrap();
        assert_eq!(data, vec![0x5Au8; 4096]);
        c.disconnect();
    }
    {
        let mut c = NbdTestClient::connect(&env.listen(), "cold", true);
        let data = c.pread(0, 4096).unwrap();
        assert_eq!(data, vec![0xA5u8; 4096]);
        c.disconnect();
    }

    let (rc, out, err) = run_cli(&["stats", "--unix", ctl_s, "--perf"]);
    assert_eq!(rc, 0, "{err}");
    assert!(!out.contains("perf collection is OFF"), "{out}");
    // Parse the ALL row: WORKER ops proto lock meta local shared copyup flush total
    let all_line = out
        .lines()
        .find(|l| l.starts_with("ALL "))
        .unwrap_or_else(|| panic!("missing ALL row:\n{out}"));
    let cols: Vec<&str> = all_line.split_whitespace().collect();
    assert_eq!(
        cols.len(),
        10,
        "expected 10 cols in ALL row: {all_line}\n{out}"
    );
    let ops: u64 = cols[1].parse().expect("ops integer");
    assert!(ops >= 4, "expected >=4 ops in ALL row: {all_line}\n{out}");
    for (idx, name) in [
        (2, "proto"),
        (3, "lock"),
        (4, "meta"),
        (5, "local"),
        (6, "shared"),
        (7, "copyup"),
        (8, "flush"),
        (9, "total"),
    ] {
        assert!(
            cols[idx].contains('/'),
            "expected p50/p90/p99 for stage {name}, got '{}' in:\n{out}",
            cols[idx]
        );
    }

    // Op filter works (`--op flush` should have flush and total, not copyup).
    let (rc, out_flush, err) = run_cli(&["stats", "--unix", ctl_s, "--perf", "--op", "flush"]);
    assert_eq!(rc, 0, "{err}");
    assert!(
        out_flush.contains("perf  op=flush  cumulative"),
        "{out_flush}"
    );
    let flush_all = out_flush
        .lines()
        .find(|l| l.starts_with("ALL "))
        .unwrap_or_else(|| panic!("missing ALL row:\n{out_flush}"));
    let fcols: Vec<&str> = flush_all.split_whitespace().collect();
    assert_eq!(fcols[7], "-", "flush should not hit copyup:\n{out_flush}");
    assert!(fcols[8].contains('/'), "flush stage missing:\n{out_flush}");

    // Interval mode produces cumulative then interval iops table.
    let (rc, out_int, err) = run_cli(&[
        "stats",
        "--unix",
        ctl_s,
        "--perf",
        "--interval",
        "0.05",
        "--count",
        "2",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out_int.contains("cumulative"), "{out_int}");
    assert!(out_int.contains("interval "), "{out_int}");
    assert!(out_int.contains("iops"), "{out_int}");

    // Reset + disable at runtime.
    let (rc, _, err) = run_cli(&["stats", "--unix", ctl_s, "--perf-reset"]);
    assert_eq!(rc, 0, "{err}");
    let (rc, out_after_reset, err) = run_cli(&["stats", "--unix", ctl_s, "--perf"]);
    assert_eq!(rc, 0, "{err}");
    let reset_all = out_after_reset
        .lines()
        .find(|l| l.starts_with("ALL "))
        .unwrap();
    assert_eq!(
        reset_all.split_whitespace().nth(1),
        Some("0"),
        "{out_after_reset}"
    );
    let (rc, _, err) = run_cli(&["stats", "--unix", ctl_s, "--perf-off"]);
    assert_eq!(rc, 0, "{err}");
    let (rc, out_off, err) = run_cli(&["stats", "--unix", ctl_s, "--perf"]);
    assert_eq!(rc, 0, "{err}");
    assert!(out_off.contains("perf collection is OFF"), "{out_off}");

    unsafe { libc::kill(child.id() as i32, libc::SIGTERM) };
    let _ = child.wait();
}

#[test]
fn test_mark_shared_turns_local_blocks_into_clean_cache_copies() {
    let env = TestEnv::new("mark-shared");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv = env.start_server(false, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        assert_eq!(c.pwrite(0, &[0xA5u8; 4096], 0), 0);
        assert_eq!(c.pwrite(4096, &[0x5Au8; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_WRITE_ZEROES, 8192, 4096, 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
    }
    srv.shutdown();
    wait_local_released(&env.local.join("vol"));

    let (rc, out, err) = run_cli(&["overlay", "mark-shared", "--dir", local, "--name", "vol"]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("marked ") && out.contains("blocks 2"), "{out}");

    let raw = fs::read(env.local.join("vol")).unwrap();
    let info = image_header(&env.local.join("vol"));
    for page in [0u32, 1] {
        assert_ne!(map_entry(&raw, &info, page) & CUBESTOR_FROM_SHARED, 0);
    }
    // A ZERO entry is not a block, so it keeps its own meaning.
    assert_eq!(map_entry(&raw, &info, 2), CUBESTOR_ZERO);

    let (rc, out, err) = run_cli(&["info", "--dir", local, "--name", "vol"]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("map_cached 2"), "{out}");
    assert!(out.contains("map_data 0"), "{out}");

    // A clean cache copy is not published: sync leaves the shared map untouched.
    let (rc, out, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("synced "), "{out}");
    let shared_raw = fs::read(env.shared.join("vol")).unwrap();
    let shared_info = image_header(&env.shared.join("vol"));
    assert_eq!(map_entry(&shared_raw, &shared_info, 0), 0);
    assert_eq!(map_entry(&shared_raw, &shared_info, 1), 0);

    // Reads still resolve: the local file serves the cached block itself.
    let srv = env.start_server(false, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0xA5u8; 4096]);
        assert_eq!(c.pread(4096, 4096).unwrap(), vec![0x5Au8; 4096]);
        c.disconnect();
    }
    srv.shutdown();
    wait_local_released(&env.local.join("vol"));

    let (rc, out, err) = run_cli(&[
        "mark-shared",
        "--file",
        &env.local.join("vol").display().to_string(),
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("unchanged "), "{out}");

    // The single-directory `local` backend exposes the same subcommand.
    let files = env.root.join("files");
    fs::create_dir_all(&files).unwrap();
    let plain = env.root.join("plain.img");
    let mut data = vec![0x11u8; 4096];
    data.extend_from_slice(&vec![0u8; 4096]);
    fs::write(&plain, &data).unwrap();
    let (rc, _, err) = run_cli(&[
        "local",
        "import",
        "--file",
        plain.to_str().unwrap(),
        "--dir",
        files.to_str().unwrap(),
        "--name",
        "disk",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, out, err) = run_cli(&[
        "local",
        "mark-shared",
        "--dir",
        files.to_str().unwrap(),
        "--name",
        "disk",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("blocks 1"), "{out}");
    let disk_raw = fs::read(files.join("disk")).unwrap();
    let disk_info = image_header(&files.join("disk"));
    assert_ne!(
        map_entry(&disk_raw, &disk_info, 0) & CUBESTOR_FROM_SHARED,
        0
    );
}

fn wait_local_released(path: &Path) {
    use std::os::fd::AsRawFd;
    let f = fs::OpenOptions::new()
        .read(true)
        .write(true)
        .open(path)
        .expect("open local image for flock fence");
    cubestor::io_util::lock_file_ex(f.as_raw_fd()).expect("flock local image");
}

fn fill_pattern(vol_tag: u8, seq: u32, start_offset: usize, len: usize) -> Vec<u8> {
    let mut out = vec![0u8; len];
    for (i, b) in out.iter_mut().enumerate() {
        let pos = (start_offset + i) as u64;
        let mix = pos
            .wrapping_mul(1315423911)
            .wrapping_add((seq as u64).wrapping_mul(2654435761))
            .wrapping_add((vol_tag as u64).wrapping_mul(97531));
        let v = ((mix ^ (mix >> 13) ^ (mix >> 29)) & 0xff) as u8;
        *b = if v == 0 { 1 } else { v };
    }
    out
}

fn verify_volume_against_oracle(sock: &str, name: &str, expected: &[u8], block_size: usize) {
    let mut c = NbdTestClient::connect(sock, name, true);
    assert_eq!(c.size as usize, expected.len(), "{name}: size mismatch");

    // 1. Full read in multi-page chunks
    let chunk = (block_size * 7).max(4096);
    let mut pos = 0usize;
    while pos < expected.len() {
        let n = (expected.len() - pos).min(chunk);
        let got = c.pread(pos as u64, n as u32).expect("pread full scan");
        if got != expected[pos..pos + n] {
            let mismatch = got
                .iter()
                .zip(&expected[pos..pos + n])
                .position(|(a, b)| a != b)
                .unwrap_or(0);
            let abs = pos + mismatch;
            panic!(
                "{name}: byte mismatch at offset {abs} (page {}, in-page {}): got {:#04x}, expected {:#04x}",
                abs / block_size,
                abs % block_size,
                got[mismatch],
                expected[abs]
            );
        }
        pos += n;
    }

    // 2. Unaligned cross-page slice reads
    let probes = [
        (0usize, expected.len().min(333)),
        (
            block_size.saturating_sub(37),
            (block_size * 2 + 73).min(expected.len()),
        ),
        (
            expected.len() / 2 + 13,
            expected
                .len()
                .min(expected.len() / 2 + 13 + block_size + 29),
        ),
    ];
    for (s, e) in probes {
        if s < e && e <= expected.len() {
            let got = c.pread(s as u64, (e - s) as u32).expect("pread unaligned");
            assert_eq!(
                &got[..],
                &expected[s..e],
                "{name}: unaligned pread [{s}..{e}) mismatch"
            );
        }
    }

    // 3. BLOCK_STATUS extents: any hole/zero extent must be strictly all-zero in oracle
    let mut off = 0u64;
    while (off as usize) < expected.len() {
        let ask = (expected.len() - off as usize) as u32;
        let exts = c.block_status(off, ask, 0).expect("block_status");
        assert!(!exts.is_empty(), "{name}: empty block_status at {off}");
        let mut advanced = 0u64;
        for (elen, eflags) in exts {
            let start = (off + advanced) as usize;
            let end = (start + elen as usize).min(expected.len());
            if (eflags & (EXTENT_HOLE | EXTENT_ZERO)) != 0 {
                if let Some(rel) = expected[start..end].iter().position(|&b| b != 0) {
                    panic!(
                        "{name}: extent [{start}..{end}) flagged {eflags:#x} (hole/zero) but oracle byte {} is {:#04x}",
                        start + rel,
                        expected[start + rel]
                    );
                }
            }
            advanced += elen as u64;
            if off + advanced >= expected.len() as u64 {
                break;
            }
        }
        assert!(advanced > 0);
        off = (off + advanced).min(expected.len() as u64);
    }

    c.disconnect();
}

fn verify_cold_shared_matches_oracle(
    shared_dir: &Path,
    names_and_expected: &[(&str, &[u8], usize)],
) {
    let cold = TestEnv::new("cold-verify");
    for &(name, _, _) in names_and_expected {
        fs::copy(shared_dir.join(name), cold.shared.join(name)).expect("copy shared to cold env");
        let (rc, _, err) = run_cli(&[
            "prepare",
            "--local-dir",
            cold.local.to_str().unwrap(),
            "--shared-dir",
            cold.shared.to_str().unwrap(),
            "--name",
            name,
        ]);
        assert_eq!(rc, 0, "cold prepare {name}: {err}");
    }
    let srv = cold.start_server(true, false);
    for &(name, expected, bs) in names_and_expected {
        verify_volume_against_oracle(&cold.listen(), name, expected, bs);
        let exp_file = cold.root.join(format!("{name}.raw"));
        let (rc, _, err) = run_cli(&[
            "export",
            "--local-dir",
            cold.local.to_str().unwrap(),
            "--shared-dir",
            cold.shared.to_str().unwrap(),
            name,
            exp_file.to_str().unwrap(),
        ]);
        assert_eq!(rc, 0, "export {name}: {err}");
        let raw = fs::read(&exp_file).unwrap();
        assert_eq!(raw, expected, "cold export {name} mismatch");
    }
    srv.shutdown();
}

/// Deterministic combinational matrix covering aligned/unaligned writes, RMW, write_zeroes,
/// monotonic allocation, page-cache flush + live sync, detach + sync, mark-shared, synced DELTA
/// clones, unsynced non-DELTA clones, grandchild clone dropping inherited DELTA, multi-page
/// lazy allocation cross-node prepare, live/offline parent deletion, and cold-shared verification.
#[test]
fn test_combinational_write_sync_clone_matrix() {
    let env = TestEnv::new("combo-matrix");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let bs = 4096usize;
    let size = 32 * bs; // 128 KiB (32 pages), leaving headroom for monotonic allocation

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        &size.to_string(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv = env.start_server(true, false);
    let mut seq = 1u32;

    let apply_write = |c: &mut NbdTestClient,
                       model: &mut [u8],
                       tag: u8,
                       seq: &mut u32,
                       off: usize,
                       len: usize,
                       fua: bool| {
        *seq += 1;
        let data = fill_pattern(tag, *seq, off, len);
        let flags = if fua { NBD_CMD_FLAG_FUA } else { 0 };
        assert_eq!(c.pwrite(off as u64, &data, flags), 0);
        model[off..off + len].copy_from_slice(&data);
    };
    let apply_zero =
        |c: &mut NbdTestClient, model: &mut [u8], cmd: u16, off: usize, len: usize, flags: u16| {
            assert_eq!(c.cmd_nodata(cmd, off as u64, len as u32, flags), 0);
            model[off..off + len].fill(0);
        };

    // 1. Populate `base`: aligned writes, cross-page unaligned RMW, and write_zeroes, then
    //    sync directly after NBD_CMD_FLUSH (durable backend fdatasync) before disconnect.
    let mut m_base = vec![0u8; size];
    {
        let mut c = NbdTestClient::connect(&env.listen(), "base", true);
        apply_write(&mut c, &mut m_base, 1, &mut seq, 0, bs * 3, false); // pages 0,1,2
        apply_write(&mut c, &mut m_base, 1, &mut seq, bs * 5, bs * 4, true); // pages 5,6,7,8 (FUA)
                                                                             // Cross-page unaligned RMW spanning pages 2 (mapped), 3 (ABSENT), 4 (ABSENT), 5 (mapped)
        apply_write(
            &mut c,
            &mut m_base,
            1,
            &mut seq,
            bs * 2 + 2900,
            bs * 3 + 700,
            false,
        );
        // Trim aligned page 6 and sub-page range inside page 7
        apply_zero(&mut c, &mut m_base, NBD_CMD_WRITE_ZEROES, bs * 6, bs, 0);
        apply_zero(
            &mut c,
            &mut m_base,
            NBD_CMD_WRITE_ZEROES,
            bs * 7 + 500,
            1900,
            0,
        );
        // Write zeroes with FAST_ZERO on page 8 and NO_HOLE across pages 10..11
        apply_zero(
            &mut c,
            &mut m_base,
            NBD_CMD_WRITE_ZEROES,
            bs * 8,
            bs,
            NBD_CMD_FLAG_FAST_ZERO,
        );
        apply_write(&mut c, &mut m_base, 1, &mut seq, bs * 10, bs * 2, false);
        apply_zero(
            &mut c,
            &mut m_base,
            NBD_CMD_WRITE_ZEROES,
            bs * 10 + 1024,
            bs,
            NBD_CMD_FLAG_NO_HOLE,
        );
        // Write page 14 so high pages also hold data
        apply_write(&mut c, &mut m_base, 1, &mut seq, bs * 14, bs, false);

        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        // Live sync right after NBD_CMD_FLUSH while `c` is still connected
        let (rc, _, err) = run_cli(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "base",
        ]);
        assert_eq!(rc, 0, "live sync base: {err}");
        assert_eq!(c.pread(0, bs as u32).unwrap(), m_base[..bs]);
        assert_eq!(
            c.pwrite(0, &vec![0x5Au8; bs], 0),
            NBD_EPERM,
            "device write after sync must be rejected"
        );
        assert_eq!(
            c.cmd_nodata(NBD_CMD_WRITE_ZEROES, 0, bs as u32, 0),
            NBD_EPERM,
            "device write-zeroes after sync must be rejected"
        );
        assert_eq!(c.pread(0, bs as u32).unwrap(), m_base[..bs]);
        c.disconnect();
    }
    wait_local_released(&env.local.join("base"));
    let (rc, out, err) = run_cli(&[
        "diff",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "diff base: {out} {err}");
    assert!(out.contains("same base"), "{out}");
    let (rc, _, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "check base: {err}");

    // Turn `local/base` blocks into FROM_SHARED clean cache entries and verify clones handle them.
    let (rc, _, err) = run_cli(&["overlay", "mark-shared", "--dir", local, "--name", "base"]);
    assert_eq!(rc, 0, "mark-shared base: {err}");

    // 2. Clone synced FULL `base` -> `c_follow` (--follow true) and `c_plain` (--follow false).
    //    Both must receive local DELTA and non-DELTA shared.
    for (dst, follow) in [("c_follow", "true"), ("c_plain", "false")] {
        let (rc, _, err) = run_cli(&[
            "clone",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--follow",
            follow,
            "base",
            dst,
        ]);
        assert_eq!(rc, 0, "clone {dst}: {err}");
        assert_ne!(
            image_header(&env.local.join(dst)).local_flags & CUBESTOR_L_F_DELTA,
            0
        );
        assert_eq!(
            image_header(&env.shared.join(dst)).local_flags & CUBESTOR_L_F_DELTA,
            0
        );
        assert_ne!(
            image_header(&env.shared.join(dst)).global_flags & CUBESTOR_G_F_FULL,
            0
        );
    }

    // Exercise `c_follow`: overwrite FROM_SHARED page, cross-page RMW, zero inherited pages -> FUA
    // flush -> allocate previously ABSENT pages without reusing physical blocks, then sync.
    let mut m_c_follow = m_base.clone();
    {
        let mut c = NbdTestClient::connect(&env.listen(), "c_follow", true);
        // Overwrite FROM_SHARED page 0 aligned
        apply_write(&mut c, &mut m_c_follow, 2, &mut seq, 0, bs, false);
        // Unaligned RMW across FROM_SHARED page 1, page 2, and zeroed neighbors
        apply_write(
            &mut c,
            &mut m_c_follow,
            2,
            &mut seq,
            bs + 3000,
            bs * 2,
            false,
        );
        // Zero inherited pages 3, 4, 5, 14 and flush with FUA.
        apply_zero(
            &mut c,
            &mut m_c_follow,
            NBD_CMD_WRITE_ZEROES,
            bs * 3,
            bs * 3,
            NBD_CMD_FLAG_FUA,
        );
        apply_zero(
            &mut c,
            &mut m_c_follow,
            NBD_CMD_WRITE_ZEROES,
            bs * 14,
            bs,
            NBD_CMD_FLAG_FUA,
        );
        // Allocate previously untouched pages 9, 12, 13, 15 (reusing freed physical blocks!)
        apply_write(&mut c, &mut m_c_follow, 2, &mut seq, bs * 9, bs, false);
        apply_write(&mut c, &mut m_c_follow, 2, &mut seq, bs * 12, bs * 2, false);
        apply_write(&mut c, &mut m_c_follow, 2, &mut seq, bs * 15, bs, false);
        c.disconnect();
    }
    wait_local_released(&env.local.join("c_follow"));
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "c_follow",
    ]);
    assert_eq!(rc, 0, "sync c_follow: {err}");

    let mut m_c_plain = m_base.clone();
    {
        let mut c = NbdTestClient::connect(&env.listen(), "c_plain", true);
        apply_write(&mut c, &mut m_c_plain, 3, &mut seq, bs * 6, bs * 2, false); // overwrite ZERO & partial page
        apply_zero(&mut c, &mut m_c_plain, NBD_CMD_WRITE_ZEROES, 0, bs, 0); // zero page 0 while c_follow modified it
        apply_write(
            &mut c,
            &mut m_c_plain,
            3,
            &mut seq,
            bs * 13 + 777,
            bs + 999,
            false,
        );
        c.disconnect();
    }
    wait_local_released(&env.local.join("c_plain"));
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "c_plain",
    ]);
    assert_eq!(rc, 0, "sync c_plain: {err}");

    // 3. Unsynced clone + grandchild clone from unsynced DELTA child (`d1` -> `d2` must strip DELTA!).
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--follow",
        "true",
        "c_follow",
        "d1",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_ne!(
        image_header(&env.local.join("d1")).local_flags & CUBESTOR_L_F_DELTA,
        0
    );

    let mut m_d1 = m_c_follow.clone();
    {
        let mut c = NbdTestClient::connect(&env.listen(), "d1", true);
        apply_write(&mut c, &mut m_d1, 4, &mut seq, bs * 4, bs * 2, false);
        apply_zero(&mut c, &mut m_d1, NBD_CMD_WRITE_ZEROES, bs * 12, bs, 0);
        apply_write(&mut c, &mut m_d1, 4, &mut seq, bs * 11 + 2048, bs, false);
        c.disconnect();
    }
    wait_local_released(&env.local.join("d1"));
    // Do NOT sync `d1`. Its shared file stays FULL, but local/d1 is UNSYNCED,
    // so d2 must not inherit DELTA. Its later sync republishes the whole image.
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--follow",
        "true",
        "d1",
        "d2",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(
        image_header(&env.local.join("d2")).local_flags & CUBESTOR_L_F_DELTA,
        0,
        "unsynced local source must not keep DELTA"
    );

    let mut m_d2 = m_d1.clone();
    {
        let mut c = NbdTestClient::connect(&env.listen(), "d2", true);
        // Touch ONLY page 14 on `d2`: `d1`'s unsynced changes on pages 4,5,11,12 must still reach `shared/d2`!
        apply_write(&mut c, &mut m_d2, 5, &mut seq, bs * 14, bs, false);
        c.disconnect();
    }
    wait_local_released(&env.local.join("d2"));
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "d2",
    ]);
    assert_eq!(rc, 0, "sync d2: {err}");

    // 4. Delete intermediate parents `base` and `d1` while `--follow` descendants exist, and
    //    restart daemon with `follow = false` then `true` to verify both paths.
    let _keep_open = NbdTestClient::connect(&env.listen(), "c_follow", true);
    let (rc, _, err) = run_cli(&[
        "delete",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "delete base: {err}");
    let (rc, _, err) = run_cli(&[
        "delete",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "d1",
    ]);
    assert_eq!(rc, 0, "delete d1: {err}");
    drop(_keep_open);
    wait_local_released(&env.local.join("c_follow"));

    srv.shutdown();
    for follow in [false, true] {
        let srv_re = env.start_server(follow, false);
        verify_volume_against_oracle(&env.listen(), "c_follow", &m_c_follow, bs);
        verify_volume_against_oracle(&env.listen(), "c_plain", &m_c_plain, bs);
        verify_volume_against_oracle(&env.listen(), "d2", &m_d2, bs);
        srv_re.shutdown();
    }

    for name in ["c_follow", "c_plain", "d2"] {
        let (rc, _, err) = run_cli(&[
            "check",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            name,
        ]);
        assert_eq!(rc, 0, "check {name}: {err}");
        let (rc, out, err) = run_cli(&[
            "diff",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            name,
        ]);
        assert_eq!(rc, 0, "diff {name}: {out} {err}");
        assert!(out.contains(&format!("same {name}")), "{out}");
    }
    verify_cold_shared_matches_oracle(
        &env.shared,
        &[
            ("c_follow", &m_c_follow, bs),
            ("c_plain", &m_c_plain, bs),
            ("d2", &m_d2, bs),
        ],
    );

    // 5. Multi-page lazy allocation cross-node clone + prepare (`block_size = 512`, 6144 blocks = 3 MiB,
    //    spanning 2 allocation bitmap pages, 48 map pages, and 2 delta bitmap pages).
    let env512 = TestEnv::new("combo-512");
    let l512 = env512.local.to_str().unwrap();
    let s512 = env512.shared.to_str().unwrap();
    let bs512 = 512usize;
    let nblocks512 = 6144usize; // > 4096 bits per 512B page => 2 alloc bitmap pages
    let mut m_imp = vec![0u8; nblocks512 * bs512];
    // Populate >4250 non-zero blocks (4800 * 8 / 9 = 4267 > 4096) so allocated physical blocks
    // span BOTH alloc page 0 (1..=4096) and alloc page 1 (4097..=6144)!
    for pg in 0..4800usize {
        if pg % 9 != 4 {
            let off = pg * bs512;
            let pat = fill_pattern(9, pg as u32 + 1, off, bs512);
            m_imp[off..off + bs512].copy_from_slice(&pat);
        }
    }
    let raw_src = env512.root.join("src512.raw");
    fs::write(&raw_src, &m_imp).unwrap();
    let (rc, _, err) = run_cli(&[
        "import",
        "--file",
        raw_src.to_str().unwrap(),
        "--dir",
        s512,
        "--local-dir",
        l512,
        "--block-size",
        "512",
        "--name",
        "imp",
    ]);
    assert_eq!(rc, 0, "import 512: {err}");
    assert_eq!(alloc_page_count(nblocks512 as u32, 512), 2);

    // Simulate cold remote node: remove `local/imp`, run shared-only `clone imp -> cold1`, then `prepare cold1`
    fs::remove_file(env512.local.join("imp")).unwrap();
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        l512,
        "--shared-dir",
        s512,
        "imp",
        "cold1",
    ]);
    assert_eq!(rc, 0, "shared-only clone cold1: {err}");
    assert!(!env512.local.join("cold1").exists());
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        l512,
        "--shared-dir",
        s512,
        "--local-block-remap=false",
        "--name",
        "cold1",
    ]);
    assert_eq!(rc, 0, "prepare cold1: {err}");
    assert_eq!(
        image_header(&env512.local.join("cold1")).alloc_loaded_pages,
        0
    );
    assert_ne!(
        image_header(&env512.local.join("cold1")).local_flags & CUBESTOR_L_F_DELTA,
        0
    );

    let srv512 = env512.start_server(true, false);
    let mut m_cold1 = m_imp.clone();
    {
        let mut c = NbdTestClient::connect(&env512.listen(), "cold1", true);
        // Touch low blocks and zero shared-backed pages while keeping their inherited
        // allocation bits reserved.
        apply_write(&mut c, &mut m_cold1, 10, &mut seq, 0, bs512, false); // overwrite shared block in page 0
        apply_write(
            &mut c,
            &mut m_cold1,
            10,
            &mut seq,
            bs512 + 100,
            bs512 + 250,
            false,
        ); // RMW across mapped pages 1..2
        apply_zero(
            &mut c,
            &mut m_cold1,
            NBD_CMD_WRITE_ZEROES,
            10 * bs512,
            bs512 * 2,
            0,
        );
        c.disconnect();
    }
    wait_local_released(&env512.local.join("cold1"));
    assert_eq!(
        image_header(&env512.local.join("cold1")).alloc_loaded_pages,
        1
    );

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        l512,
        "--shared-dir",
        s512,
        "--name",
        "cold1",
    ]);
    assert_eq!(rc, 0, "sync cold1: {err}");
    let (rc, _, err) = run_cli(&[
        "check",
        "--local-dir",
        l512,
        "--shared-dir",
        s512,
        "--name",
        "cold1",
    ]);
    assert_eq!(rc, 0, "check cold1: {err}");

    // Clone `cold1 -> cold2` on the same node (`local/cold1` has one loaded allocation page, `DELTA` set on `cold2`),
    // then modify high pages requiring alloc page 1 from `shared/cold2` and new block allocations > 4200!
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        l512,
        "--shared-dir",
        s512,
        "--follow",
        "true",
        "cold1",
        "cold2",
    ]);
    assert_eq!(rc, 0, "clone cold2: {err}");
    assert_ne!(
        image_header(&env512.local.join("cold2")).local_flags & CUBESTOR_L_F_DELTA,
        0
    );

    let mut m_cold2 = m_cold1.clone();
    {
        let mut c = NbdTestClient::connect(&env512.listen(), "cold2", true);
        // RMW across zero-hole page 4 + mapped page 5, plus high mapped page 4750 (blk > 4096 in alloc page 1)
        apply_write(
            &mut c,
            &mut m_cold2,
            11,
            &mut seq,
            4 * bs512 + 100,
            bs512 + 250,
            false,
        );
        apply_write(
            &mut c,
            &mut m_cold2,
            11,
            &mut seq,
            4750 * bs512,
            bs512 * 2,
            false,
        );
        // Write brand-new unmapped high pages 5500..5510 (forces loading alloc page 1 and allocating > 4267)
        apply_write(
            &mut c,
            &mut m_cold2,
            11,
            &mut seq,
            5500 * bs512 + 77,
            bs512 * 8 + 199,
            false,
        );
        // Zero high mapped page 4700 and low page 1
        apply_zero(
            &mut c,
            &mut m_cold2,
            NBD_CMD_WRITE_ZEROES,
            4700 * bs512,
            bs512,
            NBD_CMD_FLAG_FUA,
        );
        apply_zero(&mut c, &mut m_cold2, NBD_CMD_WRITE_ZEROES, bs512, bs512, 0);
        c.disconnect();
    }
    wait_local_released(&env512.local.join("cold2"));
    assert_eq!(
        image_header(&env512.local.join("cold2")).alloc_loaded_pages,
        2
    );

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        l512,
        "--shared-dir",
        s512,
        "--name",
        "cold2",
    ]);
    assert_eq!(rc, 0, "sync cold2: {err}");
    let (rc, _, err) = run_cli(&[
        "check",
        "--local-dir",
        l512,
        "--shared-dir",
        s512,
        "--name",
        "cold2",
    ]);
    assert_eq!(rc, 0, "check cold2: {err}");

    verify_volume_against_oracle(&env512.listen(), "cold1", &m_cold1, bs512);
    verify_volume_against_oracle(&env512.listen(), "cold2", &m_cold2, bs512);
    srv512.shutdown();

    verify_cold_shared_matches_oracle(
        &env512.shared,
        &[
            ("imp", &m_imp, bs512),
            ("cold1", &m_cold1, bs512),
            ("cold2", &m_cold2, bs512),
        ],
    );
}

/// Multi-seed PRNG stateful DAG model checker exercising arbitrary interleaved sequences of
/// aligned/unaligned writes, write_zeroes, page-cache flushes, syncs, mark-shared,
/// local+shared clones, cross-node shared-only clones + prepare, ancestor deletions, and
/// daemon restarts (`follow` on & off) against byte-exact per-volume shadow buffers.
#[test]
fn test_stateful_dag_model_checker() {
    struct Rng(u64);
    impl Rng {
        fn next(&mut self) -> u64 {
            self.0 ^= self.0 >> 12;
            self.0 ^= self.0 << 25;
            self.0 ^= self.0 >> 27;
            self.0.wrapping_mul(0x2545_f491_4f6c_dd1d)
        }
        fn usize(&mut self, bound: usize) -> usize {
            (self.next() as usize) % bound
        }
        fn bool(&mut self) -> bool {
            (self.next() & 1) != 0
        }
    }

    struct VolState {
        name: String,
        tag: u8,
        bytes: Vec<u8>,
        /// Bytes published in the shared file. A delta clone keeps the copied baseline.
        shared_bytes: Vec<u8>,
        shared_full: bool,
        delta: bool,
        dirty: Vec<bool>,
        synced: bool,
        frozen: bool,
        deleted: bool,
    }
    let mark_dirty = |vol: &mut VolState, off: usize, len: usize, bs: usize| {
        if !vol.delta || len == 0 {
            return;
        }
        let start = off / bs;
        let end = (off + len).div_ceil(bs);
        for page in start..end.min(vol.dirty.len()) {
            vol.dirty[page] = true;
        }
    };

    for (seed_idx, seed) in [
        0xC0BE_5701_u64,
        0x9E37_79B9_u64,
        0xD1B5_4A32_u64,
        0x517C_C1B7_u64,
        0xA5A5_5A5A_u64,
        0x1234_5678_u64,
    ]
    .into_iter()
    .enumerate()
    {
        let env = TestEnv::new(&format!("dag-model-{seed_idx}"));
        let local = env.local.to_str().unwrap();
        let shared = env.shared.to_str().unwrap();
        let bs = 4096usize;
        let npages = 96usize; // 384 KiB: enough headroom for monotonic clone/zero allocation
        let vsize = npages * bs;
        let mut rng = Rng(seed);
        let mut seq = 100u32;
        let mut vols: Vec<VolState> = Vec::new();

        // Seed 2 root volumes: one `create`d empty, one `import`ed with initial data
        let (rc, _, err) = run_cli(&[
            "create",
            "--size",
            &vsize.to_string(),
            "--dir",
            shared,
            "--local-dir",
            local,
            "--name",
            "v0",
        ]);
        assert_eq!(rc, 0, "{err}");
        vols.push(VolState {
            name: "v0".into(),
            tag: 1,
            bytes: vec![0u8; vsize],
            shared_bytes: vec![0u8; vsize],
            shared_full: false,
            delta: false,
            dirty: vec![false; npages],
            synced: false,
            frozen: false,
            deleted: false,
        });

        let mut imp_bytes = vec![0u8; vsize];
        for p in [0usize, 3, 7, 12, 19, 23] {
            let off = p * bs;
            imp_bytes[off..off + bs].copy_from_slice(&fill_pattern(2, p as u32 + 1, off, bs));
        }
        let imp_file = env.root.join("seed_imp.raw");
        fs::write(&imp_file, &imp_bytes).unwrap();
        let (rc, _, err) = run_cli(&[
            "import",
            "--file",
            imp_file.to_str().unwrap(),
            "--dir",
            shared,
            "--local-dir",
            local,
            "--name",
            "v1",
        ]);
        assert_eq!(rc, 0, "{err}");
        vols.push(VolState {
            name: "v1".into(),
            tag: 2,
            bytes: imp_bytes.clone(),
            shared_bytes: imp_bytes,
            shared_full: true,
            delta: false,
            dirty: vec![false; npages],
            synced: true,
            frozen: true,
            deleted: false,
        });

        let mut follow = seed_idx % 2 == 0;
        let mut srv = env.start_server(follow, false);
        let mut trace_log: Vec<String> = Vec::new();

        for step in 0..65usize {
            let action = rng.usize(100);
            let live_writable: Vec<usize> = vols
                .iter()
                .enumerate()
                .filter(|(_, v)| !v.deleted && !v.frozen)
                .map(|(i, _)| i)
                .collect();
            let live_any: Vec<usize> = vols
                .iter()
                .enumerate()
                .filter(|(_, v)| !v.deleted)
                .map(|(i, _)| i)
                .collect();

            if action < 48 && !live_writable.is_empty() {
                // Mutate a writable (not-yet-synced) volume with a mixed burst of I/O ops
                let idx = live_writable[rng.usize(live_writable.len())];
                let vname = vols[idx].name.clone();
                let vtag = vols[idx].tag;
                let structured = rng.bool();
                let mut c = NbdTestClient::connect(&env.listen(), &vname, structured);
                let sub_ops = 1 + rng.usize(5);
                for _ in 0..sub_ops {
                    let kind = rng.usize(10);
                    if kind < 4 {
                        // Page-aligned single or multi-page write
                        let cnt = 1 + rng.usize(4);
                        let p0 = rng.usize(npages - cnt + 1);
                        let off = p0 * bs;
                        let len = cnt * bs;
                        seq += 1;
                        let data = fill_pattern(vtag, seq, off, len);
                        let flags = if rng.usize(4) == 0 {
                            NBD_CMD_FLAG_FUA
                        } else {
                            0
                        };
                        assert_eq!(c.pwrite(off as u64, &data, flags), 0);
                        vols[idx].bytes[off..off + len].copy_from_slice(&data);
                        mark_dirty(&mut vols[idx], off, len, bs);
                    } else if kind < 7 {
                        // Arbitrary unaligned RMW / cross-page write
                        let off = rng.usize(vsize - 1);
                        let max_len = (vsize - off).min(bs * 3 + 511);
                        let len = 1 + rng.usize(max_len);
                        seq += 1;
                        let data = fill_pattern(vtag, seq, off, len);
                        let flags = if rng.usize(5) == 0 {
                            NBD_CMD_FLAG_FUA
                        } else {
                            0
                        };
                        assert_eq!(c.pwrite(off as u64, &data, flags), 0);
                        vols[idx].bytes[off..off + len].copy_from_slice(&data);
                        mark_dirty(&mut vols[idx], off, len, bs);
                    } else if kind == 7 {
                        // Aligned or unaligned write-zeroes
                        let (off, len) = if rng.bool() {
                            let cnt = 1 + rng.usize(3);
                            let p0 = rng.usize(npages - cnt + 1);
                            (p0 * bs, cnt * bs)
                        } else {
                            let off = rng.usize(vsize - 1);
                            let len = 1 + rng.usize((vsize - off).min(bs * 2 + 300));
                            (off, len)
                        };
                        let flags = if rng.usize(4) == 0 {
                            NBD_CMD_FLAG_FUA
                        } else {
                            0
                        };
                        assert_eq!(
                            c.cmd_nodata(NBD_CMD_WRITE_ZEROES, off as u64, len as u32, flags),
                            0
                        );
                        vols[idx].bytes[off..off + len].fill(0);
                        mark_dirty(&mut vols[idx], off, len, bs);
                    } else if kind == 8 {
                        // WRITE_ZEROES (FAST_ZERO when aligned, or NO_HOLE / plain)
                        let aligned = rng.bool();
                        let (off, len, mut flags) = if aligned {
                            let cnt = 1 + rng.usize(3);
                            let p0 = rng.usize(npages - cnt + 1);
                            let fl = match rng.usize(3) {
                                0 => NBD_CMD_FLAG_FAST_ZERO,
                                1 => NBD_CMD_FLAG_NO_HOLE,
                                _ => 0,
                            };
                            (p0 * bs, cnt * bs, fl)
                        } else {
                            let off = rng.usize(vsize - 1);
                            let len = 1 + rng.usize((vsize - off).min(bs * 2));
                            let fl = if rng.bool() { NBD_CMD_FLAG_NO_HOLE } else { 0 };
                            (off, len, fl)
                        };
                        if rng.usize(5) == 0 {
                            flags |= NBD_CMD_FLAG_FUA;
                        }
                        assert_eq!(
                            c.cmd_nodata(NBD_CMD_WRITE_ZEROES, off as u64, len as u32, flags),
                            0
                        );
                        vols[idx].bytes[off..off + len].fill(0);
                        mark_dirty(&mut vols[idx], off, len, bs);
                    } else {
                        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
                    }
                }
                // Spot-check random slice immediately on the same connection
                let probe_off = rng.usize(vsize - 1);
                let probe_len = 1 + rng.usize((vsize - probe_off).min(bs * 2 + 137));
                let got = c.pread(probe_off as u64, probe_len as u32).unwrap();
                assert_eq!(
                    &got[..],
                    &vols[idx].bytes[probe_off..probe_off + probe_len],
                    "seed {seed_idx} step {step} live read mismatch on {vname}"
                );
                trace_log.push(format!("step {step}: io on {vname} (sub_ops={sub_ops})"));
                c.disconnect();
                wait_local_released(&env.local.join(&vname));
            } else if action < 68 && !live_writable.is_empty() {
                // Sync a writable volume (respecting invariant: never write to a volume after sync)
                let idx = live_writable[rng.usize(live_writable.len())];
                let vname = vols[idx].name.clone();
                if rng.usize(3) == 0 {
                    // Exercise live NBD_CMD_FLUSH -> sync while connection is still open
                    let mut c = NbdTestClient::connect(&env.listen(), &vname, false);
                    let p = rng.usize(npages);
                    let off = p * bs;
                    seq += 1;
                    let data = fill_pattern(vols[idx].tag, seq, off, bs);
                    assert_eq!(c.pwrite(off as u64, &data, 0), 0);
                    vols[idx].bytes[off..off + bs].copy_from_slice(&data);
                    mark_dirty(&mut vols[idx], off, bs, bs);
                    assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
                    let (rc, _, err) = run_cli(&[
                        "sync",
                        "--local-dir",
                        local,
                        "--shared-dir",
                        shared,
                        "--name",
                        &vname,
                    ]);
                    assert_eq!(
                        rc, 0,
                        "seed {seed_idx} step {step} live sync {vname}: {err}"
                    );
                    trace_log.push(format!("step {step}: LIVE-SYNC {vname} (wrote page {p})"));
                    c.disconnect();
                    wait_local_released(&env.local.join(&vname));
                } else {
                    let (rc, _, err) = run_cli(&[
                        "sync",
                        "--local-dir",
                        local,
                        "--shared-dir",
                        shared,
                        "--name",
                        &vname,
                    ]);
                    assert_eq!(rc, 0, "seed {seed_idx} step {step} sync {vname}: {err}");
                    trace_log.push(format!("step {step}: SYNC {vname}"));
                }
                if vols[idx].delta {
                    for page in 0..npages {
                        if vols[idx].dirty[page] {
                            let off = page * bs;
                            let page_bytes = vols[idx].bytes[off..off + bs].to_vec();
                            vols[idx].shared_bytes[off..off + bs].copy_from_slice(&page_bytes);
                        }
                    }
                    vols[idx].dirty.fill(false);
                } else {
                    vols[idx].shared_bytes = vols[idx].bytes.clone();
                }
                vols[idx].shared_full = true;
                vols[idx].synced = true;
                vols[idx].frozen = true;

                let (rc, out, err) = run_cli(&[
                    "diff",
                    "--local-dir",
                    local,
                    "--shared-dir",
                    shared,
                    "--name",
                    &vname,
                ]);
                if vols[idx].bytes == vols[idx].shared_bytes {
                    assert_eq!(rc, 0, "diff after sync {vname}: {out} {err}");
                    assert!(out.contains(&format!("same {vname}")), "{out}");
                } else {
                    assert_ne!(
                        rc, 0,
                        "delta sync should leave inherited pages local: {out}"
                    );
                    assert!(
                        out.contains(&format!("differ {vname}")),
                        "delta sync keeps inherited local pages out of shared: {out}"
                    );
                }

                if rng.usize(3) == 0 {
                    let (rc, _, err) =
                        run_cli(&["overlay", "mark-shared", "--dir", local, "--name", &vname]);
                    assert_eq!(rc, 0, "mark-shared {vname}: {err}");
                    trace_log.push(format!("step {step}: MARK-SHARED {vname}"));
                }
            } else if action < 88 && !live_any.is_empty() && vols.len() < 26 {
                // Clone from any live volume. A synced local source becomes DELTA.
                // An unsynced local source stays non-DELTA even when its shared
                // file is already FULL. A synced cross-node clone is prepare'd.
                let src_idx = live_any[rng.usize(live_any.len())];
                let src_name = vols[src_idx].name.clone();
                let src_synced = vols[src_idx].synced;
                let src_bytes = vols[src_idx].bytes.clone();
                let dst_id = vols.len();
                let dst_name = format!("v{dst_id}");
                // `--follow true` shares the parent's local data blocks directly, so the parent
                // must be immutable once followed; `--follow false` allows parent writes to continue.
                let use_follow = (vols[src_idx].frozen || rng.bool()) && rng.bool();
                if use_follow {
                    vols[src_idx].frozen = true;
                }
                let follow = if use_follow { "true" } else { "false" };

                let cross_node = src_synced && rng.usize(4) == 0;
                trace_log.push(format!(
                    "step {step}: CLONE {src_name} (synced={src_synced}) -> {dst_name} (follow={follow}, cross_node={cross_node})"
                ));
                let saved_local = if cross_node {
                    let stash = env.root.join(format!("stash_{src_name}_{step}"));
                    fs::rename(env.local.join(&src_name), &stash).unwrap();
                    Some(stash)
                } else {
                    None
                };

                let (rc, _, err) = run_cli(&[
                    "clone",
                    "--local-dir",
                    local,
                    "--shared-dir",
                    shared,
                    "--follow",
                    follow,
                    &src_name,
                    &dst_name,
                ]);
                assert_eq!(
                    rc, 0,
                    "seed {seed_idx} step {step} clone {src_name}->{dst_name}: {err}"
                );

                let child_delta;
                if let Some(stash) = saved_local {
                    fs::rename(&stash, env.local.join(&src_name)).unwrap();
                    let (rc, _, err) = run_cli(&[
                        "prepare",
                        "--local-dir",
                        local,
                        "--shared-dir",
                        shared,
                        "--name",
                        &dst_name,
                    ]);
                    assert_eq!(rc, 0, "prepare {dst_name}: {err}");
                    let lhdr = image_header(&env.local.join(&dst_name));
                    if vols[src_idx].shared_full {
                        assert_ne!(
                            lhdr.local_flags & CUBESTOR_L_F_DELTA,
                            0,
                            "{dst_name} expected DELTA"
                        );
                    } else {
                        assert_eq!(
                            lhdr.local_flags & CUBESTOR_L_F_DELTA,
                            0,
                            "{dst_name} must not have DELTA"
                        );
                    }
                    child_delta = vols[src_idx].shared_full;
                } else {
                    let lhdr = image_header(&env.local.join(&dst_name));
                    child_delta = vols[src_idx].synced && vols[src_idx].shared_full;
                    if child_delta {
                        assert_ne!(
                            lhdr.local_flags & CUBESTOR_L_F_DELTA,
                            0,
                            "{dst_name} expected DELTA"
                        );
                    } else {
                        assert_eq!(
                            lhdr.local_flags & CUBESTOR_L_F_DELTA,
                            0,
                            "{dst_name} must not have DELTA"
                        );
                    }
                }
                let shared_hdr = image_header(&env.shared.join(&dst_name));
                assert_eq!(shared_hdr.local_flags & CUBESTOR_L_F_DELTA, 0);
                if vols[src_idx].shared_full {
                    assert_ne!(shared_hdr.global_flags & CUBESTOR_G_F_FULL, 0);
                } else {
                    assert_eq!(shared_hdr.global_flags & CUBESTOR_G_F_FULL, 0);
                }
                vols.push(VolState {
                    name: dst_name,
                    tag: (dst_id as u8).wrapping_add(1),
                    bytes: src_bytes,
                    shared_bytes: vols[src_idx].shared_bytes.clone(),
                    shared_full: vols[src_idx].shared_full,
                    delta: child_delta,
                    dirty: vec![false; npages],
                    synced: false,
                    frozen: false,
                    deleted: false,
                });
            } else if action < 94 && live_any.len() > 4 {
                // Delete a random volume (including parents of `--follow` clones!)
                let del_idx = live_any[rng.usize(live_any.len())];
                let dname = vols[del_idx].name.clone();
                let (rc, _, err) = run_cli(&[
                    "delete",
                    "--dir",
                    shared,
                    "--local-dir",
                    local,
                    "--name",
                    &dname,
                ]);
                assert_eq!(rc, 0, "delete {dname}: {err}");
                vols[del_idx].deleted = true;
            } else {
                // Restart daemon and flip `follow_enabled`
                srv.shutdown();
                follow = !follow;
                srv = env.start_server(follow, false);
            }

            if step % 20 == 19 {
                for v in vols.iter().filter(|v| !v.deleted) {
                    if let Err(e) = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                        verify_volume_against_oracle(&env.listen(), &v.name, &v.bytes, bs);
                    })) {
                        eprintln!(
                            "=== TRACE LOG BEFORE FAILURE AT STEP {step} (follow={follow}) ==="
                        );
                        for line in &trace_log {
                            eprintln!("  {line}");
                        }
                        std::panic::resume_unwind(e);
                    }
                }
            }
        }

        // Sync half of remaining unsynced volumes so final state has both synced and unsynced leaves
        for (i, vol) in vols.iter_mut().enumerate() {
            if !vol.deleted && !vol.synced && i % 2 == 0 {
                let (rc, _, err) = run_cli(&[
                    "sync",
                    "--local-dir",
                    local,
                    "--shared-dir",
                    shared,
                    "--name",
                    &vol.name,
                ]);
                assert_eq!(rc, 0, "final sync {}: {err}", vol.name);
                if vol.delta {
                    for page in 0..npages {
                        if vol.dirty[page] {
                            let off = page * bs;
                            let page_bytes = vol.bytes[off..off + bs].to_vec();
                            vol.shared_bytes[off..off + bs].copy_from_slice(&page_bytes);
                        }
                    }
                } else {
                    vol.shared_bytes = vol.bytes.clone();
                }
                vol.shared_full = true;
                vol.synced = true;
                vol.frozen = true;
            }
        }

        // Full oracle verification across all surviving volumes on both `follow = true` and `false`
        srv.shutdown();
        for br in [true, false] {
            let s = env.start_server(br, false);
            for v in vols.iter().filter(|v| !v.deleted) {
                verify_volume_against_oracle(&env.listen(), &v.name, &v.bytes, bs);
            }
            s.shutdown();
        }

        for v in vols.iter().filter(|v| !v.deleted) {
            let (rc, _, err) = run_cli(&[
                "check",
                "--local-dir",
                local,
                "--shared-dir",
                shared,
                "--name",
                &v.name,
            ]);
            assert_eq!(rc, 0, "seed {seed_idx} check {}: {err}", v.name);
        }

        let synced_refs: Vec<(&str, &[u8], usize)> = vols
            .iter()
            .filter(|v| !v.deleted && v.synced)
            .map(|v| (v.name.as_str(), v.shared_bytes.as_slice(), bs))
            .collect();
        if !synced_refs.is_empty() {
            verify_cold_shared_matches_oracle(&env.shared, &synced_refs);
        }
    }
}

/// Regression: zeroing shared-backed pages must mask the shared data without aliasing a later
/// rewrite with another page.
#[test]
fn test_regression_zeroed_shared_page_rewrite_does_not_alias_another_page() {
    let env = TestEnv::new("zero-shared-alias");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let bs = 4096usize;

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "24576",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "seed",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv = env.start_server(true, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "seed", false);
        assert_eq!(c.pwrite(0, &[0xAAu8; 4096], 0), 0);
        assert_eq!(c.pwrite(4096, &[0xBBu8; 4096], 0), 0);
        c.disconnect();
    }
    wait_local_released(&env.local.join("seed"));
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "seed",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Cold-node clone + prepare produces a non-FULL local (`flags == 0`) backed by `shared`.
    fs::remove_file(env.local.join("seed")).unwrap();
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "seed",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", true);
        // 1. Zero page 0 (shared blk 1) and page 1 (shared blk 2).
        assert_eq!(
            c.cmd_nodata(NBD_CMD_WRITE_ZEROES, 0, (bs * 2) as u32, NBD_CMD_FLAG_FUA),
            0
        );
        // 2. Write previously unmapped pages 2 and 3.
        assert_eq!(c.pwrite((bs * 2) as u64, &[0x74u8; 4096], 0), 0);
        assert_eq!(c.pwrite((bs * 3) as u64, &[0x85u8; 4096], 0), 0);
        // 3. Rewrite page 0 (aligned) and page 1 (unaligned RMW).
        assert_eq!(c.pwrite(0, &[0xDBu8; 4096], 0), 0);
        assert_eq!(c.pwrite((bs + 128) as u64, &[0xEEu8; 512], 0), 0);

        assert_eq!(c.pread(0, 4096).unwrap(), vec![0xDBu8; 4096]);
        let mut expect_p1 = vec![0u8; 4096];
        expect_p1[128..640].fill(0xEE);
        assert_eq!(c.pread(4096, 4096).unwrap(), expect_p1);
        assert_eq!(c.pread((bs * 2) as u64, 4096).unwrap(), vec![0x74u8; 4096]);
        assert_eq!(c.pread((bs * 3) as u64, 4096).unwrap(), vec![0x85u8; 4096]);
        c.disconnect();
    }
    wait_local_released(&env.local.join("vol"));
    srv.shutdown();

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "sync vol: {err}");
    let (rc, _, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "check vol: {err}");

    let mut expected = vec![0u8; 24576];
    expected[0..4096].fill(0xDB);
    expected[4096 + 128..4096 + 640].fill(0xEE);
    expected[8192..12288].fill(0x74);
    expected[12288..16384].fill(0x85);
    verify_cold_shared_matches_oracle(&env.shared, &[("vol", &expected, bs)]);
}

/// Concurrent multi-connection writes/zeroes/flushes on a shared export plus LocalBackend
/// multi-generation clone/write/zero/delete verification against byte-exact shadow buffers.
#[test]
fn test_concurrent_multiconn_and_local_clone_data_integrity() {
    let env = TestEnv::new("multiconn-local");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let bs = 4096usize;
    let threads = 6usize;
    let pages_per_thread = 12usize;
    let total_pages = threads * pages_per_thread;
    let vsize = total_pages * bs;

    // Seed parent volume, sync, and clone `--follow true` child for concurrent multi-conn hammer
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        &vsize.to_string(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "p0",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv = env.start_server(true, false);
    let mut m_p0 = vec![0u8; vsize];
    {
        let mut c = NbdTestClient::connect(&env.listen(), "p0", true);
        for pg in (0..total_pages).step_by(2) {
            let off = pg * bs;
            let pat = fill_pattern(1, pg as u32 + 1, off, bs);
            assert_eq!(c.pwrite(off as u64, &pat, 0), 0);
            m_p0[off..off + bs].copy_from_slice(&pat);
        }
        c.disconnect();
    }
    wait_local_released(&env.local.join("p0"));
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "p0",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--follow",
        "true",
        "p0",
        "mc",
    ]);
    assert_eq!(rc, 0, "{err}");

    // 6 concurrent connections mutating disjoint 12-page stripes with aligned writes, zeroes, FUA, and flushes
    let sock_arc = Arc::new(env.listen());
    let base_slice = Arc::new(m_p0);
    let mut handles = Vec::new();
    for tid in 0..threads {
        let sock = Arc::clone(&sock_arc);
        let init = Arc::clone(&base_slice);
        handles.push(thread::spawn(move || -> Vec<u8> {
            let stripe_off = tid * pages_per_thread * bs;
            let stripe_len = pages_per_thread * bs;
            let mut stripe = init[stripe_off..stripe_off + stripe_len].to_vec();
            let mut c = NbdTestClient::connect(&sock, "mc", true);

            for round in 0..20u32 {
                let rel_pg = (round as usize * 5 + tid) % pages_per_thread;
                let off_in_stripe = rel_pg * bs;
                let abs_off = stripe_off + off_in_stripe;
                match round % 4 {
                    0 => {
                        let pat = fill_pattern(tid as u8 + 10, round + 1, abs_off, bs);
                        let fl = if round % 8 == 0 { NBD_CMD_FLAG_FUA } else { 0 };
                        assert_eq!(c.pwrite(abs_off as u64, &pat, fl), 0);
                        stripe[off_in_stripe..off_in_stripe + bs].copy_from_slice(&pat);
                    }
                    1 => {
                        let sub = 311 + (round as usize * 73) % 1500;
                        let len = (bs * 2 - sub)
                            .min(stripe_len - off_in_stripe - sub.min(stripe_len - off_in_stripe));
                        if len > 0 && off_in_stripe + sub + len <= stripe_len {
                            let pat = fill_pattern(tid as u8 + 30, round + 100, abs_off + sub, len);
                            assert_eq!(c.pwrite((abs_off + sub) as u64, &pat, 0), 0);
                            stripe[off_in_stripe + sub..off_in_stripe + sub + len]
                                .copy_from_slice(&pat);
                        }
                    }
                    2 => {
                        assert_eq!(
                            c.cmd_nodata(NBD_CMD_WRITE_ZEROES, abs_off as u64, bs as u32, 0),
                            0
                        );
                        stripe[off_in_stripe..off_in_stripe + bs].fill(0);
                    }
                    _ => {
                        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
                    }
                }
            }
            c.disconnect();
            stripe
        }));
    }

    let mut m_mc = Vec::with_capacity(vsize);
    for h in handles {
        m_mc.extend_from_slice(&h.join().unwrap());
    }
    wait_local_released(&env.local.join("mc"));
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "mc",
    ]);
    assert_eq!(rc, 0, "sync mc: {err}");
    let (rc, _, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "mc",
    ]);
    assert_eq!(rc, 0, "check mc: {err}");
    verify_volume_against_oracle(&env.listen(), "mc", &m_mc, bs);
    srv.shutdown();
    verify_cold_shared_matches_oracle(&env.shared, &[("mc", &m_mc, bs)]);

    // LocalBackend combinational clone chain (`f0 -> f1 (--follow true) -> f2 (--follow false)`) + delete f0
    let fdir = env.root.join("files");
    fs::create_dir_all(&fdir).unwrap();
    let fdir_s = fdir.to_str().unwrap();
    let fsize = 12 * bs;
    let (rc, _, err) = run_cli(&[
        "local",
        "create",
        "--dir",
        fdir_s,
        "--name",
        "f0",
        "--size",
        &fsize.to_string(),
    ]);
    assert_eq!(rc, 0, "{err}");

    let fbackend = cubestor::backend::local::LocalBackend::open(&fdir, true).unwrap();
    let fsock = {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap().to_string();
        drop(listener);
        addr
    };
    let fsrv = NbdServer::start(
        NbdConfig {
            listen: fsock.parse().unwrap(),
            threads: Some(4),
            conn_batch: 4,
            readonly: false,
            max_io_size: None,
        },
        Arc::new(fbackend),
    )
    .unwrap();

    let mut m_f0 = vec![0u8; fsize];
    {
        let mut c = NbdTestClient::connect(&fsock, "f0", true);
        let p = fill_pattern(50, 1, 0, bs * 4);
        assert_eq!(c.pwrite(0, &p, 0), 0);
        m_f0[0..bs * 4].copy_from_slice(&p);
        let p2 = fill_pattern(50, 2, bs * 3 + 700, bs * 2);
        assert_eq!(c.pwrite((bs * 3 + 700) as u64, &p2, NBD_CMD_FLAG_FUA), 0);
        m_f0[bs * 3 + 700..bs * 5 + 700].copy_from_slice(&p2);
        c.disconnect();
    }
    wait_local_released(&fdir.join("f0"));
    let (rc, _, err) = run_cli(&[
        "local", "clone", "--dir", fdir_s, "--follow", "true", "f0", "f1",
    ]);
    assert_eq!(rc, 0, "{err}");

    let mut m_f1 = m_f0.clone();
    {
        let mut c = NbdTestClient::connect(&fsock, "f1", true);
        assert_eq!(
            c.cmd_nodata(
                NBD_CMD_WRITE_ZEROES,
                bs as u64,
                (bs * 2) as u32,
                NBD_CMD_FLAG_FUA
            ),
            0
        );
        m_f1[bs..bs * 3].fill(0);
        let p = fill_pattern(51, 3, bs * 8 + 123, bs * 2);
        assert_eq!(c.pwrite((bs * 8 + 123) as u64, &p, 0), 0);
        m_f1[bs * 8 + 123..bs * 10 + 123].copy_from_slice(&p);
        c.disconnect();
    }
    wait_local_released(&fdir.join("f1"));
    let (rc, _, err) = run_cli(&[
        "local", "clone", "--dir", fdir_s, "--follow", "false", "f1", "f2",
    ]);
    assert_eq!(rc, 0, "{err}");

    let mut m_f2 = m_f1.clone();
    {
        let mut c = NbdTestClient::connect(&fsock, "f2", true);
        let p = fill_pattern(52, 4, 0, bs);
        assert_eq!(c.pwrite(0, &p, 0), 0);
        m_f2[0..bs].copy_from_slice(&p);
        c.disconnect();
    }
    wait_local_released(&fdir.join("f2"));
    let (rc, _, err) = run_cli(&["local", "delete", "--dir", fdir_s, "--name", "f0"]);
    assert_eq!(rc, 0, "{err}");

    verify_volume_against_oracle(&fsock, "f1", &m_f1, bs);
    verify_volume_against_oracle(&fsock, "f2", &m_f2, bs);
    fsrv.shutdown();
}

#[test]
fn test_quiet_hides_success_text_but_keeps_query_output() {
    let env = TestEnv::new("quiet");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let (rc, out, err) = run_cli(&[
        "--quiet",
        "create",
        "--size",
        "4096",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(out, "");
    assert!(env.local.join("vol").exists());

    let (rc, out, err) = run_cli(&["--quiet", "info", "--dir", local, "--name", "vol", "--size"]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(out, "4096\n");

    fs::remove_file(env.shared.join("vol")).unwrap();
    let (rc, out, err) = run_cli(&[
        "--quiet",
        "reclaim",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--level",
        "0",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.starts_with("reclaim summary "), "{out}");
    assert!(!out.contains("action="), "{out}");
    assert!(env.local.join("vol").exists());
}

#[test]
fn test_detach_routes_nvme_device_without_frontend() {
    let (rc, _, err) = run_cli(&["detach", "--device", "/dev/nvme0n1"]);
    assert_ne!(rc, 0);
    assert!(err.contains("no attached nvme device matched"), "{err}");
    assert!(!err.contains("must be /dev/nbdN"), "{err}");

    let (rc, _, err) = run_cli(&["--frontend", "nbd", "detach", "nvme0n1"]);
    assert_ne!(rc, 0);
    assert!(err.contains("no attached nvme device matched"), "{err}");

    let (rc, _, err) = run_cli(&["detach", "--device", "/dev/sda"]);
    assert_ne!(rc, 0);
    assert!(
        err.contains("detach device must be /dev/nbdN, /dev/nvmeXnY, or /dev/ublkbN"),
        "{err}"
    );

    let (rc, _, err) = run_cli(&[
        "detach",
        "--device",
        "/dev/nvme0n1",
        "--listen",
        "127.0.0.1:1",
    ]);
    assert_ne!(rc, 0);
    assert!(
        err.contains("--listen is not an nvme detach option"),
        "{err}"
    );

    let (rc, _, err) = run_cli(&["detach", "--device", "/dev/nvme0n1", "--export", "vol"]);
    assert_ne!(rc, 0);
    assert!(err.contains("--export is an nbd detach option"), "{err}");

    let (rc, _, err) = run_cli(&["detach", "--device", "/dev/ublkb999", "--export", "vol"]);
    assert_ne!(rc, 0);
    assert!(err.contains("--export is an nbd detach option"), "{err}");
}

#[test]
fn test_detach_listen_does_not_probe_non_ublk_endpoint() {
    use std::net::TcpListener;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::Arc;
    use std::time::Duration;

    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = listener.local_addr().unwrap().to_string();
    listener.set_nonblocking(true).unwrap();

    let stop = Arc::new(AtomicBool::new(false));
    let accepted = Arc::new(AtomicBool::new(false));
    let stop_bg = Arc::clone(&stop);
    let accepted_bg = Arc::clone(&accepted);
    let handle = thread::spawn(move || {
        while !stop_bg.load(Ordering::Acquire) {
            if listener.accept().is_ok() {
                accepted_bg.store(true, Ordering::Release);
                break;
            }
            thread::sleep(Duration::from_millis(5));
        }
    });

    // Under the default (nvme) frontend, passing `--listen` for a non-ublk TCP
    // endpoint must NOT blindly connect and send ublk `"LIST\n"` to that port.
    let (rc, _, err) = run_cli(&["detach", "--listen", &addr, "--all"]);
    stop.store(true, Ordering::Release);
    handle.join().unwrap();

    assert_eq!(rc, 0, "{err}");
    assert!(
        !accepted.load(Ordering::Acquire),
        "detach --listen blindly connected to non-ublk endpoint {addr}"
    );
}

static UBLK_CLI_TEST_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());

fn can_run_ublk_cli_test() -> bool {
    // SAFETY: `geteuid` has no preconditions.
    let is_root = unsafe { libc::geteuid() == 0 };
    is_root && cubestor::frontend::ublk::ctrl::UblkControl::open().is_ok()
}

fn free_loopback_addr() -> String {
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    listener.local_addr().unwrap().to_string()
}

fn wait_ublk_rpc_ready(listen: &str, child: &mut Child) {
    let deadline = Instant::now() + Duration::from_secs(10);
    while Instant::now() < deadline {
        if cubestor::frontend::ublk::rpc_list(listen).is_ok() {
            return;
        }
        if let Ok(Some(status)) = child.try_wait() {
            panic!("ublk cubestord exited prematurely with {status}");
        }
        thread::sleep(Duration::from_millis(25));
    }
    panic!("ublk cubestord did not become ready on {listen}");
}

fn stop_child_sigterm(child: &mut Child) {
    // SAFETY: valid child PID from `Command::spawn`.
    unsafe {
        libc::kill(child.id() as libc::pid_t, libc::SIGTERM);
    }
    let deadline = Instant::now() + Duration::from_secs(10);
    while Instant::now() < deadline {
        if let Ok(Some(_)) = child.try_wait() {
            return;
        }
        thread::sleep(Duration::from_millis(25));
    }
    let _ = child.kill();
    let _ = child.wait();
}

struct UblkCliCleanup {
    listen: String,
    child: Option<Child>,
    dev_ids: Vec<u32>,
}

impl Drop for UblkCliCleanup {
    fn drop(&mut self) {
        if let Some(ref mut child) = self.child {
            stop_child_sigterm(child);
        }
        for &dev_id in &self.dev_ids {
            let _ = cubestor::frontend::ublk::force_detach_kernel_device(dev_id);
            cubestor::frontend::ublk::remove_binding(
                Path::new(cubestor::frontend::ublk::BIND_DIR),
                dev_id,
            );
            let dev_path = PathBuf::from(format!("/dev/ublkb{dev_id}"));
            if let Ok((major, minor)) = cubestor::bindings::device_major_minor(&dev_path) {
                cubestor::bindings::remove_by_major_minor(
                    Path::new(cubestor::bindings::BINDINGS_DIR),
                    major,
                    minor,
                );
            }
        }
        // Also remove any unified bindings left for our test listen endpoint.
        let bindings_dir = Path::new(cubestor::bindings::BINDINGS_DIR);
        for b in cubestor::bindings::list_bindings(bindings_dir) {
            if b.frontend == "ublk" && b.instance == self.listen {
                cubestor::bindings::remove_by_major_minor(bindings_dir, b.major, b.minor);
            }
        }
    }
}

fn parse_attached_ublk_dev(out: &str) -> (String, u32) {
    let dev = out
        .lines()
        .find_map(|line| line.strip_prefix("device "))
        .expect("attach output missing device line")
        .trim()
        .to_string();
    let dev_id = cubestor::frontend::ublk::parse_ublk_dev_id(&dev)
        .unwrap_or_else(|| panic!("unexpected ublk device path: {dev}"));
    (dev, dev_id)
}

#[test]
fn test_ublk_quiesced_blocks_mutating_cli_commands() {
    if !can_run_ublk_cli_test() {
        return;
    }
    let _serial = UBLK_CLI_TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let env = TestEnv::new("ublk-quiesced-guards");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let local_only_dir = env.root.join("local-backend");
    fs::create_dir_all(&local_only_dir).unwrap();
    let local_only = local_only_dir.to_str().unwrap();
    let pid = std::process::id();

    // --- Part 1: Overlay backend ---
    let ovl_name = format!("qovl_{pid}");
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "8M",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        &ovl_name,
    ]);
    assert_eq!(rc, 0, "{err}");

    let listen_ovl = free_loopback_addr();
    let mut guard_ovl = UblkCliCleanup {
        listen: listen_ovl.clone(),
        child: None,
        dev_ids: Vec::new(),
    };
    let mut daemon = Command::new(srv_bin())
        .args([
            "--backend",
            "overlay",
            "--frontend",
            "ublk",
            "--listen",
            &listen_ovl,
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--io-queues",
            "1",
            "--threads",
            "1",
        ])
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .expect("spawn overlay ublk cubestord");
    wait_ublk_rpc_ready(&listen_ovl, &mut daemon);
    guard_ovl.child = Some(daemon);

    let (rc, out, err) = run_cli(&[
        "attach",
        "--frontend",
        "ublk",
        "--listen",
        &listen_ovl,
        "--name",
        &ovl_name,
    ]);
    assert_eq!(rc, 0, "attach overlay: {err}");
    let (ovl_dev, ovl_dev_id) = parse_attached_ublk_dev(&out);
    guard_ovl.dev_ids.push(ovl_dev_id);

    // Stop daemon so the ublk device enters QUIESCED (flock released, binding kept).
    stop_child_sigterm(guard_ovl.child.as_mut().unwrap());
    guard_ovl.child = None;

    let ovl_local_file = env.local.join(&ovl_name);
    let ovl_local_file_s = ovl_local_file.to_str().unwrap();
    let ovl_cases: Vec<(&str, Vec<&str>)> = vec![
        (
            "overlay resize",
            vec![
                "resize",
                "--local-dir",
                local,
                "--shared-dir",
                shared,
                "--name",
                &ovl_name,
                "--size",
                "16M",
            ],
        ),
        (
            "overlay delete",
            vec![
                "delete",
                "--dir",
                shared,
                "--local-dir",
                local,
                "--name",
                &ovl_name,
            ],
        ),
        (
            "overlay mark-shared --dir --name",
            vec![
                "overlay",
                "mark-shared",
                "--dir",
                local,
                "--name",
                &ovl_name,
            ],
        ),
        (
            "overlay mark-shared --file",
            vec!["overlay", "mark-shared", "--file", ovl_local_file_s],
        ),
        (
            "overlay check --fix --name",
            vec![
                "check",
                "--fix",
                "--local-dir",
                local,
                "--shared-dir",
                shared,
                "--name",
                &ovl_name,
            ],
        ),
        (
            "overlay check --fix --file",
            vec!["check", "--fix", "--file", ovl_local_file_s],
        ),
    ];
    for (label, args) in ovl_cases {
        let (rc, _, err) = run_cli(&args);
        assert_ne!(rc, 0, "{label} unexpectedly succeeded while QUIESCED");
        assert!(
            err.contains("is mapped"),
            "{label} expected 'is mapped' error, got: {err}"
        );
    }
    assert!(ovl_local_file.exists());
    assert_eq!(image_header(&ovl_local_file).virtual_size, 8 * 1024 * 1024);

    // Offline detach QUIESCED device, then resize + delete must succeed.
    let (rc, _, err) = run_cli(&["detach", "--device", &ovl_dev, "--listen", &listen_ovl]);
    assert_eq!(rc, 0, "detach overlay QUIESCED: {err}");
    guard_ovl.dev_ids.clear();

    let (rc, _, err) = run_cli(&[
        "resize",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        &ovl_name,
        "--size",
        "16M",
    ]);
    assert_eq!(rc, 0, "overlay resize after detach: {err}");
    assert_eq!(image_header(&ovl_local_file).virtual_size, 16 * 1024 * 1024);
    let (rc, _, err) = run_cli(&[
        "delete",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        &ovl_name,
    ]);
    assert_eq!(rc, 0, "overlay delete after detach: {err}");
    drop(guard_ovl);

    // --- Part 2: Local backend ---
    let loc_name = format!("qloc_{pid}");
    let (rc, _, err) = run_cli(&[
        "local", "create", "--dir", local_only, "--name", &loc_name, "--size", "8M",
    ]);
    assert_eq!(rc, 0, "{err}");

    let listen_loc = free_loopback_addr();
    let mut guard_loc = UblkCliCleanup {
        listen: listen_loc.clone(),
        child: None,
        dev_ids: Vec::new(),
    };
    let mut daemon = Command::new(srv_bin())
        .args([
            "--backend",
            "local",
            "--frontend",
            "ublk",
            "--listen",
            &listen_loc,
            "--dir",
            local_only,
            "--io-queues",
            "1",
            "--threads",
            "1",
        ])
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .expect("spawn local ublk cubestord");
    wait_ublk_rpc_ready(&listen_loc, &mut daemon);
    guard_loc.child = Some(daemon);

    let (rc, out, err) = run_cli(&[
        "attach",
        "--frontend",
        "ublk",
        "--listen",
        &listen_loc,
        "--name",
        &loc_name,
    ]);
    assert_eq!(rc, 0, "attach local: {err}");
    let (loc_dev, loc_dev_id) = parse_attached_ublk_dev(&out);
    guard_loc.dev_ids.push(loc_dev_id);

    stop_child_sigterm(guard_loc.child.as_mut().unwrap());
    guard_loc.child = None;

    let loc_file = local_only_dir.join(&loc_name);
    let loc_file_s = loc_file.to_str().unwrap();
    let loc_cases: Vec<(&str, Vec<&str>)> = vec![
        (
            "local resize",
            vec![
                "local", "resize", "--dir", local_only, "--name", &loc_name, "--size", "16M",
            ],
        ),
        (
            "local delete",
            vec!["local", "delete", "--dir", local_only, "--name", &loc_name],
        ),
        (
            "local check --fix --dir --name",
            vec!["check", "--fix", "--dir", local_only, "--name", &loc_name],
        ),
        (
            "local check --fix --file",
            vec!["check", "--fix", "--file", loc_file_s],
        ),
    ];
    for (label, args) in loc_cases {
        let (rc, _, err) = run_cli(&args);
        assert_ne!(rc, 0, "{label} unexpectedly succeeded while QUIESCED");
        assert!(
            err.contains("is mapped"),
            "{label} expected 'is mapped' error, got: {err}"
        );
    }
    assert!(loc_file.exists());
    assert_eq!(image_header(&loc_file).virtual_size, 8 * 1024 * 1024);

    let (rc, _, err) = run_cli(&["detach", "--device", &loc_dev, "--listen", &listen_loc]);
    assert_eq!(rc, 0, "detach local QUIESCED: {err}");
    guard_loc.dev_ids.clear();

    let (rc, _, err) = run_cli(&[
        "local", "resize", "--dir", local_only, "--name", &loc_name, "--size", "16M",
    ]);
    assert_eq!(rc, 0, "local resize after detach: {err}");
    assert_eq!(image_header(&loc_file).virtual_size, 16 * 1024 * 1024);
    let (rc, _, err) = run_cli(&["local", "delete", "--dir", local_only, "--name", &loc_name]);
    assert_eq!(rc, 0, "local delete after detach: {err}");
    assert!(!loc_file.exists());
}

#[test]
fn test_ublk_live_daemon_quiesced_orphan_detach_paths() {
    if !can_run_ublk_cli_test() {
        return;
    }
    let _serial = UBLK_CLI_TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
    let env = TestEnv::new("ublk-live-orphans");
    let vol_dir = env.root.join("vols");
    fs::create_dir_all(&vol_dir).unwrap();
    let vol_dir_s = vol_dir.to_str().unwrap();
    let pid = std::process::id();

    let n_dev = format!("odev_{pid}");
    let n_name = format!("oname_{pid}");
    let n_all = format!("oall_{pid}");
    let n_keep = format!("keep_{pid}");
    for name in [&n_dev, &n_name, &n_all, &n_keep] {
        let (rc, _, err) = run_cli(&[
            "local", "create", "--dir", vol_dir_s, "--name", name, "--size", "8M",
        ]);
        assert_eq!(rc, 0, "create {name}: {err}");
    }

    let listen = free_loopback_addr();
    let mut guard = UblkCliCleanup {
        listen: listen.clone(),
        child: None,
        dev_ids: Vec::new(),
    };
    let spawn_daemon = || {
        let mut child = Command::new(srv_bin())
            .args([
                "--backend",
                "local",
                "--frontend",
                "ublk",
                "--listen",
                &listen,
                "--dir",
                vol_dir_s,
                "--io-queues",
                "1",
                "--threads",
                "1",
            ])
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .expect("spawn ublk cubestord");
        wait_ublk_rpc_ready(&listen, &mut child);
        child
    };

    guard.child = Some(spawn_daemon());

    let mut attach_one = |name: &str| -> (String, u32) {
        let (rc, out, err) = run_cli(&[
            "attach",
            "--frontend",
            "ublk",
            "--listen",
            &listen,
            "--name",
            name,
        ]);
        assert_eq!(rc, 0, "attach {name}: {err}");
        let (dev, id) = parse_attached_ublk_dev(&out);
        guard.dev_ids.push(id);
        (dev, id)
    };
    let (dev_orphan, id_orphan_dev) = attach_one(&n_dev);
    let (_dev_name, id_orphan_name) = attach_one(&n_name);
    let (_dev_all, _id_orphan_all) = attach_one(&n_all);
    let (_dev_keep, _id_keep) = attach_one(&n_keep);

    // Stop daemon, remove the 3 orphan backing files so only `keeper` recovers,
    // then restart daemon so 3 QUIESCED orphans coexist with a live daemon.
    stop_child_sigterm(guard.child.as_mut().unwrap());
    guard.child = None;
    for name in [&n_dev, &n_name, &n_all] {
        fs::remove_file(vol_dir.join(name)).unwrap();
    }
    guard.child = Some(spawn_daemon());

    let cfg_path = env.root.join("ublk.conf");
    fs::write(
        &cfg_path,
        format!(
            "[frontend]\ntype = ublk\nlisten = {listen}\n\n[backend]\ntype = local\ndir = {vol_dir_s}\n"
        ),
    )
    .unwrap();
    let cfg_s = cfg_path.to_str().unwrap();

    // `devices` must show both the live recovered device and all 3 QUIESCED orphans.
    let (rc, out, err) = run_cli(&["--config", cfg_s, "devices"]);
    assert_eq!(rc, 0, "devices: {err}");
    for name in [&n_dev, &n_name, &n_all, &n_keep] {
        assert!(out.contains(name), "devices missing {name}:\n{out}");
    }

    // 1) Detach QUIESCED orphan by --device while daemon is live (must NOT hang in fsync).
    let (rc, _, err) = run_cli(&["detach", "--device", &dev_orphan, "--listen", &listen]);
    assert_eq!(rc, 0, "detach --device orphan: {err}");
    guard.dev_ids.retain(|&id| id != id_orphan_dev);

    // 2) Detach QUIESCED orphan by --name while daemon is live.
    let (rc, _, err) = run_cli(&["detach", "--name", &n_name, "--listen", &listen]);
    assert_eq!(rc, 0, "detach --name orphan: {err}");
    guard.dev_ids.retain(|&id| id != id_orphan_name);

    // `keeper` must still be live and managed by the daemon.
    assert!(
        cubestor::frontend::ublk::rpc_lookup(&listen, &n_keep)
            .unwrap()
            .is_some(),
        "keeper should remain live after detaching orphans"
    );

    // 3) Detach --listen --all (WITHOUT --frontend ublk) must clean both live keeper and remaining orphan.
    let (rc, _, err) = run_cli(&["detach", "--listen", &listen, "--all"]);
    assert_eq!(rc, 0, "detach --listen --all: {err}");
    guard.dev_ids.clear();

    let (rc, out, err) = run_cli(&["--config", cfg_s, "devices"]);
    assert_eq!(rc, 0, "devices after --all: {err}");
    assert!(
        out.trim().is_empty(),
        "expected no devices left after detach --all, got:\n{out}"
    );
}

#[test]
fn test_info_formats_volume_times() {
    let env = TestEnv::new("volume-times");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let (rc, out, err) = run_cli(&["info", "--dir", local, "--name", "vol"]);
    assert_eq!(rc, 0, "{err}");
    let (rc, size_out, err) = run_cli(&["info", "--dir", local, "--name", "vol", "--size"]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(size_out, "8192\n");
    let cfg = env.root.join("cubestord.conf");
    fs::write(
        &cfg,
        format!(
            "[frontend]\ntype = nbd\nlisten = {}\n\n[backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n",
            env.listen(), local, shared
        ),
    )
    .unwrap();
    let (rc, size_out, err) = run_cli(&[
        "--config",
        cfg.to_str().unwrap(),
        "info",
        "--name",
        "vol",
        "--size",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(size_out, "8192\n");
    assert!(out.contains("last_dev_write_time never"), "{out}");
    assert!(out.contains("last_copyup_time never"), "{out}");
    assert!(out.contains("last_sync_time never"), "{out}");
    assert!(out.contains("local_clone_time never"), "{out}");
    assert!(out.contains("last_meta_write_time 20"), "{out}");
    assert!(out.contains(" UTC"), "{out}");

    let srv = env.start_server(false, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        assert_eq!(c.pwrite(0, &[0x11u8; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
    }
    srv.shutdown();
    wait_local_released(&env.local.join("vol"));

    let (rc, out, err) = run_cli(&["info", "--dir", local, "--name", "vol"]);
    assert_eq!(rc, 0, "{err}");
    assert!(out.contains("last_dev_write_time 20"), "{out}");
    assert!(out.contains("last_copyup_time never"), "{out}");

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, local_out, err) = run_cli(&["info", "--dir", local, "--name", "vol"]);
    assert_eq!(rc, 0, "{err}");
    assert!(local_out.contains("last_sync_time never"), "{local_out}");
    let (rc, shared_out, err) = run_cli(&["info", "--dir", shared, "--name", "vol"]);
    assert_eq!(rc, 0, "{err}");
    assert!(shared_out.contains("last_sync_time 20"), "{shared_out}");
    assert!(
        shared_out.contains("local_clone_time never"),
        "{shared_out}"
    );

    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "vol",
        "child",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, child, err) = run_cli(&["info", "--dir", local, "--name", "child"]);
    assert_eq!(rc, 0, "{err}");
    assert!(child.contains("local_clone_time 20"), "{child}");
    assert!(child.contains("last_dev_write_time never"), "{child}");
    assert!(child.contains("last_copyup_time never"), "{child}");
}

#[test]
fn test_shared_fallback_writes_shared_until_sync() {
    use std::os::unix::fs::MetadataExt;

    let env = TestEnv::new("fallback");
    let shm = PathBuf::from(format!("/dev/shm/cubestor-fallback-{}", std::process::id()));
    let _ = fs::remove_dir_all(&shm);
    fs::create_dir_all(&shm).unwrap();
    let local = env.local.to_str().unwrap();
    let shared = shm.to_str().unwrap();
    assert_ne!(
        fs::metadata(local).unwrap().dev(),
        fs::metadata(shared).unwrap().dev(),
        "fallback test needs local and shared on different filesystems"
    );

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let backend = OverlayBackend::open(&env.local, &shm, false).expect("open overlay");
    let srv = NbdServer::start(
        NbdConfig {
            listen: env.listen().parse().unwrap(),
            threads: Some(2),
            conn_batch: 1,
            readonly: false,
            max_io_size: None,
        },
        Arc::new(backend),
    )
    .expect("start server");
    let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
    assert_eq!(c.pwrite(0, &[0x11u8; 4096], 0), 0);
    c.disconnect();
    srv.shutdown();
    wait_local_released(&env.local.join("vol"));

    let local_raw = fs::read(env.local.join("vol")).unwrap();
    let shared_raw = fs::read(shm.join("vol")).unwrap();
    let local_info = image_header(&env.local.join("vol"));
    let shared_info = image_header(&shm.join("vol"));
    assert!(cubestor_is_block(map_entry(&local_raw, &local_info, 0)));
    assert_eq!(map_entry(&shared_raw, &shared_info, 0), CUBESTOR_ABSENT);

    let backend =
        OverlayBackend::open_with_fallback(&env.local, &shm, false, u64::MAX / 4, 0, false)
            .expect("open fallback overlay");
    let srv = NbdServer::start(
        NbdConfig {
            listen: env.listen().parse().unwrap(),
            threads: Some(2),
            conn_batch: 1,
            readonly: false,
            max_io_size: None,
        },
        Arc::new(backend),
    )
    .expect("start fallback server");
    let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
    assert_eq!(c.pwrite(0, &[0x33u8; 4096], 0), 0);
    assert_eq!(c.pwrite(4096, &[0x22u8; 4096], 0), 0);
    assert_eq!(c.cmd_nodata(NBD_CMD_WRITE_ZEROES, 8192, 4096, 0), 0);
    assert_eq!(c.pread(0, 4096).unwrap(), vec![0x33u8; 4096]);
    assert_eq!(c.pread(4096, 4096).unwrap(), vec![0x22u8; 4096]);
    assert_eq!(c.pread(8192, 4096).unwrap(), vec![0u8; 4096]);
    assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
    c.disconnect();
    srv.shutdown();
    wait_local_released(&env.local.join("vol"));

    let local_raw = fs::read(env.local.join("vol")).unwrap();
    let shared_raw = fs::read(shm.join("vol")).unwrap();
    let local_info = image_header(&env.local.join("vol"));
    let shared_info = image_header(&shm.join("vol"));
    assert_eq!(map_entry(&local_raw, &local_info, 0), CUBESTOR_ABSENT);
    assert_eq!(map_entry(&local_raw, &local_info, 1), CUBESTOR_ABSENT);
    assert_eq!(map_entry(&local_raw, &local_info, 2), CUBESTOR_ZERO);
    assert!(cubestor_is_block(map_entry(&shared_raw, &shared_info, 0)));
    assert!(cubestor_is_block(map_entry(&shared_raw, &shared_info, 1)));
    assert_eq!(image_page(&shm.join("vol"), 0), vec![0x33u8; 4096]);
    assert_eq!(image_page(&shm.join("vol"), 1), vec![0x22u8; 4096]);
    assert_eq!(local_info.alloc_loaded_pages, 0);
    assert_eq!(local_info.global_flags & CUBESTOR_G_F_FULL, 0);
    assert_ne!(local_info.local_flags & CUBESTOR_L_F_FALLBACK, 0);
    assert_eq!(shared_info.local_flags & CUBESTOR_L_F_FALLBACK, 0);

    let (rc, local_out, err) = run_cli(&["info", "--dir", local, "--name", "vol"]);
    assert_eq!(rc, 0, "{err}");
    assert!(local_out.contains("fallback"), "{local_out}");
    let (rc, shared_out, err) = run_cli(&["info", "--dir", shared, "--name", "vol"]);
    assert_eq!(rc, 0, "{err}");
    assert!(shared_out.contains("flags"), "{shared_out}");

    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "vol",
        "snap",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_page(&shm.join("snap"), 0), vec![0x33u8; 4096]);
    assert_eq!(image_page(&shm.join("snap"), 1), vec![0x22u8; 4096]);
    let snap = image_header(&env.local.join("snap"));
    assert_eq!(snap.local_flags & CUBESTOR_L_F_FALLBACK, 0);

    let (rc, _, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let backend = OverlayBackend::open_with_fallback(&env.local, &shm, false, 1, 0, false)
        .expect("open recovered overlay");
    let srv = NbdServer::start(
        NbdConfig {
            listen: env.listen().parse().unwrap(),
            threads: Some(2),
            conn_batch: 1,
            readonly: false,
            max_io_size: None,
        },
        Arc::new(backend),
    )
    .expect("start recovered server");
    let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
    assert_eq!(c.pwrite(12288, &[0x44u8; 4096], 0), 0);
    assert_eq!(c.pread(0, 4096).unwrap(), vec![0x33u8; 4096]);
    assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
    c.disconnect();
    srv.shutdown();
    wait_local_released(&env.local.join("vol"));

    let local_raw = fs::read(env.local.join("vol")).unwrap();
    let shared_raw = fs::read(shm.join("vol")).unwrap();
    let local_info = image_header(&env.local.join("vol"));
    let shared_info = image_header(&shm.join("vol"));
    assert_eq!(local_info.local_flags & CUBESTOR_L_F_FALLBACK, 0);
    assert!(cubestor_is_block(map_entry(&local_raw, &local_info, 3)));
    assert_eq!(map_entry(&shared_raw, &shared_info, 3), CUBESTOR_ABSENT);
    assert_eq!(image_page(&env.local.join("vol"), 3), vec![0x44u8; 4096]);

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let local_info = image_header(&env.local.join("vol"));
    let shared_info = image_header(&shm.join("vol"));
    assert_eq!(local_info.local_flags & CUBESTOR_L_F_FALLBACK, 0);
    assert_ne!(shared_info.global_flags & CUBESTOR_G_F_FULL, 0);
    assert_eq!(image_page(&shm.join("vol"), 0), vec![0x33u8; 4096]);
    assert_eq!(image_page(&shm.join("vol"), 1), vec![0x22u8; 4096]);
    assert_eq!(image_page(&shm.join("vol"), 3), vec![0x44u8; 4096]);

    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "vol",
        "child",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_page(&shm.join("child"), 0), vec![0x33u8; 4096]);
    assert_eq!(image_page(&shm.join("child"), 1), vec![0x22u8; 4096]);
    assert_eq!(image_page(&shm.join("child"), 3), vec![0x44u8; 4096]);
    let _ = fs::remove_dir_all(&shm);
}

#[test]
fn test_shared_cache_off_and_all() {
    let env = TestEnv::new("cachewrites");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv = env.start_server(false, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        for page in 0..5u64 {
            assert_eq!(c.pwrite(page * 4096, &[0x40 + page as u8; 4096], 0), 0);
        }
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
    }
    srv.shutdown();
    wait_local_released(&env.local.join("vol"));
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    fs::remove_file(env.local.join("vol")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let serve = |cache_shared: bool, max_io: Option<u64>| {
        let backend = match max_io {
            Some(limit) => OverlayBackend::open_with_fallback_and_cache_limit(
                &env.local,
                &env.shared,
                false,
                0,
                0,
                cache_shared,
                limit,
            ),
            None => OverlayBackend::open_with_fallback(
                &env.local,
                &env.shared,
                false,
                0,
                0,
                cache_shared,
            ),
        }
        .expect("open overlay");
        NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server")
    };
    let map = |page: u32| {
        let raw = fs::read(env.local.join("vol")).unwrap();
        let info = image_header(&env.local.join("vol"));
        map_entry(&raw, &info, page)
    };

    let srv = serve(false, None);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0x40u8; 4096]);
        c.disconnect();
    }
    srv.shutdown();
    assert_eq!(map(0), CUBESTOR_ABSENT);

    // Explicit 256 KiB cap skips copy-up for a 512 KiB read.
    let srv = serve(true, Some(256 * 1024));
    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        let large = c.pread(4 * 4096, 512 * 1024).unwrap();
        assert_eq!(&large[..4096], &[0x44u8; 4096]);
        assert!(large[4096..].iter().all(|byte| *byte == 0));
        c.disconnect();
    }
    srv.shutdown();
    assert_eq!(map(4), CUBESTOR_ABSENT);

    // Default shared-cache-max-io = 0 (unlimited) caches small and large reads alike.
    let srv = serve(true, None);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        assert_eq!(c.pread(7 * 4096, 4096).unwrap(), vec![0u8; 4096]);
        assert_eq!(c.pread(0, 512).unwrap(), vec![0x40u8; 512]);
        let mut two_pages = vec![0x41u8; 4096];
        two_pages.extend(std::iter::repeat_n(0x42u8, 4096));
        assert_eq!(c.pread(4096, 8192).unwrap(), two_pages);
        let large = c.pread(3 * 4096, 512 * 1024).unwrap();
        assert_eq!(&large[..4096], &[0x43u8; 4096]);
        assert_eq!(&large[4096..8192], &[0x44u8; 4096]);
        assert!(large[8192..].iter().all(|byte| *byte == 0));
        c.disconnect();
    }
    assert_eq!(map(7), CUBESTOR_ABSENT);
    assert_eq!(map(0) & CUBESTOR_FROM_SHARED, CUBESTOR_FROM_SHARED);
    assert_eq!(image_page(&env.local.join("vol"), 0), vec![0x40u8; 4096]);
    assert_eq!(map(1) & CUBESTOR_FROM_SHARED, CUBESTOR_FROM_SHARED);
    assert_eq!(map(2) & CUBESTOR_FROM_SHARED, CUBESTOR_FROM_SHARED);
    assert_eq!(map(3) & CUBESTOR_FROM_SHARED, CUBESTOR_FROM_SHARED);
    assert_eq!(image_page(&env.local.join("vol"), 3), vec![0x43u8; 4096]);
    assert_eq!(map(4) & CUBESTOR_FROM_SHARED, CUBESTOR_FROM_SHARED);
    assert_eq!(image_page(&env.local.join("vol"), 4), vec![0x44u8; 4096]);
    srv.shutdown();
}

#[test]
fn test_writebehind_custom_max_age_and_max_dirty_dataplane() {
    let env = TestEnv::new("wb-custom-limits");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "16M",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let conf = env.root.join("cubestord.conf");
    let ctl = env.root.join("cubestord.ctl");
    fs::write(
        &conf,
        format!(
            "[common]\nthreads = 2\ncontrol-socket = {}\n\n\
             [frontend]\ntype = nbd\nlisten = {}\n\n\
             [backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n\
             local-cache-policy = writebehind\n\
             local-cache-writebehind-threads-max = 2\n\
             local-cache-writebehind-threshold = 64K\n\
             local-cache-writebehind-max-age-ms = 25\n\
             local-cache-writebehind-max-dirty = 32M\n",
            ctl.display(),
            env.listen(),
            env.local.display(),
            env.shared.display()
        ),
    )
    .unwrap();

    struct DaemonGuard(Option<Child>);
    impl Drop for DaemonGuard {
        fn drop(&mut self) {
            if let Some(mut child) = self.0.take() {
                unsafe {
                    libc::kill(child.id() as libc::pid_t, libc::SIGTERM);
                }
                let _ = child.wait();
            }
        }
    }

    let mut daemon = DaemonGuard(Some(
        Command::new(srv_bin())
            .args([
                "--multi-instance",
                "--config",
                conf.to_str().unwrap(),
                "--local-cache-writebehind-max-age-ms=20",
                "--local-cache-writebehind-max-dirty=24M",
            ])
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::piped())
            .spawn()
            .expect("spawn cubestord"),
    ));

    for _ in 0..100 {
        if ctl.exists() {
            break;
        }
        thread::sleep(Duration::from_millis(20));
    }
    assert!(ctl.exists(), "control socket did not appear");

    {
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        // Small write (< 64K threshold) exercises the custom 20ms max-age timer path.
        assert_eq!(c.pwrite(0, &[0x11u8; 4096], 0), 0);
        // Larger write (>= 64K threshold) across second 8 MiB region exercises threshold path.
        let region2_off = 8 * 1024 * 1024;
        assert_eq!(c.pwrite(region2_off, &[0x22u8; 128 * 1024], 0), 0);
        thread::sleep(Duration::from_millis(50));
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0x11u8; 4096]);
        assert_eq!(
            c.pread(region2_off, 128 * 1024).unwrap(),
            vec![0x22u8; 128 * 1024]
        );
        c.disconnect();
    }

    let child = daemon.0.take().unwrap();
    unsafe {
        libc::kill(child.id() as libc::pid_t, libc::SIGTERM);
    }
    let output = child.wait_with_output().expect("wait cubestord");
    assert!(
        output.status.success(),
        "cubestord failed: {}",
        String::from_utf8_lossy(&output.stderr)
    );
}

#[test]
fn test_sync_shares_reclaim_lock_and_excludes_reclaim() {
    use cubestor::io_util::{lock_file_try_shared, open_path};
    use std::os::fd::AsRawFd;

    let env = TestEnv::new("sync-shared-reclaim-lock");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "4096",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Another sync holding LOCK_SH must not block a concurrent sync.
    let lock_fd = open_path(
        &env.local.join(".reclaim.lock"),
        libc::O_RDWR | libc::O_CREAT | libc::O_CLOEXEC,
        0o600,
    )
    .unwrap();
    assert!(lock_file_try_shared(lock_fd.as_raw_fd()).unwrap());

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "sync should not block on LOCK_SH: {err}");

    // Reclaim (LOCK_EX) must still be excluded while LOCK_SH is held.
    let (rc, _, err) = run_cli(&[
        "reclaim",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--level",
        "1",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("reclaim is already running"), "{err}");
    drop(lock_fd);
}

#[test]
fn test_clone_rejects_existing_destination_and_cleans_up_other_side() {
    let env = TestEnv::new("clone-existing-dst");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "src",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Existing shared destination must fail via O_CREAT|O_EXCL and remove the
    // newly created local file.
    fs::write(env.shared.join("dup"), b"occupied").unwrap();
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "src",
        "dup",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("already exists"), "{err}");
    assert!(!env.local.join("dup").exists());
    assert_eq!(fs::read(env.shared.join("dup")).unwrap(), b"occupied");
}

#[test]
fn test_delete_refuses_locked_local_without_removing_shared() {
    use cubestor::io_util::{lock_file_ex, open_path};
    use std::os::fd::AsRawFd;

    let env = TestEnv::new("delete-locked-local");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "4096",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "busy",
    ]);
    assert_eq!(rc, 0, "{err}");

    let lock_fd = open_path(&env.local.join("busy"), libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap();
    lock_file_ex(lock_fd.as_raw_fd()).unwrap();

    let (rc, _, err) = run_cli(&[
        "delete",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "busy",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("is in use"), "{err}");
    assert!(env.shared.join("busy").exists());
    assert!(env.local.join("busy").exists());
    drop(lock_fd);

    let (rc, _, err) = run_cli(&[
        "delete",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "busy",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(!env.shared.join("busy").exists());
    assert!(!env.local.join("busy").exists());
}

#[test]
fn test_prepare_fast_path_checks_shared_metadata_only() {
    let env = TestEnv::new("prepare-fast-path");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "8192",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Fast path succeeds when local is valid and shared exists.
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Removing shared must still fail prepare on the fast path.
    fs::remove_file(env.shared.join("vol")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("open "), "{err}");
}

#[test]
fn test_overlay_info_size_prefers_local_and_falls_back_to_shared() {
    let env = TestEnv::new("info-size-local-first");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();
    let cfg = env.root.join("cubestord.conf");
    fs::write(
        &cfg,
        format!(
            "[frontend]\ntype = nbd\nlisten = {}\n\n[backend]\ntype = overlay\nlocal-dir = {}\nshared-dir = {}\n",
            env.listen(), local, shared
        ),
    )
    .unwrap();

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "12288",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    // When local exists, info --size must read local without touching shared
    // (proven by replacing shared with invalid bytes).
    let shared_backup = fs::read(env.shared.join("vol")).unwrap();
    fs::write(env.shared.join("vol"), b"not-a-cubestor-header").unwrap();
    let (rc, out, err) = run_cli(&[
        "--config",
        cfg.to_str().unwrap(),
        "info",
        "--name",
        "vol",
        "--size",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(out, "12288\n");

    // When local is absent, info --size falls back to shared.
    fs::write(env.shared.join("vol"), shared_backup).unwrap();
    fs::remove_file(env.local.join("vol")).unwrap();
    let (rc, out, err) = run_cli(&[
        "--config",
        cfg.to_str().unwrap(),
        "info",
        "--name",
        "vol",
        "--size",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(out, "12288\n");

    // When neither side exists, info --size fails.
    fs::remove_file(env.shared.join("vol")).unwrap();
    let (rc, _, err) = run_cli(&[
        "--config",
        cfg.to_str().unwrap(),
        "info",
        "--name",
        "vol",
        "--size",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("not found"), "{err}");
}

#[test]
fn test_export_absent_does_not_follow_parent() {
    let env = TestEnv::new("export-absent-no-follow");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // 1MiB volume so resize to 1MiB + 8KiB adds chunk 1.
    let size = 1024 * 1024u64;
    let grown = size + 8192;
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        &size.to_string(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "parent",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv = env.start_server(true, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "parent", false);
        assert_eq!(c.pwrite(0, &[0x11; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
    }
    srv.shutdown();

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "parent",
    ]);
    assert_eq!(rc, 0, "{err}");

    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--follow",
        "true",
        "parent",
        "child",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Grow both parent and child into chunk 1, then write to parent's chunk 1
    // page (child's chunk 1 page remains ABSENT) and overwrite parent's page 0
    // directly in place to prove mapped page 0 follows parent.
    // `sync` marks `parent` READONLY | RECLAIMABLE; clear both first so this fixture can grow `parent`.
    let (rc, _, err) = run_cli(&[
        "clear-local-flags",
        "--local-dir",
        local,
        "--name",
        "parent",
        "--readonly",
        "--reclaimable",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, _, err) = run_cli(&[
        "resize",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "parent",
        "--size",
        &grown.to_string(),
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, _, err) = run_cli(&[
        "resize",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "child",
        "--size",
        &grown.to_string(),
    ]);
    assert_eq!(rc, 0, "{err}");

    // Write chunk 1 page 0 in parent via a fresh writable file-level edit (parent is synced
    // so overwrite page 0 in place and write chunk 1 page in a fresh local parent via NBD?
    // Synced parent rejects NBD writes, so poke parent page 0 and write chunk 1 page 0 directly).
    overwrite_page_bytes(&env.local.join("parent"), 0, 0x22);
    {
        let mut raw = fs::read(env.local.join("parent")).unwrap();
        let info = image_header(&env.local.join("parent"));
        assert_eq!(info.chunk_count, 2);
        let meta1 = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            1,
        ) as usize;
        // Map chunk 1 local page 0 -> physical block 1 in parent.
        raw[meta1..meta1 + 4].copy_from_slice(&1u32.to_ne_bytes());
        let data1 = chunk_data_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            1,
        ) as usize;
        raw[data1..data1 + 4096].fill(0x33);
        fs::write(env.local.join("parent"), &raw).unwrap();
    }

    // Export child: page 0 (mapped, unchanged) follows parent (0x22);
    // chunk 1 page 0 (ABSENT in child) must NOT follow parent (must be 0x00).
    let out_file = env.root.join("child.raw");
    let (rc, _, err) = run_cli(&[
        "export",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "child",
        out_file.to_str().unwrap(),
    ]);
    assert_eq!(rc, 0, "{err}");
    let exported = fs::read(&out_file).unwrap();
    assert_eq!(exported.len() as u64, grown);
    assert_eq!(&exported[0..4096], &vec![0x22u8; 4096][..]);
    assert_eq!(
        &exported[size as usize..size as usize + 4096],
        &vec![0u8; 4096][..]
    );
}

#[test]
fn test_multichunk_sync_publishes_all_chunks_when_map_page_spans_chunks() {
    let env = TestEnv::new("multichunk-sync-span");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // 1MiB => chunk_blocks = 256 (< 1024 map entries per 4KiB page).
    // Resize to 3MiB => 3 chunks (768 entries total, all inside dirty map page 0).
    let chunk_bytes = 1024 * 1024u64;
    let total_bytes = chunk_bytes * 3;
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        &chunk_bytes.to_string(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "multi",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, _, err) = run_cli(&[
        "resize",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "multi",
        "--size",
        &total_bytes.to_string(),
    ]);
    assert_eq!(rc, 0, "{err}");
    let hdr = image_header(&env.local.join("multi"));
    assert_eq!(hdr.chunk_count, 3);
    assert_eq!(hdr.nentries, 256);

    let srv = env.start_server(true, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "multi", false);
        assert_eq!(c.pwrite(0, &[0xA1; 4096], 0), 0);
        assert_eq!(c.pwrite(chunk_bytes, &[0xB2; 4096], 0), 0);
        assert_eq!(c.pwrite(chunk_bytes * 2 + 4096, &[0xC3; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
    }
    srv.shutdown();

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "multi",
    ]);
    assert_eq!(rc, 0, "{err}");

    let (rc, out, err) = run_cli(&[
        "diff",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "multi",
    ]);
    assert_eq!(rc, 0, "diff failed: out={out} err={err}");

    // Cold prepare into a fresh local dir and verify every chunk's data survived on shared.
    fs::remove_file(env.local.join("multi")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "multi",
    ]);
    assert_eq!(rc, 0, "{err}");

    let srv2 = env.start_server(true, false);
    {
        let mut c = NbdTestClient::connect(&env.listen(), "multi", true);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0xA1; 4096]);
        assert_eq!(c.pread(chunk_bytes, 4096).unwrap(), vec![0xB2; 4096]);
        assert_eq!(
            c.pread(chunk_bytes * 2 + 4096, 4096).unwrap(),
            vec![0xC3; 4096]
        );
        assert_eq!(c.pread(chunk_bytes * 2, 4096).unwrap(), vec![0u8; 4096]);
        c.disconnect();
    }
    srv2.shutdown();
}

#[test]
fn test_prepare_copies_journal_prefix() {
    let env = TestEnv::new("prepare-journal-prefix");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "16384",
        "--journal-size",
        "65536",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "jvol",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Stamp a marker inside the prefix between local_header_end and chunk_meta_offset on shared.
    let info = image_header(&env.shared.join("jvol"));
    let prefix_from = (info.local_header_begin + CUBESTOR_HEADER_SIZE as u64) as usize;
    assert!(info.chunk_meta_offset as usize > prefix_from);
    {
        let mut raw = fs::read(env.shared.join("jvol")).unwrap();
        raw[prefix_from..prefix_from + 16].copy_from_slice(b"CUBESTOR-PREFIX!");
        fs::write(env.shared.join("jvol"), &raw).unwrap();
    }

    fs::remove_file(env.local.join("jvol")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "jvol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let prepared = fs::read(env.local.join("jvol")).unwrap();
    assert_eq!(
        &prepared[prefix_from..prefix_from + 16],
        b"CUBESTOR-PREFIX!"
    );
}

#[test]
fn test_local_block_remap_lifecycle_overwrites_cache_zeroes_clone_and_sync() {
    let env = TestEnv::new("remap-lifecycle");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // 1. `create` does NOT enable local-block-remap even when config enables it.
    let conf_path = env.root.join("cubestord.conf");
    fs::write(
        &conf_path,
        format!(
            "[frontend]\ntype = nbd\nlisten = {}\n\n[backend]\ntype = overlay\nlocal-dir = {local}\nshared-dir = {shared}\nlocal-block-remap = true\n",
            env.listen()
        ),
    )
    .unwrap();
    let conf = conf_path.to_str().unwrap();

    let (rc, _, err) = run_cli(&["--config", conf, "create", "--size", "1M", "--name", "base"]);
    assert_eq!(rc, 0, "{err}");
    assert!(!image_header(&env.local.join("base")).block_remap());

    // Populate 95% of `base` (244 of 256 pages) in scrambled order so shared physical
    // block numbers are scattered and almost full, leaving 12 pages ABSENT for new writes.
    let pages = 256usize;
    let mut oracle = vec![[0u8; 4096]; pages];
    {
        let srv = env.start_server(false, false);
        let mut c = NbdTestClient::connect(&env.listen(), "base", false);
        for step in 0..244usize {
            let p = (step * 73) % pages;
            let mut blk = [0u8; 4096];
            blk.fill(((p + 1) & 0xff) as u8);
            blk[0] = (step & 0xff) as u8;
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            oracle[p] = blk;
        }
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
    }
    let (rc, _, err) = run_cli(&["--config", conf, "sync", "--name", "base"]);
    assert_eq!(rc, 0, "{err}");

    // 2. Remove local and `prepare` via config (`local-block-remap = true`): must set bit.
    fs::remove_file(env.local.join("base")).unwrap();
    let (rc, _, err) = run_cli(&["--config", conf, "prepare", "--name", "base"]);
    assert_eq!(rc, 0, "{err}");
    let prepared_hdr = image_header(&env.local.join("base"));
    assert!(prepared_hdr.block_remap());
    assert_eq!(
        prepared_hdr.local_incompat_features,
        CUBESTOR_L_INCOMPAT_BLOCK_REMAP
    );

    // `info` must display `local_incompat_features block-remap`.
    let (rc, info_out, err) = run_cli(&["--config", conf, "info", "--name", "base"]);
    assert_eq!(rc, 0, "{err}");
    assert!(
        info_out.contains("local_incompat_features block-remap"),
        "{info_out}"
    );

    // Repeated `prepare --local-block-remap=false` on an existing local must keep the bit.
    let (rc, _, err) = run_cli(&[
        "--config",
        conf,
        "prepare",
        "--local-block-remap=false",
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(image_header(&env.local.join("base")).block_remap());

    // 3. Clone from local parent -> child inherits `block_remap`; clone from shared-only -> target prepare decides.
    let (rc, _, err) = run_cli(&[
        "--config", conf, "clone", "--follow", "true", "--src", "base", "--dst", "child",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(image_header(&env.local.join("child")).block_remap());

    let shared_before_map: Vec<u32> = {
        let raw = fs::read(env.shared.join("child")).unwrap();
        let hdr = image_header(&env.shared.join("child"));
        (0..pages)
            .map(|p| map_entry(&raw, &hdr, p as u32))
            .collect()
    };

    // 4. Open `child` with `cache_shared = true`, exercise:
    //    - random reads (copy-up with CUBESTOR_FROM_SHARED -> sequential lblks 1,2,3...)
    //    - random overwrites of existing shared pages (including a cached page & 2nd round overwrites)
    //    - brand-new writes on previously ABSENT shared pages
    //    - WRITE_ZEROES on unmapped shared pages (-> CUBESTOR_ZERO) and multi-block WRITE_ZEROES on local pages
    let absent_pages: Vec<usize> = (0..pages)
        .filter(|&p| shared_before_map[p] == CUBESTOR_ABSENT)
        .collect();
    assert_eq!(absent_pages.len(), 12);
    let present_pages: Vec<usize> = (0..pages)
        .filter(|&p| cubestor_is_block(shared_before_map[p]))
        .collect();
    let cached_keep = present_pages[0];
    let cached_then_overwrite = present_pages[1];
    let overwrite_pages: Vec<usize> = present_pages[2..42].to_vec();
    let zero_unmapped_shared: Vec<usize> = present_pages[42..46].to_vec();
    let zero_local_multi: Vec<usize> = present_pages[46..50].to_vec();

    {
        let backend = OverlayBackend::open_with_fallback(&env.local, &env.shared, true, 0, 0, true)
            .expect("open overlay");
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(4),
                conn_batch: 4,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server");
        let mut c = NbdTestClient::connect(&env.listen(), "child", false);

        // Random reads -> cached in local sequentially.
        for &p in &[cached_keep, cached_then_overwrite] {
            let data = c.pread((p * 4096) as u64, 4096).unwrap();
            assert_eq!(data.as_slice(), &oracle[p]);
        }

        // Overwrite cached page + 40 scattered shared pages, then overwrite a subset a second time.
        for (i, &p) in std::iter::once(&cached_then_overwrite)
            .chain(overwrite_pages.iter())
            .enumerate()
        {
            let mut blk = [0u8; 4096];
            blk.fill((0x80 + (i % 60)) as u8);
            blk[1] = (p & 0xff) as u8;
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            oracle[p] = blk;
        }
        for (i, &p) in overwrite_pages.iter().take(10).enumerate() {
            let mut blk = [0u8; 4096];
            blk.fill((0xC0 + i) as u8);
            blk[2] = (p & 0xff) as u8;
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            oracle[p] = blk;
        }

        // Brand-new writes on previously ABSENT shared pages (all 12 -> shared becomes 100% full!).
        for (i, &p) in absent_pages.iter().enumerate() {
            let mut blk = [0u8; 4096];
            blk.fill((0xE0 + i) as u8);
            blk[3] = (p & 0xff) as u8;
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            oracle[p] = blk;
        }

        // WRITE_ZEROES on unmapped shared pages -> CUBESTOR_ZERO without local block allocation.
        for &p in &zero_unmapped_shared {
            assert_eq!(
                c.cmd_nodata(NBD_CMD_WRITE_ZEROES, (p * 4096) as u64, 4096, 0),
                0
            );
            oracle[p] = [0u8; 4096];
        }

        // Write locally then multi-block WRITE_ZEROES to punch holes in local blocks.
        for &p in &zero_local_multi {
            assert_eq!(c.pwrite((p * 4096) as u64, &[0x99u8; 4096], 0), 0);
        }
        let first_z = zero_local_multi[0];
        let contiguous = zero_local_multi.windows(2).all(|w| w[1] == w[0] + 1);
        if contiguous {
            assert_eq!(
                c.cmd_nodata(
                    NBD_CMD_WRITE_ZEROES,
                    (first_z * 4096) as u64,
                    (zero_local_multi.len() * 4096) as u32,
                    0,
                ),
                0
            );
        } else {
            for &p in &zero_local_multi {
                assert_eq!(
                    c.cmd_nodata(NBD_CMD_WRITE_ZEROES, (p * 4096) as u64, 4096, 0),
                    0
                );
            }
        }
        for &p in &zero_local_multi {
            oracle[p] = [0u8; 4096];
        }

        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
    }

    // Verify local_map properties before sync:
    {
        let raw = fs::read(env.local.join("child")).unwrap();
        let hdr = image_header(&env.local.join("child"));
        let keep_ent = map_entry(&raw, &hdr, cached_keep as u32);
        assert_ne!(
            keep_ent & CUBESTOR_FROM_SHARED,
            0,
            "cached_keep must retain FROM_SHARED"
        );
        assert_eq!(cubestor_block(keep_ent), 1);
        assert_eq!(map_entry(&raw, &hdr, cached_then_overwrite as u32), 2);
        for &p in &zero_unmapped_shared {
            assert_eq!(map_entry(&raw, &hdr, p as u32), CUBESTOR_ZERO);
        }
    }

    // 5. `check` must be clean before sync.
    let (rc, out, err) = run_cli(&["--config", conf, "check", "--name", "child"]);
    assert_eq!(rc, 0, "check before sync: out={out} err={err}");

    // 6. `sync` child -> shared.
    let (rc, out, err) = run_cli(&["--config", conf, "sync", "--name", "child"]);
    assert_eq!(rc, 0, "sync failed: out={out} err={err}");

    // Overwritten & zeroed existing shared pages MUST keep their exact original `sblk`!
    {
        let raw = fs::read(env.shared.join("child")).unwrap();
        let hdr = image_header(&env.shared.join("child"));
        for &p in overwrite_pages
            .iter()
            .chain(zero_unmapped_shared.iter())
            .chain(zero_local_multi.iter())
            .chain(std::iter::once(&cached_then_overwrite))
            .chain(std::iter::once(&cached_keep))
        {
            assert_eq!(
                map_entry(&raw, &hdr, p as u32),
                shared_before_map[p],
                "shared_map[{p}] must keep original sblk"
            );
        }
        // All 12 previously absent pages now have valid unique sblks in shared.
        for &p in &absent_pages {
            assert!(cubestor_is_block(map_entry(&raw, &hdr, p as u32)));
        }
    }

    // `diff` and `check` must both be clean after sync!
    let (rc, out, err) = run_cli(&["--config", conf, "diff", "--name", "child"]);
    assert_eq!(rc, 0, "diff after sync: out={out} err={err}");
    let (rc, out, err) = run_cli(&["--config", conf, "check", "--name", "child"]);
    assert_eq!(rc, 0, "check after sync: out={out} err={err}");

    // 7. Cold `prepare` into a fresh local dir and verify every single page matches oracle byte-for-byte!
    fs::remove_file(env.local.join("child")).unwrap();
    let (rc, _, err) = run_cli(&["--config", conf, "prepare", "--name", "child"]);
    assert_eq!(rc, 0, "{err}");
    {
        let srv = env.start_server(false, true);
        let mut c = NbdTestClient::connect(&env.listen(), "child", true);
        for (p, expected) in oracle.iter().enumerate() {
            let got = c.pread((p * 4096) as u64, 4096).unwrap();
            assert_eq!(got.as_slice(), expected, "cold read mismatch on page {p}");
        }
        c.disconnect();
        srv.shutdown();
    }
}

#[test]
fn test_local_block_remap_sync_crash_retry_at_every_stage() {
    let crash_points = [
        "sync-after-data",
        "sync-after-alloc",
        "sync-after-map",
        "sync-after-shared-header",
    ];
    for point in crash_points {
        let env = TestEnv::new(&format!("remap-crash-{point}"));
        let local = env.local.to_str().unwrap();
        let shared = env.shared.to_str().unwrap();

        let (rc, _, err) = run_cli(&[
            "create",
            "--size",
            "1M",
            "--dir",
            shared,
            "--local-dir",
            local,
            "--name",
            "vol",
        ]);
        assert_eq!(rc, 0, "{err}");

        // Seed 64 pages in baseline and sync.
        let pages = 256usize;
        let mut oracle = vec![[0u8; 4096]; pages];
        {
            let srv = env.start_server(false, false);
            let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
            for (p, slot) in oracle.iter_mut().enumerate().take(64) {
                let mut blk = [0u8; 4096];
                blk.fill((0x10 + (p & 0x3f)) as u8);
                assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
                *slot = blk;
            }
            assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
            c.disconnect();
            srv.shutdown();
        }
        let (rc, _, err) = run_cli(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "vol",
        ]);
        assert_eq!(rc, 0, "{err}");

        // Re-prepare with --local-block-remap=true.
        fs::remove_file(env.local.join("vol")).unwrap();
        let (rc, _, err) = run_cli(&[
            "prepare",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--local-block-remap=true",
            "--name",
            "vol",
        ]);
        assert_eq!(rc, 0, "{err}");

        // Overwrite 20 existing pages, write 30 brand-new pages, zero 5 existing pages.
        {
            let srv = env.start_server(false, false);
            let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
            for (p, slot) in oracle.iter_mut().enumerate().take(20) {
                let mut blk = [0u8; 4096];
                blk.fill((0xA0 + p) as u8);
                assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
                *slot = blk;
            }
            for (p, slot) in oracle.iter_mut().enumerate().take(130).skip(100) {
                let mut blk = [0u8; 4096];
                blk.fill((0x50 + (p - 100)) as u8);
                assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
                *slot = blk;
            }
            for (p, slot) in oracle.iter_mut().enumerate().take(25).skip(20) {
                assert_eq!(
                    c.cmd_nodata(NBD_CMD_WRITE_ZEROES, (p * 4096) as u64, 4096, 0),
                    0
                );
                *slot = [0u8; 4096];
            }
            assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
            c.disconnect();
            srv.shutdown();
        }

        // First sync crashes at `point` with exit code 99.
        let crashed = Command::new(cli_bin())
            .env("CUBESTOR_CRASH_AT", point)
            .args([
                "sync",
                "--local-dir",
                local,
                "--shared-dir",
                shared,
                "--name",
                "vol",
            ])
            .output()
            .expect("spawn crashed sync");
        assert_eq!(
            crashed.status.code(),
            Some(99),
            "crash point {point} should exit 99: {}",
            String::from_utf8_lossy(&crashed.stderr)
        );

        // Retry sync cleanly without crash injection.
        let (rc, out, err) = run_cli(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "vol",
        ]);
        assert_eq!(rc, 0, "retry after {point} failed: out={out} err={err}");

        // `check` must report ZERO issues (proving zero leaked blocks in shared.alloc!).
        let (rc, out, err) = run_cli(&[
            "check",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "vol",
        ]);
        assert_eq!(rc, 0, "check after {point}: out={out} err={err}");

        // Cold read from shared must match oracle byte-for-byte.
        fs::remove_file(env.local.join("vol")).unwrap();
        let (rc, _, err) = run_cli(&[
            "prepare",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--local-block-remap=true",
            "--name",
            "vol",
        ]);
        assert_eq!(rc, 0, "{err}");
        let srv = env.start_server(false, true);
        let mut c = NbdTestClient::connect(&env.listen(), "vol", true);
        for (p, expected) in oracle.iter().enumerate() {
            let got = c.pread((p * 4096) as u64, 4096).unwrap();
            assert_eq!(got.as_slice(), expected, "crash {point} mismatch page {p}");
        }
        c.disconnect();
        srv.shutdown();
    }
}

#[test]
fn test_local_block_remap_shared_fallback_sync_and_check() {
    use std::os::unix::fs::MetadataExt;

    let env = TestEnv::new("remap-fallback-e2e");
    let shm = PathBuf::from(format!("/dev/shm/cubestor-remap-fb-{}", std::process::id()));
    let _ = fs::remove_dir_all(&shm);
    fs::create_dir_all(&shm).unwrap();
    let local = env.local.to_str().unwrap();
    let shared = shm.to_str().unwrap();
    assert_ne!(
        fs::metadata(local).unwrap().dev(),
        fs::metadata(shared).unwrap().dev(),
        "fallback test needs local and shared on different filesystems"
    );

    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let pages = 256usize;
    let mut oracle = vec![[0u8; 4096]; pages];
    // Seed 32 pages on baseline and sync.
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).expect("open overlay");
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server");
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        for (p, slot) in oracle.iter_mut().enumerate().take(32) {
            let blk = [(0x10 + p) as u8; 4096];
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            *slot = blk;
        }
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("vol"));
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Prepare with local-block-remap.
    fs::remove_file(env.local.join("vol")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Step A: normal local writes on pages 0..10 (overwrite shared) and 100..110 (local-only).
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).expect("open overlay");
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server");
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        for (p, slot) in oracle.iter_mut().enumerate().take(10) {
            let blk = [(0x30 + p) as u8; 4096];
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            *slot = blk;
        }
        for (p, slot) in oracle.iter_mut().enumerate().take(110).skip(100) {
            let blk = [(0x50 + (p - 100)) as u8; 4096];
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            *slot = blk;
        }
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("vol"));
    }

    // Step B: open in forced shared_fallback, overwrite local+shared, local-only, and brand-new pages, plus write_zeroes.
    {
        let backend =
            OverlayBackend::open_with_fallback(&env.local, &shm, false, u64::MAX / 4, 0, true)
                .expect("open fallback");
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start fallback server");
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        for p in [0usize, 1, 100, 101, 200, 201] {
            let blk = [(0x70 + (p & 0x1f)) as u8; 4096];
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            oracle[p] = blk;
        }
        // Unaligned RMW during fallback on a locally-held page (102) and shared-held page (15).
        assert_eq!(c.pwrite(102 * 4096 + 512, &[0xCCu8; 512], 0), 0);
        oracle[102][512..1024].fill(0xCC);
        assert_eq!(c.pwrite(15 * 4096 + 1024, &[0xDDu8; 512], 0), 0);
        oracle[15][1024..1536].fill(0xDD);
        // Zero during fallback on local-only (103) and shared-backed (20).
        assert_eq!(c.cmd_nodata(NBD_CMD_WRITE_ZEROES, 103 * 4096, 4096, 0), 0);
        oracle[103] = [0u8; 4096];
        assert_eq!(c.cmd_nodata(NBD_CMD_WRITE_ZEROES, 20 * 4096, 4096, 0), 0);
        oracle[20] = [0u8; 4096];
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("vol"));
    }

    assert_ne!(
        image_header(&env.local.join("vol")).local_flags & CUBESTOR_L_F_FALLBACK,
        0
    );

    // Step C: exit fallback (low = 0) and write again locally (reusing reclaimed slots).
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).expect("reopen normal");
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server");
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        for p in [0usize, 100, 210] {
            let blk = [(0x90 + (p & 0x0f)) as u8; 4096];
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            oracle[p] = blk;
        }
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("vol"));
    }

    // Step D: `check` clean -> `sync` -> `check` clean -> cold read matches oracle!
    let (rc, out, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "check before sync: out={out} err={err}");

    let (rc, out, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "sync failed: out={out} err={err}");

    let (rc, out, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "check after sync: out={out} err={err}");

    fs::remove_file(env.local.join("vol")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    {
        let backend = OverlayBackend::open(&env.local, &shm, false).expect("open cold");
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: true,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server");
        let mut c = NbdTestClient::connect(&env.listen(), "vol", true);
        for (p, expected) in oracle.iter().enumerate() {
            let got = c.pread((p * 4096) as u64, 4096).unwrap();
            assert_eq!(got.as_slice(), expected, "fallback cold mismatch page {p}");
        }
        c.disconnect();
        srv.shutdown();
    }

    let _ = fs::remove_dir_all(&shm);
}

#[test]
fn test_local_block_remap_multichunk_and_verify() {
    let env = TestEnv::new("remap-multichunk-verify");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // 1 MiB (256 blocks/chunk) with --verify, then resize to 3 chunks (3 MiB).
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--verify",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "mcv",
    ]);
    assert_eq!(rc, 0, "{err}");
    let chunk_bytes = 256u64 * 4096;
    let total_bytes = chunk_bytes * 3;
    let (rc, _, err) = run_cli(&[
        "resize",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "mcv",
        "--size",
        &total_bytes.to_string(),
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(image_header(&env.shared.join("mcv")).chunk_count, 3);

    // Seed baseline data across all 3 chunks and sync.
    {
        let backend = OverlayBackend::open(&env.local, &env.shared, false).expect("open");
        backend.set_verify_policy(cubestor::backend::overlay::VerifyPolicy::Error);
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(4),
                conn_batch: 4,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server");
        let mut c = NbdTestClient::connect(&env.listen(), "mcv", false);
        assert_eq!(c.pwrite(0, &[0x11; 4096], 0), 0);
        assert_eq!(c.pwrite(chunk_bytes, &[0x22; 4096], 0), 0);
        assert_eq!(c.pwrite(chunk_bytes * 2 + 8192, &[0x33; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "mcv",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Prepare with local-block-remap, then overwrite + new write + zero across all 3 chunks.
    fs::remove_file(env.local.join("mcv")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "mcv",
    ]);
    assert_eq!(rc, 0, "{err}");

    {
        let backend = OverlayBackend::open(&env.local, &env.shared, false).expect("open");
        backend.set_verify_policy(cubestor::backend::overlay::VerifyPolicy::Error);
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(4),
                conn_batch: 4,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server");
        let mut c = NbdTestClient::connect(&env.listen(), "mcv", false);
        // Chunk 0: overwrite page 0, new write page 5.
        assert_eq!(c.pwrite(0, &[0xA1; 4096], 0), 0);
        assert_eq!(c.pwrite(5 * 4096, &[0xA5; 4096], 0), 0);
        // Chunk 1: zero existing page 0, new write page 10.
        assert_eq!(c.cmd_nodata(NBD_CMD_WRITE_ZEROES, chunk_bytes, 4096, 0), 0);
        assert_eq!(c.pwrite(chunk_bytes + 10 * 4096, &[0xB2; 4096], 0), 0);
        // Chunk 2: overwrite page 2, new write page 0.
        assert_eq!(c.pwrite(chunk_bytes * 2 + 8192, &[0xC3; 4096], 0), 0);
        assert_eq!(c.pwrite(chunk_bytes * 2, &[0xC0; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
    }

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "mcv",
    ]);
    assert_eq!(rc, 0, "{err}");

    let (rc, out, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "mcv",
    ]);
    assert_eq!(rc, 0, "check multichunk: out={out} err={err}");

    // Cold prepare and verify every chunk under VerifyPolicy::Error (proves CRCs match!).
    fs::remove_file(env.local.join("mcv")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "mcv",
    ]);
    assert_eq!(rc, 0, "{err}");

    {
        let backend = OverlayBackend::open(&env.local, &env.shared, false).expect("open cold");
        backend.set_verify_policy(cubestor::backend::overlay::VerifyPolicy::Error);
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(4),
                conn_batch: 4,
                readonly: true,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server");
        let mut c = NbdTestClient::connect(&env.listen(), "mcv", true);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0xA1; 4096]);
        assert_eq!(c.pread(5 * 4096, 4096).unwrap(), vec![0xA5; 4096]);
        assert_eq!(c.pread(chunk_bytes, 4096).unwrap(), vec![0u8; 4096]);
        assert_eq!(
            c.pread(chunk_bytes + 10 * 4096, 4096).unwrap(),
            vec![0xB2; 4096]
        );
        assert_eq!(
            c.pread(chunk_bytes * 2 + 8192, 4096).unwrap(),
            vec![0xC3; 4096]
        );
        assert_eq!(c.pread(chunk_bytes * 2, 4096).unwrap(), vec![0xC0; 4096]);
        c.disconnect();
        srv.shutdown();
    }
}

#[test]
fn test_local_block_remap_randomized_matrix_clone_export_diff_and_reclaim() {
    let env = TestEnv::new("remap-rand-matrix");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // Deterministic LCG PRNG for reproducible stress testing.
    struct Rng(u64);
    impl Rng {
        fn next(&mut self) -> u64 {
            self.0 = self
                .0
                .wrapping_mul(6364136223846793005)
                .wrapping_add(1442695040888963407);
            self.0
        }
        fn usize(&mut self, bound: usize) -> usize {
            (self.next() >> 16) as usize % bound
        }
    }
    let mut rng = Rng(0xC0BE_5704_CAFE_BABEu64);

    let pages = 512usize; // 2 MiB volume
    let vol_bytes = pages * 4096;
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        &vol_bytes.to_string(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "v0",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Seed v0 with 90% scattered pages and sync to shared.
    let mut oracle_v0 = vec![0u8; vol_bytes];
    {
        let srv = env.start_server(false, false);
        let mut c = NbdTestClient::connect(&env.listen(), "v0", false);
        for step in 0..460usize {
            let p = (step * 197 + 13) % pages;
            let val = ((step.wrapping_mul(31) ^ p) & 0xff) as u8;
            let buf = vec![val; 4096];
            assert_eq!(c.pwrite((p * 4096) as u64, &buf, 0), 0);
            oracle_v0[p * 4096..(p + 1) * 4096].copy_from_slice(&buf);
        }
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "v0",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Remove local v0 -> clone shared-only v0 -> v1 -> prepare v1 with local-block-remap=true.
    fs::remove_file(env.local.join("v0")).unwrap();
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--src",
        "v0",
        "--dst",
        "v1",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(!env.local.join("v1").exists());
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "v1",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(image_header(&env.local.join("v1")).block_remap());

    // Hammer v1 with 300 mixed ops: random reads (cache_shared=all), aligned writes,
    // multi-page writes, unaligned RMW writes, WRITE_ZEROES (punch & NO_HOLE).
    let mut oracle_v1 = oracle_v0.clone();
    {
        let backend = OverlayBackend::open_with_fallback(&env.local, &env.shared, true, 0, 0, true)
            .expect("open overlay");
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(4),
                conn_batch: 4,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server");
        let mut c = NbdTestClient::connect(&env.listen(), "v1", false);
        for op in 0..300usize {
            match rng.usize(5) {
                0 => {
                    // Random read (1..=4 pages) triggering shared-cache copy-up.
                    let start = rng.usize(pages);
                    let cnt = (rng.usize(4) + 1).min(pages - start);
                    let off = (start * 4096) as u64;
                    let got = c.pread(off, (cnt * 4096) as u32).unwrap();
                    assert_eq!(
                        got.as_slice(),
                        &oracle_v1[start * 4096..(start + cnt) * 4096]
                    );
                }
                1 => {
                    // Single 4 KiB random overwrite or new write.
                    let p = rng.usize(pages);
                    let mut buf = vec![((op * 17 + p) & 0xff) as u8; 4096];
                    buf[0] = (op & 0xff) as u8;
                    assert_eq!(c.pwrite((p * 4096) as u64, &buf, 0), 0);
                    oracle_v1[p * 4096..(p + 1) * 4096].copy_from_slice(&buf);
                }
                2 => {
                    // Multi-page write (2..=6 pages).
                    let start = rng.usize(pages - 1);
                    let cnt = (rng.usize(5) + 2).min(pages - start);
                    let buf = vec![((op + 0x41) & 0xff) as u8; cnt * 4096];
                    assert_eq!(c.pwrite((start * 4096) as u64, &buf, 0), 0);
                    oracle_v1[start * 4096..(start + cnt) * 4096].copy_from_slice(&buf);
                }
                3 => {
                    // Unaligned RMW write spanning 1 or 2 pages.
                    let off = rng.usize(vol_bytes - 6000);
                    let len = 512 + rng.usize(5000);
                    let buf = vec![((op + 0x91) & 0xff) as u8; len];
                    assert_eq!(c.pwrite(off as u64, &buf, 0), 0);
                    oracle_v1[off..off + len].copy_from_slice(&buf);
                }
                _ => {
                    // WRITE_ZEROES (1..=4 pages, half with NO_HOLE).
                    let start = rng.usize(pages);
                    let cnt = (rng.usize(4) + 1).min(pages - start);
                    let flags = if op % 2 == 0 { NBD_CMD_FLAG_NO_HOLE } else { 0 };
                    assert_eq!(
                        c.cmd_nodata(
                            NBD_CMD_WRITE_ZEROES,
                            (start * 4096) as u64,
                            (cnt * 4096) as u32,
                            flags,
                        ),
                        0
                    );
                    oracle_v1[start * 4096..(start + cnt) * 4096].fill(0);
                }
            }
        }
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
    }

    // Clone unsynced v1 -> v1_unsynced (must inherit block_remap and drop DELTA), then sync v1!
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--follow",
        "true",
        "--src",
        "v1",
        "--dst",
        "v1_unsynced",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(image_header(&env.local.join("v1_unsynced")).block_remap());
    assert_eq!(
        image_header(&env.local.join("v1_unsynced")).local_flags & CUBESTOR_L_F_DELTA,
        0
    );

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "v1",
    ]);
    assert_eq!(rc, 0, "sync v1: {err}");

    // Clone synced v1 -> v2 (must inherit block_remap AND set DELTA), mutate 40 pages on v2, sync v2.
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--follow",
        "true",
        "--src",
        "v1",
        "--dst",
        "v2",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(image_header(&env.local.join("v2")).block_remap());
    assert_ne!(
        image_header(&env.local.join("v2")).local_flags & CUBESTOR_L_F_DELTA,
        0
    );

    let mut oracle_v2 = oracle_v1.clone();
    {
        let srv = env.start_server(true, false);
        let mut c = NbdTestClient::connect(&env.listen(), "v2", false);
        for step in 0..40usize {
            let p = rng.usize(pages);
            let buf = vec![((0xD0 + step) & 0xff) as u8; 4096];
            assert_eq!(c.pwrite((p * 4096) as u64, &buf, 0), 0);
            oracle_v2[p * 4096..(p + 1) * 4096].copy_from_slice(&buf);
        }
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
    }

    // Export v2 raw BEFORE sync (tests follow + remap export path) and verify byte-exact oracle!
    let raw_export = env.root.join("v2.raw");
    let (rc, _, err) = run_cli(&[
        "export",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "v2",
        "--format",
        "raw",
        raw_export.to_str().unwrap(),
    ]);
    assert_eq!(rc, 0, "export v2: {err}");
    assert_eq!(fs::read(&raw_export).unwrap(), oracle_v2);

    // Sync v2 and v1_unsynced, check all volumes, and verify cold shared images match oracles.
    for (name, oracle) in [("v2", &oracle_v2), ("v1_unsynced", &oracle_v1)] {
        let (rc, _, err) = run_cli(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            name,
        ]);
        assert_eq!(rc, 0, "sync {name}: {err}");
        let (rc, out, err) = run_cli(&[
            "check",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            name,
        ]);
        assert_eq!(rc, 0, "check {name}: out={out} err={err}");
        let (rc, out, err) = run_cli(&[
            "diff",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            name,
        ]);
        assert_eq!(rc, 0, "diff {name}: out={out} err={err}");

        fs::remove_file(env.local.join(name)).unwrap();
        let (rc, _, err) = run_cli(&[
            "prepare",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--local-block-remap=true",
            "--name",
            name,
        ]);
        assert_eq!(rc, 0, "cold prepare {name}: {err}");
        let srv = env.start_server(false, true);
        let mut c = NbdTestClient::connect(&env.listen(), name, true);
        let got = c.pread(0, vol_bytes as u32).unwrap();
        assert_eq!(&got, oracle, "cold read {name} mismatch");
        c.disconnect();
        srv.shutdown();
    }
}

#[test]
fn test_local_block_remap_abnormal_incompat_headers_and_cli_rejection() {
    use cubestor::backend::overlay::format::{store_u64, CUBESTOR_LOCAL_OFF_INCOMPAT};

    let env = TestEnv::new("remap-abnormal-headers");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // 1. Create baseline volume, write data, sync.
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    {
        let srv = env.start_server(false, false);
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        assert_eq!(c.pwrite(0, &[0x42u8; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    // 2. Interrupted prepare (`prepare-before-header`) followed by retry with --local-block-remap=true.
    fs::remove_file(env.local.join("vol")).unwrap();
    let crashed = Command::new(cli_bin())
        .env("CUBESTOR_CRASH_AT", "prepare-before-header")
        .args([
            "prepare",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--local-block-remap=false",
            "--name",
            "vol",
        ])
        .output()
        .expect("spawn prepare crash");
    assert_eq!(crashed.status.code(), Some(99));
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "retry prepare after crash failed: {err}");
    assert!(image_header(&env.local.join("vol")).block_remap());

    // 3. Repeated prepare in BOTH directions preserves existing valid local header feature bit.
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=false",
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(image_header(&env.local.join("vol")).block_remap());

    fs::remove_file(env.local.join("vol")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=false",
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(!image_header(&env.local.join("vol")).block_remap());
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(
        !image_header(&env.local.join("vol")).block_remap(),
        "repeated prepare must preserve existing non-remap image"
    );

    // Re-prepare cleanly as remap for live-sync & post-sync rejection checks.
    fs::remove_file(env.local.join("vol")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    // 4. Local backend must reject opening a block-remap image and reject the config key.
    {
        let lb = cubestor::backend::local::LocalBackend::open(&env.local, false).unwrap();
        let err = cubestor::core::Backend::open(&lb, "vol", false)
            .err()
            .expect("local backend must refuse block-remap volume");
        assert!(err.message.contains("local-block-remap"), "{err}");
    }
    let bad_conf = env.root.join("bad_local.conf");
    fs::write(
        &bad_conf,
        format!("[backend]\ntype = local\ndir = {local}\nlocal-block-remap = true\n"),
    )
    .unwrap();
    let (rc, _, err) = run_cli(&["--config", bad_conf.to_str().unwrap(), "list"]);
    assert_ne!(rc, 0);
    assert!(err.contains("local-block-remap"), "{err}");

    // 5. Live sync on an open remap session: post-sync writes & write_zeroes must fail (EROFS),
    //    reads keep working, and second sync fails with `already synced`.
    {
        let srv = env.start_server(false, false);
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        assert_eq!(c.pwrite(0, &[0x77u8; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);

        let (rc, _, err) = run_cli(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "vol",
        ]);
        assert_eq!(rc, 0, "live sync failed: {err}");

        assert_ne!(
            c.pwrite(0, &[0x88u8; 4096], 0),
            0,
            "write after live sync must fail"
        );
        assert_ne!(
            c.cmd_nodata(NBD_CMD_WRITE_ZEROES, 0, 4096, 0),
            0,
            "write_zeroes after live sync must fail"
        );
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0x77u8; 4096]);
        c.disconnect();
        srv.shutdown();
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("already synced"), "{err}");

    // 6. Unknown `local_incompat_features` bit (1 << 42) must be rejected by open, info, sync,
    //    clone, and `check --fix` (fatal exit code 2, on-disk header untouched!).
    let local_path = env.local.join("vol");
    let info = image_header(&local_path);
    {
        let mut bytes = fs::read(&local_path).unwrap();
        let off = info.local_header_begin as usize + CUBESTOR_LOCAL_OFF_INCOMPAT;
        store_u64(
            &mut bytes[off..off + 8],
            CUBESTOR_L_INCOMPAT_BLOCK_REMAP | (1u64 << 42),
        );
        fs::write(&local_path, &bytes).unwrap();
    }
    let snapshot_before = fs::read(&local_path).unwrap();

    // Backend open rejects unknown bit.
    {
        let ob = OverlayBackend::open(&env.local, &env.shared, false).unwrap();
        assert!(cubestor::core::Backend::open(&ob, "vol", true).is_err());
    }
    // `info`, `sync`, `clone` all reject unknown bit.
    let (rc, _, err) = run_cli(&["info", "--dir", local, "--name", "vol"]);
    assert_ne!(rc, 0, "info should reject unknown local_incompat_features");
    assert!(err.contains("incompatible feature"), "{err}");

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_ne!(rc, 0, "sync should reject unknown local_incompat_features");
    assert!(err.contains("incompatible feature"), "{err}");

    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--src",
        "vol",
        "--dst",
        "vol_clone",
    ]);
    assert_ne!(rc, 0, "clone should reject unknown local_incompat_features");
    assert!(err.contains("incompatible feature"), "{err}");

    // `check --fix` MUST report fatal (exit 2) and MUST NOT overwrite/rebuild the file!
    let (rc, out, err) = run_cli(&[
        "check",
        "--fix",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(
        rc, 2,
        "check --fix must exit 2 (fatal): out={out} err={err}"
    );
    assert!(out.contains("unrecoverable"), "{out}");
    assert_eq!(
        fs::read(&local_path).unwrap(),
        snapshot_before,
        "check --fix must not modify image with unknown local_incompat_features"
    );
}

#[test]
fn test_local_block_remap_corrupt_maps_and_check_fix_all_damages() {
    use cubestor::backend::overlay::format::{
        alloc_set, store_u32, CUBESTOR_LOCAL_OFF_ALLOC_LOADED,
    };

    let env = TestEnv::new("remap-corrupt-check");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // 2-chunk volume (2 MiB, 256 blocks/chunk) to exercise multi-chunk repair too.
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    let chunk_bytes = 256u64 * 4096;
    let total_bytes = chunk_bytes * 2;
    let (rc, _, err) = run_cli(&[
        "resize",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
        "--size",
        &total_bytes.to_string(),
    ]);
    assert_eq!(rc, 0, "{err}");

    // Seed baseline pages in both chunks (pages 0..10 in chunk 0, page 256 in chunk 1) and sync.
    {
        let srv = env.start_server(false, false);
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        for p in 0..10u64 {
            assert_eq!(c.pwrite(p * 4096, &[(0x10 + p) as u8; 4096], 0), 0);
        }
        assert_eq!(c.pwrite(chunk_bytes, &[0x21u8; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Re-prepare with local-block-remap=true, write dirty pages in both chunks.
    fs::remove_file(env.local.join("vol")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    {
        let srv = env.start_server(false, false);
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        assert_eq!(c.pwrite(0, &[0xAAu8; 4096], 0), 0);
        assert_eq!(c.pwrite(4096, &[0xBBu8; 4096], 0), 0);
        assert_eq!(c.pwrite(chunk_bytes + 4096, &[0xCCu8; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
    }

    let local_path = env.local.join("vol");
    let shared_path = env.shared.join("vol");
    let clean_local = fs::read(&local_path).unwrap();
    let clean_shared = fs::read(&shared_path).unwrap();
    let hdr = image_header(&local_path);
    let c0_meta = chunk_meta_begin(
        hdr.chunk_meta_offset,
        hdr.chunk_meta_bytes,
        hdr.chunk_blocks,
        hdr.block_size,
        0,
    ) as usize;
    let c1_meta = chunk_meta_begin(
        hdr.chunk_meta_offset,
        hdr.chunk_meta_bytes,
        hdr.chunk_blocks,
        hdr.block_size,
        1,
    ) as usize;

    // Part A: `sync` must reject corrupt out-of-range lblk, out-of-range sblk, and duplicate sblk!
    {
        // A1: out-of-range lblk in local_map on a dirty page (page 0 has delta bit set)
        let mut bad = clean_local.clone();
        store_u32(&mut bad[c0_meta..], hdr.block_count + 5);
        fs::write(&local_path, &bad).unwrap();
        let (rc, _, err) = run_cli(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "vol",
        ]);
        assert_ne!(rc, 0, "sync must fail on out-of-range lblk");
        assert!(err.contains("out of range"), "{err}");
        fs::write(&local_path, &clean_local).unwrap();

        // A2: out-of-range sblk in shared_map
        let mut bad_s = clean_shared.clone();
        store_u32(&mut bad_s[c0_meta..], hdr.block_count + 9);
        fs::write(&shared_path, &bad_s).unwrap();
        let (rc, _, err) = run_cli(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "vol",
        ]);
        assert_ne!(rc, 0, "sync must fail on out-of-range sblk");
        assert!(err.contains("out of range"), "{err}");

        // A3: duplicate target sblk across two dirty pages in shared_map
        let mut dup_s = clean_shared.clone();
        store_u32(&mut dup_s[c0_meta..], 1);
        store_u32(&mut dup_s[c0_meta + 4..], 1);
        fs::write(&shared_path, &dup_s).unwrap();
        let (rc, _, err) = run_cli(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "vol",
        ]);
        assert_ne!(rc, 0, "sync must fail on duplicate target sblk");
        assert!(err.contains("duplicate target block"), "{err}");
        fs::write(&shared_path, &clean_shared).unwrap();
    }

    // Part B: Inject 5 simultaneous damages into remap local image and verify `check --fix`:
    //   1) duplicate lblk (page 0 and page 1 both point to lblk 1)
    //   2) stale FROM_SHARED on page 20 (shared_map[20] == ABSENT) pointing to lblk 3
    //   3) out-of-range lblk on page 21
    //   4) wiped local alloc_loaded_pages = 0 + missing bits + orphan bit 8 (which IS set in shared.alloc!)
    //   5) truncated file length (by 4096 bytes)
    {
        let mut bad = clean_local.clone();
        // Write recognizable data into lblk 3 for page 20.
        let c0_data = chunk_data_begin(
            hdr.chunk_meta_offset,
            hdr.chunk_meta_bytes,
            hdr.chunk_blocks,
            hdr.block_size,
            0,
        ) as usize;
        bad[c0_data + 2 * 4096..c0_data + 3 * 4096].fill(0x5E);
        store_u32(&mut bad[c0_meta + 4..], 1); // duplicate lblk 1 on page 1
        store_u32(&mut bad[c0_meta + 20 * 4..], 3 | CUBESTOR_FROM_SHARED); // stale cached
        store_u32(&mut bad[c0_meta + 21 * 4..], hdr.block_count + 1); // out of range
                                                                      // Clear chunk 0 alloc bitmap and inject orphan bit 8 (shared.alloc has 1..=10 set!).
        let c0_alloc =
            chunk_alloc_bitmap_begin(c0_meta as u64, hdr.chunk_blocks, hdr.block_size) as usize;
        let blen = cubestor::backend::overlay::format::bitmap_bytes(hdr.nentries) as usize;
        bad[c0_alloc..c0_alloc + blen].fill(0);
        alloc_set(&mut bad[c0_alloc..c0_alloc + blen], 8);
        // Clear chunk 1 alloc bitmap too and reset alloc_loaded_pages to 0.
        let c1_alloc =
            chunk_alloc_bitmap_begin(c1_meta as u64, hdr.chunk_blocks, hdr.block_size) as usize;
        bad[c1_alloc..c1_alloc + blen].fill(0);
        store_u32(
            &mut bad[hdr.local_header_begin as usize + CUBESTOR_LOCAL_OFF_ALLOC_LOADED..],
            0,
        );
        // Truncate tail by 4096 bytes.
        bad.truncate(bad.len() - 4096);
        fs::write(&local_path, &bad).unwrap();
    }

    // Dry-run check must report status 1 (dirty, repairable).
    let (rc, out, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 1, "dry check should report dirty: out={out} err={err}");

    // `check --fix` must repair everything cleanly (status 0) and preserve block_remap!
    let (rc, out, err) = run_cli(&[
        "check",
        "--fix",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "check --fix failed: out={out} err={err}");
    let repaired_hdr = image_header(&local_path);
    assert!(repaired_hdr.block_remap());
    assert!(repaired_hdr.alloc_loaded_pages >= 2);

    // Verify orphan bit 8 (present in shared.alloc!) was cleared in local.alloc,
    // stale FROM_SHARED on page 20 was cleared to plain lblk 3, and page 0 & 1 have distinct lblks.
    {
        let raw = fs::read(&local_path).unwrap();
        let p0 = map_entry(&raw, &repaired_hdr, 0);
        let p1 = map_entry(&raw, &repaired_hdr, 1);
        let p20 = map_entry(&raw, &repaired_hdr, 20);
        let p21 = map_entry(&raw, &repaired_hdr, 21);
        assert_eq!(p0, 1);
        assert!(cubestor_is_block(p1) && cubestor_block(p1) != 1);
        assert_eq!(p20, 3);
        assert_eq!(p21, CUBESTOR_ABSENT);

        let c0_alloc =
            chunk_alloc_bitmap_begin(c0_meta as u64, hdr.chunk_blocks, hdr.block_size) as usize;
        let blen = cubestor::backend::overlay::format::bitmap_bytes(hdr.nentries) as usize;
        let lalloc = &raw[c0_alloc..c0_alloc + blen];
        assert!(
            !cubestor::backend::overlay::format::alloc_test(lalloc, 8),
            "orphan bit 8 must be cleared even though shared.alloc has bit 8 set"
        );
    }

    // Post-fix sync + cold read must succeed cleanly!
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "sync after check --fix failed: {err}");

    fs::remove_file(&local_path).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    {
        let srv = env.start_server(false, true);
        let mut c = NbdTestClient::connect(&env.listen(), "vol", true);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0xAAu8; 4096]);
        assert_eq!(c.pread(4096, 4096).unwrap(), vec![0xAAu8; 4096]); // duplicated from lblk 1
        assert_eq!(c.pread(20 * 4096, 4096).unwrap(), vec![0x5Eu8; 4096]);
        assert_eq!(
            c.pread(chunk_bytes + 4096, 4096).unwrap(),
            vec![0xCCu8; 4096]
        );
        c.disconnect();
        srv.shutdown();
    }
}

#[test]
fn test_local_block_remap_fallback_crash_recovery_multi_cycle_verify_and_reclaim() {
    use std::os::unix::fs::MetadataExt;

    let env = TestEnv::new("remap-fb-cycles-reclaim");
    let shm = PathBuf::from(format!(
        "/dev/shm/cubestor-remap-fb-cyc-{}",
        std::process::id()
    ));
    let _ = fs::remove_dir_all(&shm);
    fs::create_dir_all(&shm).unwrap();
    let local = env.local.to_str().unwrap();
    let shared = shm.to_str().unwrap();
    assert_ne!(
        fs::metadata(local).unwrap().dev(),
        fs::metadata(shared).unwrap().dev(),
        "fallback test needs local and shared on different filesystems"
    );

    // 1 MiB (256 pages) volume with `--verify` enabled!
    let pages = 256usize;
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--verify",
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    let mut oracle = vec![[0u8; 4096]; pages];
    // Seed 64 pages in baseline and sync.
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).expect("open");
        backend.set_verify_policy(cubestor::backend::overlay::VerifyPolicy::Error);
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server");
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        for (p, slot) in oracle.iter_mut().enumerate().take(64) {
            let blk = [(0x10 + (p & 0x3f)) as u8; 4096];
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            *slot = blk;
        }
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("vol"));
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    fs::remove_file(env.local.join("vol")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Fill 100% of local pages (all 256 pages) first.
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).expect("open");
        backend.set_verify_policy(cubestor::backend::overlay::VerifyPolicy::Error);
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server");
        let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
        for (p, slot) in oracle.iter_mut().enumerate() {
            let blk = [((p ^ 0x33) & 0xff) as u8; 4096];
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            *slot = blk;
        }
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("vol"));
    }

    // Run 5 consecutive fallback-enter -> crash/reopen-in-fallback -> exit-fallback -> local-refill cycles!
    for cycle in 0..5usize {
        let base_p = (cycle * 16) % (pages - 16);
        // Enter fallback (forced low = u64::MAX / 4), write shared-backed + local-only + NO_HOLE & punch zeroes.
        {
            let backend =
                OverlayBackend::open_with_fallback(&env.local, &shm, false, u64::MAX / 4, 0, true)
                    .expect("open fallback");
            backend.set_verify_policy(cubestor::backend::overlay::VerifyPolicy::Error);
            let srv = NbdServer::start(
                NbdConfig {
                    listen: env.listen().parse().unwrap(),
                    threads: Some(2),
                    conn_batch: 1,
                    readonly: false,
                    max_io_size: None,
                },
                Arc::new(backend),
            )
            .expect("start fallback");
            let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
            for offset_p in 0..8usize {
                let p = base_p + offset_p;
                let blk = [((0x60 + cycle * 10 + offset_p) & 0xff) as u8; 4096];
                assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
                oracle[p] = blk;
            }
            // Punch zero & NO_HOLE zero during fallback.
            assert_eq!(
                c.cmd_nodata(NBD_CMD_WRITE_ZEROES, ((base_p + 8) * 4096) as u64, 4096, 0),
                0
            );
            oracle[base_p + 8] = [0u8; 4096];
            assert_eq!(
                c.cmd_nodata(
                    NBD_CMD_WRITE_ZEROES,
                    ((base_p + 9) * 4096) as u64,
                    4096,
                    NBD_CMD_FLAG_NO_HOLE,
                ),
                0
            );
            oracle[base_p + 9] = [0u8; 4096];
            assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
            c.disconnect();
            srv.shutdown();
            wait_local_released(&env.local.join("vol"));
        }

        // Reopen STILL in fallback (simulating crash-restart while disk space remains low):
        // must preserve local alloc_loaded > 0 and continue writing to shared cleanly.
        assert_ne!(
            image_header(&env.local.join("vol")).local_flags & CUBESTOR_L_F_FALLBACK,
            0
        );
        assert!(image_header(&env.local.join("vol")).alloc_loaded_pages >= 1);
        {
            let backend =
                OverlayBackend::open_with_fallback(&env.local, &shm, false, u64::MAX / 4, 0, true)
                    .expect("reopen fallback");
            backend.set_verify_policy(cubestor::backend::overlay::VerifyPolicy::Error);
            let srv = NbdServer::start(
                NbdConfig {
                    listen: env.listen().parse().unwrap(),
                    threads: Some(2),
                    conn_batch: 1,
                    readonly: false,
                    max_io_size: None,
                },
                Arc::new(backend),
            )
            .expect("restart fallback");
            let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
            let p = base_p + 10;
            let blk = [((0xA0 + cycle) & 0xff) as u8; 4096];
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            oracle[p] = blk;
            assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
            c.disconnect();
            srv.shutdown();
            wait_local_released(&env.local.join("vol"));
        }

        // Reclaim L2 MUST skip while FALLBACK is set!
        let (rc, _, err) = run_cli(&[
            "reclaim",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--level",
            "2",
            "--reclaim-low",
            "999999999",
            "--reclaim-high",
            "1999999999",
        ]);
        assert_eq!(rc, 0, "reclaim while fallback failed: {err}");
        assert!(
            env.local.join("vol").exists(),
            "reclaim L2 must never delete a FALLBACK remap volume"
        );

        // Exit fallback (low = 0) and rewrite all 11 moved pages locally -> zero ENOSPC!
        {
            let backend = OverlayBackend::open(&env.local, &shm, false).expect("exit fallback");
            backend.set_verify_policy(cubestor::backend::overlay::VerifyPolicy::Error);
            let srv = NbdServer::start(
                NbdConfig {
                    listen: env.listen().parse().unwrap(),
                    threads: Some(2),
                    conn_batch: 1,
                    readonly: false,
                    max_io_size: None,
                },
                Arc::new(backend),
            )
            .expect("start normal");
            let mut c = NbdTestClient::connect(&env.listen(), "vol", false);
            for offset_p in 0..11usize {
                let p = base_p + offset_p;
                let blk = [((0xC0 + cycle * 7 + offset_p) & 0xff) as u8; 4096];
                assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
                oracle[p] = blk;
            }
            assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
            c.disconnect();
            srv.shutdown();
            wait_local_released(&env.local.join("vol"));
        }
    }

    // Reclaim L2 MUST still skip while UNSYNCED.
    let (rc, _, err) = run_cli(&[
        "reclaim",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--level",
        "2",
        "--reclaim-low",
        "999999999",
        "--reclaim-high",
        "1999999999",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(env.local.join("vol").exists());

    // `check` clean -> `sync` -> `check` clean -> reclaim L2 deletes synced remap local!
    let (rc, out, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "check before sync: out={out} err={err}");

    let (rc, out, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "sync failed: out={out} err={err}");

    let (rc, out, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "check after sync: out={out} err={err}");

    let (rc, out, err) = run_cli(&[
        "reclaim",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--level",
        "2",
        "--reclaim-low",
        "999999999",
        "--reclaim-high",
        "1999999999",
    ]);
    assert_eq!(rc, 0, "reclaim after sync: out={out} err={err}");
    assert!(
        !env.local.join("vol").exists(),
        "reclaim L2 should reclaim synced remap local file: {out}"
    );

    // Re-prepare and verify every page under VerifyPolicy::Error!
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).expect("open cold");
        backend.set_verify_policy(cubestor::backend::overlay::VerifyPolicy::Error);
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: true,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start cold");
        let mut c = NbdTestClient::connect(&env.listen(), "vol", true);
        for (p, expected) in oracle.iter().enumerate() {
            let got = c.pread((p * 4096) as u64, 4096).unwrap();
            assert_eq!(got.as_slice(), expected, "mismatch page {p}");
        }
        c.disconnect();
        srv.shutdown();
    }

    let _ = fs::remove_dir_all(&shm);
}

#[test]
fn test_local_block_remap_concurrent_clients_follow_chain_and_resize() {
    let env = TestEnv::new("remap-conc-follow-resize");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // 4 MiB (1024 pages) baseline with 100% scattered pages.
    let pages = 1024usize;
    let vol_bytes = pages * 4096;
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        &vol_bytes.to_string(),
        "--dir",
        shared,
        "--local-dir",
        local,
        "--name",
        "gp",
    ]);
    assert_eq!(rc, 0, "{err}");

    let mut oracle = vec![[0u8; 4096]; pages];
    {
        let srv = env.start_server(false, false);
        let mut c = NbdTestClient::connect(&env.listen(), "gp", false);
        for step in 0..pages {
            let p = (step * 331 + 7) % pages;
            let blk = [(p & 0xff) as u8; 4096];
            assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
            oracle[p] = blk;
        }
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "gp",
    ]);
    assert_eq!(rc, 0, "{err}");

    // Re-prepare `gp` with local-block-remap=true, hammer concurrently with 4 NBD clients.
    fs::remove_file(env.local.join("gp")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "gp",
    ]);
    assert_eq!(rc, 0, "{err}");

    {
        let backend = OverlayBackend::open_with_fallback(&env.local, &env.shared, true, 0, 0, true)
            .expect("open overlay");
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(8),
                conn_batch: 4,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start server");
        let listen = env.listen();
        let stripes: Vec<Vec<(usize, [u8; 4096])>> = thread::scope(|scope| {
            let mut handles = Vec::new();
            for worker in 0..4usize {
                let listen = listen.clone();
                handles.push(scope.spawn(move || {
                    let mut c = NbdTestClient::connect(&listen, "gp", false);
                    let mut updates = Vec::new();
                    let start = worker * 256;
                    // Read 64 pages (triggers concurrent shared-cache copy-ups).
                    for i in 0..64usize {
                        let p = start + i * 4;
                        let got = c.pread((p * 4096) as u64, 4096).unwrap();
                        assert_eq!(got, vec![(p & 0xff) as u8; 4096]);
                    }
                    // Overwrite 128 pages + 16 WRITE_ZEROES + 16 unaligned RMW writes.
                    for i in 0..128usize {
                        let p = start + i * 2;
                        let blk = [((0x40 + worker * 32 + (i & 0x1f)) & 0xff) as u8; 4096];
                        assert_eq!(c.pwrite((p * 4096) as u64, &blk, 0), 0);
                        updates.push((p, blk));
                    }
                    for i in 0..16usize {
                        let p = start + 1 + i * 4;
                        assert_eq!(
                            c.cmd_nodata(NBD_CMD_WRITE_ZEROES, (p * 4096) as u64, 4096, 0),
                            0
                        );
                        updates.push((p, [0u8; 4096]));
                    }
                    for i in 0..16usize {
                        let p = start + 3 + i * 4;
                        let mut blk = [(p & 0xff) as u8; 4096];
                        blk[1000..1500].fill((0xE0 + worker) as u8);
                        assert_eq!(
                            c.pwrite((p * 4096 + 1000) as u64, &[(0xE0 + worker) as u8; 500], 0),
                            0
                        );
                        updates.push((p, blk));
                    }
                    assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
                    c.disconnect();
                    updates
                }));
            }
            handles.into_iter().map(|h| h.join().unwrap()).collect()
        });
        for updates in stripes {
            for (p, blk) in updates {
                oracle[p] = blk;
            }
        }
        srv.shutdown();
    }

    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "gp",
    ]);
    assert_eq!(rc, 0, "sync gp: {err}");

    // Build 3-level follow chain: gp -> p -> c (all inherit block-remap), then delete `p` online while `c` reads!
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--follow",
        "true",
        "--src",
        "gp",
        "--dst",
        "p",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(image_header(&env.local.join("p")).block_remap());
    {
        let srv = env.start_server(true, false);
        let mut c = NbdTestClient::connect(&env.listen(), "p", false);
        assert_eq!(c.pwrite(0, &[0xF1u8; 4096], 0), 0);
        oracle[0] = [0xF1u8; 4096];
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "p",
    ]);
    assert_eq!(rc, 0, "{err}");

    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--follow",
        "true",
        "--src",
        "p",
        "--dst",
        "c",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert!(image_header(&env.local.join("c")).block_remap());

    // Open `c`, read across >4096 follow reads while unlinking parent `p` online!
    {
        let srv = env.start_server(true, false);
        let mut client = NbdTestClient::connect(&env.listen(), "c", false);
        assert_eq!(client.pread(0, 4096).unwrap(), oracle[0]);
        // Delete parent `p` while `c` is live.
        let (rc, _, err) = run_cli(&[
            "delete",
            "--local-dir",
            local,
            "--dir",
            shared,
            "--name",
            "p",
        ]);
        assert_eq!(rc, 0, "online delete parent p: {err}");
        // Read all 1024 pages x 5 rounds (>5000 reads triggers periodic st_nlink check & parent detach).
        for _round in 0..5 {
            for (pg, expected) in oracle.iter().enumerate() {
                let got = client.pread((pg * 4096) as u64, 4096).unwrap();
                assert_eq!(got.as_slice(), expected, "follow-detach mismatch page {pg}");
            }
        }
        client.disconnect();
        srv.shutdown();
    }

    // Grow remap volume `c` from 4 MiB (1 chunk) to 8 MiB (2 chunks), write into chunk 1, sync, check!
    let grown_bytes = (vol_bytes * 2) as u64;
    let (rc, _, err) = run_cli(&[
        "resize",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "c",
        "--size",
        &grown_bytes.to_string(),
    ]);
    assert_eq!(rc, 0, "resize remap c: {err}");
    assert!(image_header(&env.local.join("c")).block_remap());
    assert_eq!(image_header(&env.local.join("c")).chunk_count, 2);

    {
        let srv = env.start_server(true, false);
        let mut client = NbdTestClient::connect(&env.listen(), "c", false);
        assert_eq!(
            client.pwrite(vol_bytes as u64 + 8192, &[0xF9u8; 4096], 0),
            0
        );
        assert_eq!(client.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        client.disconnect();
        srv.shutdown();
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "c",
    ]);
    assert_eq!(rc, 0, "sync grown remap c: {err}");
    let (rc, out, err) = run_cli(&[
        "check",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "c",
    ]);
    assert_eq!(rc, 0, "check grown remap c: out={out} err={err}");

    fs::remove_file(env.local.join("c")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "c",
    ]);
    assert_eq!(rc, 0, "{err}");
    {
        let srv = env.start_server(false, true);
        let mut client = NbdTestClient::connect(&env.listen(), "c", true);
        assert_eq!(client.pread(0, 4096).unwrap(), oracle[0]);
        assert_eq!(
            client.pread(vol_bytes as u64 + 8192, 4096).unwrap(),
            vec![0xF9u8; 4096]
        );
        client.disconnect();
        srv.shutdown();
    }
}

#[test]
fn test_control_set_local_flags_attach_reclaim_and_cli_validation() {
    use cubestor::backend::overlay::format::{CUBESTOR_L_F_READONLY, CUBESTOR_L_F_RECLAIMABLE};
    use cubestor::backend::overlay::reclaim::{run_reclaim, ReclaimRequest, ReclaimRole};
    use cubestor::control::{ControlServer, ListenAddr};
    use std::io::{Read as _, Write as _};
    use std::sync::atomic::AtomicBool;

    let env = TestEnv::new("attach-reclaimable-ctl");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // 1) Create a FULL shared baseline, then run plain `prepare` WITHOUT --reclaimable.
    let raw = env.root.join("src.raw");
    fs::write(&raw, vec![0x42u8; 16 * 4096]).unwrap();
    let (rc, _, err) = run_cli(&[
        "import",
        "--shared-dir",
        shared,
        "--name",
        "img",
        "--file",
        raw.to_str().unwrap(),
    ]);
    assert_eq!(rc, 0, "import shared: {err}");
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "img",
    ]);
    assert_eq!(rc, 0, "prepare plain: {err}");

    let run_l2_reclaim = || {
        let stop = AtomicBool::new(false);
        let never_mapped = |_: &str| false;
        let req = ReclaimRequest {
            local_dir: &env.local,
            shared_dir: &env.shared,
            shared_store: None,
            level: 2,
            dry_run: false,
            low_bytes: u64::MAX - 1,
            high_bytes: u64::MAX,
            role: ReclaimRole::Daemon,
            stop: &stop,
            mapped: &never_mapped,
        };
        let mut logs = Vec::new();
        let report = run_reclaim(&req, &mut |line| logs.push(line)).unwrap();
        (report, logs)
    };

    // Before attach, the prepared volume has no RECLAIMABLE flag so L2 reclaim must NOT touch it.
    let (report, logs) = run_l2_reclaim();
    assert_eq!(report.deleted, 0, "unexpected pre-attach reclaim: {logs:?}");
    assert!(env.local.join("img").exists());

    // 2) Start daemon + Unix control socket (0600), attach via NBD, then set READONLY | RECLAIMABLE over control socket.
    let backend = Arc::new(
        OverlayBackend::open(&env.local, &env.shared, false).expect("open overlay backend"),
    );
    let ctl_path = env.root.join("cubestord.ctl");
    let ctl = ControlServer::start_with_backend(
        ListenAddr::Unix(ctl_path.clone()),
        Some(Arc::clone(&backend) as Arc<dyn cubestor::core::Backend>),
    )
    .expect("start control server");
    let srv = NbdServer::start(
        NbdConfig {
            listen: env.listen().parse().unwrap(),
            readonly: false,
            threads: Some(2),
            conn_batch: 8,
            max_io_size: None,
        },
        backend,
    )
    .expect("start nbd server");

    {
        let mut client = NbdTestClient::connect(&env.listen(), "img", false);
        assert_eq!(client.pread(0, 4096).unwrap(), vec![0x42u8; 4096]);

        let mut stream = std::os::unix::net::UnixStream::connect(&ctl_path).unwrap();
        stream
            .write_all(b"SET_LOCAL_FLAGS img readonly reclaimable\n")
            .unwrap();
        let mut reply = String::new();
        stream.read_to_string(&mut reply).unwrap();
        assert_eq!(reply, "ok\nupdated 1\nend\n");

        // On-disk local header immediately carries READONLY | RECLAIMABLE.
        let hdr = image_header(&env.local.join("img"));
        assert_eq!(
            hdr.local_flags & (CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE),
            CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE
        );

        // While attached (flocked by daemon), L2 reclaim must skip it as in-use.
        let (report, logs) = run_l2_reclaim();
        assert_eq!(report.deleted, 0, "reclaimed while attached: {logs:?}");
        assert!(
            logs.iter().any(|l| l.contains("reason=in-use")),
            "expected in-use skip: {logs:?}"
        );
        assert!(env.local.join("img").exists());

        // Subsequent guest writes on the live session must be rejected with EROFS.
        let write_err = client.pwrite(0, &[0x99u8; 4096], 0);
        assert_ne!(
            write_err, 0,
            "write after SET_LOCAL_FLAGS readonly must fail"
        );

        client.disconnect();
    }

    // Wait briefly for server disconnect to drop the session and release flock.
    let mut reclaimed = false;
    for _ in 0..40 {
        let (report, _) = run_l2_reclaim();
        if report.deleted == 1 {
            reclaimed = true;
            break;
        }
        std::thread::sleep(Duration::from_millis(25));
    }
    assert!(
        reclaimed,
        "detached READONLY|RECLAIMABLE volume must be reclaimed"
    );
    assert!(!env.local.join("img").exists());

    srv.shutdown();
    ctl.shutdown();

    // 3) CLI option validation for `attach --reclaimable`.
    let (rc, _, err) = run_cli(&[
        "--frontend",
        "nbd",
        "attach",
        "--listen",
        "127.0.0.1:10809",
        "--name",
        "img",
        "--reclaimable",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("--reclaimable requires --readonly"), "{err}");

    let (rc, _, err) = run_cli(&[
        "--frontend",
        "nbd",
        "attach",
        "--listen",
        "127.0.0.1:10809",
        "--control",
        "127.0.0.1:9100",
        "--name",
        "img",
        "--readonly",
        "--reclaimable",
    ]);
    assert_eq!(rc, libc::EACCES);
    assert!(err.contains("requires a Unix control socket"), "{err}");

    let local_conf = env.root.join("local.conf");
    fs::write(
        &local_conf,
        format!(
            "[frontend]\ntype = nvme\nlisten = 127.0.0.1:4420\n\n[backend]\ntype = local\ndir = {local}\n"
        ),
    )
    .unwrap();
    let (rc, _, err) = run_cli(&[
        "--config",
        local_conf.to_str().unwrap(),
        "attach",
        "--name",
        "img",
        "--readonly",
        "--reclaimable",
    ]);
    assert_ne!(rc, 0);
    assert!(
        err.contains("reclaimable is only supported by the overlay backend"),
        "{err}"
    );

    // 4) Mandatory control socket without `[common] control-socket` in config:
    // cubestord must open /run/cubestor/control/<ip>-<port>.ctl automatically
    // (tested here on NVMe) and cubestorcli must discover it via --config alone.
    let nvme_listen = {
        let l = TcpListener::bind("127.0.0.1:0").unwrap();
        l.local_addr().unwrap().to_string()
    };
    let expected_ctl = match cubestor::control::default_control_for_endpoint(&nvme_listen).unwrap()
    {
        cubestor::control::ListenAddr::Unix(p) => p,
        other => panic!("expected unix default control path, got {other:?}"),
    };
    let nvme_conf = env.root.join("nvme-default-ctl.conf");
    fs::write(
        &nvme_conf,
        format!(
            "[common]\nthreads = 2\n\n\
             [frontend]\ntype = nvme\nlisten = {nvme_listen}\nio-queues = 2\n\n\
             [backend]\ntype = overlay\nlocal-dir = {local}\nshared-dir = {shared}\n"
        ),
    )
    .unwrap();
    struct DaemonCleanup {
        child: Option<std::process::Child>,
        ctl_path: PathBuf,
    }
    impl Drop for DaemonCleanup {
        fn drop(&mut self) {
            if let Some(mut child) = self.child.take() {
                unsafe {
                    libc::kill(child.id() as libc::pid_t, libc::SIGTERM);
                }
                let _ = child.wait();
            }
            let _ = fs::remove_file(&self.ctl_path);
        }
    }
    let daemon = Command::new(srv_bin())
        .args(["--multi-instance", "--config", nvme_conf.to_str().unwrap()])
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()
        .expect("spawn nvme cubestord without control-socket");
    let mut daemon_guard = DaemonCleanup {
        child: Some(daemon),
        ctl_path: expected_ctl.clone(),
    };
    for _ in 0..100 {
        if expected_ctl.exists() {
            break;
        }
        thread::sleep(Duration::from_millis(20));
    }
    let ctl_appeared = expected_ctl.exists();
    let stats_res = if ctl_appeared {
        Some(run_cli(&["--config", nvme_conf.to_str().unwrap(), "stats"]))
    } else {
        None
    };
    if let Some(mut child) = daemon_guard.child.take() {
        unsafe {
            libc::kill(child.id() as libc::pid_t, libc::SIGTERM);
        }
        let _ = child.wait();
    }
    assert!(
        ctl_appeared,
        "expected mandatory default control socket {}",
        expected_ctl.display()
    );
    let (rc, out, err) = stats_res.unwrap();
    assert_eq!(rc, 0, "stats via default control socket failed: {err}");
    assert!(out.contains("frontend_reads") || !out.is_empty(), "{out}");
    assert!(
        !expected_ctl.exists(),
        "default control socket should be removed on graceful shutdown"
    );
}

#[test]
fn test_concurrent_cross_node_attach_reclaimable_control_burst() {
    use cubestor::backend::overlay::format::{CUBESTOR_L_F_READONLY, CUBESTOR_L_F_RECLAIMABLE};
    use cubestor::backend::overlay::reclaim::{run_reclaim, ReclaimRequest, ReclaimRole};
    use cubestor::control::{ControlServer, ListenAddr};
    use std::io::{Read as _, Write as _};
    use std::sync::atomic::AtomicBool;
    use std::sync::Barrier;

    const CONCURRENCY: usize = 32;
    let env = TestEnv::new("concurrent-attach-reclaimable");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // Prepare CONCURRENCY distinct FULL shared snapshots and materialize them
    // locally without --reclaimable, mirroring cross-node concurrent resume.
    for i in 0..CONCURRENCY {
        let name = format!("snap-{i:02}");
        let raw = env.root.join(format!("{name}.raw"));
        fs::write(&raw, vec![(0x30 + i) as u8; 4 * 4096]).unwrap();
        let (rc, _, err) = run_cli(&[
            "import",
            "--shared-dir",
            shared,
            "--name",
            &name,
            "--file",
            raw.to_str().unwrap(),
        ]);
        assert_eq!(rc, 0, "import {name}: {err}");
        let (rc, _, err) = run_cli(&[
            "prepare",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            &name,
        ]);
        assert_eq!(rc, 0, "prepare {name}: {err}");
    }

    let backend = Arc::new(
        OverlayBackend::open(&env.local, &env.shared, false).expect("open overlay backend"),
    );
    let ctl_path = env.root.join("cubestord.ctl");
    let ctl = ControlServer::start_with_backend(
        ListenAddr::Unix(ctl_path.clone()),
        Some(Arc::clone(&backend) as Arc<dyn cubestor::core::Backend>),
    )
    .expect("start control server");
    let srv = NbdServer::start(
        NbdConfig {
            listen: env.listen().parse().unwrap(),
            readonly: false,
            threads: Some(4),
            conn_batch: 8,
            max_io_size: None,
        },
        backend,
    )
    .expect("start nbd server");

    let barrier = Arc::new(Barrier::new(CONCURRENCY));
    let listen = env.listen();
    let mut handles = Vec::with_capacity(CONCURRENCY);
    for i in 0..CONCURRENCY {
        let barrier = Arc::clone(&barrier);
        let listen = listen.clone();
        let ctl_path = ctl_path.clone();
        handles.push(thread::spawn(move || {
            let name = format!("snap-{i:02}");
            let expected_byte = (0x30 + i) as u8;
            // Synchronize right before attach + SET_LOCAL_FLAGS so all 32
            // distinct snapshots hit the daemon and control socket together.
            barrier.wait();
            let mut client = NbdTestClient::connect(&listen, &name, true);
            let mut stream = std::os::unix::net::UnixStream::connect(&ctl_path)
                .expect("connect unix control socket");
            stream
                .write_all(format!("SET_LOCAL_FLAGS {name} readonly reclaimable\n").as_bytes())
                .expect("write SET_LOCAL_FLAGS");
            let mut reply = String::new();
            stream
                .read_to_string(&mut reply)
                .expect("read SET_LOCAL_FLAGS reply");
            assert_eq!(
                reply, "ok\nupdated 1\nend\n",
                "unexpected control reply for {name}: {reply}"
            );
            assert_eq!(
                client.pread(0, 4096).expect("pread after attach"),
                vec![expected_byte; 4096]
            );
            client.disconnect();
        }));
    }
    for h in handles {
        h.join().expect("worker thread panicked");
    }

    // All 32 distinct snapshots must now have READONLY | RECLAIMABLE persisted.
    for i in 0..CONCURRENCY {
        let name = format!("snap-{i:02}");
        let hdr = image_header(&env.local.join(&name));
        assert_eq!(
            hdr.local_flags & (CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE),
            CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE,
            "{name} missing READONLY | RECLAIMABLE"
        );
    }

    // After all sessions disconnect, L2 reclaim should be able to clean all 32.
    let stop = AtomicBool::new(false);
    let never_mapped = |_: &str| false;
    let mut total_deleted = 0usize;
    for _ in 0..40 {
        let req = ReclaimRequest {
            local_dir: &env.local,
            shared_dir: &env.shared,
            shared_store: None,
            level: 2,
            dry_run: false,
            low_bytes: u64::MAX - 1,
            high_bytes: u64::MAX,
            role: ReclaimRole::Daemon,
            stop: &stop,
            mapped: &never_mapped,
        };
        let report = run_reclaim(&req, &mut |_| {}).unwrap();
        total_deleted += report.deleted;
        if total_deleted == CONCURRENCY {
            break;
        }
        thread::sleep(Duration::from_millis(25));
    }
    assert_eq!(
        total_deleted, CONCURRENCY,
        "all {CONCURRENCY} detached reclaimable snapshots must be reclaimed"
    );

    srv.shutdown();
    ctl.shutdown();
}

#[test]
fn test_shared_fast_clone_sync_offline_live_and_delete() {
    use cubestor::backend::overlay::format::CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE;
    use std::os::unix::fs::MetadataExt;

    let env = TestEnv::new("shared-fc-sync");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // 1. Create `base`, write baseline blocks, and sync it so it becomes FULL + READONLY + SYNCED.
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    {
        let srv = env.start_server(false, false);
        let mut client = NbdTestClient::connect(&env.listen(), "base", false);
        assert_eq!(client.pwrite(0, &[0x11u8; 4096], 0), 0);
        assert_eq!(client.pwrite(4096, &[0x22u8; 4096], 0), 0);
        assert_eq!(client.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        client.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("base"));
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    let base_shared_ino = fs::metadata(env.shared.join("base")).unwrap().ino();
    let base_shared_bytes = fs::read(env.shared.join("base")).unwrap();

    // 2. Clone `child_live` with `--shared-fast-clone` -> O(1) hard link in shared + local flag set.
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--shared-fast-clone",
        "base",
        "child_live",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(
        fs::metadata(env.shared.join("child_live")).unwrap().ino(),
        base_shared_ino,
        "child_live must share inode with base before materialization"
    );
    assert_eq!(fs::metadata(env.shared.join("base")).unwrap().nlink(), 2);
    assert_ne!(
        image_header(&env.local.join("child_live")).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        0
    );
    let (rc, info_out, err) = run_cli(&["info", "--dir", local, "--name", "child_live"]);
    assert_eq!(rc, 0, "{err}");
    assert!(
        info_out.contains("shared-fast-clone"),
        "info must report shared-fast-clone flag: {info_out}"
    );

    // 3. Open `child_live` in live daemon, read baseline, overwrite block 0, then LIVE sync!
    {
        let srv = env.start_server(false, false);
        let mut client = NbdTestClient::connect(&env.listen(), "child_live", false);
        assert_eq!(client.pread(0, 4096).unwrap(), vec![0x11u8; 4096]);
        assert_eq!(client.pread(4096, 4096).unwrap(), vec![0x22u8; 4096]);
        assert_eq!(client.pwrite(0, &[0xAAu8; 4096], 0), 0);
        assert_eq!(client.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);

        let (rc, _, err) = run_cli(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "child_live",
        ]);
        assert_eq!(rc, 0, "live sync on shared-fast-clone child failed: {err}");

        // Shared file was materialized to a new inode; base untouched!
        assert_ne!(
            fs::metadata(env.shared.join("child_live")).unwrap().ino(),
            base_shared_ino
        );
        assert_eq!(
            fs::metadata(env.shared.join("child_live")).unwrap().nlink(),
            1
        );
        assert_eq!(fs::metadata(env.shared.join("base")).unwrap().nlink(), 1);
        assert_eq!(
            fs::read(env.shared.join("base")).unwrap(),
            base_shared_bytes
        );
        assert_eq!(
            image_header(&env.local.join("child_live")).local_incompat_features
                & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
            0,
            "sync must clear CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE"
        );

        // Daemon flush after live sync must NOT resurrect CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE.
        assert_eq!(client.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        client.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("child_live"));
    }
    assert_eq!(
        image_header(&env.local.join("child_live")).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        0,
        "daemon shutdown must not resurrect CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE"
    );

    // Re-running sync on already-synced child returns already synced (EALREADY).
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "child_live",
    ]);
    assert_ne!(rc, 0);
    assert!(err.contains("already synced"), "{err}");

    // 4. Offline sync after writing to a second shared-fast-clone child.
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--shared-fast-clone=true",
        "base",
        "child_off",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(
        fs::metadata(env.shared.join("child_off")).unwrap().ino(),
        base_shared_ino
    );
    {
        let srv = env.start_server(false, false);
        let mut client = NbdTestClient::connect(&env.listen(), "child_off", false);
        assert_eq!(client.pwrite(4096, &[0xBBu8; 4096], 0), 0);
        assert_eq!(client.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        client.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("child_off"));
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "child_off",
    ]);
    assert_eq!(rc, 0, "offline sync failed: {err}");
    assert_ne!(
        fs::metadata(env.shared.join("child_off")).unwrap().ino(),
        base_shared_ino
    );
    assert_eq!(
        fs::read(env.shared.join("base")).unwrap(),
        base_shared_bytes
    );
    assert_eq!(
        image_header(&env.local.join("child_off")).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        0
    );

    // Verify synced child_live and child_off read back their distinct writes after fresh prepare.
    fs::remove_file(env.local.join("child_live")).unwrap();
    fs::remove_file(env.local.join("child_off")).unwrap();
    for name in ["child_live", "child_off"] {
        let (rc, _, err) = run_cli(&[
            "prepare",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            name,
        ]);
        assert_eq!(rc, 0, "{err}");
    }
    {
        let srv = env.start_server(false, true);
        let mut c1 = NbdTestClient::connect(&env.listen(), "child_live", true);
        assert_eq!(c1.pread(0, 4096).unwrap(), vec![0xAAu8; 4096]);
        assert_eq!(c1.pread(4096, 4096).unwrap(), vec![0x22u8; 4096]);
        c1.disconnect();
        let mut c2 = NbdTestClient::connect(&env.listen(), "child_off", true);
        assert_eq!(c2.pread(0, 4096).unwrap(), vec![0x11u8; 4096]);
        assert_eq!(c2.pread(4096, 4096).unwrap(), vec![0xBBu8; 4096]);
        c2.disconnect();
        let mut cb = NbdTestClient::connect(&env.listen(), "base", true);
        assert_eq!(cb.pread(0, 4096).unwrap(), vec![0x11u8; 4096]);
        assert_eq!(cb.pread(4096, 4096).unwrap(), vec![0x22u8; 4096]);
        cb.disconnect();
        srv.shutdown();
    }

    // 5. Deleting an unmaterialized hard-linked clone must succeed without hitting EMLINK.
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--shared-fast-clone",
        "base",
        "child_del",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(fs::metadata(env.shared.join("base")).unwrap().nlink(), 2);
    let (rc, _, err) = run_cli(&[
        "delete",
        "--local-dir",
        local,
        "--dir",
        shared,
        "--name",
        "child_del",
    ]);
    assert_eq!(rc, 0, "delete unmaterialized fast-clone failed: {err}");
    assert!(!env.shared.join("child_del").exists());
    assert!(!env.local.join("child_del").exists());
    assert_eq!(fs::metadata(env.shared.join("base")).unwrap().nlink(), 1);
}

#[test]
fn test_shared_fast_clone_fallback_resize_check_fix_and_cross_node_prepare() {
    use cubestor::backend::overlay::format::CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE;
    use std::os::unix::fs::MetadataExt;

    let env = TestEnv::new("shared-fc-edges");
    let shm = PathBuf::from(format!(
        "/dev/shm/cubestor-shared-fc-edges-{}",
        std::process::id()
    ));
    let _ = fs::remove_dir_all(&shm);
    fs::create_dir_all(&shm).unwrap();
    struct ShmGuard(PathBuf);
    impl Drop for ShmGuard {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.0);
        }
    }
    let _shm_guard = ShmGuard(shm.clone());
    let local = env.local.to_str().unwrap();
    let shared = shm.to_str().unwrap();
    assert_ne!(
        fs::metadata(local).unwrap().dev(),
        fs::metadata(shared).unwrap().dev(),
        "fallback test needs local and shared on different filesystems"
    );

    // Seed an immutable synced FULL baseline `base`.
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).expect("open base overlay");
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start base server");
        let mut client = NbdTestClient::connect(&env.listen(), "base", false);
        assert_eq!(client.pwrite(0, &[0x44u8; 4096], 0), 0);
        assert_eq!(client.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        client.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("base"));
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    let base_ino = fs::metadata(shm.join("base")).unwrap().ino();
    let base_bytes = fs::read(shm.join("base")).unwrap();

    // 1. shared-fallback auto-materializes before writing shared and leaves base untouched.
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--shared-fast-clone",
        "base",
        "fb_child",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(fs::metadata(shm.join("fb_child")).unwrap().ino(), base_ino);
    {
        let backend =
            OverlayBackend::open_with_fallback(&env.local, &shm, false, u64::MAX / 4, 0, false)
                .expect("open fallback overlay");
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start fallback server");
        let mut client = NbdTestClient::connect(&env.listen(), "fb_child", false);
        // Reads succeed before fallback triggers.
        assert_eq!(client.pread(0, 4096).unwrap(), vec![0x44u8; 4096]);
        // First write enters shared-fallback -> auto-materializes shared/fb_child!
        assert_eq!(client.pwrite(0, &[0x55u8; 4096], 0), 0);
        assert_eq!(client.pwrite(8192, &[0x66u8; 4096], 0), 0);
        assert_eq!(client.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        assert_eq!(client.pread(0, 4096).unwrap(), vec![0x55u8; 4096]);
        assert_eq!(client.pread(8192, 4096).unwrap(), vec![0x66u8; 4096]);
        client.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("fb_child"));
    }
    assert_ne!(
        fs::metadata(shm.join("fb_child")).unwrap().ino(),
        base_ino,
        "shared-fallback must materialize fb_child before writing"
    );
    assert_eq!(fs::read(shm.join("base")).unwrap(), base_bytes);
    assert_eq!(
        image_header(&env.local.join("fb_child")).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        0
    );

    // 2. resize auto-materializes before growing shared and keeps base original size/bytes.
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--shared-fast-clone",
        "base",
        "rz_child",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(fs::metadata(shm.join("rz_child")).unwrap().ino(), base_ino);
    let (rc, _, err) = run_cli(&[
        "resize",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "rz_child",
        "--size",
        "2M",
    ]);
    assert_eq!(rc, 0, "resize on shared-fast-clone child failed: {err}");
    assert_ne!(
        fs::metadata(shm.join("rz_child")).unwrap().ino(),
        base_ino,
        "resize must materialize shared file"
    );
    assert_eq!(
        image_header(&shm.join("rz_child")).virtual_size,
        2 * 1024 * 1024
    );
    assert_eq!(image_header(&shm.join("base")).virtual_size, 1024 * 1024);
    assert_eq!(fs::read(shm.join("base")).unwrap(), base_bytes);
    assert_eq!(
        image_header(&env.local.join("rz_child")).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        0
    );

    // 3. check --fix auto-materializes hard-linked shared volume and keeps base untouched.
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--shared-fast-clone",
        "base",
        "ck_child",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(fs::metadata(shm.join("ck_child")).unwrap().ino(), base_ino);
    // `check --fix` on a busy live volume MUST fail with VolumeBusy BEFORE
    // materializing the shared hard link or clearing 0x2.
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).expect("open busy check");
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start busy check server");
        let client = NbdTestClient::connect(&env.listen(), "ck_child", false);
        let (rc, _, err) = run_cli(&[
            "check",
            "--fix",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "ck_child",
        ]);
        assert_ne!(rc, 0, "check --fix on busy volume must fail");
        assert!(err.contains("in use"), "expected busy error, got: {err}");
        assert_eq!(
            fs::metadata(shm.join("ck_child")).unwrap().ino(),
            base_ino,
            "rejected busy check --fix must not break shared hard link"
        );
        assert_ne!(
            image_header(&env.local.join("ck_child")).local_incompat_features
                & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
            0
        );
        client.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("ck_child"));
    }
    let (rc, out, err) = run_cli(&[
        "check",
        "--fix",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "ck_child",
    ]);
    assert_eq!(rc, 0, "check --fix failed: out={out} err={err}");
    assert_ne!(
        fs::metadata(shm.join("ck_child")).unwrap().ino(),
        base_ino,
        "check --fix must materialize hard-linked shared file"
    );
    assert_eq!(fs::read(shm.join("base")).unwrap(), base_bytes);
    assert_eq!(
        image_header(&env.local.join("ck_child")).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        0
    );

    // 4. Shared-only `--shared-fast-clone` + cross-node `prepare`:
    // Node 2 has no local `base`, clones shared-only, prepares locally (no local
    // CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE flag!), writes, and syncs -> EMLINK guard
    // triggers automatic materialization!
    let local2 = env.root.join("local2");
    fs::create_dir_all(&local2).unwrap();
    let local2_str = local2.to_str().unwrap();
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local2_str,
        "--shared-dir",
        shared,
        "--shared-fast-clone",
        "base",
        "remote_child",
    ]);
    assert_eq!(rc, 0, "shared-only fast clone failed: {err}");
    assert!(!local2.join("remote_child").exists());
    assert_eq!(
        fs::metadata(shm.join("remote_child")).unwrap().ino(),
        base_ino,
        "shared-only fast clone must hard-link base"
    );
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local2_str,
        "--shared-dir",
        shared,
        "--name",
        "remote_child",
    ]);
    assert_eq!(rc, 0, "prepare on node2 failed: {err}");
    // Directory `prepare` sees `st_nlink > 1` on shared/remote_child and stamps
    // `CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE` on the local header immediately,
    // protecting local downgrades and avoiding an extra EMLINK round-trip.
    assert_ne!(
        image_header(&local2.join("remote_child")).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        0
    );
    {
        let backend = OverlayBackend::open(&local2, &shm, false).expect("open node2");
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .expect("start node2 server");
        let mut client = NbdTestClient::connect(&env.listen(), "remote_child", false);
        assert_eq!(client.pread(0, 4096).unwrap(), vec![0x44u8; 4096]);
        assert_eq!(client.pwrite(0, &[0x77u8; 4096], 0), 0);
        assert_eq!(client.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        client.disconnect();
        srv.shutdown();
        wait_local_released(&local2.join("remote_child"));
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local2_str,
        "--shared-dir",
        shared,
        "--name",
        "remote_child",
    ]);
    assert_eq!(
        rc, 0,
        "cross-node sync on prepared hard-linked child failed: {err}"
    );
    assert_eq!(
        image_header(&local2.join("remote_child")).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        0,
        "sync must clear 0x2 after materializing prepared child"
    );
    assert_ne!(
        fs::metadata(shm.join("remote_child")).unwrap().ino(),
        base_ino
    );
    assert_eq!(fs::read(shm.join("base")).unwrap(), base_bytes);
}

#[test]
fn test_shared_fast_clone_through_so_and_grpc_plugins() {
    use std::os::unix::fs::MetadataExt;
    use std::sync::OnceLock;

    static SO_PATH: OnceLock<PathBuf> = OnceLock::new();
    let so_path = SO_PATH.get_or_init(|| {
        let manifest =
            PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("plugins/shared-fs-so/Cargo.toml");
        let target_dir = PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("target");
        let status = std::process::Command::new("cargo")
            .arg("build")
            .arg("--manifest-path")
            .arg(&manifest)
            .arg("--target-dir")
            .arg(&target_dir)
            .status()
            .expect("build shared-fs-so plugin");
        assert!(status.success(), "shared-fs-so build failed");
        target_dir.join("debug/libcubestor_shared_fs_so.so")
    });

    for mode in ["so", "grpc"] {
        let env = TestEnv::new(&format!("shared-fc-{mode}"));
        let conf_path = env.root.join("cubestord.conf");
        let backend_lines = match mode {
            "so" => format!(
                "local-dir = {}\nshared-plugin-so = {}\nshared-plugin-so-config = {}\n",
                env.local.display(),
                so_path.display(),
                env.shared.display(),
            ),
            "grpc" => format!(
                "local-dir = {}\nshared-plugin-grpc = {}\n",
                env.local.display(),
                cubestor_shared_fs_grpc::spawn(&env.shared).unwrap(),
            ),
            _ => unreachable!(),
        };
        fs::write(
            &conf_path,
            format!("[backend]\ntype = overlay\n{backend_lines}"),
        )
        .unwrap();
        let conf = conf_path.to_str().unwrap();

        // Create and sync baseline `base`.
        cache_cli_ok(conf, &["create", "--size", "1M", "--name", "base"]);
        cache_cli_ok(conf, &["sync", "--name", "base"]);
        let base_ino = fs::metadata(env.shared.join("base")).unwrap().ino();
        let base_bytes = fs::read(env.shared.join("base")).unwrap();

        // Default is `shared-fast-clone = true` (no config key or CLI flag needed!).
        cache_cli_ok(conf, &["clone", "base", "child"]);
        assert_eq!(
            fs::metadata(env.shared.join("child")).unwrap().ino(),
            base_ino,
            "{mode}: default clone must hard-link base"
        );
        assert_eq!(fs::metadata(env.shared.join("base")).unwrap().nlink(), 2);

        // Explicit `--shared-fast-clone=false` forces an independent shared copy.
        cache_cli_ok(
            conf,
            &["clone", "--shared-fast-clone=false", "base", "child_full"],
        );
        assert_ne!(
            fs::metadata(env.shared.join("child_full")).unwrap().ino(),
            base_ino,
            "{mode}: --shared-fast-clone=false must allocate distinct inode"
        );
        assert_eq!(
            fs::metadata(env.shared.join("child_full")).unwrap().nlink(),
            1
        );
        cache_cli_ok(conf, &["delete", "--name", "child_full"]);

        // Sync child -> materializes via plugin/gRPC and leaves base untouched.
        cache_cli_ok(conf, &["sync", "--name", "child"]);
        assert_ne!(
            fs::metadata(env.shared.join("child")).unwrap().ino(),
            base_ino,
            "{mode}: sync must materialize child"
        );
        assert_eq!(fs::metadata(env.shared.join("base")).unwrap().nlink(), 1);
        assert_eq!(fs::read(env.shared.join("base")).unwrap(), base_bytes);

        // Resize hard-linked clone through plugin/gRPC -> materializes cleanly.
        cache_cli_ok(conf, &["clone", "base", "child_rz"]);
        assert_eq!(
            fs::metadata(env.shared.join("child_rz")).unwrap().ino(),
            base_ino
        );
        cache_cli_ok(conf, &["resize", "--name", "child_rz", "--size", "2M"]);
        assert_ne!(
            fs::metadata(env.shared.join("child_rz")).unwrap().ino(),
            base_ino,
            "{mode}: resize must materialize child_rz"
        );
        assert_eq!(
            image_header(&env.shared.join("base")).virtual_size,
            1024 * 1024
        );

        // Check --fix on hard-linked clone through plugin/gRPC -> materializes cleanly.
        cache_cli_ok(conf, &["clone", "base", "child_ck"]);
        assert_eq!(
            fs::metadata(env.shared.join("child_ck")).unwrap().ino(),
            base_ino
        );
        cache_cli_ok(conf, &["check", "--fix", "--name", "child_ck"]);
        assert_ne!(
            fs::metadata(env.shared.join("child_ck")).unwrap().ino(),
            base_ino,
            "{mode}: check --fix must materialize child_ck"
        );
        assert_eq!(fs::read(env.shared.join("base")).unwrap(), base_bytes);

        // Shared-only delete on hard-linked clone through plugin/gRPC succeeds without EMLINK.
        cache_cli_ok(conf, &["clone", "base", "child_del"]);
        assert_eq!(
            fs::metadata(env.shared.join("child_del")).unwrap().ino(),
            base_ino
        );
        fs::remove_file(env.local.join("child_del")).unwrap();
        cache_cli_ok(conf, &["delete", "--name", "child_del"]);
        assert!(!env.shared.join("child_del").exists());
        assert_eq!(fs::metadata(env.shared.join("base")).unwrap().nlink(), 1);
    }
}

#[test]
fn test_grpc_server_without_fast_clone_capability_degrades_cleanly_and_drains_existing_links() {
    use cubestor::backend::overlay::format::CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE;
    use std::os::unix::fs::MetadataExt;

    let env = TestEnv::new("shared-fc-grpc-nocap");
    // Phase 1: server with fast-clone enabled creates baseline + one hard-linked clone.
    let endpoint_on = cubestor_shared_fs_grpc::spawn_with_options(&env.shared, true).unwrap();
    let conf_on_path = env.root.join("cubestord-on.conf");
    fs::write(
        &conf_on_path,
        format!(
            "[backend]\ntype = overlay\nlocal-dir = {}\nshared-plugin-grpc = {endpoint_on}\n",
            env.local.display(),
        ),
    )
    .unwrap();
    let conf_on = conf_on_path.to_str().unwrap();

    cache_cli_ok(conf_on, &["create", "--size", "1M", "--name", "base"]);
    cache_cli_ok(conf_on, &["sync", "--name", "base"]);
    let base_ino = fs::metadata(env.shared.join("base")).unwrap().ino();
    let base_bytes = fs::read(env.shared.join("base")).unwrap();

    cache_cli_ok(conf_on, &["clone", "base", "prelinked"]);
    assert_eq!(
        fs::metadata(env.shared.join("prelinked")).unwrap().ino(),
        base_ino
    );

    // Phase 2: server restarted with `--fast-clone=false` (omits CAP_FAST_CLONE).
    let endpoint_off = cubestor_shared_fs_grpc::spawn_with_options(&env.shared, false).unwrap();
    let conf_off_path = env.root.join("cubestord-off.conf");
    fs::write(
        &conf_off_path,
        format!(
            "[backend]\ntype = overlay\nlocal-dir = {}\nshared-plugin-grpc = {endpoint_off}\n",
            env.local.display(),
        ),
    )
    .unwrap();
    let conf_off = conf_off_path.to_str().unwrap();

    // New clone degrades transparently to regular copy without sending LinkVolume.
    cache_cli_ok(conf_off, &["clone", "base", "regular_child"]);
    assert_ne!(
        fs::metadata(env.shared.join("regular_child"))
            .unwrap()
            .ino(),
        base_ino,
        "server without CAP_FAST_CLONE must fall back to regular clone"
    );
    assert_eq!(
        fs::metadata(env.shared.join("regular_child"))
            .unwrap()
            .nlink(),
        1
    );
    assert_eq!(
        image_header(&env.local.join("regular_child")).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        0
    );

    // Pre-existing hard-linked clone still materializes cleanly on sync!
    cache_cli_ok(conf_off, &["sync", "--name", "prelinked"]);
    assert_ne!(
        fs::metadata(env.shared.join("prelinked")).unwrap().ino(),
        base_ino,
        "pre-existing hard-linked volume must still materialize after fast-clone is disabled"
    );
    assert_eq!(fs::metadata(env.shared.join("base")).unwrap().nlink(), 1);
    assert_eq!(fs::read(env.shared.join("base")).unwrap(), base_bytes);
}

#[test]
fn test_shared_fast_clone_unsynced_multilevel_chain_and_create_parent() {
    use cubestor::backend::overlay::format::CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE;
    use std::os::unix::fs::MetadataExt;

    let env = TestEnv::new("shared-fc-chain");
    let shm = PathBuf::from(format!(
        "/dev/shm/cubestor-shared-fc-chain-{}",
        std::process::id()
    ));
    let _ = fs::remove_dir_all(&shm);
    fs::create_dir_all(&shm).unwrap();
    struct ShmGuard(PathBuf);
    impl Drop for ShmGuard {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.0);
        }
    }
    let _shm_guard = ShmGuard(shm.clone());
    let local = env.local.to_str().unwrap();
    let shared = shm.to_str().unwrap();

    // 1. Seed synced `base` (block 0 = 0x11).
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).unwrap();
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .unwrap();
        let mut client = NbdTestClient::connect(&env.listen(), "base", false);
        assert_eq!(client.pwrite(0, &[0x11u8; 4096], 0), 0);
        assert_eq!(client.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        client.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("base"));
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    let base_ino = fs::metadata(shm.join("base")).unwrap().ino();
    let base_bytes = fs::read(shm.join("base")).unwrap();

    // 2. Multi-level chain: base -> vol1 (live, unsynced) -> snap1 (live, unsynced) -> snap2.
    // All four share inode `base_ino` with O(1) hard links!
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "base",
        "vol1",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(fs::metadata(shm.join("vol1")).unwrap().ino(), base_ino);
    assert_ne!(
        image_header(&env.local.join("vol1")).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        0
    );

    // Keep vol1 LIVE and UNSYNCED while writing block 1 = 0x22, then clone vol1 -> snap1!
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).unwrap();
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .unwrap();
        let mut c1 = NbdTestClient::connect(&env.listen(), "vol1", false);
        assert_eq!(c1.pwrite(4096, &[0x22u8; 4096], 0), 0);
        assert_eq!(c1.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);

        let (rc, _, err) = run_cli(&[
            "clone",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "vol1",
            "snap1",
        ]);
        assert_eq!(rc, 0, "live clone from unsynced vol1 failed: {err}");
        assert_eq!(
            fs::metadata(shm.join("snap1")).unwrap().ino(),
            base_ino,
            "snap1 must hard-link the same shared inode as vol1/base"
        );
        assert_eq!(fs::metadata(shm.join("base")).unwrap().nlink(), 3);
        assert_ne!(
            image_header(&env.local.join("snap1")).local_incompat_features
                & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
            0
        );

        // Attach snap1 too, verify vol1's write is visible, write block 2 = 0x33, then clone snap1 -> snap2!
        let mut c2 = NbdTestClient::connect(&env.listen(), "snap1", false);
        assert_eq!(c2.pread(0, 4096).unwrap(), vec![0x11u8; 4096]);
        assert_eq!(c2.pread(4096, 4096).unwrap(), vec![0x22u8; 4096]);
        assert_eq!(c2.pwrite(8192, &[0x33u8; 4096], 0), 0);
        assert_eq!(c2.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);

        let (rc, _, err) = run_cli(&[
            "clone",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "snap1",
            "snap2",
        ]);
        assert_eq!(rc, 0, "live clone from unsynced snap1 failed: {err}");
        assert_eq!(fs::metadata(shm.join("snap2")).unwrap().ino(), base_ino);
        assert_eq!(fs::metadata(shm.join("base")).unwrap().nlink(), 4);

        // Live sync vol1 while snap1 & snap2 remain hard-linked on base_ino!
        let (rc, _, err) = run_cli(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "vol1",
        ]);
        assert_eq!(rc, 0, "live sync vol1 failed: {err}");
        assert_ne!(fs::metadata(shm.join("vol1")).unwrap().ino(), base_ino);
        assert_eq!(fs::metadata(shm.join("base")).unwrap().nlink(), 3);
        assert_eq!(
            image_header(&env.local.join("vol1")).local_incompat_features
                & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
            0
        );

        c2.disconnect();
        c1.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("snap1"));
    }

    // 3. snap1 enters shared-fallback -> persists FALLBACK first, materializes, clears 0x2.
    // While snap1 is in FALLBACK, cloning snap1 -> fb_snap MUST fall back to regular copy!
    {
        let backend =
            OverlayBackend::open_with_fallback(&env.local, &shm, false, u64::MAX / 4, 0, false)
                .unwrap();
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .unwrap();
        let mut c = NbdTestClient::connect(&env.listen(), "snap1", false);
        assert_eq!(c.pwrite(12288, &[0x44u8; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        assert_ne!(fs::metadata(shm.join("snap1")).unwrap().ino(), base_ino);
        assert_eq!(fs::metadata(shm.join("base")).unwrap().nlink(), 2);
        assert_eq!(
            image_header(&env.local.join("snap1")).local_incompat_features
                & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
            0
        );

        let snap1_ino = fs::metadata(shm.join("snap1")).unwrap().ino();
        let (rc, _, err) = run_cli(&[
            "clone",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "snap1",
            "fb_snap",
        ]);
        assert_eq!(rc, 0, "clone from FALLBACK snap1 failed: {err}");
        assert_ne!(
            fs::metadata(shm.join("fb_snap")).unwrap().ino(),
            snap1_ino,
            "clone from FALLBACK volume must fall back to regular copy"
        );
        assert_eq!(
            image_header(&env.local.join("fb_snap")).local_incompat_features
                & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
            0
        );

        c.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("snap1"));
    }

    // 4. snap2 resizes to 2M + syncs -> materializes cleanly, base untouched!
    let (rc, _, err) = run_cli(&[
        "resize",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "snap2",
        "--size",
        "2M",
    ]);
    assert_eq!(rc, 0, "resize snap2 failed: {err}");
    assert_ne!(fs::metadata(shm.join("snap2")).unwrap().ino(), base_ino);
    assert_eq!(fs::metadata(shm.join("base")).unwrap().nlink(), 1);
    assert_eq!(fs::read(shm.join("base")).unwrap(), base_bytes);
    assert_eq!(
        image_header(&env.local.join("snap2")).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        0
    );
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "snap2",
    ]);
    assert_eq!(rc, 0, "sync snap2 failed: {err}");
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "snap1",
    ]);
    assert_eq!(rc, 0, "sync snap1 failed: {err}");

    // Verify all 4 volumes read back exact isolated data after fresh prepare.
    for name in ["vol1", "snap1", "snap2"] {
        fs::remove_file(env.local.join(name)).unwrap();
        let (rc, _, err) = run_cli(&[
            "prepare",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            name,
        ]);
        assert_eq!(rc, 0, "prepare {name}: {err}");
    }
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).unwrap();
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: true,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .unwrap();
        let mut cb = NbdTestClient::connect(&env.listen(), "base", true);
        assert_eq!(cb.pread(0, 4096).unwrap(), vec![0x11u8; 4096]);
        assert_eq!(cb.pread(4096, 4096).unwrap(), vec![0u8; 4096]);
        cb.disconnect();
        let mut c1 = NbdTestClient::connect(&env.listen(), "vol1", true);
        assert_eq!(c1.pread(0, 4096).unwrap(), vec![0x11u8; 4096]);
        assert_eq!(c1.pread(4096, 4096).unwrap(), vec![0x22u8; 4096]);
        assert_eq!(c1.pread(8192, 4096).unwrap(), vec![0u8; 4096]);
        c1.disconnect();
        let mut cs1 = NbdTestClient::connect(&env.listen(), "snap1", true);
        assert_eq!(cs1.pread(0, 4096).unwrap(), vec![0x11u8; 4096]);
        assert_eq!(cs1.pread(4096, 4096).unwrap(), vec![0x22u8; 4096]);
        assert_eq!(cs1.pread(8192, 4096).unwrap(), vec![0x33u8; 4096]);
        assert_eq!(cs1.pread(12288, 4096).unwrap(), vec![0x44u8; 4096]);
        cs1.disconnect();
        let mut cs2 = NbdTestClient::connect(&env.listen(), "snap2", true);
        assert_eq!(cs2.pread(0, 4096).unwrap(), vec![0x11u8; 4096]);
        assert_eq!(cs2.pread(4096, 4096).unwrap(), vec![0x22u8; 4096]);
        assert_eq!(cs2.pread(8192, 4096).unwrap(), vec![0x33u8; 4096]);
        assert_eq!(cs2.pread(12288, 4096).unwrap(), vec![0u8; 4096]);
        cs2.disconnect();
        srv.shutdown();
    }

    // 5. Fresh `create`d UNSYNCED parent (shared NOT FULL, local has NO 0x2) -> clone O(1) hard link!
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "raw_vol",
    ]);
    assert_eq!(rc, 0, "{err}");
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).unwrap();
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .unwrap();
        let mut c = NbdTestClient::connect(&env.listen(), "raw_vol", false);
        assert_eq!(c.pwrite(0, &[0xAAu8; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("raw_vol"));
    }
    let raw_ino = fs::metadata(shm.join("raw_vol")).unwrap().ino();
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "raw_vol",
        "raw_snap",
    ]);
    assert_eq!(rc, 0, "clone unsynced raw_vol failed: {err}");
    assert_eq!(fs::metadata(shm.join("raw_snap")).unwrap().ino(), raw_ino);
    assert_ne!(
        image_header(&env.local.join("raw_snap")).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        0
    );
    // Write distinct block 1 to each, then sync raw_vol (symmetric EMLINK materialize!) and raw_snap.
    {
        let backend = OverlayBackend::open(&env.local, &shm, false).unwrap();
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .unwrap();
        let mut c1 = NbdTestClient::connect(&env.listen(), "raw_vol", false);
        assert_eq!(c1.pwrite(4096, &[0xBBu8; 4096], 0), 0);
        assert_eq!(c1.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c1.disconnect();
        let mut c2 = NbdTestClient::connect(&env.listen(), "raw_snap", false);
        assert_eq!(c2.pwrite(4096, &[0xCCu8; 4096], 0), 0);
        assert_eq!(c2.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c2.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("raw_vol"));
        wait_local_released(&env.local.join("raw_snap"));
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "raw_vol",
    ]);
    assert_eq!(rc, 0, "sync raw_vol via EMLINK failed: {err}");
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "raw_snap",
    ]);
    assert_eq!(rc, 0, "sync raw_snap failed: {err}");
    assert_ne!(
        fs::metadata(shm.join("raw_vol")).unwrap().ino(),
        fs::metadata(shm.join("raw_snap")).unwrap().ino()
    );
    for (name, expected_b1) in [("raw_vol", 0xBBu8), ("raw_snap", 0xCCu8)] {
        fs::remove_file(env.local.join(name)).unwrap();
        let (rc, _, err) = run_cli(&[
            "prepare",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            name,
        ]);
        assert_eq!(rc, 0, "{err}");
        let backend = OverlayBackend::open(&env.local, &shm, false).unwrap();
        let srv = NbdServer::start(
            NbdConfig {
                listen: env.listen().parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: true,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .unwrap();
        let mut c = NbdTestClient::connect(&env.listen(), name, true);
        assert_eq!(c.pread(0, 4096).unwrap(), vec![0xAAu8; 4096]);
        assert_eq!(c.pread(4096, 4096).unwrap(), vec![expected_b1; 4096]);
        c.disconnect();
        srv.shutdown();
    }
}

#[test]
fn test_shared_fast_clone_incompat_crash_recovery_and_no_leak_on_regular_clone() {
    use cubestor::backend::overlay::format::{
        CUBESTOR_L_INCOMPAT_BLOCK_REMAP, CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
    };
    use std::os::unix::fs::MetadataExt;

    let env = TestEnv::new("shared-fc-incompat");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // Seed synced base and prepare a local-block-remap local copy of base so
    // cloned children carry BOTH `BLOCK_REMAP` (0x1) and `SHARED_FAST_CLONE` (0x2).
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    fs::remove_file(env.local.join("base")).unwrap();
    let (rc, _, err) = run_cli(&[
        "prepare",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-block-remap=true",
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    let base_ino = fs::metadata(env.shared.join("base")).unwrap().ino();

    // Clone base -> vol1 (fast-clone): local/vol1 carries BLOCK_REMAP | SHARED_FAST_CLONE.
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "base",
        "vol1",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_eq!(
        fs::metadata(env.shared.join("vol1")).unwrap().ino(),
        base_ino
    );
    assert_eq!(
        image_header(&env.local.join("vol1")).local_incompat_features,
        CUBESTOR_L_INCOMPAT_BLOCK_REMAP | CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE
    );

    // Case 1: Regular clones from vol1 (--shared-fast-clone=false and template override)
    // must NOT inherit SHARED_FAST_CLONE (0x2) while preserving BLOCK_REMAP (0x1).
    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--shared-fast-clone=false",
        "vol1",
        "reg_child",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_ne!(
        fs::metadata(env.shared.join("reg_child")).unwrap().ino(),
        base_ino
    );
    assert_eq!(
        image_header(&env.local.join("reg_child")).local_incompat_features,
        CUBESTOR_L_INCOMPAT_BLOCK_REMAP,
        "regular clone must preserve BLOCK_REMAP and clear SHARED_FAST_CLONE"
    );

    let (rc, _, err) = run_cli(&[
        "clone",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--local-cache-policy=writeback",
        "vol1",
        "patched_child",
    ]);
    assert_eq!(rc, 0, "{err}");
    assert_ne!(
        fs::metadata(env.shared.join("patched_child"))
            .unwrap()
            .ino(),
        base_ino
    );
    assert_eq!(
        image_header(&env.local.join("patched_child")).local_incompat_features,
        CUBESTOR_L_INCOMPAT_BLOCK_REMAP,
        "template-patched clone must preserve BLOCK_REMAP and clear SHARED_FAST_CLONE"
    );

    // Case 2: Sync crash at `sync-after-shared-header` must NOT clear SHARED_FAST_CLONE
    // before the atomic final local header write!
    {
        let srv = env.start_server(false, false);
        let mut c = NbdTestClient::connect(&env.listen(), "vol1", false);
        assert_eq!(c.pwrite(0, &[0x99u8; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("vol1"));
    }
    let crashed = Command::new(cli_bin())
        .env("CUBESTOR_CRASH_AT", "sync-after-shared-header")
        .args([
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            "vol1",
        ])
        .output()
        .expect("spawn crashed sync");
    assert_eq!(crashed.status.code(), Some(99));
    // Still unsynced -> 0x2 MUST still be present!
    assert_eq!(
        image_header(&env.local.join("vol1")).local_incompat_features,
        CUBESTOR_L_INCOMPAT_BLOCK_REMAP | CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
        "crashed sync must retain CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE until SYNCED commits"
    );

    // Retry sync -> idempotent materialize + atomic SYNCED + clears 0x2 while keeping BLOCK_REMAP.
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "vol1",
    ]);
    assert_eq!(rc, 0, "retry sync after crash failed: {err}");
    assert_eq!(
        image_header(&env.local.join("vol1")).local_incompat_features,
        CUBESTOR_L_INCOMPAT_BLOCK_REMAP,
        "completed sync must clear SHARED_FAST_CLONE while keeping BLOCK_REMAP"
    );
}

#[test]
fn test_shared_fast_clone_concurrent_sync_and_clone_preserves_incompat_and_data() {
    use cubestor::backend::overlay::format::CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE;
    use std::os::unix::fs::MetadataExt;
    use std::sync::Barrier;

    let env = TestEnv::new("shared-fc-race-sync-clone");
    let local = env.local.to_str().unwrap();
    let shared = env.shared.to_str().unwrap();

    // Seed base with 2 baseline blocks.
    let (rc, _, err) = run_cli(&[
        "create",
        "--size",
        "1M",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    {
        let srv = env.start_server(false, false);
        let mut c = NbdTestClient::connect(&env.listen(), "base", false);
        assert_eq!(c.pwrite(0, &[0x11u8; 4096], 0), 0);
        assert_eq!(c.pwrite(4096, &[0x22u8; 4096], 0), 0);
        assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
        c.disconnect();
        srv.shutdown();
        wait_local_released(&env.local.join("base"));
    }
    let (rc, _, err) = run_cli(&[
        "sync",
        "--local-dir",
        local,
        "--shared-dir",
        shared,
        "--name",
        "base",
    ]);
    assert_eq!(rc, 0, "{err}");
    let base_bytes = fs::read(env.shared.join("base")).unwrap();

    for round in 0..4u8 {
        let src_name = format!("src_{round}");
        let dst_name = format!("dst_{round}");
        let (rc, _, err) = run_cli(&[
            "clone",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "base",
            &src_name,
        ]);
        assert_eq!(rc, 0, "{err}");
        // Write 64 distinct blocks (pages 2..66) to src_name.
        {
            let srv = env.start_server(false, false);
            let mut c = NbdTestClient::connect(&env.listen(), &src_name, false);
            for blk in 2..66u64 {
                let pat = (blk as u8).wrapping_add(round.wrapping_mul(17));
                assert_eq!(c.pwrite(blk * 4096, &[pat; 4096], 0), 0);
            }
            assert_eq!(c.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0), 0);
            c.disconnect();
            srv.shutdown();
            wait_local_released(&env.local.join(&src_name));
        }

        // Race `sync src_name` against `clone src_name dst_name`!
        let barrier = Arc::new(Barrier::new(2));
        let (sync_res, clone_res) = thread::scope(|s| {
            let b1 = Arc::clone(&barrier);
            let sn1 = src_name.clone();
            let h1 = s.spawn(move || {
                b1.wait();
                run_cli(&[
                    "sync",
                    "--local-dir",
                    local,
                    "--shared-dir",
                    shared,
                    "--name",
                    &sn1,
                ])
            });
            let b2 = Arc::clone(&barrier);
            let sn2 = src_name.clone();
            let dn2 = dst_name.clone();
            let h2 = s.spawn(move || {
                b2.wait();
                run_cli(&[
                    "clone",
                    "--local-dir",
                    local,
                    "--shared-dir",
                    shared,
                    &sn2,
                    &dn2,
                ])
            });
            (h1.join().unwrap(), h2.join().unwrap())
        });
        assert_eq!(sync_res.0, 0, "round {round} sync failed: {}", sync_res.2);
        assert_eq!(
            clone_res.0, 0,
            "round {round} clone failed: {}",
            clone_res.2
        );

        // Invariant 1: src is SYNCED with 0x2 cleared.
        assert_eq!(
            image_header(&env.local.join(&src_name)).local_incompat_features
                & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
            0
        );
        // Invariant 2: if shared/dst is hard-linked (nlink > 1), local/dst MUST carry 0x2!
        let dst_nlink = fs::metadata(env.shared.join(&dst_name)).unwrap().nlink();
        let dst_incompat = image_header(&env.local.join(&dst_name)).local_incompat_features
            & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE;
        if dst_nlink > 1 {
            assert_ne!(
                dst_incompat, 0,
                "round {round}: hard-linked shared/{dst_name} MUST keep local 0x2 incompat bit"
            );
        }

        // Invariant 3: dst reads back 100% intact (baseline + all 64 blocks), and syncs cleanly!
        {
            let srv = env.start_server(false, true);
            let mut c = NbdTestClient::connect(&env.listen(), &dst_name, true);
            assert_eq!(c.pread(0, 4096).unwrap(), vec![0x11u8; 4096]);
            assert_eq!(c.pread(4096, 4096).unwrap(), vec![0x22u8; 4096]);
            for blk in 2..66u64 {
                let pat = (blk as u8).wrapping_add(round.wrapping_mul(17));
                assert_eq!(
                    c.pread(blk * 4096, 4096).unwrap(),
                    vec![pat; 4096],
                    "round {round} block {blk} mismatch on dst"
                );
            }
            c.disconnect();
            srv.shutdown();
        }
        let (rc, _, err) = run_cli(&[
            "sync",
            "--local-dir",
            local,
            "--shared-dir",
            shared,
            "--name",
            &dst_name,
        ]);
        assert_eq!(rc, 0, "round {round} sync dst failed: {err}");
        assert_eq!(
            image_header(&env.local.join(&dst_name)).local_incompat_features
                & CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE,
            0
        );
    }
    assert_eq!(fs::read(env.shared.join("base")).unwrap(), base_bytes);
}
