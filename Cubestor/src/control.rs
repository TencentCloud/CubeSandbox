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

//! Daemon control socket.
//!
//! Frontends (NBD today, NVMe or ublk later) do not carry this protocol.
//! A client sends one line, `STATS` or `STATS <export>`, and receives a
//! snapshot of the process counters.

use std::fs;
use std::io::{self, Read, Write};
use std::net::{SocketAddr, TcpListener};
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::os::unix::fs::PermissionsExt;
use std::os::unix::net::{UnixListener, UnixStream};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::Arc;
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use crate::observe;
use crate::perf;

/// Stats listener. A filesystem path is a Unix socket. `ADDR:PORT` and
/// `tcp:ADDR:PORT` are TCP, and the address must be loopback.
#[derive(Clone, Debug)]
pub enum ListenAddr {
    Unix(PathBuf),
    Tcp(SocketAddr),
}

impl ListenAddr {
    pub fn to_string_lossy(&self) -> String {
        match self {
            ListenAddr::Unix(path) => path.to_string_lossy().into_owned(),
            ListenAddr::Tcp(addr) => addr.to_string(),
        }
    }
}

pub fn parse_endpoint(raw: &str) -> Result<ListenAddr, String> {
    let raw = raw.trim();
    if raw.is_empty() {
        return Err("address is empty".into());
    }
    if let Some(path) = raw.strip_prefix("unix:") {
        let path = path.strip_prefix("//").unwrap_or(path);
        if path.is_empty() {
            return Err(format!("invalid unix address '{raw}'"));
        }
        return Ok(ListenAddr::Unix(PathBuf::from(path)));
    }
    let tcp = raw.strip_prefix("tcp:").unwrap_or(raw);
    if let Ok(addr) = tcp.parse::<SocketAddr>() {
        if !addr.ip().is_loopback() {
            return Err(format!("tcp address '{raw}' must be loopback"));
        }
        return Ok(ListenAddr::Tcp(addr));
    }
    if raw.contains(':') && !raw.starts_with('/') {
        return Err(format!("invalid address '{raw}'"));
    }
    Ok(ListenAddr::Unix(PathBuf::from(raw)))
}

const MAX_CONTROL_CLIENTS: usize = 4;

pub struct ControlServer {
    stop: Arc<AtomicBool>,
    clients: Arc<AtomicUsize>,
    bound: ListenAddr,
    unix_path: Option<PathBuf>,
    wake_write: Option<OwnedFd>,
    thread: Option<JoinHandle<()>>,
}

impl ControlServer {
    pub fn start(addr: ListenAddr) -> Result<Self, String> {
        match addr {
            ListenAddr::Unix(path) => start_unix(path),
            ListenAddr::Tcp(addr) => start_tcp(addr),
        }
    }

    pub fn bound(&self) -> &ListenAddr {
        &self.bound
    }

    pub fn shutdown(mut self) {
        self.shutdown_inner();
    }

    fn shutdown_inner(&mut self) {
        self.stop.store(true, Ordering::Release);
        if let Some(wake) = self.wake_write.take() {
            let one = 1u8;
            // SAFETY: `wake` is a valid open pipe fd and `&one` points to 1 readable byte.
            unsafe {
                libc::write(
                    wake.as_raw_fd(),
                    &one as *const u8 as *const libc::c_void,
                    1,
                );
            }
        }
        if let Some(thread) = self.thread.take() {
            let _ = thread.join();
        }
        let started = Instant::now();
        while self.clients.load(Ordering::Acquire) > 0 && started.elapsed() < Duration::from_secs(3)
        {
            thread::sleep(Duration::from_millis(10));
        }
        if let Some(path) = self.unix_path.take() {
            let _ = fs::remove_file(path);
        }
    }
}

