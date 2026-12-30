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

//! ublk frontend daemon lifecycle, loopback TCP control protocol, and parallel
//! `UBLK_F_USER_RECOVERY` takeover on daemon restart.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::fs::OpenOptions;
use std::io::{self, Read, Write};
use std::net::{SocketAddr, TcpListener, TcpStream};
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use super::ctrl::UblkControl;
use super::uapi::{
    page_size, UblkCtrlDevInfo, UblkParamBasic, UblkParamDiscard, UblkParams, UBLK_ATTR_FUA,
    UBLK_ATTR_READ_ONLY, UBLK_ATTR_VOLATILE_CACHE, UBLK_BLOCK_DEV_PREFIX, UBLK_CHAR_DEV_PREFIX,
    UBLK_F_CMD_IOCTL_ENCODE, UBLK_F_URING_CMD_COMP_IN_TASK, UBLK_F_USER_COPY, UBLK_F_USER_RECOVERY,
    UBLK_F_USER_RECOVERY_REISSUE, UBLK_PARAM_TYPE_BASIC, UBLK_PARAM_TYPE_DISCARD, UBLK_S_DEV_DEAD,
    UBLK_S_DEV_LIVE, UBLK_S_DEV_QUIESCED,
};
use super::worker::{MmapRegion, UblkDeviceRuntime, WorkerPool};
use super::{
    list_bindings, parse_ublk_dev_id, remove_binding_if_matches, ublk_block_sysfs_ino,
    write_binding, UblkBinding, BIND_DIR, DEFAULT_UBLK_IO_QUEUES, DEFAULT_UBLK_QUEUE_DEPTH,
};
use crate::bindings::{
    self, record_device as record_unified_binding,
    refresh_or_record_device as refresh_unified_binding, remove_by_dev_name as remove_unified_name,
    remove_if_ino_matches as remove_unified_if_ino, BINDINGS_DIR,
};
use crate::core::{Backend, Error, Frontend, Result};
use crate::frontend::default_worker_threads;
use crate::io_util::{
    classify_accept_error, listen_backlog_for_queue, lock_unpoison, poll_readable_until,
    raise_listen_backlog, should_log_rate_limited, wait_accept_backoff, AcceptErrorAction,
    BoundedQueue, ACCEPT_QUEUE_CAPACITY,
};
use crate::observe;

const UBLK_CONTROL_WORKERS_MIN: usize = 8;
const UBLK_CONTROL_WORKERS_MAX: usize = 32;
const CONTROL_READ_TIMEOUT_SECS: i64 = 5;
const CONTROL_IO_TIMEOUT_SECS: i64 = 60;
const MAX_IO_BYTES_CAP: u32 = 512 * 1024;
const MAX_QUEUE_DEPTH: u16 = 1024;
const DRAIN_TIMEOUT: Duration = Duration::from_secs(30);
/// Linux 6.6 `UBLK_DAEMON_MONITOR_PERIOD` is 5s (`5 * HZ`); allow comfortable
/// headroom for all devices to transition `LIVE` -> `QUIESCED` on restart.
const RECOVERY_STATE_WAIT: Duration = Duration::from_secs(15);
const RECOVERY_OPEN_WAIT: Duration = Duration::from_secs(3);
const DEVICE_READY_WAIT: Duration = Duration::from_secs(10);

#[derive(Clone, Debug)]
pub struct UblkConfig {
    pub listen: SocketAddr,
    pub threads: Option<usize>,
    pub readonly: bool,
    pub io_queues: u16,
    pub queue_depth: u16,
    pub max_io_size: Option<u32>,
    pub bind_dir: PathBuf,
    pub bindings_dir: PathBuf,
    pub control_endpoint: String,
}

impl UblkConfig {
    pub fn new(listen: SocketAddr) -> Self {
        Self {
            listen,
            threads: None,
            readonly: false,
            io_queues: DEFAULT_UBLK_IO_QUEUES,
            queue_depth: DEFAULT_UBLK_QUEUE_DEPTH,
            max_io_size: None,
            bind_dir: PathBuf::from(BIND_DIR),
            bindings_dir: PathBuf::from(BINDINGS_DIR),
            control_endpoint: String::new(),
        }
    }
}

const REQUIRED_UBLK_FLAGS: u64 = UBLK_F_USER_COPY
    | UBLK_F_USER_RECOVERY
    | UBLK_F_USER_RECOVERY_REISSUE
    | UBLK_F_CMD_IOCTL_ENCODE;

struct ManagedDevice {
    runtime: Arc<UblkDeviceRuntime>,
    worker_indices: Vec<usize>,
    binding: UblkBinding,
    major_minor: Option<(u32, u32)>,
    sysfs_ino: u64,
}

#[derive(Default)]
struct DeviceTable {
    devices: BTreeMap<u32, ManagedDevice>,
    by_export: HashMap<String, u32>,
    pending_exports: HashSet<String>,
    detaching: HashSet<u32>,
}

struct ServerShared {
    backend: Arc<dyn Backend>,
    pool: WorkerPool,
    table: Mutex<DeviceTable>,
    bound: SocketAddr,
    readonly: bool,
    default_io_queues: u16,
    default_queue_depth: u16,
    max_io_bytes_cap: u32,
    bind_dir: PathBuf,
    bindings_dir: PathBuf,
    control_endpoint: Mutex<String>,
    dev_flags: u64,
    online_cpus: usize,
    stop: AtomicBool,
    #[cfg(test)]
    clients: AtomicUsize,
}

pub struct UblkServer {
    shared: Arc<ServerShared>,
    wake_write: Option<OwnedFd>,
    listener_thread: Option<JoinHandle<()>>,
    control_queue: Arc<BoundedQueue<TcpStream>>,
    control_threads: Vec<JoinHandle<()>>,
}

impl UblkServer {
    pub fn start(cfg: UblkConfig, backend: Arc<dyn Backend>) -> Result<Self> {
        Self::start_with_accept_queue(cfg, backend, ACCEPT_QUEUE_CAPACITY)
    }

