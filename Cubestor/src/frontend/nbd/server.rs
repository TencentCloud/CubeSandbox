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

//! Lean `cubestor` NBD server lifecycle (TCP loopback accept
//! loop, handshake timeout guard, and clean drain).

use std::io::{self, Read, Write};
use std::net::{SocketAddr, TcpListener, TcpStream};
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use super::pool::WorkerPool;
use super::protocol::{negotiate_newstyle_with_max_io, set_socket_timeout};
use crate::core::{Backend, Error, Frontend, Result};
use crate::frontend::default_worker_threads;
use crate::io_util::{
    classify_accept_error, listen_backlog_for_queue, poll_readable_until, poll_writable_until,
    raise_listen_backlog, should_log_rate_limited, wait_accept_backoff, AcceptErrorAction,
    BoundedQueue, ACCEPT_QUEUE_CAPACITY, ACCEPT_WORKERS_MAX, ACCEPT_WORKERS_MIN,
};
use crate::observe;

const HANDSHAKE_TIMEOUT_SECS: i64 = 30;

type HandshakeQueue = BoundedQueue<TcpStream>;

#[derive(Debug, Clone)]
pub struct NbdConfig {
    pub listen: SocketAddr,
    pub threads: Option<usize>,
    pub readonly: bool,
    /// Requests handled on one connection before it is armed again.
    pub conn_batch: usize,
    pub max_io_size: Option<u32>,
}

pub struct NbdServer {
    backend: Arc<dyn Backend>,
    pool: Option<Arc<WorkerPool>>,
    stop: Arc<AtomicBool>,
    tcp_addr: SocketAddr,
    wake_write: Option<OwnedFd>,
    listener_thread: Option<JoinHandle<()>>,
    hs_queue: Arc<HandshakeQueue>,
    hs_threads: Vec<JoinHandle<()>>,
}

impl NbdServer {
    pub fn start(cfg: NbdConfig, backend: Arc<dyn Backend>) -> Result<Self> {
        Self::start_with_accept_queue(cfg, backend, ACCEPT_QUEUE_CAPACITY)
    }

    pub fn start_with_accept_queue(
        cfg: NbdConfig,
        backend: Arc<dyn Backend>,
        accept_queue: usize,
    ) -> Result<Self> {
        if !cfg.listen.ip().is_loopback() {
            return Err(Error::einval(format!(
                "nbd tcp listen {} must be loopback",
                cfg.listen
            )));
        }
        let max_io_size = match cfg.max_io_size {
            Some(bytes) => {
                Some(crate::config::validate_frontend_max_io_size(bytes).map_err(Error::einval)?)
            }
            None => None,
        };
        let parts = prepare_runtime(cfg.threads, cfg.conn_batch)?;
        let listener =
            TcpListener::bind(cfg.listen).map_err(|e| Error::from_io("bind nbd tcp", e))?;
        raise_listen_backlog(listener.as_raw_fd(), listen_backlog_for_queue(accept_queue))
            .map_err(|e| Error::from_io("nbd listen backlog", e))?;
        listener
            .set_nonblocking(true)
            .map_err(|e| Error::from_io("set_nonblocking", e))?;
        let bound = listener
            .local_addr()
            .map_err(|e| Error::from_io("nbd local_addr", e))?;
        observe::info(format_args!(
            "listening nbd tcp {bound} threads {} accept-queue {accept_queue} conn-batch {} max-io-size {:?} readonly {}",
            parts.nthreads, parts.conn_batch, max_io_size, cfg.readonly
        ));
        Self::spawn(
            parts,
            backend,
            cfg.readonly,
            max_io_size,
            bound,
            listener,
            accept_queue,
        )
    }