fn start_unix(path: PathBuf) -> Result<ControlServer, String> {
    match UnixStream::connect(&path) {
        Ok(_) => {
            return Err(format!(
                "control socket {} is already in use",
                path.display()
            ));
        }
        Err(err)
            if matches!(
                err.raw_os_error(),
                Some(libc::ENOENT) | Some(libc::ECONNREFUSED)
            ) =>
        {
            let _ = fs::remove_file(&path);
        }
        Err(err) => {
            return Err(format!("check control socket {}: {err}", path.display()));
        }
    }
    let listener = UnixListener::bind(&path)
        .map_err(|e| format!("bind control socket {}: {e}", path.display()))?;
    if let Err(err) = fs::set_permissions(&path, fs::Permissions::from_mode(0o600)) {
        drop(listener);
        let _ = fs::remove_file(&path);
        return Err(format!("chmod control socket {}: {err}", path.display()));
    }
    listener
        .set_nonblocking(true)
        .map_err(|e| format!("control socket nonblocking: {e}"))?;
    let fd = listener.as_raw_fd();
    observe::info(format_args!("control socket {}", path.display()));
    let clients = Arc::new(AtomicUsize::new(0));
    spawn_control(
        fd,
        ListenAddr::Unix(path.clone()),
        Some(path),
        Arc::clone(&clients),
        clients,
        move || listener.accept().map(|(stream, _)| stream),
    )
}

fn start_tcp(addr: SocketAddr) -> Result<ControlServer, String> {
    let listener =
        TcpListener::bind(addr).map_err(|e| format!("bind control socket {addr}: {e}"))?;
    listener
        .set_nonblocking(true)
        .map_err(|e| format!("control socket nonblocking: {e}"))?;
    let bound = listener
        .local_addr()
        .map_err(|e| format!("control local_addr: {e}"))?;
    let fd = listener.as_raw_fd();
    observe::info(format_args!("control socket {bound}"));
    let clients = Arc::new(AtomicUsize::new(0));
    spawn_control(
        fd,
        ListenAddr::Tcp(bound),
        None,
        Arc::clone(&clients),
        clients,
        move || listener.accept().map(|(stream, _)| stream),
    )
}

fn spawn_control<S, F>(
    listener_fd: RawFd,
    bound: ListenAddr,
    unix_path: Option<PathBuf>,
    clients: Arc<AtomicUsize>,
    clients_thread: Arc<AtomicUsize>,
    accept: F,
) -> Result<ControlServer, String>
where
    S: Read + Write + AsRawFd + Send + 'static,
    F: FnMut() -> io::Result<S> + Send + 'static,
{
    let mut fds = [-1 as RawFd; 2];
    // SAFETY: `fds` is a valid 2-element array for `pipe2` to populate.
    if unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC | libc::O_NONBLOCK) } < 0 {
        if let Some(path) = &unix_path {
            let _ = fs::remove_file(path);
        }
        return Err(format!("pipe2: {}", io::Error::last_os_error()));
    }
    // SAFETY: `pipe2` succeeded, returning two newly opened fds owned exclusively here.
    let wake_read = unsafe { OwnedFd::from_raw_fd(fds[0]) };
    let wake_write = unsafe { OwnedFd::from_raw_fd(fds[1]) };
    let stop = Arc::new(AtomicBool::new(false));
    let stop_thread = Arc::clone(&stop);
    let thread = thread::Builder::new()
        .name("cubestord-control".to_string())
        .spawn(move || accept_loop(listener_fd, wake_read, stop_thread, clients_thread, accept))
        .map_err(|e| format!("spawn control thread: {e}"))?;
    Ok(ControlServer {
        stop,
        clients,
        bound,
        unix_path,
        wake_write: Some(wake_write),
        thread: Some(thread),
    })
}

impl Drop for ControlServer {
    fn drop(&mut self) {
        self.shutdown_inner();
    }
}