    pub fn start_with_accept_queue(
        cfg: UblkConfig,
        backend: Arc<dyn Backend>,
        accept_queue: usize,
    ) -> Result<Self> {
        if !cfg.listen.ip().is_loopback() {
            return Err(Error::einval(format!(
                "ublk listen {} must be loopback",
                cfg.listen
            )));
        }
        if cfg.io_queues == 0 || cfg.io_queues > crate::frontend::MAX_FRONTEND_IO_QUEUES {
            return Err(Error::einval(format!(
                "ublk io-queues must be in 1..={}",
                crate::frontend::MAX_FRONTEND_IO_QUEUES
            )));
        }
        if cfg.queue_depth == 0 || cfg.queue_depth > MAX_QUEUE_DEPTH {
            return Err(Error::einval(format!(
                "ublk queue-depth must be in 1..={MAX_QUEUE_DEPTH}"
            )));
        }
        let max_io_bytes_cap = match cfg.max_io_size {
            Some(bytes) => {
                crate::config::validate_frontend_max_io_size(bytes).map_err(Error::einval)?
            }
            None => MAX_IO_BYTES_CAP,
        };

        let dev_flags = probe_kernel_features()?;
        let listener =
            TcpListener::bind(cfg.listen).map_err(|e| Error::from_io("bind ublk control", e))?;
        raise_listen_backlog(listener.as_raw_fd(), listen_backlog_for_queue(accept_queue))
            .map_err(|e| Error::from_io("ublk listen backlog", e))?;
        listener
            .set_nonblocking(true)
            .map_err(|e| Error::from_io("ublk nonblocking", e))?;
        let bound = listener
            .local_addr()
            .map_err(|e| Error::from_io("ublk local_addr", e))?;

        let threads = cfg.threads.unwrap_or_else(default_worker_threads).max(1);
        let pool =
            WorkerPool::start(threads).map_err(|e| Error::from_io("start ublk workers", e))?;

        let shared = Arc::new(ServerShared {
            backend,
            pool,
            table: Mutex::new(DeviceTable::default()),
            bound,
            readonly: cfg.readonly,
            default_io_queues: cfg.io_queues,
            default_queue_depth: cfg.queue_depth,
            max_io_bytes_cap,
            bind_dir: cfg.bind_dir,
            bindings_dir: cfg.bindings_dir,
            control_endpoint: Mutex::new(cfg.control_endpoint),
            dev_flags,
            online_cpus: crate::frontend::online_cpus(),
            stop: AtomicBool::new(false),
            #[cfg(test)]
            clients: AtomicUsize::new(0),
        });

        let recovered = recover_existing_devices(&shared);
        observe::info(format_args!(
            "ublk listening {bound} threads {threads} accept-queue {accept_queue} io-queues {} queue-depth {} max-io-size {max_io_bytes_cap} readonly {} recovered {recovered}",
            cfg.io_queues, cfg.queue_depth, cfg.readonly
        ));

        let mut fds = [-1 as RawFd; 2];
        // SAFETY: `fds` is a valid 2-element array for `pipe2`.
        if unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC | libc::O_NONBLOCK) } < 0 {
            shared.pool.shutdown();
            return Err(Error::from_io("pipe2", io::Error::last_os_error()));
        }
        // SAFETY: `pipe2` succeeded; both fds are owned exclusively here.
        let wake_read = unsafe { OwnedFd::from_raw_fd(fds[0]) };
        let wake_write = unsafe { OwnedFd::from_raw_fd(fds[1]) };

        let control_queue = Arc::new(BoundedQueue::new(accept_queue));
        let control_workers = threads.clamp(UBLK_CONTROL_WORKERS_MIN, UBLK_CONTROL_WORKERS_MAX);
        let mut control_threads = Vec::with_capacity(control_workers);
        for i in 0..control_workers {
            let q = Arc::clone(&control_queue);
            let s = Arc::clone(&shared);
            match thread::Builder::new()
                .name(format!("cubestord-ublk-ctl-{i}"))
                .spawn(move || control_worker(q, s))
            {
                Ok(h) => control_threads.push(h),
                Err(e) => {
                    shared.stop.store(true, Ordering::Release);
                    control_queue.close();
                    for h in control_threads {
                        let _ = h.join();
                    }
                    shared.pool.shutdown();
                    return Err(Error::from_io("spawn ublk control worker", e));
                }
            }
        }

        let accept_shared = Arc::clone(&shared);
        let accept_queue_ref = Arc::clone(&control_queue);
        let listener_thread = match thread::Builder::new()
            .name("cubestord-ublk-accept".to_string())
            .spawn(move || accept_loop(listener, wake_read, accept_queue_ref, accept_shared))
        {
            Ok(h) => h,
            Err(e) => {
                shared.stop.store(true, Ordering::Release);
                control_queue.close();
                for h in control_threads {
                    let _ = h.join();
                }
                shared.pool.shutdown();
                return Err(Error::from_io("spawn ublk accept", e));
            }
        };

        Ok(Self {
            shared,
            wake_write: Some(wake_write),
            listener_thread: Some(listener_thread),
            control_queue,
            control_threads,
        })
    }

    pub fn bound_addr(&self) -> SocketAddr {
        self.shared.bound
    }

    pub fn shutdown(mut self) {
        self.shutdown_inner();
    }

    fn shutdown_inner(&mut self) {
        self.shared.stop.store(true, Ordering::Release);
        self.shared.backend.begin_shutdown();
        if let Some(wake) = self.wake_write.take() {
            let one = 1u8;
            // SAFETY: `wake` is a valid open pipe fd and `&one` points to 1 byte.
            unsafe {
                libc::write(wake.as_raw_fd(), (&one as *const u8).cast(), 1);
            }
        }
        if let Some(h) = self.listener_thread.take() {
            let _ = h.join();
        }
        self.control_queue.close();
        for h in self.control_threads.drain(..) {
            let _ = h.join();
        }

        // Stop workers first without sending `STOP_DEV`, so no I/O is in flight
        // and all live devices transition cleanly to `UBLK_S_DEV_QUIESCED`.
        self.shared.pool.shutdown();

        // Flush and drain all cached backend images in parallel BEFORE dropping
        // `ManagedDevice` sessions, otherwise `ExportSession::drop` would flush
        // each image sequentially on this thread and leave `cache.images` empty.
        self.shared.backend.shutdown();

        // Drop all `ManagedDevice` handles so every `/dev/ublkcN` and `Session`
        // closes (releasing per-volume `flock`s).
        {
            let mut tbl = lock_unpoison(&self.shared.table);
            tbl.devices.clear();
            tbl.by_export.clear();
        }
    }
}

impl Drop for UblkServer {
    fn drop(&mut self) {
        if self.listener_thread.is_some() || self.wake_write.is_some() {
            self.shutdown_inner();
        }
    }
}

impl Frontend for UblkServer {
    fn shutdown(self: Box<Self>) {
        (*self).shutdown();
    }

    fn run_env(&self) -> Vec<(&'static str, String)> {
        let addr = self.shared.bound;
        vec![
            ("CUBESTOR_FRONTEND", "ublk".to_string()),
            ("ublk_addr", addr.ip().to_string()),
            ("ublk_port", addr.port().to_string()),
        ]
    }

    fn bound_endpoint(&self) -> Option<String> {
        Some(self.shared.bound.to_string())
    }

    fn set_control_endpoint(&self, endpoint: &str) {
        *lock_unpoison(&self.shared.control_endpoint) = endpoint.to_string();
    }

    fn owns_binding(&self, dev: &str) -> Option<bool> {
        let dev_id = parse_ublk_dev_id(dev)?;
        let tbl = lock_unpoison(&self.shared.table);
        Some(tbl.devices.contains_key(&dev_id))
    }

    fn drain_hook(&self) -> Option<crate::core::DrainHook> {
        let shared = Arc::clone(&self.shared);
        Some(Arc::new(
            move |export_name: &str, _target_id: Option<u16>| {
                let targets: Vec<(Arc<UblkDeviceRuntime>, Vec<usize>, u32)> = {
                    let tbl = lock_unpoison(&shared.table);
                    tbl.devices
                        .values()
                        .filter(|m| m.binding.export == export_name)
                        .map(|m| {
                            (
                                Arc::clone(&m.runtime),
                                m.worker_indices.clone(),
                                m.binding.dev_id,
                            )
                        })
                        .collect()
                };
                for (runtime, worker_indices, dev_id) in &targets {
                    runtime.mark_stopping();
                    shared.pool.drain_device(worker_indices, *dev_id);
                }
                targets.len()
            },
        ))
    }
}

fn probe_kernel_features() -> Result<u64> {
    let mut ctrl = UblkControl::open().map_err(|err| {
        Error::from_io(
            "open /dev/ublk-control (load ublk_drv module and run with CAP_SYS_ADMIN)",
            err,
        )
    })?;
    let supported = ctrl.get_features().map_err(|err| {
        Error::from_io(
            "ublk GET_FEATURES failed (requires Linux >= 6.5 with ublk_drv)",
            err,
        )
    })?;
    let required = REQUIRED_UBLK_FLAGS;
    if (supported & required) != required {
        return Err(Error::enotsup(format!(
            "kernel ublk_drv lacks required features (supported=0x{supported:x}, required=0x{required:x}; Linux >= 6.6 required)"
        )));
    }
    let mut flags = required;
    if (supported & UBLK_F_URING_CMD_COMP_IN_TASK) != 0 {
        flags |= UBLK_F_URING_CMD_COMP_IN_TASK;
    }
    Ok(flags)
}

fn control_worker(queue: Arc<BoundedQueue<TcpStream>>, shared: Arc<ServerShared>) {
    while let Some(stream) = queue.pop() {
        #[cfg(test)]
        shared.clients.fetch_add(1, Ordering::AcqRel);
        serve_client(stream, &shared);
        #[cfg(test)]
        shared.clients.fetch_sub(1, Ordering::AcqRel);
    }
}

fn accept_loop(
    listener: TcpListener,
    wake: OwnedFd,
    queue: Arc<BoundedQueue<TcpStream>>,
    shared: Arc<ServerShared>,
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
        // SAFETY: `pfds` contains 2 valid `pollfd` entries.
        let rc = unsafe { libc::poll(pfds.as_mut_ptr(), 2, -1) };
        if rc < 0 {
            if io::Error::last_os_error().kind() == io::ErrorKind::Interrupted {
                continue;
            }
            break;
        }
        if shared.stop.load(Ordering::Acquire) || (pfds[1].revents & libc::POLLIN) != 0 {
            break;
        }
        if (pfds[0].revents & libc::POLLIN) == 0 {
            continue;
        }
        loop {
            match listener.accept() {
                Ok((stream, _)) => {
                    if shared.stop.load(Ordering::Acquire) {
                        break;
                    }
                    if let Err(stream) = queue.push(stream) {
                        let total = observe::ublk_control_rejected();
                        let cap = queue.capacity();
                        if should_log_rate_limited(total) {
                            observe::warn(format_args!(
                                "ublk control connection queue full ({cap}), rejecting client (rejected_total={total})"
                            ));
                        }
                        let reply =
                            format!("error busy: ublk control connection queue full ({cap})\n");
                        crate::control::reject_busy(stream, reply.as_bytes());
                    }
                }
                Err(err) => match classify_accept_error(&err) {
                    AcceptErrorAction::Break => break,
                    AcceptErrorAction::Retry => continue,
                    AcceptErrorAction::Backoff => {
                        accept_errors += 1;
                        if should_log_rate_limited(accept_errors) {
                            observe::warn(format_args!(
                                "ublk control accept failed ({err}), backing off (errors_total={accept_errors})"
                            ));
                        }
                        wait_accept_backoff(wake.as_raw_fd(), &shared.stop, 25);
                        break;
                    }
                    AcceptErrorAction::Fatal => {
                        observe::warn(format_args!("ublk control accept fatal error: {err}"));
                        return;
                    }
                },
            }
        }
    }
}

