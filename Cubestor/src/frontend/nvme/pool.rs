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

//! Separate control and I/O epolls, with one connection table for teardown.
//! One worker owns a connection until it rearms `EPOLLONESHOT`.

mod control;

use std::collections::HashMap;
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, RwLock, RwLockReadGuard, RwLockWriteGuard, Weak};
use std::thread::{self, JoinHandle};
use std::time::Duration;

use super::controller::{mono_ms, AttachedQueue, Controller, Target};
use super::exec::{self, IoJob, Pending, Step};
use super::wire::{self, PooledPdu};
use crate::frontend::defer::TimerWheel;
use crate::io_util::{ACCEPT_WORKERS_MAX, ACCEPT_WORKERS_MIN};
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

#[derive(Debug)]
pub(super) enum HandshakeError {
    QueueFull,
    Setup(io::Error),
}

pub(super) struct PoolShared {
    io: OwnedFd,
    control: OwnedFd,
    handshakes: Mutex<control::Handshakes>,
    eventfd: OwnedFd,
    kato_fd: OwnedFd,
    stop: AtomicBool,
    table: RwLock<SlotTable>,
    #[cfg(test)]
    io_queue_scans: AtomicUsize,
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
    admin: control::Frames,
    pendings: Vec<Option<Pending>>,
    pending_perf: Vec<Option<crate::perf::DeferredPerf>>,
}

fn watch(epfd: RawFd, op: i32, fd: RawFd, token: u64, events: i32) -> io::Result<()> {
    let mut ev = libc::epoll_event {
        events: events as u32,
        u64: token,
    };
    // SAFETY: the kernel borrows ev only for this call and validates both fds.
    if unsafe { libc::epoll_ctl(epfd, op, fd, &mut ev) } < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
}

impl WorkerPool {
    fn new(conn_batch: usize) -> io::Result<Self> {
        // SAFETY: each successful creation returns a new, uniquely owned fd.
        let (io, control, eventfd, kato_fd) = unsafe {
            let create = |fd| {
                if fd < 0 {
                    Err(io::Error::last_os_error())
                } else {
                    Ok(OwnedFd::from_raw_fd(fd))
                }
            };
            (
                create(libc::epoll_create1(libc::EPOLL_CLOEXEC))?,
                create(libc::epoll_create1(libc::EPOLL_CLOEXEC))?,
                create(libc::eventfd(0, libc::EFD_CLOEXEC | libc::EFD_NONBLOCK))?,
                create(libc::timerfd_create(
                    libc::CLOCK_MONOTONIC,
                    libc::TFD_CLOEXEC | libc::TFD_NONBLOCK,
                ))?,
            )
        };
        for poller in [&io, &control] {
            watch(
                poller.as_raw_fd(),
                libc::EPOLL_CTL_ADD,
                eventfd.as_raw_fd(),
                WAKE_ID,
                libc::EPOLLIN,
            )?;
        }
        let wheel = TimerWheel::new()?;
        watch(
            io.as_raw_fd(),
            libc::EPOLL_CTL_ADD,
            wheel.fd(),
            TIMER_ID,
            libc::EPOLLIN,
        )?;
        arm_keep_alive(kato_fd.as_raw_fd())?;
        watch(
            control.as_raw_fd(),
            libc::EPOLL_CTL_ADD,
            kato_fd.as_raw_fd(),
            KATO_ID,
            libc::EPOLLIN,
        )?;
        let shared = Arc::new(PoolShared {
            io,
            control,
            handshakes: Mutex::default(),
            eventfd,
            kato_fd,
            stop: AtomicBool::new(false),
            table: RwLock::new(SlotTable {
                slots: Vec::with_capacity(64),
                free_ids: Vec::new(),
            }),
            #[cfg(test)]
            io_queue_scans: AtomicUsize::new(0),
            conn_batch: conn_batch.max(1),
            wheel,
        });
        Ok(Self {
            shared,
            threads: Vec::new(),
        })
    }