    fn spawn(
        parts: RuntimeParts,
        backend: Arc<dyn Backend>,
        readonly: bool,
        max_io_size: Option<u32>,
        tcp_addr: SocketAddr,
        listener: TcpListener,
        accept_queue: usize,
    ) -> Result<Self> {
        let RuntimeParts {
            pool,
            stop,
            wake_read,
            wake_write,
            nthreads,
            ..
        } = parts;
        let hs_queue = Arc::new(HandshakeQueue::new(accept_queue));
        let hs_workers = nthreads.clamp(ACCEPT_WORKERS_MIN, ACCEPT_WORKERS_MAX);
        let mut hs_threads = Vec::with_capacity(hs_workers);
        for i in 0..hs_workers {
            let q = Arc::clone(&hs_queue);
            let p = Arc::clone(&pool);
            let b = Arc::clone(&backend);
            let s = Arc::clone(&stop);
            match thread::Builder::new()
                .name(format!("cubestord-nbd-hs-{i}"))
                .spawn(move || handshake_worker(q, p, b, readonly, max_io_size, s))
            {
                Ok(h) => hs_threads.push(h),
                Err(e) => {
                    stop.store(true, Ordering::Release);
                    hs_queue.close();
                    for h in hs_threads {
                        let _ = h.join();
                    }
                    pool.shutdown();
                    return Err(Error::from_io("spawn nbd handshake worker", e));
                }
            }
        }
        let stop_clone = Arc::clone(&stop);
        let hs_accept = Arc::clone(&hs_queue);
        let listener_thread = match thread::Builder::new()
            .name("cubestord-accept".to_string())
            .spawn(move || accept_loop(listener, wake_read, hs_accept, stop_clone))
        {
            Ok(h) => h,
            Err(e) => {
                stop.store(true, Ordering::Release);
                hs_queue.close();
                for h in hs_threads {
                    let _ = h.join();
                }
                pool.shutdown();
                return Err(Error::from_io("spawn accept thread", e));
            }
        };
        Ok(Self {
            backend,
            pool: Some(pool),
            stop,
            tcp_addr,
            wake_write: Some(wake_write),
            listener_thread: Some(listener_thread),
            hs_queue,
            hs_threads,
        })
    }

    pub fn listen_addr(&self) -> SocketAddr {
        self.tcp_addr
    }

    pub fn shutdown(mut self) {
        self.shutdown_inner();
    }

    fn shutdown_inner(&mut self) {
        self.stop.store(true, Ordering::Release);
        self.backend.begin_shutdown();
        if let Some(wake) = self.wake_write.take() {
            let one: u8 = 1;
            // SAFETY: `wake` is a valid open pipe fd and `&one` points to 1 readable byte.
            unsafe {
                libc::write(
                    wake.as_raw_fd(),
                    &one as *const u8 as *const libc::c_void,
                    1,
                );
            }
        }
        if let Some(h) = self.listener_thread.take() {
            let _ = h.join();
        }
        self.hs_queue.close();
        for h in self.hs_threads.drain(..) {
            let _ = h.join();
        }
        if let Some(pool_arc) = self.pool.take() {
            pool_arc.shutdown();
        }
        self.backend.shutdown();
    }
}

impl Frontend for NbdServer {
    fn shutdown(self: Box<Self>) {
        (*self).shutdown();
    }

    fn run_env(&self) -> Vec<(&'static str, String)> {
        let addr = self.tcp_addr;
        vec![
            ("CUBESTOR_FRONTEND", "nbd".to_string()),
            ("nbd_addr", addr.ip().to_string()),
            ("nbd_port", addr.port().to_string()),
            ("uri", format!("nbd://{addr}")),
        ]
    }

    fn bound_endpoint(&self) -> Option<String> {
        Some(self.tcp_addr.to_string())
    }
}

struct RuntimeParts {
    pool: Arc<WorkerPool>,
    stop: Arc<AtomicBool>,
    wake_read: OwnedFd,
    wake_write: OwnedFd,
    nthreads: usize,
    conn_batch: usize,
}

fn prepare_runtime(threads: Option<usize>, conn_batch: usize) -> Result<RuntimeParts> {
    let nthreads = threads.unwrap_or_else(default_worker_threads).max(1);
    let conn_batch = conn_batch.max(1);
    let pool = Arc::new(
        WorkerPool::start(nthreads, conn_batch)
            .map_err(|e| Error::from_io("start worker pool", e))?,
    );
    let mut fds = [-1 as RawFd; 2];
    // SAFETY: `fds` is a valid 2-element array for `pipe2` to populate.
    if unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC | libc::O_NONBLOCK) } < 0 {
        return Err(Error::from_io("pipe2", io::Error::last_os_error()));
    }
    // SAFETY: `pipe2` succeeded, returning two newly opened fds owned exclusively here.
    let wake_read = unsafe { OwnedFd::from_raw_fd(fds[0]) };
    let wake_write = unsafe { OwnedFd::from_raw_fd(fds[1]) };
    Ok(RuntimeParts {
        pool,
        stop: Arc::new(AtomicBool::new(false)),
        wake_read,
        wake_write,
        nthreads,
        conn_batch,
    })
}

impl Drop for NbdServer {
    fn drop(&mut self) {
        self.shutdown_inner();
    }
}

