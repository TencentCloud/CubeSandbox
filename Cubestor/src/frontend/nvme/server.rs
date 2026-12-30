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

//! NVMe/TCP target on a loopback (or any configured) TCP port.
//!
//! Header and data digests are refused. Each accepted socket is handed to
//! the worker pool after the ICReq exchange and the Connect capsule.

use std::io::{self, ErrorKind};
use std::net::{SocketAddr, TcpListener, TcpStream};
use std::os::fd::{AsRawFd, FromRawFd, IntoRawFd, OwnedFd, RawFd};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use super::controller::Target;
use super::pool::{PoolShared, WorkerPool};
use super::wire::{self, Pdu};
use crate::core::{Backend, Error, Frontend, Result};
use crate::io_util::{
    classify_accept_error, listen_backlog_for_queue, raise_listen_backlog, should_log_rate_limited,
    wait_accept_backoff, AcceptErrorAction, BoundedQueue, ACCEPT_QUEUE_CAPACITY,
    ACCEPT_WORKERS_MAX, ACCEPT_WORKERS_MIN,
};
use crate::observe;

const HANDSHAKE_TIMEOUT_SECS: i64 = 30;

type HandshakeQueue = BoundedQueue<TcpStream>;

#[derive(Clone, Debug)]
pub struct NvmeConfig {
    pub listen: SocketAddr,
    pub threads: Option<usize>,
    pub conn_batch: usize,
    pub readonly: bool,
    pub io_queues: u16,
    pub max_io_size: Option<u32>,
}

pub struct NvmeServer {
    pool: Option<WorkerPool>,
    pool_shared: Arc<PoolShared>,
    target: Arc<Target>,
    backend: Arc<dyn Backend>,
    stop: Arc<AtomicBool>,
    bound: SocketAddr,
    wake_write: Option<OwnedFd>,
    listener_thread: Option<JoinHandle<()>>,
    hs_queue: Arc<HandshakeQueue>,
    hs_threads: Vec<JoinHandle<()>>,
}

impl NvmeServer {
    pub fn start(cfg: NvmeConfig, backend: Arc<dyn Backend>) -> Result<Self> {
        Self::start_with_accept_queue(cfg, backend, ACCEPT_QUEUE_CAPACITY)
    }

