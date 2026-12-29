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

//! Shared epoll worker pool. One worker owns a connection until it has
//! handled a batch of PDUs, then arms `EPOLLONESHOT` again.

use std::io;
use std::os::fd::{AsRawFd, OwnedFd, RawFd};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, RwLock, RwLockReadGuard, RwLockWriteGuard, Weak};
use std::thread::{self, JoinHandle};
use std::time::Duration;

use super::controller::{AttachedQueue, Target};
use super::exec::{self, IoJob, Pending, Step};
use super::wire::{self, Pdu};
use crate::frontend::defer::TimerWheel;
use crate::observe;
use crate::ratelimit::DeferGuard;

const WAKE_ID: u64 = u64::MAX;
const TIMER_ID: u64 = u64::MAX - 1;
const KATO_ID: u64 = u64::MAX - 2;

/// Low 32 bits are the slot index. High 32 bits are the slot generation
/// (`1..u32::MAX`, so valid tokens never collide with sentinel IDs above).
#[inline]
fn event_token(slot_id: usize, generation: u32) -> u64 {
    (u64::from(generation) << 32) | (slot_id as u32 as u64)
}

#[inline]
fn split_token(token: u64) -> (usize, u32) {
    ((token as u32) as usize, (token >> 32) as u32)
}

#[inline]
fn next_generation(prev: u32) -> u32 {
    let next = prev.wrapping_add(1);
    if next == 0 || next == u32::MAX {
        1
    } else {
        next
    }
}

struct Slot {
    generation: u32,
    entry: Option<Arc<Conn>>,
}

struct SlotTable {
    slots: Vec<Slot>,
    free_ids: Vec<usize>,
}

pub struct WorkerPool {
    shared: Arc<PoolShared>,
    threads: Vec<JoinHandle<()>>,
}

pub(super) struct PoolShared {
    epfd: RawFd,
    eventfd: RawFd,
    kato_fd: RawFd,
    stop: AtomicBool,
    table: RwLock<SlotTable>,
    conn_batch: usize,
    wheel: TimerWheel,
}

struct Conn {
    slot_id: usize,
    generation: u32,
    token: u64,
    fd: OwnedFd,
    pool: Weak<PoolShared>,
    target: Arc<Target>,
    queue: AttachedQueue,
    runtime: Mutex<Runtime>,
    closing: AtomicBool,
    refs: AtomicUsize,
    deferred: Mutex<Option<(IoJob, Option<crate::perf::DeferredPerf>)>>,
}

struct Runtime {
    sqhd: u16,
    pendings: Vec<Option<Pending>>,
    pending_perf: Vec<Option<crate::perf::DeferredPerf>>,
}

impl WorkerPool {
    pub fn start(threads: usize, conn_batch: usize) -> io::Result<Self> {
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
            u64: WAKE_ID,
        };
        // SAFETY: `epfd` and `eventfd` are valid open fds and `&mut ev` is valid.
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
        // SAFETY: `epfd` and `wheel.fd()` are valid open fds and `&mut timer_ev` is valid.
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
        // SAFETY: `timerfd_create` takes only integer clock and flag arguments.
        let kato_fd = unsafe {
            libc::timerfd_create(
                libc::CLOCK_MONOTONIC,
                libc::TFD_CLOEXEC | libc::TFD_NONBLOCK,
            )
        };
        if kato_fd < 0 {
            let err = io::Error::last_os_error();
            drop(wheel);
            // SAFETY: Closing `eventfd` and `epfd` on init failure.
            unsafe {
                libc::close(eventfd);
                libc::close(epfd);
            }
            return Err(err);
        }
        arm_keep_alive(kato_fd);
        let mut kato_ev = libc::epoll_event {
            events: libc::EPOLLIN as u32,
            u64: KATO_ID,
        };
        // SAFETY: `epfd` and `kato_fd` are valid open fds and `&mut kato_ev` is valid.
        if unsafe { libc::epoll_ctl(epfd, libc::EPOLL_CTL_ADD, kato_fd, &mut kato_ev) } < 0 {
            let err = io::Error::last_os_error();
            drop(wheel);
            // SAFETY: Closing `kato_fd`, `eventfd`, and `epfd` on init failure.
            unsafe {
                libc::close(kato_fd);
                libc::close(eventfd);
                libc::close(epfd);
            }
            return Err(err);
        }
        let shared = Arc::new(PoolShared {
            epfd,
            eventfd,
            kato_fd,
            stop: AtomicBool::new(false),
            table: RwLock::new(SlotTable {
                slots: Vec::with_capacity(64),
                free_ids: Vec::new(),
            }),
            conn_batch: conn_batch.max(1),
            wheel,
        });
        let n = threads.max(1);
        let mut handles = Vec::with_capacity(n);
        for i in 0..n {
            let shared = Arc::clone(&shared);
            handles.push(
                thread::Builder::new()
                    .name(format!("cubestord-nvme-{i}"))
                    .spawn(move || worker(i, shared))?,
            );
        }
        Ok(Self {
            shared,
            threads: handles,
        })
    }

    pub fn hub(&self) -> Arc<PoolShared> {
        Arc::clone(&self.shared)
    }

    pub fn shutdown(&mut self) {
        self.shared.stop.store(true, Ordering::Release);
        let conns: Vec<Arc<Conn>> = read_table(&self.shared.table)
            .slots
            .iter()
            .filter_map(|s| s.entry.as_ref().cloned())
            .collect();
        for conn in conns {
            conn.initiate_close();
        }
        wake(self.shared.eventfd);
        for handle in self.threads.drain(..) {
            let _ = handle.join();
        }
    }
}