    pub fn start(threads: usize, conn_batch: usize) -> io::Result<Self> {
        let mut pool = Self::new(conn_batch)?;
        // Reuse the former handshake thread budget. --threads remains the
        // number of I/O workers, including for very small configurations.
        for (control, count) in [
            (false, threads.max(1)),
            (true, threads.clamp(ACCEPT_WORKERS_MIN, ACCEPT_WORKERS_MAX)),
        ] {
            for i in 0..count {
                let shared = Arc::clone(&pool.shared);
                let name = if control {
                    format!("nvme-ctrl-{i}")
                } else {
                    format!("cubestord-nvme-{i}")
                };
                pool.threads.push(
                    thread::Builder::new()
                        .name(name)
                        .spawn(move || worker(i, shared, control))?,
                );
            }
        }
        Ok(pool)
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
        wake(self.shared.eventfd.as_raw_fd());
        for handle in self.threads.drain(..) {
            let _ = handle.join();
        }
        self.shared.expire_handshakes(std::time::Instant::now());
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
    fn poller(&self, qid: u16) -> RawFd {
        if qid == 0 {
            self.control.as_raw_fd()
        } else {
            self.io.as_raw_fd()
        }
    }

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
        // Admin commands never own R2T transfers or deferred data requests.
        // Allocate the I/O slots outside the shared registration lock.
        let depth = if queue.qid == 0 {
            0
        } else {
            usize::from(queue.depth)
        };
        let runtime = Runtime {
            sqhd: queue.sqhd,
            admin: control::Frames::default(),
            pendings: (0..depth).map(|_| None).collect(),
            pending_perf: (0..depth).map(|_| None).collect(),
        };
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
        if let Err(err) = watch(
            self.poller(queue.qid),
            libc::EPOLL_CTL_ADD,
            raw,
            token,
            libc::EPOLLIN | libc::EPOLLONESHOT,
        ) {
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
            runtime: Mutex::new(runtime),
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
        release_queue(target, Some(self), &queue);
    }
}

fn release_queue(target: &Target, pool: Option<&PoolShared>, queue: &AttachedQueue) {
    if queue.qid == 0 {
        target.detach_admin(&queue.controller);
        // After detach, register rejects new I/O queues. Every published
        // queue holds its QID until drop, so an empty set rules out peers.
        if !queue.controller.has_io_queues() {
            return;
        }
        if let Some(pool) = pool {
            for conn in pool.io_queues(&queue.controller) {
                conn.initiate_close();
            }
        }
    } else {
        queue.controller.release_io_qid(queue.qid);
    }
}

fn worker(worker_id: usize, shared: Arc<PoolShared>, control: bool) {
    let epfd = if control {
        shared.control.as_raw_fd()
    } else {
        shared.io.as_raw_fd()
    };
    let _perf_worker =
        (!control).then(|| crate::perf::register_worker(format!("nvme-w{worker_id}")));
    let mut event = libc::epoll_event { events: 0, u64: 0 };
    loop {
        // SAFETY: shared owns epfd and event is valid for one result.
        let n = unsafe { libc::epoll_wait(epfd, &mut event, 1, -1) };
        if n < 0 {
            if io::Error::last_os_error().kind() == io::ErrorKind::Interrupted {
                continue;
            }
            break;
        }
        if n == 0 {
            continue;
        }
        // Shutdown is the only writer. Leave the level-triggered fd readable
        // so both epolls wake all their waiters, including late starters.
        if event.u64 == WAKE_ID || shared.stop.load(Ordering::Acquire) {
            break;
        }
        if event.u64 == KATO_ID {
            let mut value = [0u8; 8];
            // SAFETY: `shared.kato_fd` is open and `value` is an 8-byte buffer.
            let n = unsafe {
                libc::read(
                    shared.kato_fd.as_raw_fd(),
                    value.as_mut_ptr().cast(),
                    value.len(),
                )
            };
            if n != value.len() as isize {
                continue;
            }
            shared.expire_handshakes(std::time::Instant::now());
            expire_keep_alive(&shared, mono_ms());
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
        if token >> 32 == 0 {
            shared.advance_handshake(token);
            continue;
        }
        let Some(conn) = lookup_conn(&shared.table, token) else {
            continue;
        };
        if !conn.try_acquire() {
            continue;
        }
        if control {
            if let Err(err) = control::dispatch_admin(&shared, &conn) {
                if err.kind() != io::ErrorKind::UnexpectedEof {
                    let ctrl = &conn.queue.controller;
                    observe::debug(format_args!(
                        "nvme controller {} admin queue closed: {err} (nqn={})",
                        ctrl.cntlid, ctrl.nqn
                    ));
                }
                conn.initiate_close();
            }
        } else {
            dispatch(&shared, &conn, false);
        }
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
    let batch = shared.conn_batch;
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
        || (!conn.closing.load(Ordering::Acquire) && !rearm(shared.io.as_raw_fd(), conn))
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
    debug_assert_ne!(conn.queue.qid, 0);
    if shared.stop.load(Ordering::Acquire) || !conn.queue.controller.alive.load(Ordering::Acquire) {
        return IoFlow::Dead;
    }
    let fd = conn.fd.as_raw_fd();
    let mut perf_req = crate::perf::begin_request(crate::perf::OpKind::Other);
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
        || !conn.queue.controller.alive.load(Ordering::Acquire)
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
            if sqe[0] == 0x7f {
                perf_req.cancel();
            } else {
                perf_req.set_op(crate::perf::op_from_nvme(sqe[0]));
            }
            exec::io_capsule(&conn.queue.controller, &sqe, data, &mut runtime.pendings)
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
    watch(
        epfd,
        libc::EPOLL_CTL_MOD,
        conn.fd.as_raw_fd(),
        conn.token,
        libc::EPOLLIN | libc::EPOLLONESHOT,
    )
    .is_ok()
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
            // SAFETY: pool and self keep both descriptors open.
            unsafe {
                libc::epoll_ctl(
                    pool.poller(self.queue.qid),
                    libc::EPOLL_CTL_DEL,
                    fd,
                    std::ptr::null_mut(),
                );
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
        release_queue(&self.target, pool.as_deref(), &self.queue);
    }
}

impl PoolShared {
    fn io_queues(&self, controller: &Arc<Controller>) -> Vec<Arc<Conn>> {
        // A controller ID may already have been reused after detach_admin.
        // Snapshot only queues owned by this particular controller instance.
        #[cfg(test)]
        self.io_queue_scans.fetch_add(1, Ordering::Relaxed);
        read_table(&self.table)
            .slots
            .iter()
            .filter_map(|s| s.entry.as_ref())
            .filter(|conn| conn.queue.qid != 0 && Arc::ptr_eq(&conn.queue.controller, controller))
            .cloned()
            .collect()
    }
}

fn expire_keep_alive(shared: &PoolShared, now_ms: u64) {
    let mut expired = Vec::new();
    let mut peers = HashMap::new();
    {
        let table = read_table(&shared.table);
        let conns = || table.slots.iter().filter_map(|s| s.entry.as_ref());
        for conn in conns() {
            let ctrl = &conn.queue.controller;
            if conn.queue.qid == 0 {
                if !ctrl.kato_expired(now_ms) {
                    continue;
                }
                if ctrl.within_queued_command_window(now_ms) {
                    peers.insert(Arc::as_ptr(ctrl), Vec::new());
                }
            } else if ctrl.alive.load(Ordering::Acquire) {
                continue;
            }
            // Also sweep orphan I/O queues so they cannot pin volume locks.
            expired.push(Arc::clone(conn));
        }
        // Only pay for a second pass when grace is possible. The Admin
        // snapshots keep controller identities alive even if cntlid is reused.
        if !peers.is_empty() {
            for conn in conns().filter(|c| c.queue.qid != 0) {
                if let Some(group) = peers.get_mut(&Arc::as_ptr(&conn.queue.controller)) {
                    group.push(Arc::clone(conn));
                }
            }
        }
    }
    for conn in expired {
        if conn.queue.qid == 0 {
            let ctrl = &conn.queue.controller;
            // During detach the host can stop keep-alives while waiting for
            // a namespace probe read. The control poller can now run ahead
            // of the I/O poller that would normally account for that request.
            if peers
                .remove(&Arc::as_ptr(ctrl))
                .into_iter()
                .flatten()
                .any(|peer| wire::queued_capsule(peer.fd.as_raw_fd(), peer.target.max_transfer()))
            {
                observe::debug(format_args!(
                    "nvme controller {} pending command at keep-alive check ({} ms)",
                    ctrl.cntlid,
                    ctrl.kato()
                ));
                continue;
            }
            if !ctrl.kato_expired(now_ms) {
                continue;
            }
            observe::warn(format_args!(
                "nvme controller {} keep-alive timeout ({} ms) export {}",
                ctrl.cntlid,
                ctrl.kato(),
                ctrl.export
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

fn arm_keep_alive(fd: RawFd) -> io::Result<()> {
    let second = libc::timespec {
        tv_sec: 1,
        tv_nsec: 0,
    };
    let spec = libc::itimerspec {
        it_interval: second,
        it_value: second,
    };
    // SAFETY: `fd` is a valid timerfd and `&spec` points to a valid `itimerspec`.
    if unsafe { libc::timerfd_settime(fd, 0, &spec, std::ptr::null_mut()) } < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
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
    fn queued_capsule_defers_expiry_once_but_cannot_pin_controller() {
        let dir = temp_dir("queued-kato");
        local::create(&dir, "disk", 1024 * 1024, 0, 4096).unwrap();
        let target = Target::new(
            Arc::new(LocalBackend::open(&dir, false).unwrap()),
            false,
            2,
            wire::MAX_TRANSFER,
            "127.0.0.1:0".parse().unwrap(),
        );
        let mut pool = WorkerPool::start(1, 1).unwrap();
        let hub = pool.hub();
        let nqn = nqn_for_export("disk").unwrap();
        let register = |qid, id| {
            let (sqe, data) = connect_sqe_and_data(&nqn, qid, id);
            let queue = target.connect(&sqe, &data).queue.unwrap();
            let ctrl = Arc::clone(&queue.controller);
            let (srv, client) = socket_pair();
            hub.register(srv, Arc::clone(&target), queue).unwrap();
            (client, ctrl)
        };
        let (_admin, ctrl) = register(0, 0xffff);
        let (slow, _) = register(1, ctrl.cntlid);
        let (queued, _) = register(2, ctrl.cntlid);
        // One partial PDU prevents the sole I/O worker from reading queue 2.
        wire::send_all(slow.as_raw_fd(), &[wire::CAPSULE_CMD]).unwrap();
        let peers = hub.io_queues(&ctrl);
        let first = peers.iter().find(|c| c.queue.qid == 1).unwrap();
        for _ in 0..100 {
            if first.refs.load(Ordering::Acquire) > 1 {
                break;
            }
            std::thread::sleep(Duration::from_millis(10));
        }
        assert!(first.refs.load(Ordering::Acquire) > 1);
        drop(peers);
        wire::send_capsule_cmd(queued.as_raw_fd(), &[0; 64], &[]).unwrap();

        // A simultaneous expiry must not inherit another controller's
        // queued command, even when the two targets allocated the same ID.
        let second = Target::new(
            Arc::new(LocalBackend::open(&dir, false).unwrap()),
            false,
            1,
            wire::MAX_TRANSFER,
            "127.0.0.1:0".parse().unwrap(),
        );
        let (sqe, data) =
            connect_sqe_and_data(crate::frontend::nvme::controller::DISCOVERY_NQN, 0, 0xffff);
        let queue = second.connect(&sqe, &data).queue.unwrap();
        let idle = Arc::clone(&queue.controller);
        assert_eq!(idle.cntlid, ctrl.cntlid);
        let (srv, _client) = socket_pair();
        hub.register(srv, second, queue).unwrap();

        // Drive both sweeps with synthetic timestamps. The real timer is
        // nowhere near expiry and cannot race either assertion.
        ctrl.set_kato(0);
        assert!(!ctrl.within_queued_command_window(0));
        ctrl.set_kato(60_000);
        idle.set_kato(60_000);
        let now = mono_ms();
        assert!(ctrl.kato_expired(now + 90_000));
        expire_keep_alive(&hub, now + 90_000);
        assert!(ctrl.alive.load(Ordering::Acquire));
        assert!(!idle.alive.load(Ordering::Acquire));
        expire_keep_alive(&hub, now + 120_001);
        assert!(!ctrl.alive.load(Ordering::Acquire));
        pool.shutdown();
        drop(ctrl);
        local::delete(&dir, "disk").unwrap();
        fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn handshake_timeout_returns_capacity_and_closes_socket() {
        use std::io::Read;
        use std::net::{TcpListener, TcpStream};
        use std::time::Instant;
        let dir = temp_dir("hs-timeout");
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let target = Target::new(
            Arc::new(LocalBackend::open(&dir, false).unwrap()),
            false,
            1,
            wire::MAX_TRANSFER,
            addr,
        );
        // No poller can temporarily take the handshake during forced expiry.
        let mut pool = WorkerPool::new(1).unwrap();
        let hub = pool.hub();
        let connect = || {
            let client = TcpStream::connect(addr).unwrap();
            client
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            (client, listener.accept().unwrap().0)
        };
        // A failed epoll registration is not a queue rejection and must not
        // consume the single available admission slot.
        let (_client, server) = connect();
        watch(
            hub.control.as_raw_fd(),
            libc::EPOLL_CTL_ADD,
            server.as_raw_fd(),
            0,
            libc::EPOLLIN,
        )
        .unwrap();
        assert!(matches!(
            hub.accept(server, target.clone(), 1),
            Err(HandshakeError::Setup(err)) if err.raw_os_error() == Some(libc::EEXIST)
        ));
        let (mut first, server) = connect();
        hub.accept(server, target.clone(), 1).unwrap();
        let (_client, server) = connect();
        hub.expire_handshakes(Instant::now());
        assert!(matches!(
            hub.accept(server, target.clone(), 1),
            Err(HandshakeError::QueueFull)
        ));
        hub.expire_handshakes(Instant::now() + Duration::from_secs(31));
        assert_eq!(first.read(&mut [0]).unwrap(), 0);
        let (mut last, server) = connect();
        hub.accept(server, target, 1).unwrap();
        pool.shutdown();
        assert_eq!(last.read(&mut [0]).unwrap(), 0);
        fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn backpressured_connect_owns_qid_until_rollback_or_handoff() {
        use std::io::{Read, Write};
        use std::net::TcpStream;
        use std::os::unix::net::UnixStream;
        use std::time::Instant;

        let dir = temp_dir("hs-reply");
        local::create(&dir, "disk", 1024 * 1024, 0, 4096).unwrap();
        let target = Target::new(
            Arc::new(LocalBackend::open(&dir, false).unwrap()),
            false,
            1,
            wire::MAX_TRANSFER,
            "127.0.0.1:0".parse().unwrap(),
        );
        let mut pool = WorkerPool::new(1).unwrap();
        let hub = pool.hub();
        let nqn = nqn_for_export("disk").unwrap();
        let (sqe, data) = connect_sqe_and_data(&nqn, 0, 0xffff);
        let admin = target.connect(&sqe, &data).queue.unwrap();
        let ctrl = &admin.controller;
        let (sqe, data) = connect_sqe_and_data(&nqn, 1, ctrl.cntlid);

        let stall = |token| {
            // A socketpair, unlike loopback TCP, cannot drain the sender
            // until the test explicitly reads from the other endpoint.
            let (server, client) = socket_pair();
            let mut writer = UnixStream::from(server.try_clone().unwrap());
            let client = UnixStream::from(client);
            client
                .set_read_timeout(Some(Duration::from_secs(2)))
                .unwrap();
            hub.accept(TcpStream::from(server), target.clone(), 1)
                .unwrap();
            wire::send_icreq(client.as_raw_fd(), 0).unwrap();
            hub.advance_handshake(token);
            assert!(matches!(
                wire::read_pdu(client.as_raw_fd()).unwrap(),
                wire::Pdu::IcResp { .. }
            ));
            let mut filled = 0;
            loop {
                match writer.write(&[0; 4096]) {
                    Ok(n) if n > 0 => filled += n,
                    Err(e) if e.kind() == ErrorKind::WouldBlock => break,
                    other => panic!("filling socket: {other:?}"),
                }
            }
            wire::send_capsule_cmd(client.as_raw_fd(), &sqe, &data).unwrap();
            hub.advance_handshake(token);
            assert!(hub.io_queues(ctrl).is_empty());
            assert!(target.connect(&sqe, &data).queue.is_none(), "qid not held");
            (client, filled)
        };
        let (first, _) = stall(0);
        hub.expire_handshakes(Instant::now() + Duration::from_secs(31));
        drop(first);

        let (mut client, filled) = stall(1);
        client.read_exact(&mut vec![0; filled]).unwrap();
        hub.advance_handshake(1);
        assert!(matches!(wire::read_pdu(client.as_raw_fd()).unwrap(),
            wire::Pdu::CapsuleResp { cqe } if cqe == wire::cqe(ctrl.cntlid.into(), 0, 1, 1, 1, 0)));
        let peers = hub.io_queues(ctrl);
        assert_eq!(peers.len(), 1);
        assert_eq!(peers[0].queue.sqhd, 1);
        peers[0].initiate_close();
        drop(peers);

        let (_last, _) = stall(2);
        pool.shutdown();
        let retry = target
            .connect(&sqe, &data)
            .queue
            .expect("qid leaked at shutdown");
        hub.release_unregistered(&target, retry);
        hub.release_unregistered(&target, admin);
        local::delete(&dir, "disk").unwrap();
        fs::remove_dir_all(dir).unwrap();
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
        // A fresh allocator models cntlid reuse without cycling through 65k IDs.
        let second = Target::new(
            Arc::new(LocalBackend::open(&dir, false).unwrap()),
            false,
            4,
            wire::MAX_TRANSFER,
            "127.0.0.1:0".parse().unwrap(),
        );
        let (admin2_sqe, admin2_data) = connect_sqe_and_data(&nqn2, 0, 0xffff);
        let admin2_res = second.connect(&admin2_sqe, &admin2_data);
        assert_eq!(admin2_res.status, 0);
        assert_eq!(admin2_res.dw0, u32::from(cntlid));
        // A pending Connect forces the peer scan despite no published I/O
        // queue on disk2. The scan must not close disk1's matching cntlid.
        let (sqe, data) = connect_sqe_and_data(&nqn2, 1, cntlid);
        let pending = second.connect(&sqe, &data).queue.unwrap();
        let null_fd2: OwnedFd = File::open("/dev/null").unwrap().into();
        let err2 = hub
            .register(null_fd2, Arc::clone(&second), admin2_res.queue.unwrap())
            .unwrap_err();
        assert_eq!(err2.raw_os_error(), Some(libc::EPERM));
        let (srv, _client) = socket_pair();
        assert_eq!(
            hub.register(srv, second, pending).unwrap_err().kind(),
            ErrorKind::BrokenPipe
        );
        local::delete(&dir, "disk2").expect("disk2 lock must be released on admin register error");
        assert_ne!(
            target.connect(&io_sqe, &io_data).status,
            0,
            "disk1 must still own qid=1"
        );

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

        expire_keep_alive(&hub, mono_ms());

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
    fn admin_detach_scans_only_when_io_queues_remain() {
        let dir = temp_dir("detach-scan");
        let target = Target::new(
            Arc::new(LocalBackend::open(&dir, false).unwrap()),
            false,
            1,
            wire::MAX_TRANSFER,
            "127.0.0.1:0".parse().unwrap(),
        );
        let mut pool = WorkerPool::new(1).unwrap();
        let hub = pool.hub();
        for io_first in [true, false] {
            local::create(&dir, "disk", 1024 * 1024, 0, 4096).unwrap();
            let nqn = nqn_for_export("disk").unwrap();
            let (sqe, data) = connect_sqe_and_data(&nqn, 0, 0xffff);
            let admin = target.connect(&sqe, &data).queue.unwrap();
            let (sqe, data) = connect_sqe_and_data(&nqn, 1, admin.controller.cntlid);
            let io = target.connect(&sqe, &data).queue.unwrap();
            let (srv, _client) = socket_pair();
            hub.register(srv, Arc::clone(&target), io).unwrap();
            if io_first {
                let conn = read_table(&hub.table).slots[0].entry.clone().unwrap();
                conn.initiate_close();
            }
            // Drive the same release path as Admin EOF, without racing a worker.
            hub.release_unregistered(&target, admin);
            assert_eq!(
                hub.io_queue_scans.swap(0, Ordering::Relaxed),
                usize::from(!io_first)
            );
            assert!(read_table(&hub.table)
                .slots
                .iter()
                .all(|s| s.entry.is_none()));
            local::delete(&dir, "disk").expect("detach left the volume locked");
        }
        pool.shutdown();
        fs::remove_dir_all(dir).unwrap();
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
}