    pub fn start_with_accept_queue(
        cfg: NvmeConfig,
        backend: Arc<dyn Backend>,
        accept_queue: usize,
    ) -> Result<Self> {
        if !cfg.listen.ip().is_loopback() {
            return Err(Error::einval(format!(
                "nvme listen {} must be loopback",
                cfg.listen
            )));
        }
        if cfg.io_queues == 0 || cfg.io_queues > crate::frontend::MAX_FRONTEND_IO_QUEUES {
            return Err(Error::einval(format!(
                "nvme io-queues must be in 1..={}",
                crate::frontend::MAX_FRONTEND_IO_QUEUES
            )));
        }
        let listener = TcpListener::bind(cfg.listen).map_err(|e| Error::from_io("bind nvme", e))?;
        raise_listen_backlog(listener.as_raw_fd(), listen_backlog_for_queue(accept_queue))
            .map_err(|e| Error::from_io("nvme listen backlog", e))?;
        listener
            .set_nonblocking(true)
            .map_err(|e| Error::from_io("nvme nonblocking", e))?;
        let bound = listener
            .local_addr()
            .map_err(|e| Error::from_io("nvme local_addr", e))?;
        let threads = cfg
            .threads
            .unwrap_or_else(crate::frontend::default_worker_threads)
            .max(1);
        let max_io_queues =
            crate::frontend::max_io_queues_for(crate::frontend::online_cpus(), threads);
        let max_transfer = match cfg.max_io_size {
            Some(bytes) => {
                crate::config::validate_frontend_max_io_size(bytes).map_err(Error::einval)? as usize
            }
            None => wire::MAX_TRANSFER,
        };
        let pool = WorkerPool::start(threads, cfg.conn_batch)
            .map_err(|e| Error::from_io("start nvme workers", e))?;
        let target = Target::new(
            Arc::clone(&backend),
            cfg.readonly,
            max_io_queues,
            max_transfer,
            bound,
        );
        observe::info(format_args!(
            "nvme listening {bound} threads {threads} accept-queue {accept_queue} io-queues {} max-io-queues {max_io_queues} max-io-size {max_transfer} readonly {}",
            cfg.io_queues, cfg.readonly
        ));

        let mut fds = [-1 as RawFd; 2];
        // SAFETY: `fds` is a valid 2-element array for `pipe2` to populate.
        if unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC | libc::O_NONBLOCK) } < 0 {
            return Err(Error::from_io("pipe2", io::Error::last_os_error()));
        }
        // SAFETY: `pipe2` succeeded, returning two newly opened fds owned exclusively here.
        let wake_read = unsafe { OwnedFd::from_raw_fd(fds[0]) };
        let wake_write = unsafe { OwnedFd::from_raw_fd(fds[1]) };
        let stop = Arc::new(AtomicBool::new(false));
        let hs_queue = Arc::new(HandshakeQueue::new(accept_queue));
        let hs_workers = threads.clamp(ACCEPT_WORKERS_MIN, ACCEPT_WORKERS_MAX);
        let mut hs_threads = Vec::with_capacity(hs_workers);
        for i in 0..hs_workers {
            let q = Arc::clone(&hs_queue);
            let pool_hub = pool.hub();
            let tgt = Arc::clone(&target);
            let stop_w = Arc::clone(&stop);
            match thread::Builder::new()
                .name(format!("cubestord-nvme-hs-{i}"))
                .spawn(move || handshake_worker(q, pool_hub, tgt, stop_w))
            {
                Ok(h) => hs_threads.push(h),
                Err(e) => {
                    stop.store(true, Ordering::Release);
                    hs_queue.close();
                    for h in hs_threads {
                        let _ = h.join();
                    }
                    return Err(Error::from_io("spawn nvme handshake", e));
                }
            }
        }
        let hs_accept = Arc::clone(&hs_queue);
        let stop_thread = Arc::clone(&stop);
        let listener_thread = match thread::Builder::new()
            .name("cubestord-nvme-accept".to_string())
            .spawn(move || accept_loop(listener, wake_read, hs_accept, stop_thread))
        {
            Ok(h) => h,
            Err(e) => {
                stop.store(true, Ordering::Release);
                hs_queue.close();
                for h in hs_threads {
                    let _ = h.join();
                }
                return Err(Error::from_io("spawn nvme accept", e));
            }
        };
        let pool_shared = pool.hub();
        Ok(Self {
            pool: Some(pool),
            pool_shared,
            target,
            backend,
            stop,
            bound,
            wake_write: Some(wake_write),
            listener_thread: Some(listener_thread),
            hs_queue,
            hs_threads,
        })
    }

    pub fn bound_addr(&self) -> SocketAddr {
        self.bound
    }

    pub fn drain_export(&self, export_name: &str) -> usize {
        self.drain_export_controller(export_name, None)
    }

    pub fn drain_export_controller(&self, export_name: &str, target_cntlid: Option<u16>) -> usize {
        let cntlids = self.target.drain_export(export_name, target_cntlid);
        if cntlids.is_empty() {
            return 0;
        }
        let _ = super::pool::drain_controllers(&self.pool_shared, &cntlids);
        cntlids.len()
    }

    pub fn shutdown(mut self) {
        self.shutdown_inner();
    }

    fn shutdown_inner(&mut self) {
        self.stop.store(true, Ordering::Release);
        self.backend.begin_shutdown();
        if let Some(wake) = self.wake_write.take() {
            let one = 1u8;
            // SAFETY: `wake` is a valid open pipe fd and `&one` points to 1 readable byte.
            unsafe {
                libc::write(wake.as_raw_fd(), (&one as *const u8).cast(), 1);
            }
        }
        if let Some(handle) = self.listener_thread.take() {
            let _ = handle.join();
        }
        self.hs_queue.close();
        for handle in self.hs_threads.drain(..) {
            let _ = handle.join();
        }
        if let Some(mut pool) = self.pool.take() {
            pool.shutdown();
        }
        self.backend.shutdown();
    }
}

impl Frontend for NvmeServer {
    fn shutdown(self: Box<Self>) {
        (*self).shutdown();
    }

    fn run_env(&self) -> Vec<(&'static str, String)> {
        vec![
            ("CUBESTOR_FRONTEND", "nvme".to_string()),
            ("nvme_addr", self.bound.ip().to_string()),
            ("nvme_port", self.bound.port().to_string()),
            ("uri", format!("nvme://{}", self.bound)),
        ]
    }