fn set_blocking(fd: RawFd) -> io::Result<()> {
    // SAFETY: Kernel validates `fd` for `F_GETFL` / `F_SETFL`.
    let flags = unsafe { libc::fcntl(fd, libc::F_GETFL) };
    if flags < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: Clearing `O_NONBLOCK` on a valid open socket fd.
    if unsafe { libc::fcntl(fd, libc::F_SETFL, flags & !libc::O_NONBLOCK) } < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
}

fn set_tcp_nodelay(fd: RawFd) {
    let mut domain: i32 = 0;
    let mut len = std::mem::size_of::<i32>() as libc::socklen_t;
    // SAFETY: `&mut domain` and `&mut len` are valid pointers matching `socklen_t`.
    let rc = unsafe {
        libc::getsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_DOMAIN,
            &mut domain as *mut i32 as *mut libc::c_void,
            &mut len,
        )
    };
    if rc != 0 || (domain != libc::AF_INET && domain != libc::AF_INET6) {
        return;
    }
    let one: i32 = 1;
    // SAFETY: `&one` is a valid `i32` with matching `socklen_t`.
    unsafe {
        libc::setsockopt(
            fd,
            libc::IPPROTO_TCP,
            libc::TCP_NODELAY,
            &one as *const i32 as *const libc::c_void,
            std::mem::size_of::<i32>() as libc::socklen_t,
        );
    }
}

struct StoppableStream<'a> {
    inner: &'a mut TcpStream,
    stop: &'a AtomicBool,
    deadline: Instant,
}

impl Read for StoppableStream<'_> {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        if !poll_readable_until(self.inner.as_raw_fd(), self.deadline, self.stop)? {
            return Err(io::Error::new(
                io::ErrorKind::TimedOut,
                "handshake timed out or server stopping",
            ));
        }
        self.inner.read(buf)
    }
}

impl Write for StoppableStream<'_> {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        if buf.is_empty() {
            return Ok(0);
        }
        let fd = self.inner.as_raw_fd();
        loop {
            if !poll_writable_until(fd, self.deadline, self.stop)? {
                return Err(io::Error::new(
                    io::ErrorKind::TimedOut,
                    "handshake timed out or server stopping",
                ));
            }
            // SAFETY: `fd` is a valid open TCP socket and `buf` points to `buf.len()` readable bytes.
            let rc = unsafe {
                libc::send(
                    fd,
                    buf.as_ptr() as *const libc::c_void,
                    buf.len(),
                    libc::MSG_DONTWAIT | libc::MSG_NOSIGNAL,
                )
            };
            if rc >= 0 {
                return Ok(rc as usize);
            }
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted || err.kind() == io::ErrorKind::WouldBlock {
                continue;
            }
            return Err(err);
        }
    }

    fn flush(&mut self) -> io::Result<()> {
        self.inner.flush()
    }
}

fn handshake_worker(
    queue: Arc<HandshakeQueue>,
    pool: Arc<WorkerPool>,
    backend: Arc<dyn Backend>,
    readonly: bool,
    max_io_size: Option<u32>,
    stop: Arc<AtomicBool>,
) {
    while let Some(stream) = queue.pop() {
        serve_stream(stream, &pool, &backend, readonly, max_io_size, &stop);
    }
}

fn serve_stream(
    mut stream: TcpStream,
    pool: &Arc<WorkerPool>,
    backend: &Arc<dyn Backend>,
    readonly: bool,
    max_io_size: Option<u32>,
    stop: &AtomicBool,
) {
    if let Err(err) = set_blocking(stream.as_raw_fd()) {
        observe::info(format_args!("set blocking failed: {err}"));
        return;
    }
    set_tcp_nodelay(stream.as_raw_fd());
    set_socket_timeout(stream.as_raw_fd(), HANDSHAKE_TIMEOUT_SECS);
    let negotiated = {
        let mut guard = StoppableStream {
            inner: &mut stream,
            stop,
            deadline: Instant::now() + Duration::from_secs(HANDSHAKE_TIMEOUT_SECS as u64),
        };
        negotiate_newstyle_with_max_io(&mut guard, backend.as_ref(), readonly, max_io_size)
    };
    match negotiated {
        Ok(Some(neg)) => {
            set_socket_timeout(stream.as_raw_fd(), 0);
            if let Err(err) = pool.register(stream, neg) {
                observe::warn(format_args!("register connection failed: {err}"));
            }
        }
        Ok(None) => {}
        Err(err) => observe::info(format_args!("handshake failed: {err}")),
    }
}