fn set_socket_timeout(fd: RawFd, secs: i64) {
    let tv = libc::timeval {
        tv_sec: secs as libc::time_t,
        tv_usec: 0,
    };
    let len = std::mem::size_of::<libc::timeval>() as libc::socklen_t;
    // SAFETY: `&tv` is a valid `libc::timeval` of size `len`.
    unsafe {
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_RCVTIMEO,
            (&tv as *const libc::timeval).cast(),
            len,
        );
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_SNDTIMEO,
            (&tv as *const libc::timeval).cast(),
            len,
        );
    }
}

fn serve_client(mut stream: TcpStream, shared: &ServerShared) {
    let _ = stream.set_nonblocking(false);
    let fd = stream.as_raw_fd();
    set_socket_timeout(fd, CONTROL_READ_TIMEOUT_SECS);
    let deadline = Instant::now() + Duration::from_secs(CONTROL_READ_TIMEOUT_SECS as u64);
    let mut buf = [0u8; 4096];
    let mut n = 0usize;
    let mut saw_newline = false;
    while n < buf.len() {
        match poll_readable_until(fd, deadline, &shared.stop) {
            Ok(true) => {}
            _ => return,
        }
        match stream.read(&mut buf[n..]) {
            Ok(0) => break,
            Ok(got) => {
                n += got;
                if buf[..n].contains(&b'\n') {
                    saw_newline = true;
                    break;
                }
            }
            Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
            Err(_) => return,
        }
    }
    if n == buf.len() && !saw_newline {
        let _ = stream.write_all(b"error command too long\n");
        return;
    }
    let line = String::from_utf8_lossy(&buf[..n]);
    let line = line.trim();
    if line.is_empty() {
        return;
    }
    let reply = handle_command(shared, line);
    let _ = stream.write_all(reply.as_bytes());
}

fn handle_command(shared: &ServerShared, line: &str) -> String {
    if shared.stop.load(Ordering::Acquire) {
        return "error daemon is stopping\n".to_string();
    }
    let mut parts = line.split_whitespace();
    let Some(cmd) = parts.next() else {
        return "error empty command\n".to_string();
    };
    match cmd {
        "ATTACH" => handle_attach_cmd(shared, parts),
        "DETACH" => handle_detach_cmd(shared, parts),
        "LIST" => handle_list_cmd(shared),
        "LOOKUP" => handle_lookup_cmd(shared, parts),
        "LOOKUP_DEV" => handle_lookup_dev_cmd(shared, parts),
        _ => format!("error unknown command '{cmd}'\n"),
    }
}

fn handle_attach_cmd<'a>(
    shared: &ServerShared,
    mut parts: impl Iterator<Item = &'a str>,
) -> String {
    let Some(export) = parts.next() else {
        return "error ATTACH requires export name\n".to_string();
    };
    let mut requested_dev_id: Option<u32> = None;
    let mut readonly = false;
    let mut io_queues = shared.default_io_queues;
    let mut queue_depth = shared.default_queue_depth;
    for tok in parts {
        let Some((k, v)) = tok.split_once('=') else {
            return format!("error invalid ATTACH option '{tok}'\n");
        };
        match k {
            "dev_id" => match v.parse::<u32>() {
                Ok(id) => requested_dev_id = Some(id),
                Err(_) => return format!("error invalid dev_id '{v}'\n"),
            },
            "readonly" => readonly = v == "1" || v == "true",
            "io_queues" => match v.parse::<u16>() {
                // Accept any n >= 1 on the wire for mixed-version CLI compatibility;
                // attach_device clamps to max_io_queues_for(online_cpus, worker_count) (<= 128).
                Ok(n) if n >= 1 => io_queues = n,
                _ => return format!("error invalid io_queues '{v}'\n"),
            },
            "queue_depth" => match v.parse::<u16>() {
                Ok(n) if (1..=MAX_QUEUE_DEPTH).contains(&n) => queue_depth = n,
                _ => return format!("error invalid queue_depth '{v}'\n"),
            },
            _ => return format!("error unknown ATTACH option '{k}'\n"),
        }
    }

    match attach_device(
        shared,
        export,
        requested_dev_id,
        readonly,
        io_queues,
        queue_depth,
    ) {
        Ok(binding) => format!(
            "ok\n\
             dev_id {}\n\
             device {}\n\
             name {}\n\
             size {}\n\
             blocksize {}\n\
             readonly {}\n\
             io_queues {}\n\
             queue_depth {}\n\
             pid {}\n\
             end\n",
            binding.dev_id,
            binding.device_path(),
            binding.export,
            binding.size,
            binding.blocksize,
            if binding.readonly { 1 } else { 0 },
            binding.io_queues,
            binding.queue_depth,
            binding.pid,
        ),
        Err(err) => format!("error {err}\n"),
    }
}

fn handle_detach_cmd<'a>(
    shared: &ServerShared,
    mut parts: impl Iterator<Item = &'a str>,
) -> String {
    let Some(target) = parts.next() else {
        return "error DETACH requires dev_id=<id>, name=<export>, or all\n".to_string();
    };
    let dev_ids: Vec<u32> = if target == "all" {
        let tbl = lock_unpoison(&shared.table);
        tbl.devices.keys().copied().collect()
    } else if let Some(raw_id) = target.strip_prefix("dev_id=") {
        let Ok(id) = raw_id.parse::<u32>() else {
            return format!("error invalid dev_id '{raw_id}'\n");
        };
        vec![id]
    } else if let Some(name) = target.strip_prefix("name=") {
        let tbl = lock_unpoison(&shared.table);
        match tbl.by_export.get(name) {
            Some(&id) => vec![id],
            None => return format!("error export '{name}' is not attached\n"),
        }
    } else {
        return format!("error invalid DETACH target '{target}'\n");
    };

    let mut out = String::from("ok\n");
    let mut errors = Vec::new();
    for id in dev_ids {
        match detach_device(shared, id) {
            Ok(binding) => {
                out.push_str(&format!(
                    "detached {} {} {}\n",
                    binding.dev_id,
                    binding.device_path(),
                    binding.export
                ));
            }
            Err(err) => errors.push(format!("detach ublkb{id}: {err}")),
        }
    }
    if !errors.is_empty() {
        return format!("error {}\n", errors.join("; "));
    }
    out.push_str("end\n");
    out
}

fn handle_list_cmd(shared: &ServerShared) -> String {
    let tbl = lock_unpoison(&shared.table);
    let mut out = String::from("ok\n");
    for dev in tbl.devices.values() {
        let b = &dev.binding;
        out.push_str(&format!(
            "device {} {} {} {} {} {} {}\n",
            b.dev_id,
            b.size,
            b.blocksize,
            if b.readonly { 1 } else { 0 },
            b.io_queues,
            b.queue_depth,
            b.export
        ));
    }
    out.push_str("end\n");
    out
}

fn handle_lookup_cmd<'a>(
    shared: &ServerShared,
    mut parts: impl Iterator<Item = &'a str>,
) -> String {
    let Some(export) = parts.next() else {
        return "error LOOKUP requires export name\n".to_string();
    };
    let tbl = lock_unpoison(&shared.table);
    match tbl.by_export.get(export) {
        Some(&id) => format!("ok\nmapped 1\ndev_id {id}\nend\n"),
        None => "ok\nmapped 0\nend\n".to_string(),
    }
}

fn handle_lookup_dev_cmd<'a>(
    shared: &ServerShared,
    mut parts: impl Iterator<Item = &'a str>,
) -> String {
    let Some(id_str) = parts.next() else {
        return "error LOOKUP_DEV requires dev_id\n".to_string();
    };
    let Ok(dev_id) = id_str.parse::<u32>() else {
        return format!("error invalid dev_id '{id_str}'\n");
    };
    let tbl = lock_unpoison(&shared.table);
    match tbl.devices.get(&dev_id) {
        Some(dev) => format!("ok\nmapped 1\nname {}\nend\n", dev.binding.export),
        None => "ok\nmapped 0\nend\n".to_string(),
    }
}

struct PendingExportGuard<'a> {
    shared: &'a ServerShared,
    export: String,
    active: bool,
}

impl<'a> Drop for PendingExportGuard<'a> {
    fn drop(&mut self) {
        if self.active {
            let mut tbl = lock_unpoison(&self.shared.table);
            tbl.pending_exports.remove(&self.export);
        }
    }
}