fn accept_loop<S, F>(
    listener_fd: RawFd,
    wake: OwnedFd,
    stop: Arc<AtomicBool>,
    clients: Arc<AtomicUsize>,
    mut accept: F,
) where
    S: Read + Write + AsRawFd + Send + 'static,
    F: FnMut() -> io::Result<S>,
{
    let mut pfds = [
        libc::pollfd {
            fd: listener_fd,
            events: libc::POLLIN,
            revents: 0,
        },
        libc::pollfd {
            fd: wake.as_raw_fd(),
            events: libc::POLLIN,
            revents: 0,
        },
    ];
    loop {
        pfds[0].revents = 0;
        pfds[1].revents = 0;
        // SAFETY: `pfds` contains 2 valid `pollfd` structs.
        let rc = unsafe { libc::poll(pfds.as_mut_ptr(), 2, -1) };
        if rc < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            break;
        }
        if stop.load(Ordering::Acquire) || (pfds[1].revents & libc::POLLIN) != 0 {
            break;
        }
        if (pfds[0].revents & libc::POLLIN) == 0 {
            continue;
        }
        loop {
            match accept() {
                Ok(stream) => spawn_client(stream, Arc::clone(&clients)),
                Err(err) if err.kind() == io::ErrorKind::WouldBlock => break,
                Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
                Err(_) => break,
            }
        }
    }
}

fn set_io_timeout(fd: RawFd) {
    let tv = libc::timeval {
        tv_sec: 2,
        tv_usec: 0,
    };
    let len = std::mem::size_of::<libc::timeval>() as libc::socklen_t;
    // SAFETY: `&tv` points to a valid `libc::timeval` of size `len`; kernel validates `fd`.
    unsafe {
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_RCVTIMEO,
            &tv as *const libc::timeval as *const libc::c_void,
            len,
        );
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_SNDTIMEO,
            &tv as *const libc::timeval as *const libc::c_void,
            len,
        );
    }
}

fn spawn_client<S>(stream: S, clients: Arc<AtomicUsize>)
where
    S: Read + Write + AsRawFd + Send + 'static,
{
    let mut current = clients.load(Ordering::Relaxed);
    loop {
        if current >= MAX_CONTROL_CLIENTS {
            return;
        }
        match clients.compare_exchange_weak(
            current,
            current + 1,
            Ordering::AcqRel,
            Ordering::Acquire,
        ) {
            Ok(_) => break,
            Err(observed) => current = observed,
        }
    }
    let permit = ClientPermit(clients);
    let _ = thread::Builder::new()
        .name("cubestord-control-io".to_string())
        .spawn(move || {
            serve(stream);
            drop(permit);
        });
}

struct ClientPermit(Arc<AtomicUsize>);

impl Drop for ClientPermit {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::AcqRel);
    }
}

fn serve<S: Read + Write + AsRawFd>(mut stream: S) {
    set_io_timeout(stream.as_raw_fd());
    let mut buf = [0u8; 1024];
    let mut n = 0usize;
    while n < buf.len() {
        match stream.read(&mut buf[n..]) {
            Ok(0) => break,
            Ok(got) => {
                n += got;
                if buf[..n].contains(&b'\n') {
                    break;
                }
            }
            Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
            Err(_) => return,
        }
    }
    let line = String::from_utf8_lossy(&buf[..n]);
    let line = line.trim();
    let reply = if let Some(rest) = line.strip_prefix("STATS") {
        let export = rest.trim();
        let export = if export.is_empty() {
            None
        } else {
            Some(export)
        };
        match observe::control_snapshot(export) {
            Ok(body) => body,
            Err(err) => format!("error {err}\n"),
        }
    } else if line == "PERF" || line.starts_with("PERF ") {
        let arg = line.strip_prefix("PERF").unwrap_or("").trim();
        match arg {
            "" | "all" => perf::control_snapshot(None),
            "ON" | "on" => {
                perf::set_enabled(true);
                "ok\nenabled 1\nend\n".to_string()
            }
            "OFF" | "off" => {
                perf::set_enabled(false);
                "ok\nenabled 0\nend\n".to_string()
            }
            "RESET" | "reset" => {
                perf::reset_all();
                "ok\nreset 1\nend\n".to_string()
            }
            other => match perf::OpKind::parse(other) {
                Some(op) => perf::control_snapshot(Some(op)),
                None => format!("error invalid perf argument '{other}'\n"),
            },
        }
    } else {
        "error unknown command\n".to_string()
    };
    let _ = stream.write_all(reply.as_bytes());
}

