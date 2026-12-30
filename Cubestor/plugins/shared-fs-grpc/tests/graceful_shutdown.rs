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

use std::fs::{self, File, OpenOptions};
use std::io::{self, BufRead, BufReader};
use std::net::SocketAddr;
use std::os::fd::AsRawFd;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, ExitStatus, Stdio};
use std::sync::mpsc;
use std::time::{Duration, Instant};

use cubestor_shared_fs_grpc::BlockingClient;

const TIMEOUT: Duration = Duration::from_secs(5);
const POLL_INTERVAL: Duration = Duration::from_millis(10);
const READY_PREFIX: &str = "cubestor-shared-fs-grpc listening on ";

struct TempDir {
    path: PathBuf,
}

impl TempDir {
    fn new(label: &str) -> Self {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let path = std::env::temp_dir().join(format!(
            "cubestor-grpc-{label}-{}-{stamp}",
            std::process::id()
        ));
        fs::create_dir_all(&path).expect("create temp dir");
        Self { path }
    }

    fn path(&self) -> &Path {
        &self.path
    }
}

impl Drop for TempDir {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.path);
    }
}

struct DaemonGuard {
    child: Child,
    addr: SocketAddr,
}

impl DaemonGuard {
    fn spawn(dir: &Path) -> Self {
        let mut child = Command::new(env!("CARGO_BIN_EXE_cubestor-shared-fs-grpc"))
            .arg("--dir")
            .arg(dir)
            .arg("--listen")
            .arg("127.0.0.1:0")
            .stdout(Stdio::null())
            .stderr(Stdio::piped())
            .spawn()
            .expect("spawn cubestor-shared-fs-grpc");

        let stderr = child.stderr.take().expect("stderr piped");
        let mut guard = Self {
            child,
            addr: SocketAddr::from(([127, 0, 0, 1], 0)),
        };
        let (tx, rx) = mpsc::channel();
        std::thread::spawn(move || {
            let mut reader = BufReader::new(stderr);
            let mut line = String::new();
            let mut sent = false;
            loop {
                line.clear();
                match reader.read_line(&mut line) {
                    Ok(0) | Err(_) => break,
                    Ok(_) => {
                        if !sent {
                            if let Some(rest) = line.strip_prefix(READY_PREFIX) {
                                if let Some(addr_str) = rest.split_whitespace().next() {
                                    if let Ok(addr) = addr_str.parse::<SocketAddr>() {
                                        let _ = tx.send(addr);
                                        sent = true;
                                    }
                                }
                            }
                        }
                    }
                }
            }
        });

        guard.addr = rx
            .recv_timeout(TIMEOUT)
            .expect("timed out waiting for cubestor-shared-fs-grpc readiness line");
        guard
    }

    fn pid(&self) -> i32 {
        self.child.id() as i32
    }

    fn addr(&self) -> SocketAddr {
        self.addr
    }

    fn send_signal(&self, sig: i32) {
        // SAFETY: `self.pid()` is a live child process owned by this guard.
        let rc = unsafe { libc::kill(self.pid(), sig) };
        assert_eq!(
            rc,
            0,
            "kill({}, {sig}) failed: {}",
            self.pid(),
            io::Error::last_os_error()
        );
    }

    fn try_wait(&mut self) -> io::Result<Option<ExitStatus>> {
        self.child.try_wait()
    }

    fn wait_with_timeout(&mut self, timeout: Duration) -> ExitStatus {
        let deadline = Instant::now() + timeout;
        loop {
            if let Some(status) = self.child.try_wait().expect("try_wait child") {
                return status;
            }
            assert!(
                Instant::now() < deadline,
                "timed out waiting for cubestor-shared-fs-grpc (pid {}) to exit",
                self.pid()
            );
            std::thread::sleep(POLL_INTERVAL);
        }
    }
}

impl Drop for DaemonGuard {
    fn drop(&mut self) {
        if let Ok(None) = self.child.try_wait() {
            let _ = self.child.kill();
            let _ = self.child.wait();
        }
    }
}

fn flock_exclusive(file: &File) {
    // SAFETY: `file` is a valid open file descriptor.
    let rc = unsafe { libc::flock(file.as_raw_fd(), libc::LOCK_EX) };
    assert_eq!(
        rc,
        0,
        "flock LOCK_EX failed: {}",
        io::Error::last_os_error()
    );
}

fn wait_until_thread_in_flock(pid: i32, timeout: Duration) {
    let task_dir = PathBuf::from(format!("/proc/{pid}/task"));
    let target_syscall = libc::SYS_flock.to_string();
    let deadline = Instant::now() + timeout;
    loop {
        if let Ok(entries) = fs::read_dir(&task_dir) {
            for entry in entries.flatten() {
                let syscall_path = entry.path().join("syscall");
                if let Ok(contents) = fs::read_to_string(&syscall_path) {
                    if contents.split_whitespace().next() == Some(target_syscall.as_str()) {
                        return;
                    }
                }
            }
        }
        assert!(
            Instant::now() < deadline,
            "timed out waiting for daemon pid {pid} to enter blocking flock RPC"
        );
        std::thread::sleep(POLL_INTERVAL);
    }
}

fn wait_until_probe_rejected(probe: &BlockingClient, timeout: Duration) {
    let deadline = Instant::now() + timeout;
    loop {
        if probe.capabilities().is_err() {
            return;
        }
        assert!(
            Instant::now() < deadline,
            "timed out waiting for daemon to reject new RPCs after SIGTERM"
        );
        std::thread::sleep(POLL_INTERVAL);
    }
}

