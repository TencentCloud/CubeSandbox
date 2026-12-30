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
use super::wire::{self, PooledPdu};
use crate::frontend::defer::TimerWheel;
use crate::observe;
use crate::ratelimit::{DeferGuard, ForceChargeGuard};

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
        let leftover: Vec<Arc<Conn>> = {
            let mut tbl = write_table(&self.shared.table);
            tbl.free_ids.clear();
            tbl.slots.drain(..).filter_map(|s| s.entry).collect()
        };
        drop(leftover);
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
    fn registration_closed_error(&self, queue: &AttachedQueue) -> Option<io::Error> {
        if self.stop.load(Ordering::Acquire) {
            Some(io::Error::new(io::ErrorKind::BrokenPipe, "shutting down"))
        } else if queue.qid != 0 && !queue.controller.alive.load(Ordering::Acquire) {
            Some(io::Error::new(
                io::ErrorKind::BrokenPipe,
                "controller closed",
            ))
        } else {
            None
        }
    }

    pub fn register(
        self: &Arc<Self>,
        fd: OwnedFd,
        target: Arc<Target>,
        queue: AttachedQueue,
    ) -> io::Result<()> {
        if let Some(err) = self.registration_closed_error(&queue) {
            self.release_unregistered(&target, queue);
            return Err(err);
        }
        let raw = fd.as_raw_fd();
        let mut tbl = write_table(&self.table);
        if let Some(err) = self.registration_closed_error(&queue) {
            drop(tbl);
            self.release_unregistered(&target, queue);
            return Err(err);
        }
        let (slot_id, generation, from_free) = if let Some(id) = tbl.free_ids.pop() {
            (id, next_generation(tbl.slots[id].generation), true)
        } else {
            (tbl.slots.len(), 1, false)
        };
        let token = event_token(slot_id, generation);
        let mut ev = libc::epoll_event {
            events: (libc::EPOLLIN | libc::EPOLLONESHOT) as u32,
            u64: token,
        };
        // SAFETY: `self.epfd` and `raw` are valid open descriptors and `&mut ev` is valid.
        if unsafe { libc::epoll_ctl(self.epfd, libc::EPOLL_CTL_ADD, raw, &mut ev) } < 0 {
            let err = io::Error::last_os_error();
            if from_free {
                tbl.free_ids.push(slot_id);
            }
            drop(tbl);
            self.release_unregistered(&target, queue);
            return Err(err);
        }
        if from_free {
            tbl.slots[slot_id].generation = generation;
        } else {
            tbl.slots.push(Slot {
                generation,
                entry: None,
            });
        }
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
        debug_assert!(tbl.slots[slot_id].entry.is_none());
        tbl.slots[slot_id].entry = Some(conn);
        drop(tbl);
        Ok(())
    }

    pub(super) fn release_unregistered(&self, target: &Target, queue: AttachedQueue) {
        release_queue(target, Some(self), 0, &queue);
    }
}