#[allow(clippy::too_many_arguments)]
pub(super) fn compute_params(
    virtual_size: u64,
    min_block: u32,
    preferred_block: u32,
    max_io_bytes: u32,
    readonly: bool,
    can_flush: bool,
    can_fua: bool,
    can_zero: bool,
) -> std::result::Result<UblkParams, String> {
    if virtual_size < 512 || !virtual_size.is_multiple_of(512) {
        return Err(format!(
            "volume size {virtual_size} must be a positive multiple of 512 bytes"
        ));
    }
    let logical_bs = min_block.max(512);
    let max_logical_bs = (page_size() as u32).max(4096);
    if !logical_bs.is_power_of_two() || logical_bs > max_logical_bs {
        return Err(format!("invalid logical block size {logical_bs}"));
    }
    if preferred_block != 0 && !preferred_block.is_power_of_two() {
        return Err(format!("invalid physical block size {preferred_block}"));
    }
    let effective_max_io = max_io_bytes.max(logical_bs);
    let max_pow2_io = 1u32 << (31 - effective_max_io.leading_zeros());
    let physical_bs = preferred_block
        .max(logical_bs)
        .min(max_pow2_io)
        .max(logical_bs);
    let mut attrs = 0u32;
    if readonly {
        attrs |= UBLK_ATTR_READ_ONLY;
    }
    if can_flush && !readonly {
        attrs |= UBLK_ATTR_VOLATILE_CACHE;
    }
    if can_fua && !readonly {
        attrs |= UBLK_ATTR_FUA;
    }
    let max_sectors = (effective_max_io / 512).max(logical_bs / 512);
    let mut types = UBLK_PARAM_TYPE_BASIC;
    let mut discard = UblkParamDiscard::default();
    if can_zero && !readonly {
        types |= UBLK_PARAM_TYPE_DISCARD;
        discard.discard_granularity = physical_bs;
        discard.discard_alignment = 0;
        discard.max_discard_sectors = 0;
        discard.max_discard_segments = 0;
        discard.max_write_zeroes_sectors = max_sectors;
    }
    Ok(UblkParams {
        len: std::mem::size_of::<UblkParams>() as u32,
        types,
        basic: UblkParamBasic {
            attrs,
            logical_bs_shift: logical_bs.trailing_zeros() as u8,
            physical_bs_shift: physical_bs.trailing_zeros() as u8,
            io_opt_shift: physical_bs.trailing_zeros() as u8,
            io_min_shift: logical_bs.trailing_zeros() as u8,
            max_sectors,
            chunk_sectors: 0,
            dev_sectors: virtual_size / 512,
            virt_boundary_mask: 0,
        },
        discard,
        ..Default::default()
    })
}

/// Open a backend session for a ublk device while separating daemon-level
/// read-only from device-level read-only.
///
/// Overlay `shared-cache` copy-up requires a writable backend session even
/// when the ublk device is read-only (`force_readonly`, `binding.readonly`,
/// or `CUBESTOR_L_F_READONLY`); device-level write protection is enforced via
/// `UBLK_ATTR_READ_ONLY` and `worker.rs`. When the daemon is writable but the
/// device is requested read-only, fall back to `readonly = true` on `EACCES`
/// / `EROFS` / `EPERM` so read-only or immutable backing files (e.g. `0444`
/// or `chattr +i`) still attach and recover cleanly.
pub(super) fn open_backend_session(
    backend: &dyn Backend,
    export: &str,
    daemon_readonly: bool,
    device_readonly: bool,
) -> crate::core::Result<(Arc<dyn crate::core::Session>, bool)> {
    let session = match backend.open(export, daemon_readonly) {
        Ok(session) => session,
        Err(err)
            if !daemon_readonly
                && device_readonly
                && matches!(err.errno, libc::EACCES | libc::EROFS | libc::EPERM) =>
        {
            backend.open(export, true)?
        }
        Err(err) => return Err(err),
    };
    let effective_ro = daemon_readonly || device_readonly || !session.info().writable;
    Ok((session, effective_ro))
}

fn attach_device(
    shared: &ServerShared,
    export: &str,
    requested_dev_id: Option<u32>,
    force_readonly: bool,
    requested_queues: u16,
    queue_depth: u16,
) -> std::result::Result<UblkBinding, String> {
    if export.is_empty() || export.chars().any(char::is_whitespace) || export.contains('\0') {
        return Err(format!("invalid export name '{export}'"));
    }
    if shared.stop.load(Ordering::Acquire) {
        return Err("daemon is stopping".to_string());
    }
    {
        let mut tbl = lock_unpoison(&shared.table);
        if let Some(&existing) = tbl.by_export.get(export) {
            return Err(format!(
                "export '{export}' is already attached as /dev/ublkb{existing}"
            ));
        }
        if !tbl.pending_exports.insert(export.to_string()) {
            return Err(format!("export '{export}' attach is already in progress"));
        }
    }
    let mut guard = PendingExportGuard {
        shared,
        export: export.to_string(),
        active: true,
    };

    let (session, effective_ro) = open_backend_session(
        shared.backend.as_ref(),
        export,
        shared.readonly,
        force_readonly,
    )
    .map_err(|err| err.message)?;
    let info = session.info();

    let max_queues =
        crate::frontend::max_io_queues_for(shared.online_cpus, shared.pool.worker_count());
    let nr_hw_queues = requested_queues.clamp(1, max_queues);
    let max_io_bytes = info
        .max_block
        .min(shared.max_io_bytes_cap)
        .max(info.min_block.max(4096))
        & !4095;
    let mut params = compute_params(
        info.virtual_size,
        info.min_block,
        info.preferred_block,
        max_io_bytes,
        effective_ro,
        info.can_flush,
        info.can_fua,
        info.can_zero,
    )?;

    let mut ctrl = UblkControl::open().map_err(|e| format!("open /dev/ublk-control: {e}"))?;
    let mut dev_info = UblkCtrlDevInfo {
        nr_hw_queues,
        queue_depth,
        max_io_buf_bytes: max_io_bytes,
        dev_id: requested_dev_id.unwrap_or(u32::MAX),
        flags: shared.dev_flags,
        ..Default::default()
    };
    ctrl.add_dev(&mut dev_info)
        .map_err(|e| format!("ublk ADD_DEV failed: {e}"))?;
    let dev_id = dev_info.dev_id;

    let setup = (|| -> std::result::Result<(Arc<UblkDeviceRuntime>, Vec<usize>), String> {
        let char_path = format!("{UBLK_CHAR_DEV_PREFIX}{dev_id}");
        let char_file = OpenOptions::new()
            .read(true)
            .write(true)
            .open(&char_path)
            .map_err(|e| format!("open {char_path}: {e}"))?;
        let char_fd: OwnedFd = char_file.into();

        let mut maps = Vec::with_capacity(usize::from(nr_hw_queues));
        for q in 0..nr_hw_queues {
            let map = MmapRegion::map_queue(char_fd.as_raw_fd(), q, queue_depth)
                .map_err(|e| format!("mmap {char_path} queue {q}: {e}"))?;
            maps.push(map);
        }

        ctrl.set_params(dev_id, &mut params)
            .map_err(|e| format!("ublk SET_PARAMS dev {dev_id}: {e}"))?;

        if shared.stop.load(Ordering::Acquire) {
            return Err("daemon is stopping".to_string());
        }

        let worker_indices = shared.pool.pick_workers(usize::from(nr_hw_queues));
        let runtime = Arc::new(UblkDeviceRuntime::new(
            dev_id,
            char_fd,
            Arc::clone(&session),
            effective_ro,
            max_io_bytes,
            usize::from(nr_hw_queues),
        ));

        for (q_idx, (worker_idx, desc_map)) in worker_indices
            .iter()
            .copied()
            .zip(maps.into_iter())
            .enumerate()
        {
            if let Err(err) = shared.pool.register_queue(
                worker_idx,
                Arc::clone(&runtime),
                q_idx as u16,
                queue_depth,
                desc_map,
            ) {
                runtime.mark_stopping();
                let _ = ctrl.stop_dev(dev_id);
                shared.pool.force_drop_device(&worker_indices, dev_id);
                return Err(format!("register ublk queue {q_idx}: {err}"));
            }
        }

        if let Err(err) = ctrl.start_dev(dev_id, std::process::id() as i32) {
            runtime.mark_stopping();
            let _ = ctrl.stop_dev(dev_id);
            if !runtime.wait_queues_drained(Duration::from_secs(3)) {
                shared.pool.force_drop_device(&worker_indices, dev_id);
            }
            return Err(format!("ublk START_DEV dev {dev_id}: {err}"));
        }

        if !wait_block_device_ready(dev_id, DEVICE_READY_WAIT) {
            runtime.mark_stopping();
            shared.pool.drain_device(&worker_indices, dev_id);
            let _ = ctrl.stop_dev(dev_id);
            if !runtime.wait_queues_drained(DRAIN_TIMEOUT) {
                shared.pool.force_drop_device(&worker_indices, dev_id);
            }
            return Err(format!(
                "{UBLK_BLOCK_DEV_PREFIX}{dev_id} did not become ready"
            ));
        }

        if shared.stop.load(Ordering::Acquire) {
            runtime.mark_stopping();
            shared.pool.drain_device(&worker_indices, dev_id);
            let _ = ctrl.stop_dev(dev_id);
            if !runtime.wait_queues_drained(DRAIN_TIMEOUT) {
                shared.pool.force_drop_device(&worker_indices, dev_id);
            }
            return Err("daemon is stopping".to_string());
        }

        Ok((runtime, worker_indices))
    })();

    let (runtime, worker_indices) = match setup {
        Ok(pair) => pair,
        Err(err) => {
            let _ = ctrl.del_dev(dev_id);
            return Err(err);
        }
    };

    let dev_path = format!("{UBLK_BLOCK_DEV_PREFIX}{dev_id}");
    let ctl = lock_unpoison(&shared.control_endpoint).clone();
    let listen_str = shared.bound.to_string();
    let pid = std::process::id();
    let (major_minor, unified_ino) = match record_unified_binding(
        &shared.bindings_dir,
        Path::new(&dev_path),
        "ublk",
        export,
        &listen_str,
        &ctl,
        pid,
    ) {
        Ok(b) => (Some((b.major, b.minor)), b.sysfs_ino),
        Err(err) => {
            observe::warn(format_args!(
                "ublk write unified binding dev {dev_id} failed: {err}"
            ));
            (None, 0)
        }
    };
    let sysfs_ino = if unified_ino != 0 {
        unified_ino
    } else {
        ublk_block_sysfs_ino(dev_id).unwrap_or(0)
    };
    let binding = UblkBinding {
        dev_id,
        listen: listen_str,
        export: export.to_string(),
        readonly: effective_ro,
        io_queues: nr_hw_queues,
        queue_depth,
        max_io_bytes,
        size: info.virtual_size,
        blocksize: info.preferred_block.max(info.min_block),
        pid,
        sysfs_ino,
    };
    if let Err(err) = write_binding(&shared.bind_dir, &binding) {
        observe::warn(format_args!(
            "ublk write binding dev {dev_id} failed: {err}"
        ));
    }

    {
        let mut tbl = lock_unpoison(&shared.table);
        tbl.pending_exports.remove(export);
        guard.active = false;
        tbl.by_export.insert(export.to_string(), dev_id);
        tbl.devices.insert(
            dev_id,
            ManagedDevice {
                runtime,
                worker_indices,
                binding: binding.clone(),
                major_minor,
                sysfs_ino,
            },
        );
    }

    observe::info(format_args!(
        "ublk attached /dev/ublkb{dev_id} export {export} size {} queues {nr_hw_queues} depth {queue_depth} readonly {effective_ro}",
        info.virtual_size
    ));
    Ok(binding)
}