fn accept_loop(
    listener: TcpListener,
    wake_read: OwnedFd,
    hs_queue: Arc<HandshakeQueue>,
    stop: Arc<AtomicBool>,
) {
    let mut accept_errors = 0u64;
    let mut pfds = [
        libc::pollfd {
            fd: listener.as_raw_fd(),
            events: libc::POLLIN,
            revents: 0,
        },
        libc::pollfd {
            fd: wake_read.as_raw_fd(),
            events: libc::POLLIN,
            revents: 0,
        },
    ];

    while !stop.load(Ordering::Acquire) {
        pfds[0].revents = 0;
        pfds[1].revents = 0;
        // SAFETY: `pfds` contains 2 valid `pollfd` structs.
        let rc = unsafe { libc::poll(pfds.as_mut_ptr(), 2, observe::stats_poll_timeout_ms()) };
        if rc < 0 {
            if io::Error::last_os_error().kind() == io::ErrorKind::Interrupted {
                continue;
            }
            break;
        }
        if rc == 0 {
            observe::refresh_stats();
            continue;
        }
        if pfds[1].revents != 0 || stop.load(Ordering::Acquire) {
            break;
        }
        if (pfds[0].revents & libc::POLLIN) != 0 {
            loop {
                match listener.accept() {
                    Ok((stream, _)) => {
                        if stop.load(Ordering::Acquire) {
                            break;
                        }
                        if hs_queue.push(stream).is_err() {
                            let total = observe::handshake_rejected();
                            if should_log_rate_limited(total) {
                                observe::warn(format_args!(
                                    "nbd handshake queue full ({}), closing connection (rejected_total={total})",
                                    hs_queue.capacity()
                                ));
                            }
                        }
                    }
                    Err(err) => match classify_accept_error(&err) {
                        AcceptErrorAction::Break => break,
                        AcceptErrorAction::Retry => continue,
                        AcceptErrorAction::Backoff => {
                            accept_errors += 1;
                            if should_log_rate_limited(accept_errors) {
                                observe::warn(format_args!(
                                    "nbd accept failed ({err}), backing off (errors_total={accept_errors})"
                                ));
                            }
                            wait_accept_backoff(wake_read.as_raw_fd(), &stop, 25);
                            break;
                        }
                        AcceptErrorAction::Fatal => {
                            observe::warn(format_args!("nbd accept fatal error: {err}"));
                            return;
                        }
                    },
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use std::fs;
    use std::io::{Read, Write};
    use std::path::PathBuf;
    use std::sync::Arc;

    use super::super::protocol::{
        NBD_FLAG_C_FIXED_NEWSTYLE, NBD_FLAG_C_NO_ZEROES, NBD_MAGIC, NBD_NEW_VERSION, NBD_OPT_LIST,
        NBD_REP_ACK, NBD_REP_MAGIC, NBD_REP_SERVER,
    };
    use super::*;
    use crate::backend::local::{self, LocalBackend};

    fn read_exact(stream: &mut std::net::TcpStream, buf: &mut [u8]) {
        let mut off = 0;
        while off < buf.len() {
            let n = stream.read(&mut buf[off..]).unwrap();
            assert!(n > 0);
            off += n;
        }
    }

    #[test]
    fn tcp_loopback_lists_export() {
        let root = PathBuf::from(format!("/tmp/cubestor-nbd-tcp-{}", std::process::id()));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();
        local::create(&root, "disk", 4096 * 4, 0, 4096).unwrap();
        let backend = LocalBackend::open(&root, false).unwrap();
        let server = NbdServer::start(
            NbdConfig {
                listen: "127.0.0.1:0".parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .unwrap();
        let addr = server.listen_addr();
        let mut sock = std::net::TcpStream::connect(addr).unwrap();
        let mut hdr = [0u8; 18];
        read_exact(&mut sock, &mut hdr);
        assert_eq!(u64::from_be_bytes(hdr[0..8].try_into().unwrap()), NBD_MAGIC);
        let flags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
        sock.write_all(&flags.to_be_bytes()).unwrap();
        let mut opt = [0u8; 16];
        opt[0..8].copy_from_slice(&NBD_NEW_VERSION.to_be_bytes());
        opt[8..12].copy_from_slice(&NBD_OPT_LIST.to_be_bytes());
        sock.write_all(&opt).unwrap();
        let mut saw_disk = false;
        loop {
            let mut oh = [0u8; 20];
            read_exact(&mut sock, &mut oh);
            assert_eq!(
                u64::from_be_bytes(oh[0..8].try_into().unwrap()),
                NBD_REP_MAGIC
            );
            let reply = u32::from_be_bytes(oh[12..16].try_into().unwrap());
            let len = u32::from_be_bytes(oh[16..20].try_into().unwrap()) as usize;
            let mut body = vec![0u8; len];
            if len > 0 {
                read_exact(&mut sock, &mut body);
            }
            if reply == NBD_REP_SERVER {
                let nlen = u32::from_be_bytes(body[0..4].try_into().unwrap()) as usize;
                let name = std::str::from_utf8(&body[4..4 + nlen]).unwrap();
                if name == "disk" {
                    saw_disk = true;
                }
            }
            if reply == NBD_REP_ACK {
                break;
            }
        }
        assert!(saw_disk);
        drop(sock);
        drop(server);
        let _ = fs::remove_dir_all(&root);
    }

    #[test]
    fn shutdown_stops_worker_pool_while_handshake_holds_arc() {
        let root = PathBuf::from(format!(
            "/tmp/cubestor-nbd-shutdown-hs-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();
        local::create(&root, "disk", 65536, 0, 4096).unwrap();

        let backend = Arc::new(LocalBackend::open(&root, false).unwrap());
        let server = NbdServer::start(
            NbdConfig {
                listen: "127.0.0.1:0".parse().unwrap(),
                threads: Some(1),
                readonly: false,
                conn_batch: 8,
                max_io_size: None,
            },
            backend,
        )
        .unwrap();
        let addr = server.listen_addr();

        // Keep a TCP client connected mid-handshake so the handshake thread holds
        // a live Arc<WorkerPool> when server.shutdown() runs.
        let mut stalled = std::net::TcpStream::connect(addr).unwrap();
        let mut banner = [0u8; 18];
        read_exact(&mut stalled, &mut banner);
        assert_eq!(
            u64::from_be_bytes(banner[0..8].try_into().unwrap()),
            NBD_MAGIC
        );

        let pool_ref = Arc::clone(server.pool.as_ref().unwrap());
        server.shutdown();

        // Even with the extra Arc alive, shutdown stopped the worker pool and
        // subsequent registrations must fail immediately.
        let (a, _b) = std::os::unix::net::UnixStream::pair().unwrap();
        let err = pool_ref
            .register(
                a,
                super::super::protocol::NegotiatedExport {
                    name: "disk".to_string(),
                    session: Arc::new(LocalBackend::open(&root, false).unwrap())
                        .open("disk", false)
                        .unwrap(),
                    size: 65536,
                    eflags: 0,
                    structured_replies: false,
                    meta_context_base_allocation: false,
                    max_io_size: None,
                },
            )
            .unwrap_err();
        assert_eq!(err.kind(), std::io::ErrorKind::BrokenPipe);

        drop(stalled);
        drop(pool_ref);
        let _ = fs::remove_dir_all(&root);
    }

    #[test]
    fn max_io_size_advertises_block_size_and_enforces_limit() {
        use super::super::protocol::{
            NBD_CMD_READ, NBD_CMD_WRITE, NBD_INFO_BLOCK_SIZE, NBD_OPT_GO, NBD_REP_INFO,
            NBD_REQUEST_MAGIC, NBD_SIMPLE_REPLY_MAGIC,
        };

        let root = PathBuf::from(format!("/tmp/cubestor-nbd-maxio-{}", std::process::id()));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();
        local::create(&root, "disk", 2 * 1024 * 1024, 0, 4096).unwrap();

        // Reject invalid max_io_size at server start.
        let bad_backend = LocalBackend::open(&root, false).unwrap();
        assert!(NbdServer::start(
            NbdConfig {
                listen: "127.0.0.1:0".parse().unwrap(),
                threads: Some(1),
                readonly: false,
                conn_batch: 1,
                max_io_size: Some(300 * 1024),
            },
            Arc::new(bad_backend),
        )
        .is_err());

        let limit: u32 = 256 * 1024;
        let backend = LocalBackend::open(&root, false).unwrap();
        let server = NbdServer::start(
            NbdConfig {
                listen: "127.0.0.1:0".parse().unwrap(),
                threads: Some(2),
                readonly: false,
                conn_batch: 4,
                max_io_size: Some(limit),
            },
            Arc::new(backend),
        )
        .unwrap();
        let addr = server.listen_addr();
        let mut sock = std::net::TcpStream::connect(addr).unwrap();
        let mut hdr = [0u8; 18];
        read_exact(&mut sock, &mut hdr);
        let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
        sock.write_all(&cflags.to_be_bytes()).unwrap();

        // NBD_OPT_GO requesting NBD_INFO_BLOCK_SIZE.
        let name = b"disk";
        let mut go_data = Vec::new();
        go_data.extend_from_slice(&(name.len() as u32).to_be_bytes());
        go_data.extend_from_slice(name);
        go_data.extend_from_slice(&1u16.to_be_bytes());
        go_data.extend_from_slice(&NBD_INFO_BLOCK_SIZE.to_be_bytes());
        let mut opt = [0u8; 16];
        opt[0..8].copy_from_slice(&NBD_NEW_VERSION.to_be_bytes());
        opt[8..12].copy_from_slice(&NBD_OPT_GO.to_be_bytes());
        opt[12..16].copy_from_slice(&(go_data.len() as u32).to_be_bytes());
        sock.write_all(&opt).unwrap();
        sock.write_all(&go_data).unwrap();

        let mut advertised_max = None;
        loop {
            let mut oh = [0u8; 20];
            read_exact(&mut sock, &mut oh);
            let reply = u32::from_be_bytes(oh[12..16].try_into().unwrap());
            let len = u32::from_be_bytes(oh[16..20].try_into().unwrap()) as usize;
            let mut body = vec![0u8; len];
            if len > 0 {
                read_exact(&mut sock, &mut body);
            }
            if reply == NBD_REP_INFO && body.len() == 14 {
                let kind = u16::from_be_bytes([body[0], body[1]]);
                if kind == NBD_INFO_BLOCK_SIZE {
                    advertised_max = Some(u32::from_be_bytes(body[10..14].try_into().unwrap()));
                }
            }
            if reply == NBD_REP_ACK {
                break;
            }
        }
        assert_eq!(advertised_max, Some(limit));

        let send_req =
            |sock: &mut std::net::TcpStream, cmd: u16, handle: u64, off: u64, len: u32| {
                let mut req = [0u8; 28];
                req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
                req[6..8].copy_from_slice(&cmd.to_be_bytes());
                req[8..16].copy_from_slice(&handle.to_be_bytes());
                req[16..24].copy_from_slice(&off.to_be_bytes());
                req[24..28].copy_from_slice(&len.to_be_bytes());
                sock.write_all(&req).unwrap();
            };
        let recv_rep = |sock: &mut std::net::TcpStream| -> (u32, u64) {
            let mut rep = [0u8; 16];
            read_exact(sock, &mut rep);
            assert_eq!(
                u32::from_be_bytes(rep[0..4].try_into().unwrap()),
                NBD_SIMPLE_REPLY_MAGIC
            );
            (
                u32::from_be_bytes(rep[4..8].try_into().unwrap()),
                u64::from_be_bytes(rep[8..16].try_into().unwrap()),
            )
        };

        // 512 KiB write (> 256 KiB limit) must return EINVAL while keeping connection alive.
        let oversized = vec![0x5au8; (limit * 2) as usize];
        send_req(&mut sock, NBD_CMD_WRITE, 1, 0, limit * 2);
        sock.write_all(&oversized).unwrap();
        assert_eq!(recv_rep(&mut sock), (libc::EINVAL as u32, 1));

        // 512 KiB read (> 256 KiB limit) must return EINVAL.
        send_req(&mut sock, NBD_CMD_READ, 2, 0, limit * 2);
        assert_eq!(recv_rep(&mut sock), (libc::EINVAL as u32, 2));

        // 256 KiB write + read (== limit) must succeed.
        let valid: Vec<u8> = (0..limit as usize)
            .map(|i| ((i / 4096) as u8).wrapping_mul(17).wrapping_add(3))
            .collect();
        send_req(&mut sock, NBD_CMD_WRITE, 3, 0, limit);
        sock.write_all(&valid).unwrap();
        assert_eq!(recv_rep(&mut sock), (0, 3));

        send_req(&mut sock, NBD_CMD_READ, 4, 0, limit);
        assert_eq!(recv_rep(&mut sock), (0, 4));
        let mut got = vec![0u8; limit as usize];
        read_exact(&mut sock, &mut got);
        assert_eq!(got, valid);

        drop(sock);
        drop(server);

        // When a volume's preferred block size exceeds max_io_size, NBD_INFO_BLOCK_SIZE
        // must clamp preferred <= maximum to satisfy the NBD specification.
        local::create(&root, "bigblk", 2 * 1024 * 1024, 0, 256 * 1024).unwrap();
        let clamp_limit: u32 = 64 * 1024;
        let clamp_backend = LocalBackend::open(&root, false).unwrap();
        let clamp_srv = NbdServer::start(
            NbdConfig {
                listen: "127.0.0.1:0".parse().unwrap(),
                threads: Some(1),
                readonly: false,
                conn_batch: 1,
                max_io_size: Some(clamp_limit),
            },
            Arc::new(clamp_backend),
        )
        .unwrap();
        let mut sock = std::net::TcpStream::connect(clamp_srv.listen_addr()).unwrap();
        let mut hdr = [0u8; 18];
        read_exact(&mut sock, &mut hdr);
        let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
        sock.write_all(&cflags.to_be_bytes()).unwrap();
        let name = b"bigblk";
        let mut go_data = Vec::new();
        go_data.extend_from_slice(&(name.len() as u32).to_be_bytes());
        go_data.extend_from_slice(name);
        go_data.extend_from_slice(&1u16.to_be_bytes());
        go_data.extend_from_slice(&NBD_INFO_BLOCK_SIZE.to_be_bytes());
        let mut opt = [0u8; 16];
        opt[0..8].copy_from_slice(&NBD_NEW_VERSION.to_be_bytes());
        opt[8..12].copy_from_slice(&NBD_OPT_GO.to_be_bytes());
        opt[12..16].copy_from_slice(&(go_data.len() as u32).to_be_bytes());
        sock.write_all(&opt).unwrap();
        sock.write_all(&go_data).unwrap();
        let mut clamped = None;
        loop {
            let mut oh = [0u8; 20];
            read_exact(&mut sock, &mut oh);
            let reply = u32::from_be_bytes(oh[12..16].try_into().unwrap());
            let len = u32::from_be_bytes(oh[16..20].try_into().unwrap()) as usize;
            let mut body = vec![0u8; len];
            if len > 0 {
                read_exact(&mut sock, &mut body);
            }
            if reply == NBD_REP_INFO && body.len() == 14 {
                let kind = u16::from_be_bytes([body[0], body[1]]);
                if kind == NBD_INFO_BLOCK_SIZE {
                    let min_b = u32::from_be_bytes(body[2..6].try_into().unwrap());
                    let pref_b = u32::from_be_bytes(body[6..10].try_into().unwrap());
                    let max_b = u32::from_be_bytes(body[10..14].try_into().unwrap());
                    clamped = Some((min_b, pref_b, max_b));
                }
            }
            if reply == NBD_REP_ACK {
                break;
            }
        }
        assert_eq!(clamped, Some((512, clamp_limit, clamp_limit)));
        drop(sock);
        drop(clamp_srv);
        let _ = fs::remove_dir_all(&root);
    }

    #[test]
    fn nbd_handshake_fixed_pool_absorbs_concurrent_burst() {
        use std::sync::Barrier;

        let root = PathBuf::from(format!("/tmp/cubestor-nbd-burst-{}", std::process::id()));
        let _ = fs::remove_dir_all(&root);
        fs::create_dir_all(&root).unwrap();
        local::create(&root, "disk", 4096 * 4, 0, 4096).unwrap();
        let backend = LocalBackend::open(&root, false).unwrap();
        let server = NbdServer::start(
            NbdConfig {
                listen: "127.0.0.1:0".parse().unwrap(),
                threads: Some(2),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            Arc::new(backend),
        )
        .unwrap();
        assert_eq!(server.hs_queue.capacity(), ACCEPT_QUEUE_CAPACITY);
        assert_eq!(server.hs_threads.len(), ACCEPT_WORKERS_MIN);
        let addr = server.listen_addr();

        let n = 64;
        let barrier = Arc::new(Barrier::new(n));
        let mut handles = Vec::with_capacity(n);
        for _ in 0..n {
            let b = Arc::clone(&barrier);
            handles.push(thread::spawn(move || {
                b.wait();
                let mut sock = std::net::TcpStream::connect(addr).expect("connect nbd");
                let mut hdr = [0u8; 18];
                read_exact(&mut sock, &mut hdr);
                assert_eq!(u64::from_be_bytes(hdr[0..8].try_into().unwrap()), NBD_MAGIC);
                let flags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
                sock.write_all(&flags.to_be_bytes()).unwrap();
                let mut opt = [0u8; 16];
                opt[0..8].copy_from_slice(&NBD_NEW_VERSION.to_be_bytes());
                opt[8..12].copy_from_slice(&NBD_OPT_LIST.to_be_bytes());
                sock.write_all(&opt).unwrap();
                let mut saw_disk = false;
                loop {
                    let mut oh = [0u8; 20];
                    read_exact(&mut sock, &mut oh);
                    let reply = u32::from_be_bytes(oh[12..16].try_into().unwrap());
                    let len = u32::from_be_bytes(oh[16..20].try_into().unwrap()) as usize;
                    let mut body = vec![0u8; len];
                    if len > 0 {
                        read_exact(&mut sock, &mut body);
                    }
                    if reply == NBD_REP_SERVER {
                        let nlen = u32::from_be_bytes(body[0..4].try_into().unwrap()) as usize;
                        if std::str::from_utf8(&body[4..4 + nlen]).unwrap() == "disk" {
                            saw_disk = true;
                        }
                    }
                    if reply == NBD_REP_ACK {
                        break;
                    }
                }
                assert!(saw_disk);
            }));
        }
        for h in handles {
            h.join().expect("nbd burst client panicked");
        }
        drop(server);
        let _ = fs::remove_dir_all(&root);
    }

    #[test]
    fn shutdown_aborts_handshake_blocked_on_write_quickly() {
        use std::sync::{Condvar, Mutex};

        struct LargeListBackend {
            exports: Vec<String>,
            listed: Arc<(Mutex<bool>, Condvar)>,
        }

        impl Backend for LargeListBackend {
            fn name(&self) -> &'static str {
                "large-list-mock"
            }

            fn list_exports(&self) -> Result<Vec<String>> {
                let (lock, cv) = &*self.listed;
                *lock.lock().unwrap() = true;
                cv.notify_all();
                Ok(self.exports.clone())
            }

            fn open(
                &self,
                name: &str,
                _force_readonly: bool,
            ) -> Result<Arc<dyn crate::core::Session>> {
                Err(Error::new(libc::ENOENT, format!("export {name} not found")))
            }

            fn shutdown(&self) {}
        }

        // Generate ~4 MiB of export entries so NBD_OPT_LIST fills the TCP send buffer
        // when the peer stops reading.
        let exports: Vec<String> = (0..2048)
            .map(|i| format!("vol-{i:04}-{}", "x".repeat(2000)))
            .collect();
        let listed = Arc::new((Mutex::new(false), Condvar::new()));
        let backend = Arc::new(LargeListBackend {
            exports,
            listed: Arc::clone(&listed),
        });
        let server = NbdServer::start(
            NbdConfig {
                listen: "127.0.0.1:0".parse().unwrap(),
                threads: Some(1),
                conn_batch: 1,
                readonly: false,
                max_io_size: None,
            },
            backend,
        )
        .unwrap();
        let addr = server.listen_addr();

        let mut sock = std::net::TcpStream::connect(addr).unwrap();
        let small_rcvbuf: libc::c_int = 4096;
        // SAFETY: `&small_rcvbuf` is a valid `c_int` with matching `socklen_t`.
        unsafe {
            libc::setsockopt(
                sock.as_raw_fd(),
                libc::SOL_SOCKET,
                libc::SO_RCVBUF,
                &small_rcvbuf as *const libc::c_int as *const libc::c_void,
                std::mem::size_of::<libc::c_int>() as libc::socklen_t,
            );
        }

        let mut hdr = [0u8; 18];
        read_exact(&mut sock, &mut hdr);
        assert_eq!(u64::from_be_bytes(hdr[0..8].try_into().unwrap()), NBD_MAGIC);

        let flags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
        sock.write_all(&flags.to_be_bytes()).unwrap();
        let mut opt = [0u8; 16];
        opt[0..8].copy_from_slice(&NBD_NEW_VERSION.to_be_bytes());
        opt[8..12].copy_from_slice(&NBD_OPT_LIST.to_be_bytes());
        sock.write_all(&opt).unwrap();

        // Wait until the handshake worker has entered NBD_OPT_LIST and begun writing
        // to the socket, then stop reading so the TCP send buffer fills up.
        let (lock, cv) = &*listed;
        let guard = lock.lock().unwrap();
        let (guard, timeout) = cv
            .wait_timeout_while(guard, Duration::from_secs(5), |done| !*done)
            .unwrap();
        assert!(!timeout.timed_out(), "server did not enter list_exports");
        drop(guard);

        // Wait until unread reply bytes appear on the client socket, confirming the
        // server is actively writing the large NBD_OPT_LIST response.
        let wait_start = Instant::now();
        let mut unread: libc::c_int = 0;
        while wait_start.elapsed() < Duration::from_secs(5) {
            // SAFETY: `&mut unread` is a valid `c_int` pointer for `FIONREAD`.
            let rc = unsafe { libc::ioctl(sock.as_raw_fd(), libc::FIONREAD, &mut unread) };
            if rc == 0 && unread > 0 {
                break;
            }
            thread::sleep(Duration::from_millis(5));
        }
        assert!(unread > 0, "expected server to begin writing list response");

        let shutdown_start = Instant::now();
        server.shutdown();
        let elapsed = shutdown_start.elapsed();
        assert!(
            elapsed < Duration::from_secs(3),
            "shutdown took {elapsed:?}, expected well below {HANDSHAKE_TIMEOUT_SECS}s"
        );
        drop(sock);
    }
}