#[test]
fn sigterm_drains_in_flight_rpc_and_exits_zero() {
    let dir = TempDir::new("sigterm-drain");
    let vol_path = dir.path().join("vol");
    fs::write(&vol_path, vec![0u8; 4096]).expect("write volume");

    // Hold an exclusive flock in the test process so the server's blocking
    // LockVolume RPC stays deterministically in-flight until we release it.
    let held_lock = OpenOptions::new()
        .read(true)
        .write(true)
        .open(&vol_path)
        .expect("open volume for flock");
    flock_exclusive(&held_lock);

    let mut daemon = DaemonGuard::spawn(dir.path());
    let endpoint = format!("http://{}", daemon.addr());
    let client = BlockingClient::connect(&endpoint).expect("connect");
    let probe =
        BlockingClient::connect_with_timeout(&endpoint, Duration::from_millis(100)).expect("probe");
    probe
        .capabilities()
        .expect("probe should succeed before SIGTERM");
    let vol_id = client.open_volume("vol", true).expect("open_volume");

    let (rpc_tx, rpc_rx) = mpsc::channel();
    let rpc_client = client.clone();
    let rpc_thread = std::thread::spawn(move || {
        let res = rpc_client.lock_volume(vol_id, false);
        let _ = rpc_tx.send(res);
    });

    // Wait until the server thread is actually blocked inside flock(2).
    wait_until_thread_in_flock(daemon.pid(), TIMEOUT);

    // Trigger graceful shutdown while LockVolume is in-flight.
    daemon.send_signal(libc::SIGTERM);

    // Confirm tonic received SIGTERM and entered graceful drain (idle probe
    // connection receives GOAWAY and new RPCs fail), while keeping the process
    // alive to drain the in-flight RPC.
    wait_until_probe_rejected(&probe, TIMEOUT);
    assert!(
        daemon.try_wait().expect("try_wait").is_none(),
        "daemon exited before in-flight RPC drained"
    );
    assert!(
        rpc_rx.try_recv().is_err(),
        "in-flight LockVolume RPC should still be blocked while flock is held"
    );

    // Release the flock so the in-flight RPC can finish.
    drop(held_lock);

    let rpc_res = rpc_rx
        .recv_timeout(TIMEOUT)
        .expect("timed out waiting for in-flight LockVolume RPC to complete");
    assert!(
        rpc_res.is_ok(),
        "in-flight LockVolume RPC should succeed during graceful drain, got: {rpc_res:?}"
    );
    rpc_thread.join().expect("join rpc thread");

    // Once all in-flight RPCs complete, the daemon must exit cleanly with 0.
    let status = daemon.wait_with_timeout(TIMEOUT);
    assert_eq!(
        status.code(),
        Some(0),
        "expected exit code 0 after SIGTERM drain, got: {status}"
    );

    drop(probe);
    drop(client);
}

#[test]
fn sigterm_and_sigint_immediately_after_readiness_exit_zero() {
    for (name, sig) in [("sigterm", libc::SIGTERM), ("sigint", libc::SIGINT)] {
        let dir = TempDir::new(name);
        let mut daemon = DaemonGuard::spawn(dir.path());
        daemon.send_signal(sig);
        let status = daemon.wait_with_timeout(TIMEOUT);
        assert_eq!(
            status.code(),
            Some(0),
            "expected exit code 0 on {name} immediately after readiness, got: {status}"
        );
    }
}

#[test]
fn second_sigterm_forces_immediate_exit_while_draining() {
    let dir = TempDir::new("second-sigterm");
    let vol_path = dir.path().join("vol");
    fs::write(&vol_path, vec![0u8; 4096]).expect("write volume");

    let held_lock = OpenOptions::new()
        .read(true)
        .write(true)
        .open(&vol_path)
        .expect("open volume for flock");
    flock_exclusive(&held_lock);

    let mut daemon = DaemonGuard::spawn(dir.path());
    let endpoint = format!("http://{}", daemon.addr());
    let client = BlockingClient::connect(&endpoint).expect("connect");
    let probe =
        BlockingClient::connect_with_timeout(&endpoint, Duration::from_millis(100)).expect("probe");
    probe
        .capabilities()
        .expect("probe should succeed before SIGTERM");
    let vol_id = client.open_volume("vol", true).expect("open_volume");

    let (rpc_tx, rpc_rx) = mpsc::channel();
    let rpc_client = client.clone();
    let rpc_thread = std::thread::spawn(move || {
        let res = rpc_client.lock_volume(vol_id, false);
        let _ = rpc_tx.send(res);
    });

    wait_until_thread_in_flock(daemon.pid(), TIMEOUT);

    daemon.send_signal(libc::SIGTERM);
    wait_until_probe_rejected(&probe, TIMEOUT);
    assert!(
        daemon.try_wait().expect("try_wait").is_none(),
        "daemon exited before second SIGTERM"
    );

    // Send a second SIGTERM while the blocking flock is still held.
    daemon.send_signal(libc::SIGTERM);

    let status = daemon.wait_with_timeout(TIMEOUT);
    assert_eq!(
        status.code(),
        Some(128 + libc::SIGTERM),
        "expected forced exit code {} on second SIGTERM, got: {status}",
        128 + libc::SIGTERM
    );

    drop(held_lock);
    let rpc_res = rpc_rx
        .recv_timeout(TIMEOUT)
        .expect("rpc thread finishes after force exit");
    assert!(
        rpc_res.is_err(),
        "expected in-flight RPC error after forced exit, got: {rpc_res:?}"
    );
    rpc_thread.join().expect("join rpc thread");

    drop(probe);
    drop(client);
}
