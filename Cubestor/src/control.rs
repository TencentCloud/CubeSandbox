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
use std::net::{SocketAddr, TcpListener, TcpStream};
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::os::unix::fs::PermissionsExt;
use std::os::unix::net::{UnixListener, UnixStream};
use std::path::{Path, PathBuf};
#[cfg(test)]
use std::sync::atomic::AtomicUsize;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use crate::backend::overlay::format::{CUBESTOR_L_F_READONLY, CUBESTOR_L_F_RECLAIMABLE};
use crate::core::{Backend, DrainHook};
use crate::io_util::{
    classify_accept_error, listen_backlog_for_queue, poll_readable_until, raise_listen_backlog,
    should_log_rate_limited, wait_accept_backoff, AcceptErrorAction, BoundedQueue,
    ACCEPT_QUEUE_CAPACITY,
};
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

pub const CONTROL_WORKERS: usize = 8;
const CONTROL_IO_TIMEOUT: Duration = Duration::from_secs(2);

enum ControlListener {
    Unix(UnixListener),
    Tcp(TcpListener),
}

impl ControlListener {
    fn as_raw_fd(&self) -> RawFd {
        match self {
            ControlListener::Unix(l) => l.as_raw_fd(),
            ControlListener::Tcp(l) => l.as_raw_fd(),
        }
    }

    fn accept(&self) -> io::Result<ControlStream> {
        match self {
            ControlListener::Unix(l) => l.accept().map(|(s, _)| ControlStream::Unix(s)),
            ControlListener::Tcp(l) => l.accept().map(|(s, _)| ControlStream::Tcp(s)),
        }
    }
}

enum ControlStream {
    Unix(UnixStream),
    Tcp(TcpStream),
}

impl Read for ControlStream {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        match self {
            ControlStream::Unix(s) => s.read(buf),
            ControlStream::Tcp(s) => s.read(buf),
        }
    }
}

impl Write for ControlStream {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        match self {
            ControlStream::Unix(s) => s.write(buf),
            ControlStream::Tcp(s) => s.write(buf),
        }
    }

    fn flush(&mut self) -> io::Result<()> {
        match self {
            ControlStream::Unix(s) => s.flush(),
            ControlStream::Tcp(s) => s.flush(),
        }
    }
}

impl AsRawFd for ControlStream {
    fn as_raw_fd(&self) -> RawFd {
        match self {
            ControlStream::Unix(s) => s.as_raw_fd(),
            ControlStream::Tcp(s) => s.as_raw_fd(),
        }
    }
}

pub struct ControlServer {
    stop: Arc<AtomicBool>,
    #[cfg(test)]
    in_flight: Arc<AtomicUsize>,
    queue: Arc<BoundedQueue<ControlStream>>,
    bound: ListenAddr,
    unix_path: Option<PathBuf>,
    wake_write: Option<OwnedFd>,
    thread: Option<JoinHandle<()>>,
    workers: Vec<JoinHandle<()>>,
}

impl ControlServer {
    pub fn start(addr: ListenAddr) -> Result<Self, String> {
        Self::start_with_backend(addr, None)
    }

    pub fn start_with_backend(
        addr: ListenAddr,
        backend: Option<Arc<dyn Backend>>,
    ) -> Result<Self, String> {
        Self::start_with_accept_queue(addr, backend, ACCEPT_QUEUE_CAPACITY)
    }

    pub fn start_with_accept_queue(
        addr: ListenAddr,
        backend: Option<Arc<dyn Backend>>,
        accept_queue: usize,
    ) -> Result<Self, String> {
        Self::start_with_hooks(addr, backend, None, accept_queue)
    }

    pub fn start_with_hooks(
        addr: ListenAddr,
        backend: Option<Arc<dyn Backend>>,
        drain_hook: Option<DrainHook>,
        accept_queue: usize,
    ) -> Result<Self, String> {
        Self::start_with_limits_and_hooks(addr, backend, drain_hook, CONTROL_WORKERS, accept_queue)
    }

    #[cfg(test)]
    fn start_with_limits(
        addr: ListenAddr,
        backend: Option<Arc<dyn Backend>>,
        workers: usize,
        queue_capacity: usize,
    ) -> Result<Self, String> {
        Self::start_with_limits_and_hooks(addr, backend, None, workers, queue_capacity)
    }