impl Drop for WorkerPool {
    fn drop(&mut self) {
        if !self.threads.is_empty() {
            self.shutdown();
        }
    }
}

impl PoolShared {
    pub fn register(
        self: &Arc<Self>,
        fd: OwnedFd,
        target: Arc<Target>,
        queue: AttachedQueue,
    ) -> io::Result<()> {
        if self.stop.load(Ordering::Acquire) {
            return Err(io::Error::new(io::ErrorKind::BrokenPipe, "shutting down"));
        }
        let raw = fd.as_raw_fd();
        let token = {
            let mut tbl = write_table(&self.table);
            let (slot_id, generation) = if let Some(id) = tbl.free_ids.pop() {
                let g = next_generation(tbl.slots[id].generation);
                tbl.slots[id].generation = g;
                (id, g)
            } else {
                let id = tbl.slots.len();
                tbl.slots.push(Slot {
                    generation: 1,
                    entry: None,
                });
                (id, 1)
            };
            let token = event_token(slot_id, generation);
            let conn = Arc::new(Conn {
                slot_id,
                generation,
                token,
                fd,
                pool: Arc::downgrade(self),
                target,
                runtime: Mutex::new(Runtime {
                    sqhd: queue.sqhd,
                    pendings: (0..queue.depth as usize).map(|_| None).collect(),
                    pending_perf: (0..queue.depth as usize).map(|_| None).collect(),
                }),
                queue,
                closing: AtomicBool::new(false),
                refs: AtomicUsize::new(1),
                deferred: Mutex::new(None),
            });
            tbl.slots[slot_id].entry = Some(conn);
            token
        };
        let mut ev = libc::epoll_event {
            events: (libc::EPOLLIN | libc::EPOLLONESHOT) as u32,
            u64: token,
        };
        // SAFETY: `self.epfd` and `raw` are valid open descriptors and `&mut ev` is valid.
        if unsafe { libc::epoll_ctl(self.epfd, libc::EPOLL_CTL_ADD, raw, &mut ev) } < 0 {
            let err = io::Error::last_os_error();
            let (slot_id, generation) = split_token(token);
            let removed = {
                let mut tbl = write_table(&self.table);
                if let Some(slot) = tbl.slots.get_mut(slot_id) {
                    if slot.generation == generation {
                        let old = slot.entry.take();
                        if old.is_some() {
                            tbl.free_ids.push(slot_id);
                        }
                        old
                    } else {
                        None
                    }
                } else {
                    None
                }
            };
            drop(removed);
            return Err(err);
        }
        Ok(())
    }
}