fn detach_device(shared: &ServerShared, dev_id: u32) -> std::result::Result<UblkBinding, String> {
    let (runtime, worker_indices, binding, major_minor, sysfs_ino) = {
        let mut tbl = lock_unpoison(&shared.table);
        if tbl.detaching.contains(&dev_id) {
            return Err(format!("ublkb{dev_id} detach is already in progress"));
        }
        let Some(managed) = tbl.devices.get(&dev_id) else {
            return Err(format!("ublkb{dev_id} is not attached"));
        };
        let info = (
            Arc::clone(&managed.runtime),
            managed.worker_indices.clone(),
            managed.binding.clone(),
            managed.major_minor,
            managed.sysfs_ino,
        );
        tbl.detaching.insert(dev_id);
        info
    };

    let mut export_released = false;
    let finish = (|| -> std::result::Result<(), String> {
        let mm = major_minor
            .or_else(|| bindings::device_major_minor(Path::new(&binding.device_path())).ok());
        let ino = if sysfs_ino != 0 {
            sysfs_ino
        } else {
            binding
                .sysfs_ino
                .max(ublk_block_sysfs_ino(dev_id).unwrap_or(0))
        };
        runtime.mark_stopping();
        shared.pool.drain_device(&worker_indices, dev_id);
        let mut ctrl = UblkControl::open().map_err(|e| format!("open /dev/ublk-control: {e}"))?;
        match ctrl.stop_dev(dev_id) {
            Ok(()) => {}
            Err(err) if matches!(err.raw_os_error(), Some(libc::ENODEV) | Some(libc::EINVAL)) => {}
            Err(err) => return Err(format!("ublk STOP_DEV dev {dev_id}: {err}")),
        }
        if !runtime.wait_queues_drained(DRAIN_TIMEOUT) {
            shared.pool.force_drop_device(&worker_indices, dev_id);
            if !runtime.wait_queues_drained(Duration::from_secs(2)) {
                return Err(format!(
                    "timed out waiting for ublkb{dev_id} worker queues to drain"
                ));
            }
        }

        // Remove persisted binding files BEFORE `DEL_DEV` frees `dev_id` and
        // `<major>:<minor>` in the kernel, eliminating the TOCTOU window where
        // a concurrent `ATTACH` reuses the same ID and has its fresh binding deleted.
        remove_binding_if_matches(&shared.bind_dir, dev_id, ino);
        if let Some((major, minor)) = mm {
            remove_unified_if_ino(&shared.bindings_dir, major, minor, ino);
        } else {
            remove_unified_name(
                &shared.bindings_dir,
                &binding.device_name(),
                Some(&binding.listen),
            );
        }

        // Remove `dev_id` from `tbl.devices` and drop `runtime` (flushing the
        // backend `Session` and releasing its `flock`) while keeping `by_export`
        // reserved so a concurrent `ATTACH` for the same export cannot race.
        {
            let mut tbl = lock_unpoison(&shared.table);
            tbl.devices.remove(&dev_id);
        }
        drop(runtime);
        {
            let mut tbl = lock_unpoison(&shared.table);
            if tbl.by_export.get(&binding.export) == Some(&dev_id) {
                tbl.by_export.remove(&binding.export);
            }
            export_released = true;
        }

        match ctrl.del_dev(dev_id) {
            Ok(()) => Ok(()),
            Err(err) if err.raw_os_error() == Some(libc::ENODEV) => Ok(()),
            Err(err) => Err(format!("ublk DEL_DEV dev {dev_id}: {err}")),
        }
    })();

    {
        let mut tbl = lock_unpoison(&shared.table);
        if !export_released
            && !tbl.devices.contains_key(&dev_id)
            && tbl.by_export.get(&binding.export) == Some(&dev_id)
        {
            tbl.by_export.remove(&binding.export);
        }
        tbl.detaching.remove(&dev_id);
    }
    finish?;
    observe::info(format_args!(
        "ublk detached /dev/ublkb{dev_id} export {}",
        binding.export
    ));
    Ok(binding)
}

fn wait_block_device_ready(dev_id: u32, timeout: Duration) -> bool {
    let sysfs_size = PathBuf::from(format!("/sys/block/ublkb{dev_id}/size"));
    let dev_path = PathBuf::from(format!("{UBLK_BLOCK_DEV_PREFIX}{dev_id}"));
    let deadline = Instant::now() + timeout;
    while Instant::now() < deadline {
        if dev_path.exists() {
            if let Ok(text) = std::fs::read_to_string(&sysfs_size) {
                if text.trim().parse::<u64>().unwrap_or(0) > 0 {
                    return true;
                }
            }
        }
        thread::sleep(Duration::from_millis(5));
    }
    false
}

/// Parallel `UBLK_F_USER_RECOVERY` takeover for all persisted bindings owned by
/// this daemon's listen endpoint.
///
/// Devices that are already `QUIESCED` are recovered immediately in parallel;
/// devices still transitioning `LIVE -> QUIESCED` (Linux `ublk_daemon_monitor_work`
/// runs on a 5-second cadence) are re-queued across passes so they never block
/// recovery worker threads from taking over ready devices.
fn recover_existing_devices(shared: &Arc<ServerShared>) -> usize {
    let listen = shared.bound.to_string();
    let mut pending: Vec<UblkBinding> = list_bindings(&shared.bind_dir)
        .into_iter()
        .filter(|b| b.listen == listen)
        .collect();
    if pending.is_empty() {
        return 0;
    }

    let deadline = Instant::now() + RECOVERY_STATE_WAIT;
    let recovered = AtomicUsize::new(0);

    while !pending.is_empty() {
        let workers = pending.len().min(shared.pool.worker_count().min(32)).max(1);
        let next = AtomicUsize::new(0);
        let deferred: Mutex<Vec<UblkBinding>> = Mutex::new(Vec::new());
        let timed_out = Instant::now() >= deadline;

        thread::scope(|scope| {
            for _ in 0..workers {
                let shared = Arc::clone(shared);
                let pending_ref = &pending;
                let next = &next;
                let recovered = &recovered;
                let deferred = &deferred;
                scope.spawn(move || {
                    let mut ctrl = match UblkControl::open() {
                        Ok(c) => c,
                        Err(err) => {
                            observe::error(format_args!(
                                "ublk recovery open /dev/ublk-control failed: {err}"
                            ));
                            return;
                        }
                    };
                    loop {
                        let idx = next.fetch_add(1, Ordering::Relaxed);
                        let Some(binding) = pending_ref.get(idx) else {
                            break;
                        };
                        match recover_one(&shared, &mut ctrl, binding, !timed_out) {
                            Ok(RecoverStep::Recovered) => {
                                recovered.fetch_add(1, Ordering::Relaxed);
                            }
                            Ok(RecoverStep::Removed) => {}
                            Ok(RecoverStep::WaitQuiesce) => {
                                lock_unpoison(deferred).push(binding.clone());
                            }
                            Err(err) => {
                                observe::error(format_args!(
                                    "ublk recovery failed for dev {} export {}: {err}",
                                    binding.dev_id, binding.export
                                ));
                            }
                        }
                    }
                });
            }
        });

        pending = lock_unpoison(&deferred).drain(..).collect();
        if !pending.is_empty() {
            thread::sleep(Duration::from_millis(50));
        }
    }

    recovered.load(Ordering::Relaxed)
}

