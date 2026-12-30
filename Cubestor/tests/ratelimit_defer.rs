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

//! A throttled connection must not stall the worker's other connections.

use std::fs;
use std::io::{Read, Write};
use std::net::TcpStream;
use std::path::PathBuf;
use std::sync::Arc;
use std::thread;
use std::time::{Duration, Instant};

use cubestor::backend::local::{self, LocalBackend};
use cubestor::core::Backend;
use cubestor::frontend::nbd::protocol::{
    NBD_CMD_READ, NBD_FLAG_C_FIXED_NEWSTYLE, NBD_FLAG_C_NO_ZEROES, NBD_INFO_EXPORT, NBD_MAGIC,
    NBD_NEW_VERSION, NBD_OPT_GO, NBD_REP_ACK, NBD_REP_INFO, NBD_REP_MAGIC, NBD_REQUEST_MAGIC,
    NBD_SIMPLE_REPLY_MAGIC,
};
use cubestor::ratelimit::RwLimit;
use cubestor::{NbdConfig, NbdServer};

fn scratch() -> PathBuf {
    let dir = PathBuf::from(format!(
        "/tmp/cubestor-ratelimit-defer-{}-{}",
        std::process::id(),
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos()
    ));
    let _ = fs::remove_dir_all(&dir);
    fs::create_dir_all(&dir).unwrap();
    dir
}

struct Client {
    sock: TcpStream,
}

impl Client {
    fn connect(addr: &str, export: &str) -> Self {
        let mut sock = TcpStream::connect(addr).unwrap();
        sock.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
        sock.set_write_timeout(Some(Duration::from_secs(3)))
            .unwrap();
        let mut init = [0u8; 18];
        sock.read_exact(&mut init).unwrap();
        assert_eq!(
            u64::from_be_bytes(init[0..8].try_into().unwrap()),
            NBD_MAGIC
        );
        let flags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
        sock.write_all(&flags.to_be_bytes()).unwrap();
        let name = export.as_bytes();
        let mut go = Vec::new();
        go.extend_from_slice(&(name.len() as u32).to_be_bytes());
        go.extend_from_slice(name);
        go.extend_from_slice(&0u16.to_be_bytes());
        send_opt(&mut sock, NBD_OPT_GO, &go);
        loop {
            let (rep, body) = recv_opt(&mut sock);
            if rep == NBD_REP_ACK {
                break;
            }
            assert_eq!(rep & 0x8000_0000, 0, "go failed {rep:#x}");
            if rep == NBD_REP_INFO && body.len() >= 12 {
                let info = u16::from_be_bytes([body[0], body[1]]);
                assert_eq!(info, NBD_INFO_EXPORT);
            }
        }
        Self { sock }
    }

    fn read_page(&mut self) -> Duration {
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_READ.to_be_bytes());
        req[8..16].copy_from_slice(&7u64.to_be_bytes());
        req[24..28].copy_from_slice(&4096u32.to_be_bytes());
        let started = Instant::now();
        self.sock.write_all(&req).unwrap();
        let mut hdr = [0u8; 16];
        self.sock.read_exact(&mut hdr).unwrap();
        assert_eq!(
            u32::from_be_bytes(hdr[0..4].try_into().unwrap()),
            NBD_SIMPLE_REPLY_MAGIC
        );
        assert_eq!(u32::from_be_bytes(hdr[4..8].try_into().unwrap()), 0);
        let mut buf = [0u8; 4096];
        self.sock.read_exact(&mut buf).unwrap();
        started.elapsed()
    }
}

fn send_opt(sock: &mut TcpStream, opt: u32, data: &[u8]) {
    let mut hdr = [0u8; 16];
    hdr[0..8].copy_from_slice(&NBD_NEW_VERSION.to_be_bytes());
    hdr[8..12].copy_from_slice(&opt.to_be_bytes());
    hdr[12..16].copy_from_slice(&(data.len() as u32).to_be_bytes());
    sock.write_all(&hdr).unwrap();
    sock.write_all(data).unwrap();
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

#[test]
fn one_worker_does_not_sleep_on_a_throttled_volume() {
    let dir = scratch();
    local::create(&dir, "a", 1024 * 1024, 0, 4096).unwrap();
    local::create(&dir, "b", 1024 * 1024, 0, 4096).unwrap();
    let backend =
        LocalBackend::open_with_limits(&dir, false, RwLimit::new(2, 0, 0, 0), RwLimit::unlimited())
            .unwrap();
    let server = NbdServer::start(
        NbdConfig {
            listen: "127.0.0.1:0".parse().unwrap(),
            threads: Some(1),
            conn_batch: 1,
            readonly: false,
            max_io_size: None,
        },
        Arc::new(backend) as Arc<dyn Backend>,
    )
    .unwrap();
    let addr = server.listen_addr().to_string();

    let mut a = Client::connect(&addr, "a");
    let mut b = Client::connect(&addr, "b");
    assert!(a.read_page() < Duration::from_millis(200));
    assert!(a.read_page() < Duration::from_millis(200));

    let slow = thread::spawn(move || a.read_page());
    thread::sleep(Duration::from_millis(30));
    let other = b.read_page();
    let waited = slow.join().unwrap();

    assert!(
        other < Duration::from_millis(100),
        "the other volume waited behind the worker sleep: {other:?}"
    );
    assert!(
        waited > Duration::from_millis(300),
        "the throttled read should still wait for tokens, took {waited:?}"
    );

    server.shutdown();
    let _ = fs::remove_dir_all(&dir);
}
