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

//! Shared `epoll` + `EPOLLONESHOT` worker pool with atomic kref-style
//! connection refcounting (zero per-request pool mutex contention).

use std::io::{self, IoSlice, Read, Write};
use std::os::fd::{AsRawFd, OwnedFd, RawFd};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, RwLock};
use std::thread::{self, JoinHandle};

use super::protocol::{
    finish_request, read_request_into, FinishStatus, NegotiatedExport, ParsedRequest,
    ReadRequestOutcome, TransmissionState, NBD_CMD_READ, NBD_CMD_WRITE,
};
use crate::core::Extent;
use crate::frontend::defer::TimerWheel;
use crate::io_util::{lock_unpoison, read_unpoison, write_unpoison, AlignedBuf};
use crate::observe;
use crate::ratelimit::{DeferGuard, ForceChargeGuard};

const POOL_WAKE_ID: u64 = u64::MAX;
const TIMER_ID: u64 = u64::MAX - 1;
const SCRATCH_INITIAL_CAP: usize = 128 * 1024;
const SCRATCH_SHRINK_THRESHOLD: usize = 4 * 1024 * 1024;
pub const DEFAULT_CONN_BATCH: usize = 8;

/// Low 32 bits are the slot index. High 32 bits are the slot generation.
fn event_token(slot_id: usize, generation: u64) -> u64 {
    ((generation as u32) as u64) << 32 | (slot_id as u32 as u64)
}

fn split_token(token: u64) -> (usize, u64) {
    ((token as u32) as usize, token >> 32)
}

struct FdIo(RawFd);

impl Read for FdIo {
    #[inline]
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        // SAFETY: `buf` is a valid mutable byte slice; `self.0` is an open connection socket fd.
        let rc = unsafe { libc::read(self.0, buf.as_mut_ptr() as *mut libc::c_void, buf.len()) };
        if rc < 0 {
            Err(io::Error::last_os_error())
        } else {
            Ok(rc as usize)
        }
    }
}