enum RecoverStep {
    Recovered,
    Removed,
    WaitQuiesce,
}

fn recover_one(
    shared: &ServerShared,
    ctrl: &mut UblkControl,
    binding: &UblkBinding,
    allow_wait: bool,
) -> std::result::Result<RecoverStep, String> {
    let dev_id = binding.dev_id;

    // Verify `sysfs_ino` before touching the kernel device so a reused `dev_id`
    // created by another service/instance is never hijacked.
    let live_ino = ublk_block_sysfs_ino(dev_id);
    if binding.sysfs_ino != 0 {
        match live_ino {
            Some(ino) if ino == binding.sysfs_ino => {}
            _ => {
                remove_binding_if_matches(&shared.bind_dir, dev_id, binding.sysfs_ino);
                return Ok(RecoverStep::Removed);
            }
        }
    }

    let dev_info = match ctrl.get_dev_info(dev_id) {
        Ok(info) if info.state == UBLK_S_DEV_QUIESCED => info,
        Ok(info) if info.state == UBLK_S_DEV_DEAD => {
            remove_binding_if_matches(&shared.bind_dir, dev_id, binding.sysfs_ino);
            return Ok(RecoverStep::Removed);
        }
        Ok(info) if info.state == UBLK_S_DEV_LIVE => {
            if allow_wait {
                return Ok(RecoverStep::WaitQuiesce);
            }
            return Err(format!(
                "dev {dev_id} stayed LIVE (pid {}) past recovery timeout",
                info.ublksrv_pid
            ));
        }
        Ok(info) => {
            return Err(format!(
                "unexpected ublk state {} for dev {dev_id}",
                info.state
            ));
        }
        Err(err) if err.raw_os_error() == Some(libc::ENODEV) => {
            remove_binding_if_matches(&shared.bind_dir, dev_id, binding.sysfs_ino);
            return Ok(RecoverStep::Removed);
        }
        Err(err) => return Err(format!("GET_DEV_INFO dev {dev_id}: {err}")),
    };

    if (dev_info.flags & REQUIRED_UBLK_FLAGS) != REQUIRED_UBLK_FLAGS {
        return Err(format!(
            "dev {dev_id} flags 0x{:x} do not match cubestor ublk flags 0x{REQUIRED_UBLK_FLAGS:x}",
            dev_info.flags
        ));
    }

    let open_deadline = Instant::now() + RECOVERY_OPEN_WAIT;
    let (session, effective_ro) = loop {
        match open_backend_session(
            shared.backend.as_ref(),
            &binding.export,
            shared.readonly,
            binding.readonly,
        ) {
            Ok(opened) => break opened,
            Err(err)
                if matches!(err.errno, libc::EBUSY | libc::EAGAIN)
                    && Instant::now() < open_deadline =>
            {
                thread::sleep(Duration::from_millis(20));
            }
            Err(err) => return Err(format!("open export '{}': {}", binding.export, err.message)),
        }
    };

    let info = session.info();

    // Linux 6.6 `ublk_quiesce_dev` transitions `state = QUIESCED` before
    // `ublk_ch_release` finishes clearing `UB_STATE_OPEN` from async `io_uring`
    // teardown; `START_USER_RECOVERY` returns `EBUSY` during that brief window.
    match ctrl.start_user_recovery(dev_id) {
        Ok(()) => {}
        Err(err)
            if matches!(err.raw_os_error(), Some(libc::EBUSY) | Some(libc::EAGAIN))
                && allow_wait =>
        {
            return Ok(RecoverStep::WaitQuiesce);
        }
        Err(err) => return Err(format!("START_USER_RECOVERY dev {dev_id}: {err}")),
    }

    let char_path = format!("{UBLK_CHAR_DEV_PREFIX}{dev_id}");
    let char_file = match OpenOptions::new().read(true).write(true).open(&char_path) {
        Ok(f) => f,
        Err(err)
            if matches!(err.raw_os_error(), Some(libc::EBUSY) | Some(libc::EAGAIN))
                && allow_wait =>
        {
            return Ok(RecoverStep::WaitQuiesce);
        }
        Err(err) => return Err(format!("open {char_path}: {err}")),
    };
    let char_fd: OwnedFd = char_file.into();

    let nr_hw_queues = dev_info.nr_hw_queues.max(1);
    let queue_depth = dev_info.queue_depth.max(1);
    let max_io_bytes = dev_info.max_io_buf_bytes.max(4096);

    let mut maps = Vec::with_capacity(usize::from(nr_hw_queues));
    for q in 0..nr_hw_queues {
        let map = MmapRegion::map_queue(char_fd.as_raw_fd(), q, queue_depth)
            .map_err(|e| format!("mmap {char_path} queue {q}: {e}"))?;
        maps.push(map);
    }

    let worker_indices = shared.pool.pick_workers(usize::from(nr_hw_queues));
    let runtime = Arc::new(UblkDeviceRuntime::new(
        dev_id,
        char_fd,
        session,
        effective_ro,
        max_io_bytes,
        usize::from(nr_hw_queues),
    ));

    for (q_idx, (worker_idx, desc_map)) in worker_indices
        .iter()
        .copied()
        .zip(maps.into_iter())
        .enumerate()
    {
        if let Err(err) = shared.pool.register_queue(
            worker_idx,
            Arc::clone(&runtime),
            q_idx as u16,
            queue_depth,
            desc_map,
        ) {
            runtime.mark_stopping();
            shared.pool.force_drop_device(&worker_indices, dev_id);
            return Err(format!("register recovery queue {q_idx}: {err}"));
        }
    }

    if let Err(err) = ctrl.end_user_recovery(dev_id, std::process::id() as i32) {
        runtime.mark_stopping();
        shared.pool.force_drop_device(&worker_indices, dev_id);
        return Err(format!("END_USER_RECOVERY dev {dev_id}: {err}"));
    }

    let sysfs_ino = live_ino
        .or_else(|| ublk_block_sysfs_ino(dev_id))
        .unwrap_or(binding.sysfs_ino);
    let mut updated = binding.clone();
    updated.readonly = effective_ro;
    updated.io_queues = nr_hw_queues;
    updated.queue_depth = queue_depth;
    updated.max_io_bytes = max_io_bytes;
    updated.size = info.virtual_size;
    updated.blocksize = info.preferred_block.max(info.min_block);
    updated.pid = std::process::id();
    updated.sysfs_ino = sysfs_ino;
    let _ = write_binding(&shared.bind_dir, &updated);
    let ctl = lock_unpoison(&shared.control_endpoint).clone();
    let major_minor = refresh_unified_binding(
        &shared.bindings_dir,
        Path::new(&updated.device_path()),
        "ublk",
        &updated.export,
        &updated.listen,
        &ctl,
        updated.pid,
    )
    .ok()
    .map(|b| (b.major, b.minor));

    {
        let mut tbl = lock_unpoison(&shared.table);
        tbl.by_export.insert(updated.export.clone(), dev_id);
        tbl.devices.insert(
            dev_id,
            ManagedDevice {
                runtime,
                worker_indices,
                binding: updated,
                major_minor,
                sysfs_ino,
            },
        );
    }

    observe::info(format_args!(
        "ublk recovered /dev/ublkb{dev_id} export {} queues {nr_hw_queues} depth {queue_depth}",
        binding.export
    ));
    Ok(RecoverStep::Recovered)
}

// ---------------------------------------------------------------------------
// Synchronous loopback TCP control client helpers (used by `cubestorcli` & tests)
// ---------------------------------------------------------------------------

#[derive(Clone, Debug)]
pub struct AttachRequest<'a> {
    pub export: &'a str,
    pub dev_id: Option<u32>,
    pub readonly: bool,
    pub io_queues: Option<u16>,
    pub queue_depth: Option<u16>,
}

