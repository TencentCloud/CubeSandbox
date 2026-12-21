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

use crate::backend::overlay::format::{CUBESTOR_L_F_READONLY, CUBESTOR_L_F_RECLAIMABLE};
use crate::core::Backend;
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
        Self::start_with_backend(addr, None)
    }

    pub fn start_with_backend(
        addr: ListenAddr,
        backend: Option<Arc<dyn Backend>>,
    ) -> Result<Self, String> {
        match addr {
            ListenAddr::Unix(path) => start_unix(path, backend),
            ListenAddr::Tcp(addr) => start_tcp(addr, backend),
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

fn start_unix(path: PathBuf, backend: Option<Arc<dyn Backend>>) -> Result<ControlServer, String> {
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
        backend,
        move || listener.accept().map(|(stream, _)| stream),
    )
}

fn start_tcp(addr: SocketAddr, backend: Option<Arc<dyn Backend>>) -> Result<ControlServer, String> {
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
        backend,
        move || listener.accept().map(|(stream, _)| stream),
    )
}

fn spawn_control<S, F>(
    listener_fd: RawFd,
    bound: ListenAddr,
    unix_path: Option<PathBuf>,
    clients: Arc<AtomicUsize>,
    clients_thread: Arc<AtomicUsize>,
    backend: Option<Arc<dyn Backend>>,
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
    let allow_mutate = unix_path.is_some();
    let thread = thread::Builder::new()
        .name("cubestord-control".to_string())
        .spawn(move || {
            accept_loop(
                listener_fd,
                wake_read,
                stop_thread,
                clients_thread,
                backend,
                allow_mutate,
                accept,
            )
        })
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
    backend: Option<Arc<dyn Backend>>,
    allow_mutate: bool,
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
                Ok(stream) => {
                    spawn_client(stream, Arc::clone(&clients), backend.clone(), allow_mutate)
                }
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

fn spawn_client<S>(
    stream: S,
    clients: Arc<AtomicUsize>,
    backend: Option<Arc<dyn Backend>>,
    allow_mutate: bool,
) where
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
            serve(stream, backend.as_deref(), allow_mutate);
            drop(permit);
        });
}

struct ClientPermit(Arc<AtomicUsize>);

impl Drop for ClientPermit {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::AcqRel);
    }
}

fn handle_set_local_flags(rest: &str, backend: Option<&dyn Backend>) -> String {
    let mut parts = rest.split_whitespace();
    let Some(export_name) = parts.next() else {
        return "error SET_LOCAL_FLAGS requires export name and flags\n".to_string();
    };
    let mut mask: u64 = 0;
    for token in parts {
        match token {
            "readonly" => mask |= CUBESTOR_L_F_READONLY,
            "reclaimable" => mask |= CUBESTOR_L_F_RECLAIMABLE,
            other => return format!("error unknown local flag '{other}'\n"),
        }
    }
    if mask == 0 {
        return "error SET_LOCAL_FLAGS requires at least one flag (readonly, reclaimable)\n"
            .to_string();
    }
    let Some(backend) = backend else {
        return "error backend does not support SET_LOCAL_FLAGS\n".to_string();
    };
    match backend.set_local_flags(export_name, mask) {
        Ok(()) => "ok\nupdated 1\nend\n".to_string(),
        Err(err) => {
            let msg = err.message.replace(['\r', '\n'], " ");
            format!("error errno={} {msg}\n", err.errno)
        }
    }
}

fn serve<S: Read + Write + AsRawFd>(
    mut stream: S,
    backend: Option<&dyn Backend>,
    allow_mutate: bool,
) {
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
    } else if line == "SET_LOCAL_FLAGS" || line.starts_with("SET_LOCAL_FLAGS ") {
        if !allow_mutate {
            format!(
                "error errno={} SET_LOCAL_FLAGS requires a Unix control socket\n",
                libc::EACCES
            )
        } else if let Some(rest) = line.strip_prefix("SET_LOCAL_FLAGS ") {
            handle_set_local_flags(rest, backend)
        } else {
            "error SET_LOCAL_FLAGS requires export name and flags\n".to_string()
        }
    } else {
        "error unknown command\n".to_string()
    };
    let _ = stream.write_all(reply.as_bytes());
}

pub const DEFAULT_CONTROL_DIR: &str = "/run/cubestor/control";