impl Write for FdIo {
    #[inline]
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        // SAFETY: `buf` is a valid byte slice; `self.0` is an open connection socket fd.
        let rc = unsafe { libc::write(self.0, buf.as_ptr() as *const libc::c_void, buf.len()) };
        if rc < 0 {
            Err(io::Error::last_os_error())
        } else {
            Ok(rc as usize)
        }
    }

    #[inline]
    fn write_vectored(&mut self, bufs: &[IoSlice<'_>]) -> io::Result<usize> {
        let count = bufs.len().min(1024);
        // SAFETY: `IoSlice` is guaranteed ABI-compatible with `libc::iovec` on Unix.
        let rc = unsafe {
            libc::writev(
                self.0,
                bufs.as_ptr() as *const libc::iovec,
                count as libc::c_int,
            )
        };
        if rc < 0 {
            Err(io::Error::last_os_error())
        } else {
            Ok(rc as usize)
        }
    }

    #[inline]
    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

struct ConnEntry {
    slot_id: usize,
    generation: u64,
    name: String,
    fd: OwnedFd,
    state: TransmissionState,
    closing: AtomicBool,
    /// Starts at 1 (held by the active epoll registration). Each dispatched worker
    /// adds 1; `initiate_close` drops the registration's 1; reaching 0 frees the slot.
    refs: AtomicUsize,
    /// Set by `DRAIN_EXPORT` right before kernel NBD disconnect so parked or
    /// in-flight requests fail fast instead of parking on low space or outage.
    draining: AtomicBool,
    /// A request that is waiting for tokens. The socket stays disarmed until it finishes.
    deferred: Mutex<Option<NbdDeferred>>,
}

struct NbdDeferred {
    req: ParsedRequest,
    payload: Vec<u8>,
    perf: Option<crate::perf::DeferredPerf>,
}

impl ConnEntry {
    #[inline]
    fn try_acquire(&self) -> bool {
        let mut cur = self.refs.load(Ordering::Acquire);
        loop {
            if cur == 0 || self.closing.load(Ordering::Acquire) {
                return false;
            }
            match self
                .refs
                .compare_exchange_weak(cur, cur + 1, Ordering::AcqRel, Ordering::Acquire)
            {
                Ok(_) => return true,
                Err(v) => cur = v,
            }
        }
    }

    fn initiate_close(self: &Arc<Self>, pool: &PoolShared, force_dead: bool) {
        if force_dead {
            self.state.mark_dead();
            // SAFETY: `self.fd` is an open socket fd owned by `ConnEntry`.
            unsafe { libc::shutdown(self.fd.as_raw_fd(), libc::SHUT_RDWR) };
        }
        if self
            .closing
            .compare_exchange(false, true, Ordering::AcqRel, Ordering::Acquire)
            .is_ok()
        {
            observe::info(format_args!("connection closed export {}", self.name));
            observe::connection_closed();
            // SAFETY: `pool.epfd` and `self.fd` are valid open descriptors; `EPOLL_CTL_DEL` ignores event ptr.
            unsafe {
                libc::epoll_ctl(
                    pool.epfd,
                    libc::EPOLL_CTL_DEL,
                    self.fd.as_raw_fd(),
                    std::ptr::null_mut(),
                );
            }
            self.release(pool);
        }
    }

    fn release(self: &Arc<Self>, pool: &PoolShared) {
        if self.refs.fetch_sub(1, Ordering::AcqRel) == 1 {
            let taken = {
                let mut table = write_unpoison(&pool.table);
                let id = self.slot_id;
                let t = table.slots.get_mut(id).and_then(|slot| slot.entry.take());
                if t.is_some() {
                    table.free_ids.push(id);
                }
                t
            };
            drop(taken);
        }
    }
}

struct Slot {
    generation: u64,
    entry: Option<Arc<ConnEntry>>,
}

struct SlotTable {
    slots: Vec<Slot>,
    free_ids: Vec<usize>,
}

struct PoolShared {
    epfd: RawFd,
    eventfd: RawFd,
    stop: AtomicBool,
    table: RwLock<SlotTable>,
    /// Requests one worker runs on a connection before arming it again.
    conn_batch: usize,
    wheel: TimerWheel,
}

impl Drop for PoolShared {
    fn drop(&mut self) {
        if self.eventfd >= 0 {
            // SAFETY: `self.eventfd` is exclusively owned by `PoolShared` and closed once on drop.
            unsafe { libc::close(self.eventfd) };
        }
        if self.epfd >= 0 {
            // SAFETY: `self.epfd` is exclusively owned by `PoolShared` and closed once on drop.
            unsafe { libc::close(self.epfd) };
        }
    }
}

pub struct WorkerPool {
    shared: Arc<PoolShared>,
    threads: Mutex<Vec<JoinHandle<()>>>,
}

impl WorkerPool {
    pub fn start(num_threads: usize, conn_batch: usize) -> io::Result<Self> {
        let n = num_threads.max(1);
        // SAFETY: `epoll_create1` takes only integer flags.
        let epfd = unsafe { libc::epoll_create1(libc::EPOLL_CLOEXEC) };
        if epfd < 0 {
            return Err(io::Error::last_os_error());
        }
        // SAFETY: `eventfd` takes only integer init value and flags.
        let eventfd = unsafe { libc::eventfd(0, libc::EFD_CLOEXEC | libc::EFD_NONBLOCK) };
        if eventfd < 0 {
            let err = io::Error::last_os_error();
            // SAFETY: Closing `epfd` on init failure.
            unsafe { libc::close(epfd) };
            return Err(err);
        }

        let mut ev = libc::epoll_event {
            events: libc::EPOLLIN as u32,
            u64: POOL_WAKE_ID,
        };
        // SAFETY: `epfd` and `eventfd` are valid open fds and `&mut ev` is a valid `epoll_event`.
        if unsafe { libc::epoll_ctl(epfd, libc::EPOLL_CTL_ADD, eventfd, &mut ev) } < 0 {
            let err = io::Error::last_os_error();
            // SAFETY: Closing `eventfd` and `epfd` on init failure.
            unsafe {
                libc::close(eventfd);
                libc::close(epfd);
            }
            return Err(err);
        }
        let wheel = match TimerWheel::new() {
            Ok(wheel) => wheel,
            Err(err) => {
                // SAFETY: Closing `eventfd` and `epfd` on init failure.
                unsafe {
                    libc::close(eventfd);
                    libc::close(epfd);
                }
                return Err(err);
            }
        };
        let mut timer_ev = libc::epoll_event {
            events: libc::EPOLLIN as u32,
            u64: TIMER_ID,
        };
        // SAFETY: `epfd` and `wheel.fd()` are valid open fds and `&mut timer_ev` is a valid `epoll_event`.
        if unsafe { libc::epoll_ctl(epfd, libc::EPOLL_CTL_ADD, wheel.fd(), &mut timer_ev) } < 0 {
            let err = io::Error::last_os_error();
            drop(wheel);
            // SAFETY: Closing `eventfd` and `epfd` on init failure.
            unsafe {
                libc::close(eventfd);
                libc::close(epfd);
            }
            return Err(err);
        }

        let shared = Arc::new(PoolShared {
            epfd,
            eventfd,
            stop: AtomicBool::new(false),
            table: RwLock::new(SlotTable {
                slots: Vec::with_capacity(64),
                free_ids: Vec::with_capacity(64),
            }),
            conn_batch: conn_batch.max(1),
            wheel,
        });

        let mut threads = Vec::with_capacity(n);
        for i in 0..n {
            let s = Arc::clone(&shared);
            let h = thread::Builder::new()
                .name(format!("cubestord-w{i}"))
                .spawn(move || pool_worker(i, s))?;
            threads.push(h);
        }

        Ok(Self {
            shared,
            threads: Mutex::new(threads),
        })
    }

    pub fn register(&self, stream: impl Into<OwnedFd>, neg: NegotiatedExport) -> io::Result<()> {
        if self.shared.stop.load(Ordering::Acquire) {
            return Err(io::Error::new(
                io::ErrorKind::BrokenPipe,
                "server is shutting down",
            ));
        }

        let fd: OwnedFd = stream.into();
        let raw_fd = fd.as_raw_fd();
        let export_name = neg.name.clone();
        let export_size = neg.size;

        let (slot_id, generation) = {
            let mut table = write_unpoison(&self.shared.table);
            if self.shared.stop.load(Ordering::Acquire) {
                return Err(io::Error::new(
                    io::ErrorKind::BrokenPipe,
                    "server is shutting down",
                ));
            }
            let id = match table.free_ids.pop() {
                Some(id) => id,
                None => {
                    let id = table.slots.len();
                    table.slots.push(Slot {
                        generation: 0,
                        entry: None,
                    });
                    id
                }
            };
            let slot = &mut table.slots[id];
            slot.generation = slot.generation.wrapping_add(1);
            if slot.generation == 0 {
                slot.generation = 1;
            }
            let generation = slot.generation;
            slot.entry = Some(Arc::new(ConnEntry {
                slot_id: id,
                generation,
                name: neg.name.clone(),
                fd,
                state: TransmissionState::new(neg),
                closing: AtomicBool::new(false),
                refs: AtomicUsize::new(1),
                draining: AtomicBool::new(false),
                deferred: Mutex::new(None),
            }));
            (id, generation)
        };

        let mut ev = libc::epoll_event {
            events: (libc::EPOLLIN | libc::EPOLLONESHOT) as u32,
            u64: event_token(slot_id, generation),
        };
        // SAFETY: `self.shared.epfd` and `raw_fd` are valid open fds and `&mut ev` is valid.
        if unsafe { libc::epoll_ctl(self.shared.epfd, libc::EPOLL_CTL_ADD, raw_fd, &mut ev) } < 0 {
            let err = io::Error::last_os_error();
            let taken = {
                let mut table = write_unpoison(&self.shared.table);
                let t = table.slots[slot_id].entry.take();
                table.free_ids.push(slot_id);
                t
            };
            drop(taken);
            return Err(err);
        }
        if self.shared.stop.load(Ordering::Acquire) {
            let taken = {
                let mut table = write_unpoison(&self.shared.table);
                if slot_id < table.slots.len() && table.slots[slot_id].generation == generation {
                    let t = table.slots[slot_id].entry.take();
                    table.free_ids.push(slot_id);
                    t
                } else {
                    None
                }
            };
            if let Some(entry) = taken {
                // SAFETY: `self.shared.epfd` and `entry.fd` are valid open descriptors.
                unsafe {
                    libc::epoll_ctl(
                        self.shared.epfd,
                        libc::EPOLL_CTL_DEL,
                        entry.fd.as_raw_fd(),
                        std::ptr::null_mut(),
                    );
                }
                drop(entry);
            }
            return Err(io::Error::new(
                io::ErrorKind::BrokenPipe,
                "server is shutting down",
            ));
        }
        observe::connection_accepted();
        observe::info(format_args!(
            "connection ready export {export_name} size {export_size}"
        ));
        Ok(())
    }

    pub fn drain_export(&self, export_name: &str) -> usize {
        let mut tokens = Vec::new();
        let mut count = 0usize;
        {
            let table = read_unpoison(&self.shared.table);
            for slot in &table.slots {
                if let Some(entry) = slot.entry.as_ref() {
                    if entry.name == export_name {
                        entry.draining.store(true, Ordering::SeqCst);
                        tokens.push(event_token(entry.slot_id, entry.generation));
                        count += 1;
                    }
                }
            }
        }
        if !tokens.is_empty() {
            self.shared.wheel.wake_now(&tokens);
        }
        count
    }

    pub fn shutdown(&self) {
        self.shared.stop.store(true, Ordering::Release);
        let active: Vec<Arc<ConnEntry>> = {
            let table = read_unpoison(&self.shared.table);
            table.slots.iter().filter_map(|s| s.entry.clone()).collect()
        };
        for entry in &active {
            entry.initiate_close(&self.shared, true);
        }
        drop(active);

        let one: u64 = 1;
        // SAFETY: `self.shared.eventfd` is open and `&one` points to an 8-byte `u64`.
        unsafe {
            libc::write(
                self.shared.eventfd,
                &one as *const u64 as *const libc::c_void,
                std::mem::size_of::<u64>(),
            );
        }
        let handles: Vec<JoinHandle<()>> = {
            let mut threads = lock_unpoison(&self.threads);
            threads.drain(..).collect()
        };
        for h in handles {
            let _ = h.join();
        }

        let leftover: Vec<Arc<ConnEntry>> = {
            let mut table = write_unpoison(&self.shared.table);
            table.free_ids.clear();
            table.slots.drain(..).filter_map(|s| s.entry).collect()
        };
        drop(leftover);
    }
}

#[inline]
fn rearm_fd(epfd: RawFd, fd: RawFd, slot_id: usize, generation: u64) -> bool {
    let mut ev = libc::epoll_event {
        events: (libc::EPOLLIN | libc::EPOLLONESHOT) as u32,
        u64: event_token(slot_id, generation),
    };
    // SAFETY: `epfd` and `fd` are open descriptors and `&mut ev` is a valid `epoll_event`.
    unsafe { libc::epoll_ctl(epfd, libc::EPOLL_CTL_MOD, fd, &mut ev) == 0 }
}

/// `Ok(false)` means the socket has no unread byte right now, or the peer closed it.
fn socket_has_bytes(fd: RawFd) -> io::Result<bool> {
    let mut byte = [0u8; 1];
    loop {
        // SAFETY: `byte` is a valid 1-byte mutable buffer; kernel validates `fd`.
        let rc = unsafe {
            libc::recv(
                fd,
                byte.as_mut_ptr() as *mut libc::c_void,
                1,
                libc::MSG_PEEK | libc::MSG_DONTWAIT,
            )
        };
        if rc > 0 {
            return Ok(true);
        }
        if rc == 0 {
            return Ok(false);
        }
        let err = io::Error::last_os_error();
        if err.kind() == io::ErrorKind::Interrupted {
            continue;
        }
        if err.kind() == io::ErrorKind::WouldBlock {
            return Ok(false);
        }
        return Err(err);
    }
}

/// A worker only needs the current request. Never copy an old payload when
/// growing, and release oversized allocations at the end of a batch.
struct Scratch(AlignedBuf);

impl Scratch {
    fn get(&mut self, len: usize) -> Option<&mut [u8]> {
        if len > self.0.capacity() {
            self.0 = AlignedBuf::try_new(len.max(SCRATCH_INITIAL_CAP))?;
        } else if len > self.0.len() {
            self.0.resize(len, 0);
        }
        Some(&mut self.0[..len])
    }

    fn trim(&mut self) {
        if self.0.capacity() > SCRATCH_SHRINK_THRESHOLD {
            self.0 = AlignedBuf::empty();
        }
    }
}

fn dispatch_slot(
    shared: &PoolShared,
    token: u64,
    scratch: &mut Scratch,
    extents_buf: &mut Vec<Extent>,
    from_timer: bool,
) {
    let (slot_id, event_gen) = split_token(token);
    let entry = {
        let table = read_unpoison(&shared.table);
        let Some(slot) = table.slots.get(slot_id) else {
            return;
        };
        if (slot.generation as u32) as u64 != event_gen {
            return;
        }
        let Some(e) = slot.entry.as_ref() else {
            return;
        };
        if e.generation != slot.generation || !e.try_acquire() {
            return;
        }
        Arc::clone(e)
    };

    let _guard = if entry.draining.load(Ordering::Acquire) {
        (None, Some(ForceChargeGuard::enter()))
    } else {
        (Some(DeferGuard::enter()), None)
    };
    let raw_fd = entry.fd.as_raw_fd();
    let batch = shared.conn_batch.max(1);
    let mut processed = 0usize;
    let mut fatal = false;
    let mut client_done = false;
    let mut parked = false;

    if from_timer {
        let pending = lock_unpoison(&entry.deferred).take();
        let Some(pending) = pending else {
            entry.release(shared);
            return;
        };
        match run_deferred(shared, &entry, pending, scratch, extents_buf) {
            DeferredOutcome::Parked => parked = true,
            DeferredOutcome::Dead => fatal = true,
            DeferredOutcome::Done => {}
        }
    }

    if !parked && !fatal {
        while processed < batch {
            if processed > 0 || from_timer {
                match socket_has_bytes(raw_fd) {
                    Ok(true) => {}
                    Ok(false) => break,
                    Err(err) => {
                        observe::warn(format_args!(
                            "probe connection failed export {} errno {}",
                            entry.name,
                            err.raw_os_error().unwrap_or(0)
                        ));
                        fatal = true;
                        break;
                    }
                }
            }
            let mut reader = FdIo(raw_fd);
            let mut perf_req = crate::perf::begin_request(crate::perf::OpKind::Other);
            let (outcome, req_opt) = {
                let _proto = crate::perf::enter_stage(crate::perf::Stage::Proto);
                read_request_into(&entry.state, &mut reader, |n| scratch.get(n))
            };
            match outcome {
                ReadRequestOutcome::Request => {
                    let req = req_opt.expect("Request outcome carries ParsedRequest");
                    perf_req.set_op(crate::perf::op_from_nbd(req.cmd));
                    match run_request(
                        shared,
                        &entry,
                        &req,
                        &mut scratch.0,
                        extents_buf,
                        &mut perf_req,
                    ) {
                        DeferredOutcome::Parked => {
                            parked = true;
                            break;
                        }
                        DeferredOutcome::Dead => {
                            perf_req.cancel();
                            fatal = true;
                            break;
                        }
                        DeferredOutcome::Done => {
                            perf_req.finish();
                            processed += 1;
                        }
                    }
                }
                ReadRequestOutcome::ClientDone => {
                    perf_req.cancel();
                    client_done = true;
                    break;
                }
                ReadRequestOutcome::Dead => {
                    perf_req.cancel();
                    fatal = true;
                    break;
                }
            }
        }
    }

    if !parked {
        if client_done {
            entry.initiate_close(shared, false);
        } else if fatal {
            entry.initiate_close(shared, true);
        } else if !entry.closing.load(Ordering::Acquire)
            && !shared.stop.load(Ordering::Acquire)
            && !rearm_fd(shared.epfd, raw_fd, entry.slot_id, entry.generation)
        {
            observe::warn(format_args!("rearm failed export {}", entry.name));
            entry.initiate_close(shared, true);
        }
    }

    scratch.trim();

    entry.release(shared);
    drop(entry);
}

enum DeferredOutcome {
    Done,
    Dead,
    Parked,
}

fn write_payload(req: &ParsedRequest, scratch: &[u8]) -> Vec<u8> {
    if req.cmd != NBD_CMD_WRITE || req.pre_error != 0 {
        return Vec::new();
    }
    let n = (req.count as usize).min(scratch.len());
    scratch[..n].to_vec()
}

fn run_request(
    shared: &PoolShared,
    entry: &ConnEntry,
    req: &ParsedRequest,
    scratch: &mut [u8],
    extents_buf: &mut Vec<Extent>,
    perf_req: &mut crate::perf::RequestGuard,
) -> DeferredOutcome {
    let mut writer = FdIo(entry.fd.as_raw_fd());
    let shutting_down = shared.stop.load(Ordering::Acquire);
    match finish_request(
        &entry.state,
        &mut writer,
        req,
        scratch,
        extents_buf,
        shutting_down,
    ) {
        FinishStatus::Wait(wait) => {
            let payload = write_payload(req, scratch);
            let perf = perf_req.suspend_for_throttle();
            *lock_unpoison(&entry.deferred) = Some(NbdDeferred {
                req: *req,
                payload,
                perf,
            });
            let tok = event_token(entry.slot_id, entry.generation);
            shared.wheel.schedule(tok, wait);
            if entry.draining.load(Ordering::SeqCst) {
                shared.wheel.wake_now(&[tok]);
            }
            DeferredOutcome::Parked
        }
        FinishStatus::Done(true) => DeferredOutcome::Dead,
        FinishStatus::Done(false) => DeferredOutcome::Done,
    }
}

fn run_deferred(
    shared: &PoolShared,
    entry: &ConnEntry,
    mut pending: NbdDeferred,
    scratch: &mut Scratch,
    extents_buf: &mut Vec<Extent>,
) -> DeferredOutcome {
    let mut perf_req =
        crate::perf::resume_request(crate::perf::op_from_nbd(pending.req.cmd), pending.perf);
    if matches!(pending.req.cmd, NBD_CMD_READ | NBD_CMD_WRITE) {
        match scratch.get(pending.req.count as usize) {
            Some(buf) if pending.req.cmd == NBD_CMD_WRITE => buf.copy_from_slice(&pending.payload),
            Some(_) => {}
            None => pending.req.pre_error = libc::ENOMEM,
        }
    }
    let outcome = run_request(
        shared,
        entry,
        &pending.req,
        &mut scratch.0,
        extents_buf,
        &mut perf_req,
    );
    match outcome {
        DeferredOutcome::Done => perf_req.finish(),
        DeferredOutcome::Dead => perf_req.cancel(),
        DeferredOutcome::Parked => {}
    }
    outcome
}

fn pool_worker(worker_id: usize, shared: Arc<PoolShared>) {
    let _perf_worker = crate::perf::register_worker(format!("nbd-w{worker_id}"));
    let mut scratch = Scratch(AlignedBuf::empty());
    let mut extents_buf = Vec::with_capacity(64);
    let mut event = libc::epoll_event { events: 0, u64: 0 };

    loop {
        // SAFETY: `shared.epfd` is open for the pool lifetime and `&mut event` is valid for 1 event.
        let n = unsafe { libc::epoll_wait(shared.epfd, &mut event, 1, -1) };
        if n < 0 {
            if io::Error::last_os_error().kind() == io::ErrorKind::Interrupted {
                continue;
            }
            break;
        }
        if n == 0 {
            continue;
        }
        let mut stopping = false;
        if event.u64 == POOL_WAKE_ID {
            let mut val: u64 = 0;
            // SAFETY: `shared.eventfd` is open and `&mut val` is an 8-byte `u64` buffer.
            unsafe {
                libc::read(
                    shared.eventfd,
                    &mut val as *mut u64 as *mut libc::c_void,
                    std::mem::size_of::<u64>(),
                );
            }
            if shared.stop.load(Ordering::Acquire) {
                stopping = true;
            }
        } else if event.u64 == TIMER_ID {
            for token in shared.wheel.expire() {
                dispatch_slot(&shared, token, &mut scratch, &mut extents_buf, true);
            }
        } else {
            dispatch_slot(&shared, event.u64, &mut scratch, &mut extents_buf, false);
        }
        if stopping {
            let one: u64 = 1;
            // SAFETY: Re-signaling `shared.eventfd` with an 8-byte `u64` wakes remaining workers.
            unsafe {
                libc::write(
                    shared.eventfd,
                    &one as *const u64 as *const libc::c_void,
                    std::mem::size_of::<u64>(),
                );
            }
            break;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::backend::local::{self, LocalBackend};
    use crate::core::Backend;
    use crate::frontend::nbd::protocol::NBD_REQUEST_MAGIC;
    use crate::io_util::DIRECT_IO_ALIGN;

    #[test]
    fn aligned_scratch_grows_reuses_and_releases_oversized_batches() {
        let mut scratch = Scratch(AlignedBuf::empty());
        let first = scratch.get(512).unwrap().as_ptr();
        assert_eq!(first as usize % DIRECT_IO_ALIGN, 0);
        assert_eq!(scratch.get(SCRATCH_INITIAL_CAP).unwrap().as_ptr(), first);
        let large = scratch.get(SCRATCH_SHRINK_THRESHOLD).unwrap().as_ptr();
        scratch.trim();
        assert_eq!(scratch.get(4096).unwrap().as_ptr(), large);
        let buf = scratch.get(SCRATCH_SHRINK_THRESHOLD + 1).unwrap();
        assert_eq!(buf.as_ptr() as usize % DIRECT_IO_ALIGN, 0);
        scratch.trim();
        assert!(scratch.0.capacity() <= SCRATCH_INITIAL_CAP);
        assert_eq!(
            scratch.get(4096).unwrap().as_ptr() as usize % DIRECT_IO_ALIGN,
            0
        );
    }

    #[test]
    fn failed_scratch_allocation_drains_only_the_rejected_write() {
        let dir = std::env::temp_dir().join(format!("cubestor-nbd-scratch-{}", std::process::id()));
        std::fs::create_dir(&dir).unwrap();
        local::create(&dir, "vol", 8192, 0, 4096).unwrap();
        let backend = LocalBackend::open(&dir, false).unwrap();
        let state = TransmissionState::new(NegotiatedExport {
            name: "vol".into(),
            session: backend.open("vol", false).unwrap(),
            size: 8192,
            eflags: 0,
            structured_replies: false,
            meta_context_base_allocation: false,
            max_io_size: None,
        });
        let mut header = [0; 28];
        header[..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        header[6..8].copy_from_slice(&NBD_CMD_WRITE.to_be_bytes());
        header[24..].copy_from_slice(&4096u32.to_be_bytes());
        let wire = [&header[..], &[1; 4096], &header, &[2; 4096]].concat();
        let mut reader = &wire[..];
        let (_, failed) = read_request_into(&state, &mut reader, |_| None);
        assert_eq!(failed.unwrap().pre_error, libc::ENOMEM);
        let mut scratch = Scratch(AlignedBuf::empty());
        let (_, next) = read_request_into(&state, &mut reader, |n| scratch.get(n));
        assert_eq!(next.unwrap().pre_error, 0);
        assert_eq!(&scratch.0[..4096], &[2; 4096]);
        assert!(reader.is_empty());
        drop(state);
        std::fs::remove_dir_all(dir).unwrap();
    }
}