pub fn control_path_beside(listen: &Path) -> PathBuf {
    let mut os = listen.as_os_str().to_os_string();
    os.push(".ctl");
    PathBuf::from(os)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::{Read, Write};
    use std::net::TcpStream;
    use std::thread;
    use std::time::Duration;

    #[test]
    fn endpoint_accepts_unix_path_or_loopback_tcp() {
        match parse_endpoint("/run/cubestord.ctl").unwrap() {
            ListenAddr::Unix(path) => assert_eq!(path, PathBuf::from("/run/cubestord.ctl")),
            ListenAddr::Tcp(_) => panic!("path became tcp"),
        }
        match parse_endpoint("unix:///run/cubestord.ctl").unwrap() {
            ListenAddr::Unix(path) => assert_eq!(path, PathBuf::from("/run/cubestord.ctl")),
            ListenAddr::Tcp(_) => panic!("unix prefix became tcp"),
        }
        match parse_endpoint("127.0.0.1:9100").unwrap() {
            ListenAddr::Tcp(addr) => assert_eq!(addr.to_string(), "127.0.0.1:9100"),
            ListenAddr::Unix(_) => panic!("tcp address became a path"),
        }
        match parse_endpoint("tcp:127.0.0.1:9100").unwrap() {
            ListenAddr::Tcp(addr) => assert_eq!(addr.port(), 9100),
            ListenAddr::Unix(_) => panic!("tcp prefix became a path"),
        }
        assert!(parse_endpoint("10.0.0.1:9100").is_err());
    }

    #[test]
    fn stats_answers_on_tcp_loopback() {
        let server = ControlServer::start(parse_endpoint("127.0.0.1:0").unwrap()).unwrap();
        let ListenAddr::Tcp(addr) = *server.bound() else {
            panic!("bound address is not tcp");
        };
        let mut stream = TcpStream::connect(addr).unwrap();
        stream.write_all(b"STATS\n").unwrap();
        let mut buf = String::new();
        stream.read_to_string(&mut buf).unwrap();
        assert!(buf.starts_with("ok\n"), "{buf}");
        drop(server);
    }

    #[test]
    fn perf_control_toggles_and_snapshots() {
        let _guard = crate::perf::test_lock();
        let prev = crate::perf::enabled();
        let server = ControlServer::start(parse_endpoint("127.0.0.1:0").unwrap()).unwrap();
        let ListenAddr::Tcp(addr) = *server.bound() else {
            panic!("bound address is not tcp");
        };
        let send = |cmd: &str| {
            let mut stream = TcpStream::connect(addr).unwrap();
            stream.write_all(cmd.as_bytes()).unwrap();
            let mut body = String::new();
            stream.read_to_string(&mut body).unwrap();
            body
        };

        assert!(send("PERF ON\n").contains("enabled 1\n"));
        assert!(crate::perf::enabled());
        let snap = send("PERF\n");
        assert!(snap.starts_with("ok\nenabled 1\n"), "{snap}");
        assert!(send("PERF RESET\n").contains("reset 1\n"));
        assert!(send("PERF OFF\n").contains("enabled 0\n"));
        assert!(!crate::perf::enabled());
        assert!(send("PERF bogus\n").starts_with("error "));

        crate::perf::set_enabled(prev);
        drop(server);
    }

    #[test]
    fn extra_control_client_is_closed() {
        let server = ControlServer::start(parse_endpoint("127.0.0.1:0").unwrap()).unwrap();
        let ListenAddr::Tcp(addr) = *server.bound() else {
            panic!("bound address is not tcp");
        };
        let mut held = Vec::new();
        for _ in 0..4 {
            let stream = TcpStream::connect(addr).unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            held.push(stream);
        }
        thread::sleep(Duration::from_millis(100));
        let mut extra = TcpStream::connect(addr).unwrap();
        extra
            .set_read_timeout(Some(Duration::from_millis(300)))
            .unwrap();
        let mut buf = [0u8; 8];
        assert_eq!(extra.read(&mut buf).unwrap(), 0);
        held[0].write_all(b"STATS\n").unwrap();
        let mut body = String::new();
        held[0].read_to_string(&mut body).unwrap();
        assert!(body.starts_with("ok\n"), "{body}");
        drop(extra);
        drop(held);
        drop(server);
    }
}