#[derive(Clone, Debug)]
pub struct AttachResponse {
    pub dev_id: u32,
    pub device: String,
    pub name: String,
    pub size: u64,
    pub blocksize: u32,
    pub readonly: bool,
    pub io_queues: u16,
    pub queue_depth: u16,
    pub pid: u32,
}

#[derive(Clone, Debug)]
pub struct DetachedDevice {
    pub dev_id: u32,
    pub device: String,
    pub name: String,
}

#[derive(Clone, Debug)]
pub struct ListedDevice {
    pub dev_id: u32,
    pub size: u64,
    pub blocksize: u32,
    pub readonly: bool,
    pub io_queues: u16,
    pub queue_depth: u16,
    pub name: String,
}

fn send_rpc(listen: &str, request: &str) -> std::result::Result<Vec<String>, String> {
    let addr: SocketAddr = listen
        .parse()
        .map_err(|_| format!("invalid ublk listen address '{listen}'"))?;
    if !addr.ip().is_loopback() {
        return Err(format!("ublk listen '{listen}' must be loopback"));
    }
    let mut stream = TcpStream::connect_timeout(&addr, Duration::from_secs(5))
        .map_err(|e| format!("connect ublk control {listen}: {e}"))?;
    set_socket_timeout(stream.as_raw_fd(), CONTROL_IO_TIMEOUT_SECS);
    let write_err = stream.write_all(request.as_bytes()).err();
    if let Some(ref e) = write_err {
        if !matches!(
            e.kind(),
            io::ErrorKind::BrokenPipe | io::ErrorKind::ConnectionReset
        ) {
            return Err(format!("write ublk control {listen}: {e}"));
        }
    }
    let _ = stream.shutdown(std::net::Shutdown::Write);
    let mut body = String::new();
    if let Err(e) = stream.read_to_string(&mut body) {
        // If `reject_busy` sent an `error ...` line and closed the socket before
        // the client finished writing, a late TCP RST can surface as ECONNRESET
        // on the trailing read after the error line was already buffered.
        if !body.starts_with("error ") || !body.contains('\n') {
            return match write_err {
                Some(we) => Err(format!("write ublk control {listen}: {we}")),
                None => Err(format!("read ublk control {listen}: {e}")),
            };
        }
    } else if body.is_empty() {
        if let Some(we) = write_err {
            return Err(format!("write ublk control {listen}: {we}"));
        }
    }
    let mut lines = body.lines();
    let Some(first) = lines.next() else {
        return Err(format!("empty reply from ublk control {listen}"));
    };
    if let Some(msg) = first.strip_prefix("error ") {
        return Err(msg.to_string());
    }
    if first != "ok" {
        return Err(format!(
            "unexpected reply from ublk control {listen}: {first}"
        ));
    }
    let mut out = Vec::new();
    for line in lines {
        if line == "end" {
            break;
        }
        out.push(line.to_string());
    }
    Ok(out)
}

pub fn rpc_attach(
    listen: &str,
    req: &AttachRequest<'_>,
) -> std::result::Result<AttachResponse, String> {
    let mut cmd = format!("ATTACH {}", req.export);
    if let Some(id) = req.dev_id {
        cmd.push_str(&format!(" dev_id={id}"));
    }
    if req.readonly {
        cmd.push_str(" readonly=1");
    }
    if let Some(q) = req.io_queues {
        cmd.push_str(&format!(" io_queues={q}"));
    }
    if let Some(d) = req.queue_depth {
        cmd.push_str(&format!(" queue_depth={d}"));
    }
    cmd.push('\n');
    let lines = send_rpc(listen, &cmd)?;
    let mut dev_id = None;
    let mut device = None;
    let mut name = None;
    let mut size = None;
    let mut blocksize = None;
    let mut readonly = false;
    let mut io_queues = 0u16;
    let mut queue_depth = 0u16;
    let mut pid = 0u32;
    for line in lines {
        let Some((k, v)) = line.split_once(' ') else {
            continue;
        };
        match k {
            "dev_id" => dev_id = v.parse().ok(),
            "device" => device = Some(v.to_string()),
            "name" => name = Some(v.to_string()),
            "size" => size = v.parse().ok(),
            "blocksize" => blocksize = v.parse().ok(),
            "readonly" => readonly = v == "1",
            "io_queues" => io_queues = v.parse().unwrap_or(0),
            "queue_depth" => queue_depth = v.parse().unwrap_or(0),
            "pid" => pid = v.parse().unwrap_or(0),
            _ => {}
        }
    }
    Ok(AttachResponse {
        dev_id: dev_id.ok_or_else(|| "missing dev_id in ATTACH reply".to_string())?,
        device: device.ok_or_else(|| "missing device in ATTACH reply".to_string())?,
        name: name.ok_or_else(|| "missing name in ATTACH reply".to_string())?,
        size: size.ok_or_else(|| "missing size in ATTACH reply".to_string())?,
        blocksize: blocksize.ok_or_else(|| "missing blocksize in ATTACH reply".to_string())?,
        readonly,
        io_queues,
        queue_depth,
        pid,
    })
}

pub fn rpc_detach_dev(
    listen: &str,
    dev_id: u32,
) -> std::result::Result<Vec<DetachedDevice>, String> {
    parse_detach_reply(send_rpc(listen, &format!("DETACH dev_id={dev_id}\n"))?)
}

pub fn rpc_detach_name(
    listen: &str,
    name: &str,
) -> std::result::Result<Vec<DetachedDevice>, String> {
    parse_detach_reply(send_rpc(listen, &format!("DETACH name={name}\n"))?)
}

pub fn rpc_detach_all(listen: &str) -> std::result::Result<Vec<DetachedDevice>, String> {
    parse_detach_reply(send_rpc(listen, "DETACH all\n")?)
}

fn parse_detach_reply(lines: Vec<String>) -> std::result::Result<Vec<DetachedDevice>, String> {
    let mut out = Vec::new();
    for line in lines {
        let mut parts = line.splitn(4, ' ');
        if parts.next() != Some("detached") {
            continue;
        }
        let Some(dev_id) = parts.next().and_then(|s| s.parse::<u32>().ok()) else {
            continue;
        };
        let Some(device) = parts.next() else {
            continue;
        };
        let Some(name) = parts.next() else {
            continue;
        };
        out.push(DetachedDevice {
            dev_id,
            device: device.to_string(),
            name: name.to_string(),
        });
    }
    Ok(out)
}

pub fn rpc_list(listen: &str) -> std::result::Result<Vec<ListedDevice>, String> {
    let lines = send_rpc(listen, "LIST\n")?;
    let mut out = Vec::new();
    for line in lines {
        let mut parts = line.splitn(8, ' ');
        if parts.next() != Some("device") {
            continue;
        }
        let Some(dev_id) = parts.next().and_then(|s| s.parse::<u32>().ok()) else {
            continue;
        };
        let Some(size) = parts.next().and_then(|s| s.parse::<u64>().ok()) else {
            continue;
        };
        let Some(blocksize) = parts.next().and_then(|s| s.parse::<u32>().ok()) else {
            continue;
        };
        let Some(ro) = parts.next() else {
            continue;
        };
        let Some(io_queues) = parts.next().and_then(|s| s.parse::<u16>().ok()) else {
            continue;
        };
        let Some(queue_depth) = parts.next().and_then(|s| s.parse::<u16>().ok()) else {
            continue;
        };
        let Some(name) = parts.next() else {
            continue;
        };
        out.push(ListedDevice {
            dev_id,
            size,
            blocksize,
            readonly: ro == "1",
            io_queues,
            queue_depth,
            name: name.to_string(),
        });
    }
    Ok(out)
}

pub fn rpc_lookup(listen: &str, export: &str) -> std::result::Result<Option<u32>, String> {
    let lines = send_rpc(listen, &format!("LOOKUP {export}\n"))?;
    let mut mapped = false;
    let mut dev_id = None;
    for line in lines {
        let Some((k, v)) = line.split_once(' ') else {
            continue;
        };
        match k {
            "mapped" => mapped = v == "1",
            "dev_id" => dev_id = v.parse().ok(),
            _ => {}
        }
    }
    if mapped {
        Ok(dev_id)
    } else {
        Ok(None)
    }
}

pub fn rpc_lookup_dev(listen: &str, dev_id: u32) -> std::result::Result<Option<String>, String> {
    let lines = send_rpc(listen, &format!("LOOKUP_DEV {dev_id}\n"))?;
    let mut mapped = false;
    let mut name = None;
    for line in lines {
        let Some((k, v)) = line.split_once(' ') else {
            continue;
        };
        match k {
            "mapped" => mapped = v == "1",
            "name" => name = Some(v.to_string()),
            _ => {}
        }
    }
    if mapped {
        Ok(name)
    } else {
        Ok(None)
    }
}