    fn bound_endpoint(&self) -> Option<String> {
        Some(self.bound.to_string())
    }

    fn drain_hook(&self) -> Option<crate::core::DrainHook> {
        let target = Arc::clone(&self.target);
        let pool = Arc::clone(&self.pool_shared);
        Some(Arc::new(
            move |export_name: &str, target_cntlid: Option<u16>| {
                let cntlids = target.drain_export(export_name, target_cntlid);
                if cntlids.is_empty() {
                    return 0;
                }
                let _ = super::pool::drain_controllers(&pool, &cntlids);
                cntlids.len()
            },
        ))
    }
}

impl Drop for NvmeServer {
    fn drop(&mut self) {
        self.shutdown_inner();
    }
}

fn handshake_worker(
    queue: Arc<HandshakeQueue>,
    pool: Arc<PoolShared>,
    target: Arc<Target>,
    stop: Arc<AtomicBool>,
) {
    while let Some(stream) = queue.pop() {
        if let Err(err) = handshake(stream, &pool, &target, &stop) {
            observe::info(format_args!("nvme handshake failed: {err}"));
        }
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
        let rc = unsafe { libc::poll(pfds.as_mut_ptr(), 2, -1) };
        if rc < 0 {
            if io::Error::last_os_error().kind() == ErrorKind::Interrupted {
                continue;
            }
            break;
        }
        if pfds[1].revents != 0 || stop.load(Ordering::Acquire) {
            break;
        }
        if pfds[0].revents & libc::POLLIN == 0 {
            continue;
        }
        loop {
            match listener.accept() {
                Ok((stream, peer)) => {
                    if stop.load(Ordering::Acquire) {
                        break;
                    }
                    if hs_queue.push(stream).is_err() {
                        let total = observe::nvme_handshake_rejected();
                        if should_log_rate_limited(total) {
                            observe::warn(format_args!(
                                "nvme handshake queue full ({}), closing {peer} (rejected_total={total})",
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
                                "nvme accept failed ({err}), backing off (errors_total={accept_errors})"
                            ));
                        }
                        wait_accept_backoff(wake_read.as_raw_fd(), &stop, 25);
                        break;
                    }
                    AcceptErrorAction::Fatal => {
                        observe::warn(format_args!("nvme accept fatal error: {err}"));
                        return;
                    }
                },
            }
        }
    }
}

fn handshake(
    stream: TcpStream,
    pool: &Arc<PoolShared>,
    target: &Arc<Target>,
    stop: &AtomicBool,
) -> io::Result<()> {
    let _ = stream.set_nodelay(true);
    stream.set_nonblocking(false)?;
    let fd = stream.as_raw_fd();
    set_timeout(fd, HANDSHAKE_TIMEOUT_SECS);
    let deadline = Instant::now() + Duration::from_secs(HANDSHAKE_TIMEOUT_SECS as u64);
    let max_transfer = target.max_transfer();
    let Pdu::IcReq { pfv, hpda, digest } =
        wire::read_pdu_with_max_until(fd, max_transfer, deadline, stop)?
    else {
        return Err(io::Error::new(ErrorKind::InvalidData, "expected ICReq"));
    };
    if pfv != 0 || hpda != 0 || digest != 0 {
        return Err(io::Error::new(ErrorKind::InvalidData, "unsupported ICReq"));
    }
    wire::send_icresp(fd, max_transfer as u32)?;
    let Pdu::Capsule { sqe, data } =
        wire::read_pdu_with_max_until(fd, max_transfer, deadline, stop)?
    else {
        return Err(io::Error::new(ErrorKind::InvalidData, "expected Connect"));
    };
    let result = target.connect(&sqe, &data);
    let mut sqhd = 0u16;
    let depth = result.queue.as_ref().map(|q| q.depth).unwrap_or(2);
    let disabled = result.queue.as_ref().is_some_and(|q| q.sqhd_disabled);
    let qid = result.queue.as_ref().map(|q| q.qid).unwrap_or(0);
    if let Err(err) = wire::send_completion_with_max(
        fd,
        qid,
        &mut sqhd,
        depth,
        disabled,
        result.cid,
        result.dw0,
        0,
        result.status,
        &[],
        max_transfer,
    ) {
        if let Some(queue) = result.queue {
            pool.release_unregistered(target, queue);
        }
        return Err(err);
    }
    let Some(mut queue) = result.queue else {
        return Ok(());
    };
    if result.status != 0 {
        pool.release_unregistered(target, queue);
        return Ok(());
    }
    queue.sqhd = sqhd;
    set_timeout(fd, 0);
    // SAFETY: `stream.into_raw_fd()` transfers unique ownership of the open socket fd.
    let owned = unsafe { OwnedFd::from_raw_fd(stream.into_raw_fd()) };
    pool.register(owned, Arc::clone(target), queue)
}