fn default_control_dir_for(
    euid: u32,
    xdg_runtime_dir: Option<&std::ffi::OsStr>,
    temp_dir: &Path,
) -> PathBuf {
    if euid == 0 {
        return PathBuf::from(DEFAULT_CONTROL_DIR);
    }
    if let Some(dir) = xdg_runtime_dir
        .filter(|v| !v.is_empty())
        .map(Path::new)
        .filter(|p| p.is_absolute())
    {
        return dir.join("cubestor").join("control");
    }
    let tmp = if temp_dir.is_absolute() {
        temp_dir
    } else {
        Path::new("/tmp")
    };
    tmp.join(format!("cubestor-control-{euid}"))
}

/// Default directory for auto-derived control sockets.
///
/// Root uses `/run/cubestor/control`; non-root processes fall back to
/// `$XDG_RUNTIME_DIR/cubestor/control` or `$TMPDIR/cubestor-control-<uid>` so
/// the mandatory control socket remains writable without root privileges.
pub fn default_control_dir() -> PathBuf {
    // SAFETY: `geteuid` has no preconditions and is always safe.
    let euid = unsafe { libc::geteuid() };
    let xdg = std::env::var_os("XDG_RUNTIME_DIR");
    default_control_dir_for(euid, xdg.as_deref(), &std::env::temp_dir())
}

/// Create and validate the auto-derived control socket directory.
///
/// Rejects relative paths, symlinks, and non-directories. When running
/// non-root (`euid != 0`), enforces ownership by the current effective UID and
/// mode `0700` (no group/other bits), returning an error instead of binding
/// inside an untrusted directory (e.g. a pre-created path in shared `/tmp`).
pub fn ensure_default_control_dir(dir: &Path) -> Result<(), String> {
    // SAFETY: `geteuid` has no preconditions and is always safe.
    let euid = unsafe { libc::geteuid() };
    ensure_default_control_dir_for(dir, euid)
}

fn ensure_default_control_dir_for(dir: &Path, euid: u32) -> Result<(), String> {
    use std::os::unix::fs::MetadataExt;

    if !dir.is_absolute() {
        return Err(format!(
            "control socket dir {} must be an absolute path",
            dir.display()
        ));
    }
    match fs::symlink_metadata(dir) {
        Ok(meta) => {
            if !meta.file_type().is_dir() {
                return Err(format!(
                    "control socket dir {} is not a directory (refusing symlinks)",
                    dir.display()
                ));
            }
        }
        Err(err) if err.kind() == io::ErrorKind::NotFound => {
            fs::create_dir_all(dir)
                .map_err(|e| format!("create control socket dir {}: {e}", dir.display()))?;
        }
        Err(err) => {
            return Err(format!("stat control socket dir {}: {err}", dir.display()));
        }
    }

    let meta = fs::symlink_metadata(dir)
        .map_err(|e| format!("stat control socket dir {}: {e}", dir.display()))?;
    if !meta.file_type().is_dir() {
        return Err(format!(
            "control socket dir {} is not a directory (refusing symlinks)",
            dir.display()
        ));
    }
    if euid != 0 {
        if meta.uid() != euid {
            return Err(format!(
                "control socket dir {} is owned by uid {}, expected {euid}",
                dir.display(),
                meta.uid()
            ));
        }
        if (meta.mode() & 0o077) != 0 {
            fs::set_permissions(dir, fs::Permissions::from_mode(0o700))
                .map_err(|e| format!("chmod 0700 control socket dir {}: {e}", dir.display()))?;
        }
        let verified = fs::symlink_metadata(dir)
            .map_err(|e| format!("stat control socket dir {}: {e}", dir.display()))?;
        if !verified.file_type().is_dir()
            || verified.uid() != euid
            || (verified.mode() & 0o077) != 0
        {
            return Err(format!(
                "control socket dir {} failed ownership/permission verification",
                dir.display()
            ));
        }
    }
    Ok(())
}

pub fn control_path_beside(listen: &Path) -> PathBuf {
    let mut os = listen.as_os_str().to_os_string();
    os.push(".ctl");
    PathBuf::from(os)
}