impl Drop for PoolShared {
    fn drop(&mut self) {
        if self.kato_fd >= 0 {
            // SAFETY: `self.kato_fd` is exclusively owned by `PoolShared` and closed once on drop.
            unsafe { libc::close(self.kato_fd) };
        }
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

fn worker(worker_id: usize, shared: Arc<PoolShared>) {
    let _perf_worker = crate::perf::register_worker(format!("nvme-w{worker_id}"));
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
        if event.u64 == WAKE_ID {
            let mut value = 0u64;
            // SAFETY: `shared.eventfd` is open and `&mut value` is an 8-byte `u64` buffer.
            unsafe {
                libc::read(
                    shared.eventfd,
                    (&mut value as *mut u64).cast(),
                    std::mem::size_of::<u64>(),
                );
            }
            if shared.stop.load(Ordering::Acquire) {
                wake(shared.eventfd);
                break;
            }
            continue;
        }
        if event.u64 == KATO_ID {
            let mut value = [0u8; 8];
            // SAFETY: `shared.kato_fd` is open and `value` is an 8-byte buffer.
            unsafe {
                libc::read(shared.kato_fd, value.as_mut_ptr().cast(), value.len());
            }
            expire_keep_alive(&shared);
            continue;
        }
        if event.u64 == TIMER_ID {
            for token in shared.wheel.expire() {
                let Some(conn) = lookup_conn(&shared.table, token) else {
                    continue;
                };
                if !conn.try_acquire() {
                    continue;
                }
                dispatch(&shared, &conn, true);
                conn.release();
            }
            continue;
        }
        let token = event.u64;
        let Some(conn) = lookup_conn(&shared.table, token) else {
            continue;
        };
        if !conn.try_acquire() {
            continue;
        }
        dispatch(&shared, &conn, false);
        conn.release();
    }
}

#[inline]
fn lookup_conn(table: &RwLock<SlotTable>, token: u64) -> Option<Arc<Conn>> {
    let (slot_id, generation) = split_token(token);
    let tbl = read_table(table);
    let slot = tbl.slots.get(slot_id)?;
    if slot.generation != generation {
        return None;
    }
    slot.entry.as_ref().cloned()
}

fn dispatch(shared: &PoolShared, conn: &Arc<Conn>, from_timer: bool) {
    let _defer = DeferGuard::enter();
    if from_timer {
        match resume(conn) {
            IoFlow::Stale => return,
            IoFlow::Parked(wait) => {
                shared.wheel.schedule(conn.token, wait);
                return;
            }
            IoFlow::Dead => {
                conn.initiate_close();
                return;
            }
            IoFlow::Continue => {}
        }
    }
    let batch = shared.conn_batch.max(1);
    let mut dead = false;
    let mut parked = false;
    for index in 0..batch {
        if index > 0 || from_timer {
            match wire::socket_has_bytes(conn.fd.as_raw_fd()) {
                Ok(true) => {}
                Ok(false) => break,
                Err(_) => {
                    dead = true;
                    break;
                }
            }
        }
        match process_one(shared, conn) {
            IoFlow::Dead => {
                dead = true;
                break;
            }
            IoFlow::Parked(wait) => {
                shared.wheel.schedule(conn.token, wait);
                parked = true;
                break;
            }
            IoFlow::Continue | IoFlow::Stale => {}
        }
    }
    if parked {
        return;
    }
    if dead
        || shared.stop.load(Ordering::Acquire)
        || (!conn.closing.load(Ordering::Acquire) && !rearm(shared.epfd, conn))
    {
        conn.initiate_close();
    }
}

enum IoFlow {
    Continue,
    Parked(Duration),
    Dead,
    Stale,
}

fn job_op_kind(job: &IoJob) -> crate::perf::OpKind {
    match job {
        IoJob::Read { .. } => crate::perf::OpKind::Read,
        IoJob::Write(_) => crate::perf::OpKind::Write,
        IoJob::Flush { .. } => crate::perf::OpKind::Flush,
        IoJob::Zero { .. } => crate::perf::OpKind::Other,
    }
}

fn resume(conn: &Conn) -> IoFlow {
    let Some((job, deferred_perf)) = lock(&conn.deferred).take() else {
        return IoFlow::Stale;
    };
    let mut perf_req = crate::perf::resume_request(job_op_kind(&job), deferred_perf);
    let step = exec::run_job(&conn.queue.controller, job);
    deliver(conn, step, &mut perf_req, None)
}

fn process_one(shared: &PoolShared, conn: &Conn) -> IoFlow {
    if shared.stop.load(Ordering::Acquire)
        || (conn.queue.qid != 0 && !conn.queue.controller.alive.load(Ordering::Acquire))
    {
        return IoFlow::Dead;
    }
    let fd = conn.fd.as_raw_fd();
    let mut perf_req = if conn.queue.qid != 0 {
        crate::perf::begin_request(crate::perf::OpKind::Other)
    } else {
        crate::perf::RequestGuard::inactive()
    };
    let pdu = {
        let _proto = crate::perf::enter_stage(crate::perf::Stage::Proto);
        match wire::read_pdu_with_max(fd, conn.target.max_transfer()) {
            Ok(pdu) => pdu,
            Err(_) => {
                perf_req.cancel();
                return IoFlow::Dead;
            }
        }
    };
    if shared.stop.load(Ordering::Acquire)
        || conn.closing.load(Ordering::Acquire)
        || (conn.queue.qid != 0 && !conn.queue.controller.alive.load(Ordering::Acquire))
    {
        perf_req.cancel();
        return IoFlow::Dead;
    }
    let mut runtime = lock(&conn.runtime);
    let mut h2c_slot: Option<usize> = None;
    let step = match pdu {
        Pdu::Capsule { sqe, data } => {
            conn.queue.controller.note_activity();
            if sqe[0] == 0x7f || conn.queue.qid == 0 {
                perf_req.cancel();
            } else {
                perf_req.set_op(crate::perf::op_from_nvme(sqe[0]));
            }
            exec::on_capsule(
                &conn.target,
                &conn.queue.controller,
                conn.queue.qid,
                &sqe,
                &data,
                &mut runtime.pendings,
            )
        }
        Pdu::H2c {
            ttag,
            offset,
            last,
            data,
            ..
        } => {
            conn.queue.controller.note_activity();
            perf_req.set_op(crate::perf::OpKind::Write);
            let slot = ttag as usize;
            if let Some(prior) = runtime.pending_perf.get_mut(slot).and_then(Option::take) {
                perf_req.merge_deferred(prior);
            }
            if !last {
                h2c_slot = Some(slot);
            }
            exec::on_h2c(
                &conn.queue.controller,
                ttag,
                offset,
                last,
                &data,
                &mut runtime.pendings,
            )
        }
        Pdu::Term => {
            perf_req.cancel();
            return IoFlow::Dead;
        }
        _ => {
            perf_req.cancel();
            return IoFlow::Dead;
        }
    };
    drop(runtime);
    match step {
        Ok(step) => deliver(conn, step, &mut perf_req, h2c_slot),
        Err(exec::ExecError::Fatal(msg)) => {
            perf_req.cancel();
            observe::warn(format_args!("nvme queue {} closed: {msg}", conn.queue.qid));
            IoFlow::Dead
        }
    }
}

fn deliver(
    conn: &Conn,
    step: Step,
    perf_req: &mut crate::perf::RequestGuard,
    h2c_slot: Option<usize>,
) -> IoFlow {
    match step {
        Step::Idle => {
            if let Some(slot) = h2c_slot {
                let saved = perf_req.suspend_for_data();
                let mut runtime = lock(&conn.runtime);
                if let Some(entry) = runtime.pending_perf.get_mut(slot) {
                    *entry = saved;
                }
            } else {
                perf_req.cancel();
            }
            IoFlow::Continue
        }
        Step::Wait { wait, job } => {
            let saved = perf_req.suspend_for_throttle();
            *lock(&conn.deferred) = Some((job, saved));
            IoFlow::Parked(wait)
        }
        Step::R2t {
            cid,
            ttag,
            offset,
            length,
        } => {
            let res = {
                let _proto = crate::perf::enter_stage(crate::perf::Stage::Proto);
                wire::send_r2t(conn.fd.as_raw_fd(), cid, ttag, offset, length)
            };
            match res {
                Ok(()) => {
                    let saved = perf_req.suspend_for_data();
                    let mut runtime = lock(&conn.runtime);
                    if let Some(entry) = runtime.pending_perf.get_mut(ttag as usize) {
                        *entry = saved;
                    }
                    IoFlow::Continue
                }
                Err(_) => {
                    perf_req.cancel();
                    IoFlow::Dead
                }
            }
        }
        Step::Response {
            cid,
            dw0,
            dw1,
            status,
            data,
            cache,
        } => {
            let sent = {
                let _proto = crate::perf::enter_stage(crate::perf::Stage::Proto);
                let mut runtime = lock(&conn.runtime);
                wire::send_completion_with_max(
                    conn.fd.as_raw_fd(),
                    conn.queue.qid,
                    &mut runtime.sqhd,
                    conn.queue.depth,
                    conn.queue.sqhd_disabled,
                    cid,
                    dw0,
                    dw1,
                    status,
                    &data,
                    conn.target.max_transfer(),
                )
            };
            if sent.is_ok() {
                if let Some(fill) = cache {
                    if let Some(session) = &conn.queue.controller.session {
                        session.finish_read_cache(fill, &data);
                    }
                }
            }
            exec::recycle_response_buf(data);
            match sent {
                Ok(()) => IoFlow::Continue,
                Err(_) => {
                    perf_req.cancel();
                    IoFlow::Dead
                }
            }
        }
    }
}

fn rearm(epfd: RawFd, conn: &Conn) -> bool {
    let mut ev = libc::epoll_event {
        events: (libc::EPOLLIN | libc::EPOLLONESHOT) as u32,
        u64: conn.token,
    };
    // SAFETY: `epfd` and `conn.fd` are valid open descriptors and `&mut ev` is valid.
    unsafe { libc::epoll_ctl(epfd, libc::EPOLL_CTL_MOD, conn.fd.as_raw_fd(), &mut ev) == 0 }
}

impl Conn {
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
                Err(observed) => cur = observed,
            }
        }
    }

    fn initiate_close(self: &Arc<Self>) {
        if self
            .closing
            .compare_exchange(false, true, Ordering::AcqRel, Ordering::Acquire)
            .is_err()
        {
            return;
        }
        let fd = self.fd.as_raw_fd();
        // SAFETY: `self.fd` is an open socket fd owned by `Conn`.
        unsafe { libc::shutdown(fd, libc::SHUT_RDWR) };
        if let Some(pool) = self.pool.upgrade() {
            // SAFETY: `pool.epfd` and `fd` are valid open descriptors.
            unsafe {
                libc::epoll_ctl(pool.epfd, libc::EPOLL_CTL_DEL, fd, std::ptr::null_mut());
            }
        }
        self.release();
    }

    fn release(self: &Arc<Self>) {
        if self.refs.fetch_sub(1, Ordering::AcqRel) != 1 {
            return;
        }
        let Some(pool) = self.pool.upgrade() else {
            return;
        };
        let removed = {
            let mut tbl = write_table(&pool.table);
            if let Some(slot) = tbl.slots.get_mut(self.slot_id) {
                if slot.generation == self.generation {
                    let old = slot.entry.take();
                    if old.is_some() {
                        tbl.free_ids.push(self.slot_id);
                    }
                    old
                } else {
                    None
                }
            } else {
                None
            }
        };
        drop(removed);
    }
}