fn set_timeout(fd: RawFd, secs: i64) {
    let tv = libc::timeval {
        tv_sec: secs as _,
        tv_usec: 0,
    };
    // SAFETY: `&tv` points to a valid `libc::timeval` with matching `socklen_t`.
    unsafe {
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_RCVTIMEO,
            (&tv as *const libc::timeval).cast(),
            std::mem::size_of::<libc::timeval>() as libc::socklen_t,
        );
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_SNDTIMEO,
            (&tv as *const libc::timeval).cast(),
            std::mem::size_of::<libc::timeval>() as libc::socklen_t,
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::core::Session;
    use std::io::Write;

    struct DummyBackend;

    impl Backend for DummyBackend {
        fn name(&self) -> &'static str {
            "dummy"
        }
        fn list_exports(&self) -> Result<Vec<String>> {
            Ok(Vec::new())
        }
        fn open(&self, _export_name: &str, _force_readonly: bool) -> Result<Arc<dyn Session>> {
            Err(Error::new(libc::ENOENT, "unused"))
        }
        fn shutdown(&self) {}
    }

    #[test]
    fn shutdown_wakes_worker_stalled_mid_icreq_pdu() {
        let server = NvmeServer::start(
            NvmeConfig {
                listen: "127.0.0.1:0".parse().unwrap(),
                threads: Some(2),
                conn_batch: 4,
                readonly: false,
                io_queues: 1,
                max_io_size: None,
            },
            Arc::new(DummyBackend),
        )
        .unwrap();
        let addr = server.bound_addr();

        // Send only 4 bytes of an 8-byte common header (and 128-byte ICReq)
        // and keep the socket open so the handshake worker stalls mid-PDU.
        let mut partial = TcpStream::connect(addr).unwrap();
        partial.write_all(&[wire::ICREQ, 0, 128, 0]).unwrap();
        thread::sleep(Duration::from_millis(50));

        let started = Instant::now();
        server.shutdown();
        assert!(
            started.elapsed() < Duration::from_secs(2),
            "nvme shutdown stalled on partial ICReq PDU: {:?}",
            started.elapsed()
        );
        drop(partial);
    }

    #[test]
    fn shutdown_signals_backend_begin_shutdown_before_shutdown() {
        use std::sync::atomic::AtomicUsize;

        struct OrderBackend {
            events: Arc<AtomicUsize>,
            saw_begin_before_shutdown: Arc<AtomicBool>,
        }

        impl Backend for OrderBackend {
            fn name(&self) -> &'static str {
                "order"
            }
            fn list_exports(&self) -> Result<Vec<String>> {
                Ok(Vec::new())
            }
            fn open(&self, _export_name: &str, _force_readonly: bool) -> Result<Arc<dyn Session>> {
                Err(Error::new(libc::ENOENT, "unused"))
            }
            fn begin_shutdown(&self) {
                self.events.fetch_add(1, Ordering::SeqCst);
            }
            fn shutdown(&self) {
                if self.events.load(Ordering::SeqCst) >= 1 {
                    self.saw_begin_before_shutdown.store(true, Ordering::SeqCst);
                }
            }
        }

        let events = Arc::new(AtomicUsize::new(0));
        let saw_begin = Arc::new(AtomicBool::new(false));
        let server = NvmeServer::start(
            NvmeConfig {
                listen: "127.0.0.1:0".parse().unwrap(),
                threads: Some(1),
                conn_batch: 4,
                readonly: false,
                io_queues: 1,
                max_io_size: None,
            },
            Arc::new(OrderBackend {
                events: Arc::clone(&events),
                saw_begin_before_shutdown: Arc::clone(&saw_begin),
            }),
        )
        .unwrap();
        server.shutdown();
        assert!(saw_begin.load(Ordering::SeqCst));
    }
}