/// Remove any stale bindings in `dir` whose kernel devices no longer exist or
/// whose `sysfs_ino` changed.
pub fn cleanup_stale_bindings(dir: &Path, listen: Option<&str>) {
    let Ok(mut ctrl) = UblkControl::open() else {
        return;
    };
    for binding in list_bindings(dir) {
        if let Some(target) = listen {
            if binding.listen != target {
                continue;
            }
        }
        if binding.sysfs_ino != 0 && ublk_block_sysfs_ino(binding.dev_id) != Some(binding.sysfs_ino)
        {
            remove_binding_if_matches(dir, binding.dev_id, binding.sysfs_ino);
            continue;
        }
        match ctrl.get_dev_info(binding.dev_id) {
            Ok(info) if info.state == UBLK_S_DEV_DEAD => {
                remove_binding_if_matches(dir, binding.dev_id, binding.sysfs_ino);
            }
            Err(err) if err.raw_os_error() == Some(libc::ENODEV) => {
                remove_binding_if_matches(dir, binding.dev_id, binding.sysfs_ino);
            }
            _ => {}
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::core::Session;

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
    fn ublk_control_fixed_pool_rejects_overflow_with_busy_and_recovers() {
        let workers = 2;
        let queue_cap = 4;
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        raise_listen_backlog(listener.as_raw_fd(), listen_backlog_for_queue(queue_cap)).unwrap();
        listener.set_nonblocking(true).unwrap();
        let bound = listener.local_addr().unwrap();
        let pool = WorkerPool::start(1).unwrap();
        let shared = Arc::new(ServerShared {
            backend: Arc::new(DummyBackend),
            pool,
            table: Mutex::new(DeviceTable::default()),
            bound,
            readonly: false,
            default_io_queues: 1,
            default_queue_depth: 64,
            max_io_bytes_cap: MAX_IO_BYTES_CAP,
            bind_dir: std::env::temp_dir(),
            bindings_dir: PathBuf::from(BINDINGS_DIR),
            control_endpoint: Mutex::new(String::new()),
            dev_flags: 0,
            online_cpus: 1,
            stop: AtomicBool::new(false),
            clients: AtomicUsize::new(0),
        });

        let mut fds = [-1 as RawFd; 2];
        // SAFETY: `fds` is a valid 2-element array for `pipe2`.
        assert_eq!(
            unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC | libc::O_NONBLOCK) },
            0
        );
        // SAFETY: `pipe2` returned two newly opened fds owned here.
        let wake_read = unsafe { OwnedFd::from_raw_fd(fds[0]) };
        let wake_write = unsafe { OwnedFd::from_raw_fd(fds[1]) };
        let queue = Arc::new(BoundedQueue::new(queue_cap));
        let mut worker_threads = Vec::with_capacity(workers);
        for _ in 0..workers {
            let q = Arc::clone(&queue);
            let s = Arc::clone(&shared);
            worker_threads.push(thread::spawn(move || control_worker(q, s)));
        }
        let shared_thread = Arc::clone(&shared);
        let queue_thread = Arc::clone(&queue);
        let accept_thread =
            thread::spawn(move || accept_loop(listener, wake_read, queue_thread, shared_thread));

        // Occupy every control worker thread first.
        let mut active = Vec::with_capacity(workers);
        for _ in 0..workers {
            let stream = TcpStream::connect(bound).unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            active.push(stream);
        }
        let deadline = Instant::now() + Duration::from_secs(3);
        while shared.clients.load(Ordering::Acquire) < workers {
            assert!(
                Instant::now() < deadline,
                "timed out waiting for {workers} active ublk control workers (got {})",
                shared.clients.load(Ordering::Acquire)
            );
            thread::sleep(Duration::from_millis(5));
        }

        // Fill the bounded queue completely.
        let mut queued = Vec::with_capacity(queue_cap);
        for _ in 0..queue_cap {
            let stream = TcpStream::connect(bound).unwrap();
            stream
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            queued.push(stream);
        }
        let deadline = Instant::now() + Duration::from_secs(3);
        while queue.len() < queue_cap {
            assert!(
                Instant::now() < deadline,
                "timed out waiting for {queue_cap} queued ublk control clients (got {})",
                queue.len()
            );
            thread::sleep(Duration::from_millis(5));
        }

        let before = observe::ublk_control_rejected_total();
        let err = rpc_list(&bound.to_string()).unwrap_err();
        assert_eq!(
            err,
            format!("busy: ublk control connection queue full ({queue_cap})")
        );
        assert!(
            observe::ublk_control_rejected_total() > before,
            "expected ublk_control_rejected counter to increment"
        );

        // One active connection can still complete a LIST command.
        active[0].write_all(b"LIST\n").unwrap();
        let _ = active[0].shutdown(std::net::Shutdown::Write);
        let mut reply = String::new();
        active[0].read_to_string(&mut reply).unwrap();
        assert!(
            reply.starts_with("ok\n") && reply.ends_with("end\n"),
            "{reply}"
        );

        drop(active);
        drop(queued);
        let deadline = Instant::now() + Duration::from_secs(3);
        while shared.clients.load(Ordering::Acquire) > 0 || !queue.is_empty() {
            assert!(
                Instant::now() < deadline,
                "timed out waiting for ublk control clients to drain"
            );
            thread::sleep(Duration::from_millis(5));
        }

        // Subsequent RPC succeeds cleanly once slots free up.
        assert!(rpc_list(&bound.to_string()).unwrap().is_empty());

        shared.stop.store(true, Ordering::Release);
        let one = 1u8;
        // SAFETY: `wake_write` is a valid open pipe fd and `&one` points to 1 byte.
        unsafe {
            libc::write(wake_write.as_raw_fd(), (&one as *const u8).cast(), 1);
        }
        drop(wake_write);
        let _ = accept_thread.join();
        queue.close();
        for h in worker_threads {
            let _ = h.join();
        }
        shared.pool.shutdown();
    }

    #[test]
    fn ublk_control_fixed_pool_absorbs_concurrent_burst() {
        use std::sync::Barrier;

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        raise_listen_backlog(
            listener.as_raw_fd(),
            listen_backlog_for_queue(ACCEPT_QUEUE_CAPACITY),
        )
        .unwrap();
        listener.set_nonblocking(true).unwrap();
        let bound = listener.local_addr().unwrap();
        let pool = WorkerPool::start(1).unwrap();
        let shared = Arc::new(ServerShared {
            backend: Arc::new(DummyBackend),
            pool,
            table: Mutex::new(DeviceTable::default()),
            bound,
            readonly: false,
            default_io_queues: 1,
            default_queue_depth: 64,
            max_io_bytes_cap: MAX_IO_BYTES_CAP,
            bind_dir: std::env::temp_dir(),
            bindings_dir: PathBuf::from(BINDINGS_DIR),
            control_endpoint: Mutex::new(String::new()),
            dev_flags: 0,
            online_cpus: 1,
            stop: AtomicBool::new(false),
            clients: AtomicUsize::new(0),
        });

        let mut fds = [-1 as RawFd; 2];
        // SAFETY: `fds` is a valid 2-element array for `pipe2`.
        assert_eq!(
            unsafe { libc::pipe2(fds.as_mut_ptr(), libc::O_CLOEXEC | libc::O_NONBLOCK) },
            0
        );
        // SAFETY: `pipe2` returned two newly opened fds owned here.
        let wake_read = unsafe { OwnedFd::from_raw_fd(fds[0]) };
        let wake_write = unsafe { OwnedFd::from_raw_fd(fds[1]) };
        let queue = Arc::new(BoundedQueue::new(ACCEPT_QUEUE_CAPACITY));
        let mut worker_threads = Vec::with_capacity(UBLK_CONTROL_WORKERS_MIN);
        for _ in 0..UBLK_CONTROL_WORKERS_MIN {
            let q = Arc::clone(&queue);
            let s = Arc::clone(&shared);
            worker_threads.push(thread::spawn(move || control_worker(q, s)));
        }
        let shared_thread = Arc::clone(&shared);
        let queue_thread = Arc::clone(&queue);
        let accept_thread =
            thread::spawn(move || accept_loop(listener, wake_read, queue_thread, shared_thread));

        let n = 128;
        let barrier = Arc::new(Barrier::new(n));
        let endpoint = bound.to_string();
        let mut handles = Vec::with_capacity(n);
        for _ in 0..n {
            let b = Arc::clone(&barrier);
            let ep = endpoint.clone();
            handles.push(thread::spawn(move || {
                b.wait();
                assert!(rpc_list(&ep).expect("rpc_list").is_empty());
            }));
        }
        for h in handles {
            h.join().expect("client thread panicked");
        }

        shared.stop.store(true, Ordering::Release);
        let one = 1u8;
        // SAFETY: `wake_write` is a valid open pipe fd and `&one` points to 1 byte.
        unsafe {
            libc::write(wake_write.as_raw_fd(), (&one as *const u8).cast(), 1);
        }
        drop(wake_write);
        let _ = accept_thread.join();
        queue.close();
        for h in worker_threads {
            let _ = h.join();
        }
        shared.pool.shutdown();
    }
}