    fn start_with_limits_and_hooks(
        addr: ListenAddr,
        backend: Option<Arc<dyn Backend>>,
        drain_hook: Option<DrainHook>,
        workers: usize,
        queue_capacity: usize,
    ) -> Result<Self, String> {
        match addr {
            ListenAddr::Unix(path) => {
                start_unix(path, backend, drain_hook, workers, queue_capacity)
            }
            ListenAddr::Tcp(addr) => start_tcp(addr, backend, drain_hook, workers, queue_capacity),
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
        self.queue.close();
        for worker in self.workers.drain(..) {
            let _ = worker.join();
        }
        if let Some(path) = self.unix_path.take() {
            let _ = fs::remove_file(path);
        }
    }
}

fn start_unix(
    path: PathBuf,
    backend: Option<Arc<dyn Backend>>,
    drain_hook: Option<DrainHook>,
    workers: usize,
    queue_capacity: usize,
) -> Result<ControlServer, String> {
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
    if let Err(err) = raise_listen_backlog(
        listener.as_raw_fd(),
        listen_backlog_for_queue(queue_capacity),
    ) {
        drop(listener);
        let _ = fs::remove_file(&path);
        return Err(format!("control socket listen backlog: {err}"));
    }
    if let Err(err) = fs::set_permissions(&path, fs::Permissions::from_mode(0o600)) {
        drop(listener);
        let _ = fs::remove_file(&path);
        return Err(format!("chmod control socket {}: {err}", path.display()));
    }
    listener
        .set_nonblocking(true)
        .map_err(|e| format!("control socket nonblocking: {e}"))?;
    observe::info(format_args!("control socket {}", path.display()));
    spawn_control(
        ControlListener::Unix(listener),
        ListenAddr::Unix(path.clone()),
        Some(path),
        backend,
        drain_hook,
        workers,
        queue_capacity,
    )
}

fn start_tcp(
    addr: SocketAddr,
    backend: Option<Arc<dyn Backend>>,
    drain_hook: Option<DrainHook>,
    workers: usize,
    queue_capacity: usize,
) -> Result<ControlServer, String> {
    let listener =
        TcpListener::bind(addr).map_err(|e| format!("bind control socket {addr}: {e}"))?;
    raise_listen_backlog(
        listener.as_raw_fd(),
        listen_backlog_for_queue(queue_capacity),
    )
    .map_err(|e| format!("control socket listen backlog: {e}"))?;
    listener
        .set_nonblocking(true)
        .map_err(|e| format!("control socket nonblocking: {e}"))?;
    let bound = listener
        .local_addr()
        .map_err(|e| format!("control local_addr: {e}"))?;
    observe::info(format_args!("control socket {bound}"));
    spawn_control(
        ControlListener::Tcp(listener),
        ListenAddr::Tcp(bound),
        None,
        backend,
        drain_hook,
        workers,
        queue_capacity,
    )
}

fn spawn_control(
    listener: ControlListener,
    bound: ListenAddr,
    unix_path: Option<PathBuf>,
    backend: Option<Arc<dyn Backend>>,
    drain_hook: Option<DrainHook>,
    worker_count: usize,
    queue_capacity: usize,
) -> Result<ControlServer, String> {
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
    #[cfg(test)]
    let in_flight = Arc::new(AtomicUsize::new(0));
    let queue = Arc::new(BoundedQueue::new(queue_capacity));
    let allow_mutate = unix_path.is_some();

    let worker_count = worker_count.max(1);
    let mut workers = Vec::with_capacity(worker_count);
    for i in 0..worker_count {
        let q = Arc::clone(&queue);
        let b = backend.clone();
        let drain = drain_hook.clone();
        let stop_w = Arc::clone(&stop);
        #[cfg(test)]
        let active = Arc::clone(&in_flight);
        match thread::Builder::new()
            .name(format!("cubestord-control-w{i}"))
            .spawn(move || {
                while let Some(stream) = q.pop() {
                    #[cfg(test)]
                    active.fetch_add(1, Ordering::AcqRel);
                    serve(stream, b.as_deref(), drain.as_ref(), allow_mutate, &stop_w);
                    #[cfg(test)]
                    active.fetch_sub(1, Ordering::AcqRel);
                }
            }) {
            Ok(h) => workers.push(h),
            Err(e) => {
                stop.store(true, Ordering::Release);
                queue.close();
                for h in workers {
                    let _ = h.join();
                }
                if let Some(path) = &unix_path {
                    let _ = fs::remove_file(path);
                }
                return Err(format!("spawn control worker: {e}"));
            }
        }
    }

    let stop_thread = Arc::clone(&stop);
    let queue_accept = Arc::clone(&queue);
    let thread = match thread::Builder::new()
        .name("cubestord-control".to_string())
        .spawn(move || accept_loop(listener, wake_read, stop_thread, queue_accept))
    {
        Ok(h) => h,
        Err(e) => {
            stop.store(true, Ordering::Release);
            queue.close();
            for h in workers {
                let _ = h.join();
            }
            if let Some(path) = &unix_path {
                let _ = fs::remove_file(path);
            }
            return Err(format!("spawn control thread: {e}"));
        }
    };
    Ok(ControlServer {
        stop,
        #[cfg(test)]
        in_flight,
        queue,
        bound,
        unix_path,
        wake_write: Some(wake_write),
        thread: Some(thread),
        workers,
    })
}

impl Drop for ControlServer {
    fn drop(&mut self) {
        self.shutdown_inner();
    }
}

fn accept_loop(
    listener: ControlListener,
    wake: OwnedFd,
    stop: Arc<AtomicBool>,
    queue: Arc<BoundedQueue<ControlStream>>,
) {
    let mut accept_errors = 0u64;
    let mut pfds = [
        libc::pollfd {
            fd: listener.as_raw_fd(),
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
            match listener.accept() {
                Ok(stream) => {
                    if stop.load(Ordering::Acquire) {
                        break;
                    }
                    if let Err(stream) = queue.push(stream) {
                        let total = observe::control_rejected();
                        let cap = queue.capacity();
                        if should_log_rate_limited(total) {
                            observe::warn(format_args!(
                                "control connection queue full ({cap}), rejecting client (rejected_total={total})"
                            ));
                        }
                        let reply = format!(
                            "error errno={} busy: control connection queue full ({cap})\n",
                            libc::EBUSY
                        );
                        reject_busy(stream, reply.as_bytes());
                    }
                }
                Err(err) => match classify_accept_error(&err) {
                    AcceptErrorAction::Break => break,
                    AcceptErrorAction::Retry => continue,
                    AcceptErrorAction::Backoff => {
                        accept_errors += 1;
                        if should_log_rate_limited(accept_errors) {
                            observe::warn(format_args!(
                                "control accept failed ({err}), backing off (errors_total={accept_errors})"
                            ));
                        }
                        wait_accept_backoff(wake.as_raw_fd(), &stop, 25);
                        break;
                    }
                    AcceptErrorAction::Fatal => {
                        observe::warn(format_args!("control accept fatal error: {err}"));
                        return;
                    }
                },
            }
        }
    }
}

fn set_io_timeout(fd: RawFd) {
    let tv = libc::timeval {
        tv_sec: CONTROL_IO_TIMEOUT.as_secs() as libc::time_t,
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

/// Send a short busy error reply on an excess control connection without
/// blocking the accept loop, draining any unread peer bytes before closing so
/// the client reads the error line instead of hitting `ECONNRESET`.
pub(crate) fn reject_busy<S: AsRawFd>(stream: S, msg: &[u8]) {
    let fd = stream.as_raw_fd();
    let mut drain = [0u8; 4096];
    // SAFETY: `fd` is a valid open socket descriptor and `drain`/`msg` are valid buffers.
    unsafe {
        let _ = libc::recv(
            fd,
            drain.as_mut_ptr().cast(),
            drain.len(),
            libc::MSG_DONTWAIT,
        );
        let _ = libc::send(
            fd,
            msg.as_ptr().cast(),
            msg.len(),
            libc::MSG_DONTWAIT | libc::MSG_NOSIGNAL,
        );
        let _ = libc::shutdown(fd, libc::SHUT_WR);
        let _ = libc::recv(
            fd,
            drain.as_mut_ptr().cast(),
            drain.len(),
            libc::MSG_DONTWAIT,
        );
    }
    drop(stream);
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

fn handle_drain_export(rest: &str, drain_hook: Option<&DrainHook>) -> String {
    let mut parts = rest.split_whitespace();
    let Some(export_name) = parts.next() else {
        return "error DRAIN_EXPORT requires export name\n".to_string();
    };
    let target_id = match parts.next() {
        None => None,
        Some(raw) => match raw.parse::<u16>() {
            Ok(id) => Some(id),
            Err(_) => return format!("error invalid DRAIN_EXPORT controller id '{raw}'\n"),
        },
    };
    if parts.next().is_some() {
        return "error DRAIN_EXPORT takes export name and optional controller id\n".to_string();
    }
    let drained = drain_hook.map_or(0, |hook| hook(export_name, target_id));
    format!("ok\ndrained {drained}\nend\n")
}

fn serve(
    mut stream: ControlStream,
    backend: Option<&dyn Backend>,
    drain_hook: Option<&DrainHook>,
    allow_mutate: bool,
    stop: &AtomicBool,
) {
    let fd = stream.as_raw_fd();
    set_io_timeout(fd);
    let deadline = Instant::now() + CONTROL_IO_TIMEOUT;
    let mut buf = [0u8; 1024];
    let mut n = 0usize;
    while n < buf.len() {
        match poll_readable_until(fd, deadline, stop) {
            Ok(true) => {}
            _ => return,
        }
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
    } else if line == "DRAIN_EXPORT" || line.starts_with("DRAIN_EXPORT ") {
        if !allow_mutate {
            format!(
                "error errno={} DRAIN_EXPORT requires a Unix control socket\n",
                libc::EACCES
            )
        } else if let Some(rest) = line.strip_prefix("DRAIN_EXPORT ") {
            handle_drain_export(rest, drain_hook)
        } else {
            "error DRAIN_EXPORT requires export name\n".to_string()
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

    fn send_and_read_busy_reply<S: Read + Write>(stream: &mut S, cmd: &[u8]) -> String {
        if let Err(err) = stream.write_all(cmd) {
            assert!(
                matches!(
                    err.kind(),
                    io::ErrorKind::BrokenPipe | io::ErrorKind::ConnectionReset
                ),
                "unexpected write error: {err}"
            );
        }
        let mut reply = String::new();
        if let Err(err) = stream.read_to_string(&mut reply) {
            assert!(
                err.kind() == io::ErrorKind::ConnectionReset
                    && reply.starts_with("error ")
                    && reply.contains('\n'),
                "unexpected read error '{err}' with partial reply {reply:?}"
            );
        }
        reply
    }

    #[test]
    fn extra_control_client_receives_busy_and_increments_rejected_counter() {
        let workers = 2;
        let queue_cap = 4;
        let server = ControlServer::start_with_limits(
            parse_endpoint("127.0.0.1:0").unwrap(),
            None,
            workers,
            queue_cap,
        )
        .unwrap();
        let ListenAddr::Tcp(addr) = *server.bound() else {
            panic!("bound address is not tcp");
        };

        // Occupy every worker thread first so subsequent connections fill the bounded queue.
        let mut active = Vec::with_capacity(workers);
        for _ in 0..workers {
            let stream = TcpStream::connect(addr).unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            active.push(stream);
        }
        let deadline = Instant::now() + Duration::from_secs(3);
        while server.in_flight.load(Ordering::Acquire) < workers {
            assert!(
                Instant::now() < deadline,
                "timed out waiting for {workers} active control workers (got {})",
                server.in_flight.load(Ordering::Acquire)
            );
            thread::sleep(Duration::from_millis(5));
        }

        // Now fill the bounded queue completely.
        let mut queued = Vec::with_capacity(queue_cap);
        for _ in 0..queue_cap {
            let stream = TcpStream::connect(addr).unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            queued.push(stream);
        }
        let deadline = Instant::now() + Duration::from_secs(3);
        while server.queue.len() < queue_cap {
            assert!(
                Instant::now() < deadline,
                "timed out waiting for {queue_cap} queued control clients (got {})",
                server.queue.len()
            );
            thread::sleep(Duration::from_millis(5));
        }

        let expected_busy = format!(
            "error errno={} busy: control connection queue full ({queue_cap})\n",
            libc::EBUSY
        );
        let before = observe::control_rejected_total();
        let mut extra = TcpStream::connect(addr).unwrap();
        extra
            .set_read_timeout(Some(Duration::from_secs(2)))
            .unwrap();
        let reply = send_and_read_busy_reply(&mut extra, b"STATS\n");
        assert_eq!(reply, expected_busy);
        assert!(
            observe::control_rejected_total() > before,
            "expected control_rejected counter to increment"
        );

        // Also exercise the worst-case race where the server rejects and closes
        // before the client writes its request.
        let before_late = observe::control_rejected_total();
        let mut late = TcpStream::connect(addr).unwrap();
        late.set_read_timeout(Some(Duration::from_secs(2))).unwrap();
        let deadline = Instant::now() + Duration::from_secs(3);
        while observe::control_rejected_total() <= before_late {
            assert!(
                Instant::now() < deadline,
                "timed out waiting for server to reject late tcp client"
            );
            thread::sleep(Duration::from_millis(2));
        }
        assert_eq!(
            send_and_read_busy_reply(&mut late, b"STATS\n"),
            expected_busy
        );
        drop(late);

        active[0].write_all(b"STATS\n").unwrap();
        let mut body = String::new();
        active[0].read_to_string(&mut body).unwrap();
        assert!(body.starts_with("ok\n"), "{body}");
        assert!(body.contains("control_rejected "), "{body}");
        drop(extra);
        drop(active);
        drop(queued);

        // Once held clients disconnect, subsequent control requests succeed again.
        let mut after = TcpStream::connect(addr).unwrap();
        after.write_all(b"STATS\n").unwrap();
        let mut after_body = String::new();
        after.read_to_string(&mut after_body).unwrap();
        assert!(after_body.starts_with("ok\n"), "{after_body}");
        drop(server);
    }

    #[test]
    fn extra_unix_control_client_receives_busy_without_econnreset() {
        let unix_dir =
            std::env::temp_dir().join(format!("cubestor-ctl-busy-unix-{}", std::process::id()));
        fs::create_dir_all(&unix_dir).unwrap();
        let unix_sock = unix_dir.join("daemon.ctl");
        let workers = 2;
        let queue_cap = 4;
        let server = ControlServer::start_with_limits(
            ListenAddr::Unix(unix_sock.clone()),
            None,
            workers,
            queue_cap,
        )
        .unwrap();

        let mut active = Vec::with_capacity(workers);
        for _ in 0..workers {
            let stream = UnixStream::connect(&unix_sock).unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            active.push(stream);
        }
        let deadline = Instant::now() + Duration::from_secs(3);
        while server.in_flight.load(Ordering::Acquire) < workers {
            assert!(Instant::now() < deadline, "timed out holding unix workers");
            thread::sleep(Duration::from_millis(5));
        }

        let mut queued = Vec::with_capacity(queue_cap);
        for _ in 0..queue_cap {
            let stream = UnixStream::connect(&unix_sock).unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            queued.push(stream);
        }
        let deadline = Instant::now() + Duration::from_secs(3);
        while server.queue.len() < queue_cap {
            assert!(Instant::now() < deadline, "timed out filling unix queue");
            thread::sleep(Duration::from_millis(5));
        }

        let expected_busy = format!(
            "error errno={} busy: control connection queue full ({queue_cap})\n",
            libc::EBUSY
        );
        let before = observe::control_rejected_total();
        let mut extra = UnixStream::connect(&unix_sock).unwrap();
        extra
            .set_read_timeout(Some(Duration::from_secs(2)))
            .unwrap();
        let reply =
            send_and_read_busy_reply(&mut extra, b"SET_LOCAL_FLAGS vol readonly reclaimable\n");
        assert_eq!(reply, expected_busy);
        assert!(observe::control_rejected_total() > before);

        // Also exercise the worst-case race where the server rejects and closes
        // before the client calls write_all (EPIPE on write, busy line still readable).
        let before_late = observe::control_rejected_total();
        let mut late = UnixStream::connect(&unix_sock).unwrap();
        late.set_read_timeout(Some(Duration::from_secs(2))).unwrap();
        let deadline = Instant::now() + Duration::from_secs(3);
        while observe::control_rejected_total() <= before_late {
            assert!(
                Instant::now() < deadline,
                "timed out waiting for server to reject late unix client"
            );
            thread::sleep(Duration::from_millis(2));
        }
        assert_eq!(
            send_and_read_busy_reply(&mut late, b"SET_LOCAL_FLAGS vol readonly reclaimable\n"),
            expected_busy
        );
        drop(late);

        drop(extra);
        drop(active);
        drop(queued);
        drop(server);
        let _ = fs::remove_dir_all(&unix_dir);
    }

    #[test]
    fn control_fixed_pool_absorbs_concurrent_burst() {
        use std::sync::Barrier;

        let server = ControlServer::start(parse_endpoint("127.0.0.1:0").unwrap()).unwrap();
        assert_eq!(server.queue.capacity(), ACCEPT_QUEUE_CAPACITY);
        assert_eq!(server.workers.len(), CONTROL_WORKERS);
        let ListenAddr::Tcp(addr) = *server.bound() else {
            panic!("bound address is not tcp");
        };

        let n = 128;
        let barrier = Arc::new(Barrier::new(n));
        let mut handles = Vec::with_capacity(n);
        for _ in 0..n {
            let b = Arc::clone(&barrier);
            handles.push(thread::spawn(move || {
                b.wait();
                let mut stream = TcpStream::connect(addr).expect("connect control");
                stream
                    .set_read_timeout(Some(Duration::from_secs(5)))
                    .unwrap();
                stream.write_all(b"STATS\n").expect("write STATS");
                let mut body = String::new();
                stream.read_to_string(&mut body).expect("read STATS");
                assert!(body.starts_with("ok\n"), "unexpected reply: {body}");
            }));
        }
        for h in handles {
            h.join().expect("client thread panicked");
        }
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

    #[test]
    fn drain_export_invokes_hook_on_unix_and_rejects_tcp() {
        let dir =
            std::env::temp_dir().join(format!("cubestor-drain-ctl-test-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let sock = dir.join("ctl.sock");

        let seen = Arc::new(std::sync::Mutex::new(Vec::<(String, Option<u16>)>::new()));
        let seen_hook = Arc::clone(&seen);
        let hook: DrainHook = Arc::new(move |export: &str, target_id: Option<u16>| {
            seen_hook
                .lock()
                .unwrap()
                .push((export.to_string(), target_id));
            if target_id.is_some() {
                1
            } else {
                2
            }
        });

        let unix_srv = ControlServer::start_with_hooks(
            ListenAddr::Unix(sock.clone()),
            None,
            Some(Arc::clone(&hook)),
            ACCEPT_QUEUE_CAPACITY,
        )
        .unwrap();

        let mut s = UnixStream::connect(&sock).unwrap();
        s.write_all(b"DRAIN_EXPORT vol-a\n").unwrap();
        let mut resp = String::new();
        s.read_to_string(&mut resp).unwrap();
        assert_eq!(resp, "ok\ndrained 2\nend\n");

        let mut s_id = UnixStream::connect(&sock).unwrap();
        s_id.write_all(b"DRAIN_EXPORT vol-a 7\n").unwrap();
        let mut resp_id = String::new();
        s_id.read_to_string(&mut resp_id).unwrap();
        assert_eq!(resp_id, "ok\ndrained 1\nend\n");

        assert_eq!(
            seen.lock().unwrap().as_slice(),
            &[("vol-a".to_string(), None), ("vol-a".to_string(), Some(7))]
        );

        // Missing, invalid controller id, or extra args return error.
        let mut s2 = UnixStream::connect(&sock).unwrap();
        s2.write_all(b"DRAIN_EXPORT\n").unwrap();
        let mut resp2 = String::new();
        s2.read_to_string(&mut resp2).unwrap();
        assert!(resp2.starts_with("error "), "{resp2}");

        let mut s3 = UnixStream::connect(&sock).unwrap();
        s3.write_all(b"DRAIN_EXPORT vol-a extra\n").unwrap();
        let mut resp3 = String::new();
        s3.read_to_string(&mut resp3).unwrap();
        assert!(resp3.starts_with("error "), "{resp3}");

        let mut s4 = UnixStream::connect(&sock).unwrap();
        s4.write_all(b"DRAIN_EXPORT vol-a 7 extra\n").unwrap();
        let mut resp4 = String::new();
        s4.read_to_string(&mut resp4).unwrap();
        assert!(resp4.starts_with("error "), "{resp4}");

        unix_srv.shutdown();

        // Loopback TCP rejects DRAIN_EXPORT with EACCES.
        let tcp_srv = ControlServer::start_with_hooks(
            ListenAddr::Tcp("127.0.0.1:0".parse().unwrap()),
            None,
            Some(hook),
            ACCEPT_QUEUE_CAPACITY,
        )
        .unwrap();
        let ListenAddr::Tcp(addr) = tcp_srv.bound() else {
            panic!("expected tcp control addr");
        };
        let mut ts = TcpStream::connect(addr).unwrap();
        ts.write_all(b"DRAIN_EXPORT vol-a\n").unwrap();
        let mut tresp = String::new();
        ts.read_to_string(&mut tresp).unwrap();
        assert!(
            tresp.contains(&format!("errno={}", libc::EACCES)),
            "expected EACCES on TCP DRAIN_EXPORT, got: {tresp}"
        );
        tcp_srv.shutdown();

        let _ = fs::remove_dir_all(&dir);
    }
}