/// Derive the default control socket address for a frontend listen endpoint
/// when `[common] control-socket` is not explicitly configured.
///
/// Unix listen paths get `<listen>.ctl`; loopback TCP listeners (NBD, NVMe,
/// ublk) get `<default_control_dir>/<ip>-<port>.ctl` so every protocol has a
/// control socket by default without colliding across multi-instance ports.
pub fn default_control_for_endpoint(endpoint: &str) -> Option<ListenAddr> {
    match parse_endpoint(endpoint).ok()? {
        ListenAddr::Unix(path) => Some(ListenAddr::Unix(control_path_beside(&path))),
        ListenAddr::Tcp(addr) => {
            let ip = addr.ip().to_string().replace(':', "_");
            let path = default_control_dir().join(format!("{ip}-{}.ctl", addr.port()));
            Some(ListenAddr::Unix(path))
        }
    }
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

    #[test]
    fn set_local_flags_control_command_validates_and_dispatches() {
        use std::sync::Mutex;

        struct MockBackend {
            calls: Mutex<Vec<(String, u64)>>,
        }
        impl Backend for MockBackend {
            fn name(&self) -> &'static str {
                "mock"
            }
            fn list_exports(&self) -> crate::core::Result<Vec<String>> {
                Ok(Vec::new())
            }
            fn open(
                &self,
                _export_name: &str,
                _force_readonly: bool,
            ) -> crate::core::Result<Arc<dyn crate::core::Session>> {
                Err(crate::core::Error::new(libc::ENOENT, "unused"))
            }
            fn set_local_flags(&self, export_name: &str, flags: u64) -> crate::core::Result<()> {
                if export_name == "missing" {
                    return Err(crate::core::Error::new(
                        libc::ENOENT,
                        "missing: export is not attached",
                    ));
                }
                self.calls
                    .lock()
                    .unwrap()
                    .push((export_name.to_string(), flags));
                Ok(())
            }
            fn shutdown(&self) {}
        }

        let backend = Arc::new(MockBackend {
            calls: Mutex::new(Vec::new()),
        });
        let unix_dir =
            std::env::temp_dir().join(format!("cubestor-ctl-set-flags-{}", std::process::id()));
        fs::create_dir_all(&unix_dir).unwrap();
        let unix_sock = unix_dir.join("daemon.ctl");
        let unix_server = ControlServer::start_with_backend(
            ListenAddr::Unix(unix_sock.clone()),
            Some(Arc::clone(&backend) as Arc<dyn Backend>),
        )
        .unwrap();
        let send_unix = |cmd: &str| {
            let mut stream = UnixStream::connect(&unix_sock).unwrap();
            stream.write_all(cmd.as_bytes()).unwrap();
            let mut body = String::new();
            stream.read_to_string(&mut body).unwrap();
            body
        };

        assert_eq!(
            send_unix("SET_LOCAL_FLAGS vol readonly reclaimable\n"),
            "ok\nupdated 1\nend\n"
        );
        assert_eq!(
            send_unix("SET_LOCAL_FLAGS missing readonly\n"),
            format!(
                "error errno={} missing: export is not attached\n",
                libc::ENOENT
            )
        );
        assert!(send_unix("SET_LOCAL_FLAGS\n").starts_with("error "));
        assert!(send_unix("SET_LOCAL_FLAGS vol\n").starts_with("error "));
        assert!(send_unix("SET_LOCAL_FLAGS vol bogus\n").starts_with("error "));

        // Loopback TCP control sockets are unauthenticated and must reject mutating commands.
        let tcp_server = ControlServer::start_with_backend(
            parse_endpoint("127.0.0.1:0").unwrap(),
            Some(Arc::clone(&backend) as Arc<dyn Backend>),
        )
        .unwrap();
        let ListenAddr::Tcp(addr) = *tcp_server.bound() else {
            panic!("bound address is not tcp");
        };
        let send_tcp = |cmd: &str| {
            let mut stream = TcpStream::connect(addr).unwrap();
            stream.write_all(cmd.as_bytes()).unwrap();
            let mut body = String::new();
            stream.read_to_string(&mut body).unwrap();
            body
        };
        let tcp_reply = send_tcp("SET_LOCAL_FLAGS vol readonly reclaimable\n");
        assert_eq!(
            tcp_reply,
            format!(
                "error errno={} SET_LOCAL_FLAGS requires a Unix control socket\n",
                libc::EACCES
            )
        );
        assert!(send_tcp("STATS\n").starts_with("ok\n"));

        let calls = backend.calls.lock().unwrap();
        assert_eq!(
            calls.as_slice(),
            &[(
                "vol".to_string(),
                CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE
            )]
        );
        drop(tcp_server);
        drop(unix_server);
        let _ = fs::remove_dir_all(&unix_dir);
    }

    #[test]
    fn default_control_for_endpoint_derives_distinct_paths_for_all_frontends() {
        let base = default_control_dir();
        assert_eq!(
            default_control_for_endpoint("127.0.0.1:10809")
                .unwrap()
                .to_string_lossy(),
            base.join("127.0.0.1-10809.ctl").to_string_lossy()
        );
        assert_eq!(
            default_control_for_endpoint("127.0.0.1:4420")
                .unwrap()
                .to_string_lossy(),
            base.join("127.0.0.1-4420.ctl").to_string_lossy()
        );
        assert_eq!(
            default_control_for_endpoint("127.0.0.1:10810")
                .unwrap()
                .to_string_lossy(),
            base.join("127.0.0.1-10810.ctl").to_string_lossy()
        );
        assert_eq!(
            default_control_for_endpoint("[::1]:4420")
                .unwrap()
                .to_string_lossy(),
            base.join("__1-4420.ctl").to_string_lossy()
        );
        assert_eq!(
            default_control_for_endpoint("/run/cubestord.sock")
                .unwrap()
                .to_string_lossy(),
            "/run/cubestord.sock.ctl"
        );

        // Verify root vs non-root runtime directory selection.
        assert_eq!(
            default_control_dir_for(
                0,
                Some(std::ffi::OsStr::new("/run/user/0")),
                Path::new("/tmp")
            ),
            PathBuf::from(DEFAULT_CONTROL_DIR)
        );
        assert_eq!(
            default_control_dir_for(
                1000,
                Some(std::ffi::OsStr::new("/run/user/1000")),
                Path::new("/tmp")
            ),
            PathBuf::from("/run/user/1000/cubestor/control")
        );
        assert_eq!(
            default_control_dir_for(1000, Some(std::ffi::OsStr::new("")), Path::new("/tmp")),
            PathBuf::from("/tmp/cubestor-control-1000")
        );
        assert_eq!(
            default_control_dir_for(1000, None, Path::new("/tmp")),
            PathBuf::from("/tmp/cubestor-control-1000")
        );
        // Relative XDG_RUNTIME_DIR / TMPDIR must be ignored.
        assert_eq!(
            default_control_dir_for(
                1000,
                Some(std::ffi::OsStr::new("relative/run")),
                Path::new("relative/tmp")
            ),
            PathBuf::from("/tmp/cubestor-control-1000")
        );
    }

    #[test]
    fn ensure_default_control_dir_validates_symlinks_ownership_and_mode() {
        use std::os::unix::fs::MetadataExt;

        let root =
            std::env::temp_dir().join(format!("cubestor-ctl-dir-guard-{}", std::process::id()));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();

        // Relative paths are rejected.
        assert!(ensure_default_control_dir_for(Path::new("relative/ctl"), 1000).is_err());

        // Symlinks pointing to a valid directory are rejected.
        let target = root.join("real-target");
        fs::create_dir_all(&target).unwrap();
        let link = root.join("symlink-dir");
        std::os::unix::fs::symlink(&target, &link).unwrap();
        let err = ensure_default_control_dir_for(&link, 0).unwrap_err();
        assert!(err.contains("refusing symlinks"), "{err}");

        // Non-root check rejects mismatched owner uid.
        let owned = root.join("owned-dir");
        fs::create_dir_all(&owned).unwrap();
        fs::set_permissions(&owned, fs::Permissions::from_mode(0o755)).unwrap();
        let actual_uid = fs::symlink_metadata(&owned).unwrap().uid();
        let other_uid = if actual_uid == 12345 { 12346 } else { 12345 };
        let err = ensure_default_control_dir_for(&owned, other_uid).unwrap_err();
        assert!(err.contains("owned by uid"), "{err}");

        // Non-root check tightens loose permissions to 0700 when owned by euid.
        if actual_uid != 0 {
            ensure_default_control_dir_for(&owned, actual_uid).unwrap();
            assert_eq!(fs::symlink_metadata(&owned).unwrap().mode() & 0o777, 0o700);
        } else {
            // When running tests as root, verify creating a new directory succeeds.
            let created = root.join("root-created");
            ensure_default_control_dir_for(&created, 0).unwrap();
            assert!(fs::symlink_metadata(&created).unwrap().file_type().is_dir());
        }

        let _ = fs::remove_dir_all(&root);
    }
}