impl Drop for Conn {
    fn drop(&mut self) {
        if self.queue.qid == 0 {
            self.target.detach_admin(&self.queue.controller);
            if let Some(pool) = self.pool.upgrade() {
                pool.close_peers(self.queue.controller.cntlid, self.token);
            }
        } else {
            self.queue.controller.release_io_qid(self.queue.qid);
        }
    }
}

impl PoolShared {
    fn close_peers(&self, cntlid: u16, except: u64) {
        let peers: Vec<Arc<Conn>> = read_table(&self.table)
            .slots
            .iter()
            .filter_map(|s| s.entry.as_ref())
            .filter(|conn| conn.token != except && conn.queue.controller.cntlid == cntlid)
            .cloned()
            .collect();
        for conn in peers {
            conn.initiate_close();
        }
    }
}

fn expire_keep_alive(shared: &PoolShared) {
    let expired: Vec<Arc<Conn>> = read_table(&shared.table)
        .slots
        .iter()
        .filter_map(|s| s.entry.as_ref())
        .filter(|conn| conn.queue.qid == 0 && conn.queue.controller.kato_expired())
        .cloned()
        .collect();
    for conn in expired {
        observe::info(format_args!(
            "nvme controller {} keep-alive timeout",
            conn.queue.controller.cntlid
        ));
        conn.initiate_close();
    }
}

fn arm_keep_alive(fd: RawFd) {
    let second = libc::timespec {
        tv_sec: 1,
        tv_nsec: 0,
    };
    let spec = libc::itimerspec {
        it_interval: second,
        it_value: second,
    };
    // SAFETY: `fd` is a valid timerfd and `&spec` points to a valid `itimerspec`.
    unsafe {
        libc::timerfd_settime(fd, 0, &spec, std::ptr::null_mut());
    }
}

fn wake(fd: RawFd) {
    let one = 1u64;
    // SAFETY: `fd` is a valid eventfd and `&one` points to an 8-byte `u64`.
    unsafe {
        libc::write(fd, (&one as *const u64).cast(), std::mem::size_of::<u64>());
    }
}

fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(|err| err.into_inner())
}

#[inline]
fn read_table(rw: &RwLock<SlotTable>) -> RwLockReadGuard<'_, SlotTable> {
    rw.read().unwrap_or_else(|err| err.into_inner())
}

#[inline]
fn write_table(rw: &RwLock<SlotTable>) -> RwLockWriteGuard<'_, SlotTable> {
    rw.write().unwrap_or_else(|err| err.into_inner())
}