fn release_queue(target: &Target, pool: Option<&PoolShared>, except: u64, queue: &AttachedQueue) {
    if queue.qid == 0 {
        target.detach_admin(&queue.controller);
        if let Some(pool) = pool {
            pool.close_peers(queue.controller.cntlid, except);
        }
    } else {
        queue.controller.release_io_qid(queue.qid);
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

pub(super) fn drain_controllers(shared: &PoolShared, cntlids: &[u16]) -> usize {
    if cntlids.is_empty() {
        return 0;
    }
    let tokens: Vec<u64> = {
        let table = read_table(&shared.table);
        table
            .slots
            .iter()
            .filter_map(|s| s.entry.as_ref())
            .filter(|c| c.queue.qid != 0 && cntlids.contains(&c.queue.controller.cntlid))
            .map(|c| c.token)
            .collect()
    };
    shared.wheel.wake_now(&tokens)
}

fn dispatch(shared: &PoolShared, conn: &Arc<Conn>, from_timer: bool) {
    let is_io = conn.queue.qid != 0;
    let draining = is_io && conn.queue.controller.draining.load(Ordering::Acquire);
    let _guard = if draining {
        (None, Some(ForceChargeGuard::enter()))
    } else {
        (Some(DeferGuard::enter()), None)
    };
    if from_timer {
        match resume(conn) {
            IoFlow::Stale => return,
            IoFlow::Parked(wait) => {
                shared.wheel.schedule(conn.token, wait);
                if is_io && conn.queue.controller.draining.load(Ordering::SeqCst) {
                    shared.wheel.wake_now(&[conn.token]);
                }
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
                if is_io && conn.queue.controller.draining.load(Ordering::SeqCst) {
                    shared.wheel.wake_now(&[conn.token]);
                }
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
        let mut recv_buf = exec::take_cached_write_buf();
        let res = wire::read_pdu_into_with_max(fd, conn.target.max_transfer(), &mut recv_buf);
        exec::recycle_write_buf(recv_buf);
        match res {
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
        match pdu {
            PooledPdu::Capsule { data, .. } | PooledPdu::H2c { data, .. } => {
                exec::recycle_write_buf(data);
            }
            PooledPdu::Term | PooledPdu::Other => {}
        }
        perf_req.cancel();
        return IoFlow::Dead;
    }
    let mut runtime = lock(&conn.runtime);
    let mut h2c_slot: Option<usize> = None;
    let step = match pdu {
        PooledPdu::Capsule { sqe, data } => {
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
                data,
                &mut runtime.pendings,
            )
        }
        PooledPdu::H2c {
            ttag,
            offset,
            last,
            data,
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
                data,
                &mut runtime.pendings,
            )
        }
        PooledPdu::Term | PooledPdu::Other => {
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
        let pool = self.pool.upgrade();
        release_queue(&self.target, pool.as_deref(), self.token, &self.queue);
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
        .filter(|conn| {
            // Backstop: `register` prevents publishing I/O queues for dead controllers,
            // but sweeping orphans here guarantees a leaked queue cannot pin a volume lock forever.
            (conn.queue.qid == 0 && conn.queue.controller.kato_expired())
                || (conn.queue.qid != 0 && !conn.queue.controller.alive.load(Ordering::Acquire))
        })
        .cloned()
        .collect();
    for conn in expired {
        if conn.queue.qid == 0 {
            observe::info(format_args!(
                "nvme controller {} keep-alive timeout",
                conn.queue.controller.cntlid
            ));
        } else {
            observe::warn(format_args!(
                "nvme controller {} orphan io queue {} closed",
                conn.queue.controller.cntlid, conn.queue.qid
            ));
        }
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

#[cfg(test)]
mod tests {
    use std::fs::{self, File};
    use std::io::ErrorKind;
    use std::os::fd::FromRawFd;
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicU32, Ordering};
    use std::sync::Barrier;

    use super::*;
    use crate::backend::local::{self, LocalBackend};
    use crate::frontend::nvme::controller::nqn_for_export;

    static TEST_SEQ: AtomicU32 = AtomicU32::new(0);

    fn temp_dir(tag: &str) -> PathBuf {
        let id = TEST_SEQ.fetch_add(1, Ordering::Relaxed);
        let dir = PathBuf::from(format!(
            "/tmp/cubestor-nvme-pool-{tag}-{}-{id}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    fn socket_pair() -> (OwnedFd, OwnedFd) {
        let mut fds = [-1 as RawFd; 2];
        // SAFETY: `fds` is a valid 2-element array for `socketpair`.
        let rc = unsafe {
            libc::socketpair(
                libc::AF_UNIX,
                libc::SOCK_STREAM | libc::SOCK_CLOEXEC,
                0,
                fds.as_mut_ptr(),
            )
        };
        assert_eq!(rc, 0, "socketpair failed: {}", io::Error::last_os_error());
        // SAFETY: `socketpair` succeeded and returned two newly opened unique fds.
        unsafe { (OwnedFd::from_raw_fd(fds[0]), OwnedFd::from_raw_fd(fds[1])) }
    }

    fn connect_sqe_and_data(nqn: &str, qid: u16, cntlid: u16) -> ([u8; 64], Vec<u8>) {
        let mut sqe = [0u8; 64];
        sqe[0] = 0x7f;
        sqe[1] = 0x40;
        sqe[2..4].copy_from_slice(&1u16.to_le_bytes());
        sqe[4] = 0x01;
        sqe[42..44].copy_from_slice(&qid.to_le_bytes());
        sqe[44..46].copy_from_slice(&31u16.to_le_bytes());
        let mut data = vec![0u8; 1024];
        data[16..18].copy_from_slice(&cntlid.to_le_bytes());
        let put = |dst: &mut [u8], s: &str| {
            let n = s.len().min(dst.len() - 1);
            dst[..n].copy_from_slice(&s.as_bytes()[..n]);
        };
        put(&mut data[256..512], nqn);
        put(
            &mut data[512..768],
            "nqn.2014-08.org.nvmexpress:uuid:pool-test",
        );
        (sqe, data)
    }

    #[test]
    fn epoll_add_failure_releases_qid_once_and_allows_reuse() {
        let dir = temp_dir("epoll-fail");
        local::create(&dir, "disk1", 1024 * 1024, 0, 4096).unwrap();
        local::create(&dir, "disk2", 1024 * 1024, 0, 4096).unwrap();
        let backend = Arc::new(LocalBackend::open(&dir, false).unwrap());
        let target = Target::new(
            backend,
            false,
            4,
            wire::MAX_TRANSFER,
            "127.0.0.1:0".parse().unwrap(),
        );
        let mut pool = WorkerPool::start(2, 4).unwrap();
        let hub = pool.hub();
        let nqn1 = nqn_for_export("disk1").unwrap();
        let nqn2 = nqn_for_export("disk2").unwrap();

        // Register Admin queue for disk1.
        let (admin_sqe, admin_data) = connect_sqe_and_data(&nqn1, 0, 0xffff);
        let admin_res = target.connect(&admin_sqe, &admin_data);
        assert_eq!(admin_res.status, 0);
        let admin_queue = admin_res.queue.unwrap();
        let cntlid = admin_queue.controller.cntlid;
        let (admin_srv, _admin_cli) = socket_pair();
        hub.register(admin_srv, Arc::clone(&target), admin_queue)
            .unwrap();

        // Connect I/O qid=1, then fail epoll_ctl(ADD) with a non-pollable /dev/null fd.
        let (io_sqe, io_data) = connect_sqe_and_data(&nqn1, 1, cntlid);
        let io_res = target.connect(&io_sqe, &io_data);
        assert_eq!(io_res.status, 0);
        let null_fd: OwnedFd = File::open("/dev/null").unwrap().into();
        let err = hub
            .register(null_fd, Arc::clone(&target), io_res.queue.unwrap())
            .unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EPERM));

        // Slot table must only hold the Admin entry (no leaked slot).
        {
            let tbl = read_table(&hub.table);
            let live = tbl.slots.iter().filter(|s| s.entry.is_some()).count();
            assert_eq!(live, 1);
        }

        // qid=1 must have been released once and be immediately reusable.
        let io_res2 = target.connect(&io_sqe, &io_data);
        assert_eq!(io_res2.status, 0, "qid=1 should be reusable after rollback");
        let (io_srv, _io_cli) = socket_pair();
        hub.register(io_srv, Arc::clone(&target), io_res2.queue.unwrap())
            .unwrap();

        // A duplicate connect for qid=1 must be rejected (proving qid=1 is still held).
        let dup_res = target.connect(&io_sqe, &io_data);
        assert_ne!(
            dup_res.status, 0,
            "duplicate qid=1 must fail while active connection owns it"
        );

        // Admin epoll_ctl(ADD) failure must detach controller and release disk2's lock.
        let (admin2_sqe, admin2_data) = connect_sqe_and_data(&nqn2, 0, 0xffff);
        let admin2_res = target.connect(&admin2_sqe, &admin2_data);
        assert_eq!(admin2_res.status, 0);
        let null_fd2: OwnedFd = File::open("/dev/null").unwrap().into();
        let err2 = hub
            .register(null_fd2, Arc::clone(&target), admin2_res.queue.unwrap())
            .unwrap_err();
        assert_eq!(err2.raw_os_error(), Some(libc::EPERM));
        local::delete(&dir, "disk2").expect("disk2 lock must be released on admin register error");

        pool.shutdown();
        local::delete(&dir, "disk1").expect("disk1 lock must be released after shutdown");
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn expire_keep_alive_closes_orphan_io_queue_for_dead_controller() {
        let dir = temp_dir("orphan-kato");
        local::create(&dir, "disk", 1024 * 1024, 0, 4096).unwrap();
        let backend = Arc::new(LocalBackend::open(&dir, false).unwrap());
        let target = Target::new(
            backend,
            false,
            4,
            wire::MAX_TRANSFER,
            "127.0.0.1:0".parse().unwrap(),
        );
        let mut pool = WorkerPool::start(1, 4).unwrap();
        let hub = pool.hub();
        let nqn = nqn_for_export("disk").unwrap();

        let (admin_sqe, admin_data) = connect_sqe_and_data(&nqn, 0, 0xffff);
        let admin_queue = target.connect(&admin_sqe, &admin_data).queue.unwrap();
        let controller = Arc::clone(&admin_queue.controller);
        let cntlid = controller.cntlid;

        let (io_sqe, io_data) = connect_sqe_and_data(&nqn, 1, cntlid);
        let io_queue = target.connect(&io_sqe, &io_data).queue.unwrap();
        let (io_srv, _io_cli) = socket_pair();
        hub.register(io_srv, Arc::clone(&target), io_queue).unwrap();

        // Simulate controller death without Admin going through Conn::drop/close_peers.
        target.detach_admin(&controller);
        drop(admin_queue);
        drop(controller);

        // Before expire_keep_alive, the orphan I/O queue is still in the slot table.
        assert_eq!(
            read_table(&hub.table)
                .slots
                .iter()
                .filter(|s| s.entry.is_some())
                .count(),
            1
        );

        expire_keep_alive(&hub);

        assert_eq!(
            read_table(&hub.table)
                .slots
                .iter()
                .filter(|s| s.entry.is_some())
                .count(),
            0
        );
        local::delete(&dir, "disk")
            .expect("volume lock must be released after orphan io queue cleanup");

        pool.shutdown();
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn shutdown_drains_slots_and_releases_volume_lock() {
        let dir = temp_dir("shutdown-drain");
        local::create(&dir, "disk", 1024 * 1024, 0, 4096).unwrap();
        let backend = Arc::new(LocalBackend::open(&dir, false).unwrap());
        let target = Target::new(
            backend,
            false,
            4,
            wire::MAX_TRANSFER,
            "127.0.0.1:0".parse().unwrap(),
        );
        let mut pool = WorkerPool::start(2, 4).unwrap();
        let hub = pool.hub();
        let nqn = nqn_for_export("disk").unwrap();

        let (admin_sqe, admin_data) = connect_sqe_and_data(&nqn, 0, 0xffff);
        let admin_queue = target.connect(&admin_sqe, &admin_data).queue.unwrap();
        let cntlid = admin_queue.controller.cntlid;
        let (admin_srv, _admin_cli) = socket_pair();
        hub.register(admin_srv, Arc::clone(&target), admin_queue)
            .unwrap();

        let mut clients = Vec::new();
        for qid in 1..=3 {
            let (io_sqe, io_data) = connect_sqe_and_data(&nqn, qid, cntlid);
            let io_queue = target.connect(&io_sqe, &io_data).queue.unwrap();
            let (io_srv, io_cli) = socket_pair();
            hub.register(io_srv, Arc::clone(&target), io_queue).unwrap();
            clients.push(io_cli);
        }

        pool.shutdown();
        {
            let tbl = read_table(&hub.table);
            assert!(tbl.slots.is_empty(), "shutdown must drain all slots");
            assert!(tbl.free_ids.is_empty(), "shutdown must clear free_ids");
        }
        local::delete(&dir, "disk")
            .expect("volume lock must be released after WorkerPool::shutdown");
        drop(clients);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn register_and_shutdown_concurrently_leave_no_slots_or_locks() {
        for round in 0..16 {
            let dir = temp_dir(&format!("race-shutdown-{round}"));
            let workers = 6;
            for i in 0..workers {
                local::create(&dir, &format!("disk{i}"), 1024 * 1024, 0, 4096).unwrap();
            }
            let backend = Arc::new(LocalBackend::open(&dir, false).unwrap());
            let target = Target::new(
                backend,
                false,
                4,
                wire::MAX_TRANSFER,
                "127.0.0.1:0".parse().unwrap(),
            );
            let mut pool = WorkerPool::start(2, 4).unwrap();
            let hub = pool.hub();
            let barrier = Arc::new(Barrier::new(workers + 1));

            let mut handles = Vec::with_capacity(workers);
            for i in 0..workers {
                let nqn = nqn_for_export(&format!("disk{i}")).unwrap();
                let (sqe, data) = connect_sqe_and_data(&nqn, 0, 0xffff);
                let queue = target.connect(&sqe, &data).queue.unwrap();
                let (srv_fd, cli_fd) = socket_pair();
                let hub_c = Arc::clone(&hub);
                let target_c = Arc::clone(&target);
                let barrier_c = Arc::clone(&barrier);
                handles.push(thread::spawn(move || {
                    barrier_c.wait();
                    let res = hub_c.register(srv_fd, target_c, queue);
                    if let Err(err) = res {
                        assert_eq!(
                            err.kind(),
                            ErrorKind::BrokenPipe,
                            "unexpected register error during shutdown: {err}"
                        );
                    }
                    drop(cli_fd);
                }));
            }

            barrier.wait();
            pool.shutdown();
            for h in handles {
                h.join().unwrap();
            }

            {
                let tbl = read_table(&hub.table);
                assert!(tbl.slots.is_empty(), "slots must be empty after shutdown");
                assert!(
                    tbl.free_ids.is_empty(),
                    "free_ids must be empty after shutdown"
                );
            }
            for i in 0..workers {
                local::delete(&dir, &format!("disk{i}")).expect("volume lock leaked after race");
            }
            let _ = fs::remove_dir_all(&dir);
        }
    }

    #[test]
    fn io_register_and_admin_disconnect_concurrently_leave_no_orphans() {
        for round in 0..16 {
            let dir = temp_dir(&format!("race-admin-io-{round}"));
            local::create(&dir, "disk", 1024 * 1024, 0, 4096).unwrap();
            let backend = Arc::new(LocalBackend::open(&dir, false).unwrap());
            let target = Target::new(
                backend,
                false,
                8,
                wire::MAX_TRANSFER,
                "127.0.0.1:0".parse().unwrap(),
            );
            let mut pool = WorkerPool::start(2, 4).unwrap();
            let hub = pool.hub();
            let nqn = nqn_for_export("disk").unwrap();

            let (admin_sqe, admin_data) = connect_sqe_and_data(&nqn, 0, 0xffff);
            let admin_queue = target.connect(&admin_sqe, &admin_data).queue.unwrap();
            let cntlid = admin_queue.controller.cntlid;
            let (admin_srv, admin_cli) = socket_pair();
            hub.register(admin_srv, Arc::clone(&target), admin_queue)
                .unwrap();

            let io_count = 6u16;
            let barrier = Arc::new(Barrier::new(io_count as usize + 1));
            let mut handles = Vec::with_capacity(io_count as usize);
            for qid in 1..=io_count {
                let (io_sqe, io_data) = connect_sqe_and_data(&nqn, qid, cntlid);
                let io_queue = target.connect(&io_sqe, &io_data).queue.unwrap();
                let (io_srv, io_cli) = socket_pair();
                let hub_c = Arc::clone(&hub);
                let target_c = Arc::clone(&target);
                let barrier_c = Arc::clone(&barrier);
                handles.push(thread::spawn(move || {
                    barrier_c.wait();
                    let res = hub_c.register(io_srv, target_c, io_queue);
                    if let Err(err) = res {
                        assert_eq!(
                            err.kind(),
                            ErrorKind::BrokenPipe,
                            "unexpected io register error during admin disconnect: {err}"
                        );
                    }
                    io_cli
                }));
            }

            // Trigger Admin disconnect concurrently with I/O queue registrations.
            barrier.wait();
            drop(admin_cli);

            let io_clients: Vec<OwnedFd> = handles.into_iter().map(|h| h.join().unwrap()).collect();

            // Wait for worker thread to process Admin EOF and close all registered peers.
            let mut released = false;
            for _ in 0..100 {
                let live = read_table(&hub.table)
                    .slots
                    .iter()
                    .filter(|s| s.entry.is_some())
                    .count();
                if live == 0 && local::delete(&dir, "disk").is_ok() {
                    released = true;
                    break;
                }
                thread::sleep(Duration::from_millis(10));
            }
            assert!(
                released,
                "round {round}: orphan I/O queue or volume lock remained after Admin disconnect"
            );
            drop(io_clients);
            pool.shutdown();
            let _ = fs::remove_dir_all(&dir);
        }
    }

    #[test]
    fn drain_export_targets_single_cntlid_without_affecting_sibling_readonly_controller() {
        let dir = temp_dir("drain-single-cntlid");
        local::create(&dir, "disk-ro", 4 * 1024 * 1024, 0, 4096).unwrap();
        let backend = Arc::new(LocalBackend::open(&dir, true).unwrap());
        let target = Target::new(
            backend,
            true,
            2,
            wire::MAX_TRANSFER,
            "127.0.0.1:0".parse().unwrap(),
        );
        let nqn = nqn_for_export("disk-ro").unwrap();

        let (a1_sqe, a1_data) = connect_sqe_and_data(&nqn, 0, 0xffff);
        let q1 = target.connect(&a1_sqe, &a1_data).queue.unwrap();
        let c1 = Arc::clone(&q1.controller);

        let (a2_sqe, a2_data) = connect_sqe_and_data(&nqn, 0, 0xffff);
        let q2 = target.connect(&a2_sqe, &a2_data).queue.unwrap();
        let c2 = Arc::clone(&q2.controller);
        assert_ne!(c1.cntlid, c2.cntlid);

        let drained = target.drain_export("disk-ro", Some(c1.cntlid));
        assert_eq!(drained, vec![c1.cntlid]);
        assert!(c1.draining.load(Ordering::Acquire));
        assert!(
            !c2.draining.load(Ordering::Acquire),
            "sibling readonly controller must remain unaffected when draining a single cntlid"
        );

        let drained_all = target.drain_export("disk-ro", None);
        assert_eq!(drained_all.len(), 2);
        assert!(c2.draining.load(Ordering::Acquire));

        drop(q1);
        drop(q2);
        drop(c1);
        drop(c2);
        drop(target);
        let _ = fs::remove_dir_all(&dir);
    }
}
