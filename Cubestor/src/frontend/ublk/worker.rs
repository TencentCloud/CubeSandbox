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

//! Sharded inline ublk worker pool.
//!
//! Each worker thread owns one `io_uring` (standard 64-byte SQEs via
//! `UringCmd16`), one reusable thread-local I/O buffer (`UBLK_F_USER_COPY`),
//! and one lock-free local timer heap for deferred rate-limit retries.
//!
//! A single worker multiplexes queues from many ublk devices (supporting 3,000+
//! devices per host without thread explosion) while executing every request
//! inline on the worker thread with zero cross-thread handoff on the hot path.

use std::cmp::Reverse;
use std::collections::{BinaryHeap, HashMap, VecDeque};
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::ptr::{self, NonNull};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::mpsc::{self, SyncSender};
use std::sync::{Arc, Condvar, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use io_uring::{opcode, squeue, types, IoUring};

use super::uapi::{
    cmd_buf_mmap_offset, cmd_buf_size, io_cmd_bytes, user_copy_offset, UblkIoCmd, UblkIoDesc,
    UBLK_IO_F_FUA, UBLK_IO_F_NOUNMAP, UBLK_IO_OP_FLUSH, UBLK_IO_OP_READ, UBLK_IO_OP_WRITE,
    UBLK_IO_OP_WRITE_ZEROES, UBLK_U_IO_COMMIT_AND_FETCH_REQ, UBLK_U_IO_FETCH_REQ,
};
use crate::core::{IoFlags, ReadCache, Session};
use crate::io_util::{lock_unpoison, AlignedBuf, DIRECT_IO_ALIGN};
use crate::observe;
use crate::ratelimit::{DeferGuard, ForceChargeGuard};

const WAKE_TOKEN: u64 = u64::MAX;
const TIMER_TOKEN: u64 = u64::MAX - 1;
const CANCEL_TOKEN: u64 = u64::MAX - 2;
const RING_SQ_ENTRIES: u32 = 512;
const RING_CQ_ENTRIES: u32 = 16384;
/// Flush queued `COMMIT_AND_FETCH_REQ` SQEs to the kernel once this many are
/// buffered so earlier fast completions do not wait behind slower I/Os later
/// in the same CQE batch.
const COMMIT_SUBMIT_BATCH: usize = 8;
const DEFAULT_BUF_CAP: usize = 512 * 1024;

#[inline]
fn encode_io_token(generation: u16, slot_id: u32, tag: u16) -> u64 {
    ((u64::from(generation)) << 48) | ((u64::from(slot_id)) << 16) | u64::from(tag)
}

#[inline]
fn decode_io_token(token: u64) -> (u16, usize, u16) {
    let generation = (token >> 48) as u16;
    let slot_id = ((token >> 16) & 0xffff_ffff) as usize;
    let tag = (token & 0xffff) as u16;
    (generation, slot_id, tag)
}

#[inline]
fn next_generation(prev: u16) -> u16 {
    let next = prev.wrapping_add(1);
    if next == 0 || next >= 0x7fff {
        1
    } else {
        next
    }
}

/// Owned `mmap` region for one queue's `ublksrv_io_desc` ring.
pub struct MmapRegion {
    ptr: NonNull<UblkIoDesc>,
    len: usize,
    depth: u16,
}

// SAFETY: Each `MmapRegion` maps one distinct `(dev_id, q_id)` descriptor array
// and is transferred exclusively to the single worker thread serving that queue.
unsafe impl Send for MmapRegion {}

impl MmapRegion {
    pub fn map_queue(char_fd: RawFd, q_id: u16, queue_depth: u16) -> io::Result<Self> {
        let len = cmd_buf_size(queue_depth);
        let offset = cmd_buf_mmap_offset(q_id);
        // SAFETY: `char_fd` is a valid open `/dev/ublkcN` fd; kernel validates offset and length.
        let addr = unsafe {
            libc::mmap(
                ptr::null_mut(),
                len,
                libc::PROT_READ,
                libc::MAP_SHARED | libc::MAP_POPULATE,
                char_fd,
                offset,
            )
        };
        if addr == libc::MAP_FAILED {
            return Err(io::Error::last_os_error());
        }
        let ptr = NonNull::new(addr.cast::<UblkIoDesc>())
            .ok_or_else(|| io::Error::other("mmap returned null"))?;
        Ok(Self {
            ptr,
            len,
            depth: queue_depth,
        })
    }

    #[inline]
    fn read_desc(&self, tag: u16) -> Option<UblkIoDesc> {
        if tag >= self.depth {
            return None;
        }
        // SAFETY: `tag < self.depth` lies within the `mmap`'d `ublksrv_io_desc` array.
        // Volatile read ensures we observe the descriptor freshly written by the kernel.
        Some(unsafe { ptr::read_volatile(self.ptr.as_ptr().add(usize::from(tag))) })
    }
}

impl Drop for MmapRegion {
    fn drop(&mut self) {
        // SAFETY: `self.ptr` and `self.len` came from a successful `libc::mmap` in `map_queue`.
        unsafe {
            libc::munmap(self.ptr.as_ptr().cast(), self.len);
        }
    }
}

/// Separate completion latch so workers can drop `MmapRegion` (`munmap`) and
/// their `Arc<UblkDeviceRuntime>` reference BEFORE waking `wait_queues_drained`.
struct QueueDrainSignal {
    active_queues: AtomicUsize,
    done_mu: Mutex<()>,
    done_cv: Condvar,
}

impl QueueDrainSignal {
    fn new(nr_queues: usize) -> Self {
        Self {
            active_queues: AtomicUsize::new(nr_queues),
            done_mu: Mutex::new(()),
            done_cv: Condvar::new(),
        }
    }

    fn queue_exited(&self) {
        if self.active_queues.fetch_sub(1, Ordering::AcqRel) == 1 {
            let _g = lock_unpoison(&self.done_mu);
            self.done_cv.notify_all();
        }
    }

    fn wait(&self, timeout: Duration) -> bool {
        let deadline = Instant::now() + timeout;
        let mut guard = lock_unpoison(&self.done_mu);
        while self.active_queues.load(Ordering::Acquire) > 0 {
            let Some(rem) = deadline.checked_duration_since(Instant::now()) else {
                return false;
            };
            let (g, _) = self
                .done_cv
                .wait_timeout(guard, rem)
                .unwrap_or_else(|e| e.into_inner());
            guard = g;
        }
        true
    }
}

/// Shared runtime state for one live ublk device across all of its queues.
///
/// Dropping the last `Arc<UblkDeviceRuntime>` closes `/dev/ublkcN` and releases
/// the device's reference to the backend `Session`. This is not a flush.
pub struct UblkDeviceRuntime {
    pub dev_id: u32,
    pub char_fd: OwnedFd,
    pub session: Arc<dyn Session>,
    pub readonly: bool,
    pub max_io_bytes: u32,
    pub stopping: AtomicBool,
    drain: Arc<QueueDrainSignal>,
}

impl UblkDeviceRuntime {
    pub fn new(
        dev_id: u32,
        char_fd: OwnedFd,
        session: Arc<dyn Session>,
        readonly: bool,
        max_io_bytes: u32,
        nr_queues: usize,
    ) -> Self {
        Self {
            dev_id,
            char_fd,
            session,
            readonly,
            max_io_bytes,
            stopping: AtomicBool::new(false),
            drain: Arc::new(QueueDrainSignal::new(nr_queues)),
        }
    }

    pub fn mark_stopping(&self) {
        self.stopping.store(true, Ordering::Release);
    }

    fn drain_signal(&self) -> Arc<QueueDrainSignal> {
        Arc::clone(&self.drain)
    }

    /// Block until every worker serving this device has unmapped its descriptor
    /// ring, dropped its `Arc<UblkDeviceRuntime>` reference, and retired its slot.
    pub fn wait_queues_drained(&self, timeout: Duration) -> bool {
        self.drain.wait(timeout)
    }
}

enum WorkerCmd {
    RegisterQueue {
        dev: Arc<UblkDeviceRuntime>,
        q_id: u16,
        queue_depth: u16,
        desc_map: MmapRegion,
        reply: SyncSender<io::Result<()>>,
    },
    /// Immediately flush any rate-limit-deferred tags for `dev_id` so kernel
    /// `STOP_DEV` is never blocked waiting on a timer.
    DrainDevice { dev_id: u32 },
    /// Rollback hook when `START_DEV` failed before kernel started cancelling tags.
    ForceDropDevice { dev_id: u32, reply: SyncSender<()> },
}

struct WorkerHandle {
    queue_count: AtomicUsize,
    eventfd: OwnedFd,
    mailbox: Mutex<VecDeque<WorkerCmd>>,
    stop: AtomicBool,
    thread: Mutex<Option<JoinHandle<()>>>,
}

impl WorkerHandle {
    fn wake(&self) {
        let val: u64 = 1;
        // SAFETY: `eventfd` is a valid non-blocking eventfd and `&val` is an 8-byte `u64`.
        unsafe {
            libc::write(
                self.eventfd.as_raw_fd(),
                (&val as *const u64).cast(),
                std::mem::size_of::<u64>(),
            );
        }
    }

    fn send(&self, cmd: WorkerCmd) {
        {
            let mut q = lock_unpoison(&self.mailbox);
            if self.stop.load(Ordering::Acquire) {
                return;
            }
            q.push_back(cmd);
        }
        self.wake();
    }
}

pub struct WorkerPool {
    workers: Vec<Arc<WorkerHandle>>,
    next_rr: AtomicUsize,
}

impl WorkerPool {
    pub fn start(threads: usize) -> io::Result<Self> {
        let n = threads.max(1);
        let mut workers = Vec::with_capacity(n);
        for i in 0..n {
            // SAFETY: `eventfd` takes only integer init value and flags.
            let raw = unsafe { libc::eventfd(0, libc::EFD_CLOEXEC | libc::EFD_NONBLOCK) };
            if raw < 0 {
                let err = io::Error::last_os_error();
                shutdown_handles(&workers);
                return Err(err);
            }
            // SAFETY: `raw >= 0` is a freshly created eventfd owned exclusively here.
            let eventfd = unsafe { OwnedFd::from_raw_fd(raw) };
            let handle = Arc::new(WorkerHandle {
                queue_count: AtomicUsize::new(0),
                eventfd,
                mailbox: Mutex::new(VecDeque::new()),
                stop: AtomicBool::new(false),
                thread: Mutex::new(None),
            });
            let (ready_tx, ready_rx) = mpsc::sync_channel::<io::Result<()>>(1);
            let h_clone = Arc::clone(&handle);
            let join = match thread::Builder::new()
                .name(format!("cubestord-ublk-{i}"))
                .spawn(move || worker_main(i, h_clone, ready_tx))
            {
                Ok(j) => j,
                Err(err) => {
                    shutdown_handles(&workers);
                    return Err(err);
                }
            };
            match ready_rx.recv() {
                Ok(Ok(())) => {
                    *lock_unpoison(&handle.thread) = Some(join);
                    workers.push(handle);
                }
                Ok(Err(err)) => {
                    let _ = join.join();
                    shutdown_handles(&workers);
                    return Err(err);
                }
                Err(_) => {
                    let _ = join.join();
                    shutdown_handles(&workers);
                    return Err(io::Error::other("ublk worker exited during init"));
                }
            }
        }
        Ok(Self {
            workers,
            next_rr: AtomicUsize::new(0),
        })
    }

    pub fn worker_count(&self) -> usize {
        self.workers.len()
    }

    /// Pick `count` workers with the fewest hosted queues (tie-broken via
    /// round-robin). Always returns exactly `count.max(1)` worker indices,
    /// wrapping across the least-loaded workers when `count > worker_count`
    /// (for example during `USER_RECOVERY` after restarting with fewer threads).
    pub fn pick_workers(&self, count: usize) -> Vec<usize> {
        let loads: Vec<usize> = self
            .workers
            .iter()
            .map(|w| w.queue_count.load(Ordering::Relaxed))
            .collect();
        let want = count.max(1);
        let start = self.next_rr.fetch_add(want, Ordering::Relaxed);
        select_least_loaded_workers(&loads, start, want)
    }

    /// Register one queue on worker `worker_idx` and wait until its initial
    /// `queue_depth` `FETCH_REQ` commands have been submitted into the kernel.
    pub fn register_queue(
        &self,
        worker_idx: usize,
        dev: Arc<UblkDeviceRuntime>,
        q_id: u16,
        queue_depth: u16,
        desc_map: MmapRegion,
    ) -> io::Result<()> {
        let (tx, rx) = mpsc::sync_channel(1);
        self.workers[worker_idx].send(WorkerCmd::RegisterQueue {
            dev,
            q_id,
            queue_depth,
            desc_map,
            reply: tx,
        });
        rx.recv()
            .map_err(|_| io::Error::other("ublk worker stopped during queue registration"))?
    }

    /// Wake all workers hosting `dev_id` so rate-limited tags finish immediately
    /// before `UBLK_U_CMD_STOP_DEV` runs.
    pub fn drain_device(&self, worker_indices: &[usize], dev_id: u32) {
        for idx in unique_worker_indices(worker_indices) {
            if let Some(worker) = self.workers.get(idx) {
                worker.send(WorkerCmd::DrainDevice { dev_id });
            }
        }
    }

    /// Best-effort rollback cleanup if `START_DEV` / `END_USER_RECOVERY` failed
    /// after `RegisterQueue`. Cancels in-flight `FETCH_REQ`s on `/dev/ublkcN`
    /// before dropping slots so kernel `DEL_DEV` never blocks on leaked fds.
    pub fn force_drop_device(&self, worker_indices: &[usize], dev_id: u32) {
        for idx in unique_worker_indices(worker_indices) {
            if let Some(worker) = self.workers.get(idx) {
                let (tx, rx) = mpsc::sync_channel(1);
                worker.send(WorkerCmd::ForceDropDevice { dev_id, reply: tx });
                let _ = rx.recv_timeout(Duration::from_secs(2));
            }
        }
    }

    /// Stop all worker threads for graceful daemon restart.
    ///
    /// Workers exit cleanly without issuing `STOP_DEV`, letting the kernel
    /// transition devices created with `UBLK_F_USER_RECOVERY` into `QUIESCED`.
    pub fn shutdown(&self) {
        shutdown_handles(&self.workers);
    }
}

pub(super) fn select_least_loaded_workers(
    loads: &[usize],
    start: usize,
    count: usize,
) -> Vec<usize> {
    let total = loads.len();
    assert!(total > 0, "worker pool must have at least one worker");
    let want = count.max(1);
    let start = start % total;
    let mut candidates: Vec<(usize, usize)> = (0..total)
        .map(|offset| {
            let idx = (start + offset) % total;
            (loads[idx], idx)
        })
        .collect();
    candidates.sort_by_key(|&(load, _)| load);
    (0..want).map(|i| candidates[i % total].1).collect()
}

fn unique_worker_indices(worker_indices: &[usize]) -> Vec<usize> {
    let mut out = Vec::with_capacity(worker_indices.len());
    for &idx in worker_indices {
        if !out.contains(&idx) {
            out.push(idx);
        }
    }
    out
}

fn shutdown_handles(workers: &[Arc<WorkerHandle>]) {
    for w in workers {
        w.stop.store(true, Ordering::Release);
        w.wake();
    }
    for w in workers {
        if let Some(join) = lock_unpoison(&w.thread).take() {
            let _ = join.join();
        }
    }
}

struct QueueSlot {
    generation: u16,
    dev: Arc<UblkDeviceRuntime>,
    q_id: u16,
    desc_map: MmapRegion,
    in_flight: usize,
}

struct SlotTable {
    slots: Vec<Option<QueueSlot>>,
    generations: Vec<u16>,
    free_ids: Vec<usize>,
}

impl SlotTable {
    fn new() -> Self {
        Self {
            slots: Vec::with_capacity(64),
            generations: Vec::with_capacity(64),
            free_ids: Vec::with_capacity(64),
        }
    }

    fn insert(
        &mut self,
        dev: Arc<UblkDeviceRuntime>,
        q_id: u16,
        desc_map: MmapRegion,
        depth: u16,
    ) -> (usize, u16) {
        if let Some(id) = self.free_ids.pop() {
            let gen = next_generation(self.generations[id]);
            self.generations[id] = gen;
            self.slots[id] = Some(QueueSlot {
                generation: gen,
                dev,
                q_id,
                desc_map,
                in_flight: usize::from(depth),
            });
            (id, gen)
        } else {
            let id = self.slots.len();
            let gen = 1;
            self.generations.push(gen);
            self.slots.push(Some(QueueSlot {
                generation: gen,
                dev,
                q_id,
                desc_map,
                in_flight: usize::from(depth),
            }));
            (id, gen)
        }
    }

    fn remove(&mut self, slot_id: usize) -> Option<QueueSlot> {
        let removed = self.slots.get_mut(slot_id)?.take()?;
        self.free_ids.push(slot_id);
        Some(removed)
    }
}

struct LocalTimer {
    fd: OwnedFd,
    heap: BinaryHeap<Reverse<(u64, u64)>>,
    armed: u64,
    perf: HashMap<u64, crate::perf::DeferredPerf>,
}

impl LocalTimer {
    fn new() -> io::Result<Self> {
        // SAFETY: `timerfd_create` takes only integer clock/flag arguments.
        let raw = unsafe {
            libc::timerfd_create(
                libc::CLOCK_MONOTONIC,
                libc::TFD_CLOEXEC | libc::TFD_NONBLOCK,
            )
        };
        if raw < 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(Self {
            // SAFETY: `raw >= 0` is a freshly created timerfd owned exclusively here.
            fd: unsafe { OwnedFd::from_raw_fd(raw) },
            heap: BinaryHeap::new(),
            armed: 0,
            perf: HashMap::new(),
        })
    }

    fn schedule(&mut self, token: u64, wait: Duration, perf: Option<crate::perf::DeferredPerf>) {
        if let Some(p) = perf {
            self.perf.insert(token, p);
        }
        let deadline = mono_ns().saturating_add(wait.as_nanos() as u64).max(1);
        self.heap.push(Reverse((deadline, token)));
        if self.armed == 0 || deadline < self.armed {
            arm_timer(self.fd.as_raw_fd(), deadline);
            self.armed = deadline;
        }
    }

    fn take_perf(&mut self, token: u64) -> Option<crate::perf::DeferredPerf> {
        self.perf.remove(&token)
    }

    fn expire(&mut self, out: &mut Vec<u64>) {
        let mut buf = [0u8; 8];
        // SAFETY: `self.fd` is an open timerfd and `buf` is an 8-byte buffer.
        unsafe {
            libc::read(self.fd.as_raw_fd(), buf.as_mut_ptr().cast(), buf.len());
        }
        let now = mono_ns().saturating_add(1_000_000);
        while let Some(Reverse((deadline, _))) = self.heap.peek().copied() {
            if deadline > now {
                break;
            }
            if let Some(Reverse((_, token))) = self.heap.pop() {
                out.push(token);
            }
        }
        self.armed = 0;
        if let Some(Reverse((deadline, _))) = self.heap.peek().copied() {
            arm_timer(self.fd.as_raw_fd(), deadline);
            self.armed = deadline;
        }
    }

    /// Pop all pending tokens belonging to `dev_id` (identified via `slots`).
    fn drain_device(&mut self, slots: &SlotTable, dev_id: u32, out: &mut Vec<u64>) {
        if self.heap.is_empty() {
            return;
        }
        let mut kept = Vec::with_capacity(self.heap.len());
        while let Some(entry @ Reverse((_, token))) = self.heap.pop() {
            let (gen, slot_id, _) = decode_io_token(token);
            let belongs = slots
                .slots
                .get(slot_id)
                .and_then(|s| s.as_ref())
                .is_some_and(|s| s.generation == gen && s.dev.dev_id == dev_id);
            if belongs {
                out.push(token);
            } else {
                kept.push(entry);
            }
        }
        for entry in kept {
            self.heap.push(entry);
        }
        self.armed = 0;
        if let Some(Reverse((deadline, _))) = self.heap.peek().copied() {
            arm_timer(self.fd.as_raw_fd(), deadline);
            self.armed = deadline;
        }
    }
}

fn mono_ns() -> u64 {
    let mut ts = libc::timespec {
        tv_sec: 0,
        tv_nsec: 0,
    };
    // SAFETY: `&mut ts` is a valid `libc::timespec`.
    unsafe {
        libc::clock_gettime(libc::CLOCK_MONOTONIC, &mut ts);
    }
    (ts.tv_sec as u64).saturating_mul(1_000_000_000) + ts.tv_nsec as u64
}

fn arm_timer(fd: RawFd, deadline_ns: u64) {
    let spec = libc::itimerspec {
        it_interval: libc::timespec {
            tv_sec: 0,
            tv_nsec: 0,
        },
        it_value: libc::timespec {
            tv_sec: (deadline_ns / 1_000_000_000) as libc::time_t,
            tv_nsec: (deadline_ns % 1_000_000_000) as libc::c_long,
        },
    };
    // SAFETY: `fd` is a valid timerfd and `&spec` points to a valid `itimerspec`.
    unsafe {
        libc::timerfd_settime(fd, libc::TFD_TIMER_ABSTIME, &spec, ptr::null_mut());
    }
}

fn submit_retry_eintr(ring: &mut IoUring) -> io::Result<usize> {
    loop {
        match ring.submit() {
            Ok(n) => return Ok(n),
            Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
            Err(err) => return Err(err),
        }
    }
}

fn push_sqe(ring: &mut IoUring, sqe: &squeue::Entry) -> io::Result<()> {
    loop {
        // SAFETY: All `UringCmd16`, `PollAdd`, and `AsyncCancel2` SQEs embed
        // their payloads inline and carry no borrowed user-space buffer pointers.
        let pushed = unsafe { ring.submission().push(sqe) };
        if pushed.is_ok() {
            return Ok(());
        }
        submit_retry_eintr(ring)?;
    }
}

/// Cancel all in-flight `io_uring` requests targeting `char_fd` (e.g. pending
/// `UBLK_U_IO_FETCH_REQ`s on rollback) so the kernel releases its `struct file`
/// reference to `/dev/ublkcN` immediately instead of blocking `DEL_DEV`.
fn cancel_fd_requests(ring: &mut IoUring, char_fd: RawFd) {
    let sqe = opcode::AsyncCancel2::new(types::CancelBuilder::fd(types::Fd(char_fd)).all())
        .build()
        .user_data(CANCEL_TOKEN);
    if push_sqe(ring, &sqe).is_ok() {
        let _ = submit_retry_eintr(ring);
    }
}

fn arm_poll(ring: &mut IoUring, fd: RawFd, token: u64) -> io::Result<()> {
    let sqe = opcode::PollAdd::new(types::Fd(fd), libc::POLLIN as u32)
        .build()
        .user_data(token);
    push_sqe(ring, &sqe)
}

fn submit_io_cmd(
    ring: &mut IoUring,
    char_fd: RawFd,
    cmd_op: u32,
    q_id: u16,
    tag: u16,
    result: i32,
    token: u64,
) -> io::Result<()> {
    let cmd = UblkIoCmd {
        q_id,
        tag,
        result,
        addr: 0,
    };
    let sqe = opcode::UringCmd16::new(types::Fd(char_fd), cmd_op)
        .cmd(io_cmd_bytes(&cmd))
        .build()
        .user_data(token);
    push_sqe(ring, &sqe)
}

fn build_worker_ring() -> io::Result<IoUring> {
    let mut builder = IoUring::builder();
    builder
        .setup_cqsize(RING_CQ_ENTRIES)
        .setup_single_issuer()
        .setup_coop_taskrun();
    match builder.build(RING_SQ_ENTRIES) {
        Ok(ring) => Ok(ring),
        Err(err) if err.raw_os_error() == Some(libc::EINVAL) => IoUring::builder()
            .setup_cqsize(RING_CQ_ENTRIES)
            .build(RING_SQ_ENTRIES),
        Err(err) => Err(err),
    }
}

#[inline]
fn flush_ring_if_nonempty(ring: &mut IoUring) {
    if !ring.submission().is_empty() {
        if let Err(err) = submit_retry_eintr(ring) {
            observe::error(format_args!("ublk worker submit: {err}"));
        }
    }
}

/// Keep cold replies in disjoint slices of the worker's existing scratch
/// buffer until their COMMIT_AND_FETCH batch is submitted. Never wait for
/// more requests to fill a batch, or carry work across a blocking ring wait.
struct WorkerBuf {
    data: AlignedBuf,
    used: usize,
    fills: Vec<(std::ops::Range<usize>, Arc<dyn Session>, ReadCache)>,
}

impl WorkerBuf {
    fn new() -> Self {
        Self {
            data: AlignedBuf::new(DEFAULT_BUF_CAP),
            used: 0,
            fills: Vec::with_capacity(COMMIT_SUBMIT_BATCH),
        }
    }

    fn retain_reply(&mut self, len: usize, session: Arc<dyn Session>, fill: ReadCache) {
        let end = self.used + len;
        self.fills.push((self.used..end, session, fill));
        self.used = end.next_multiple_of(DIRECT_IO_ALIGN);
    }

    fn submit(&mut self, ring: &mut IoUring) {
        flush_ring_if_nonempty(ring);
        if !self.fills.is_empty() {
            // A failed or partial submit leaves SQEs for the normal retry.
            // Drop optional fills instead of caching before delivery.
            self.finish_batch(ring.submission().is_empty());
        }
    }

    fn finish_batch(&mut self, submitted: bool) {
        let _defer = DeferGuard::enter();
        for (range, session, fill) in self.fills.drain(..) {
            if submitted {
                let started = crate::perf::enabled().then(Instant::now);
                session.finish_read_cache(fill, &self.data[range]);
                if let Some(started) = started {
                    crate::perf::record_batched_copyup(started.elapsed());
                }
            }
        }
        self.used = 0;
    }
}

fn worker_main(worker_id: usize, handle: Arc<WorkerHandle>, ready_tx: SyncSender<io::Result<()>>) {
    let _perf_worker = crate::perf::register_worker(format!("ublk-w{worker_id}"));
    let mut ring = match build_worker_ring() {
        Ok(ring) => ring,
        Err(err) => {
            let _ = ready_tx.send(Err(err));
            return;
        }
    };
    let mut timer = match LocalTimer::new() {
        Ok(timer) => timer,
        Err(err) => {
            let _ = ready_tx.send(Err(err));
            return;
        }
    };
    if let Err(err) = arm_poll(&mut ring, handle.eventfd.as_raw_fd(), WAKE_TOKEN) {
        let _ = ready_tx.send(Err(err));
        return;
    }
    if let Err(err) = arm_poll(&mut ring, timer.fd.as_raw_fd(), TIMER_TOKEN) {
        let _ = ready_tx.send(Err(err));
        return;
    }
    if let Err(err) = submit_retry_eintr(&mut ring) {
        let _ = ready_tx.send(Err(err));
        return;
    }
    let _ = ready_tx.send(Ok(()));

    let mut slots = SlotTable::new();
    let mut io_buf = WorkerBuf::new();
    let mut cqes: Vec<(u64, i32)> = Vec::with_capacity(256);
    let mut due_tokens: Vec<u64> = Vec::with_capacity(64);

    loop {
        if handle.stop.load(Ordering::Acquire) {
            break;
        }
        match ring.submit_and_wait(1) {
            Ok(_) => {}
            Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
            Err(err) => {
                observe::error(format_args!("ublk worker submit_and_wait: {err}"));
                break;
            }
        }

        cqes.clear();
        {
            let mut cq = ring.completion();
            for cqe in &mut cq {
                cqes.push((cqe.user_data(), cqe.result()));
            }
        }

        let mut wake_triggered = false;
        let mut timer_triggered = false;

        for &(token, res) in &cqes {
            if token == WAKE_TOKEN {
                wake_triggered = true;
                continue;
            }
            if token == TIMER_TOKEN {
                timer_triggered = true;
                continue;
            }
            if token == CANCEL_TOKEN {
                continue;
            }
            handle_io_cqe(
                &handle,
                &mut ring,
                &mut slots,
                &mut timer,
                &mut io_buf,
                token,
                res,
            );
        }

        if !io_buf.fills.is_empty() || timer_triggered {
            io_buf.submit(&mut ring);
        }
        if timer_triggered {
            due_tokens.clear();
            timer.expire(&mut due_tokens);
            for &token in &due_tokens {
                retry_deferred_token(
                    &handle,
                    &mut ring,
                    &mut slots,
                    &mut timer,
                    &mut io_buf,
                    token,
                    true,
                );
            }
            if !io_buf.fills.is_empty() {
                io_buf.submit(&mut ring);
            }
            if !handle.stop.load(Ordering::Acquire) {
                if let Err(err) = arm_poll(&mut ring, timer.fd.as_raw_fd(), TIMER_TOKEN) {
                    observe::error(format_args!("ublk worker arm timer poll: {err}"));
                    break;
                }
            }
        }

        if wake_triggered {
            flush_ring_if_nonempty(&mut ring);
            drain_eventfd(handle.eventfd.as_raw_fd());
            process_mailbox(
                &handle,
                &mut ring,
                &mut slots,
                &mut timer,
                &mut io_buf,
                &mut due_tokens,
            );
            if handle.stop.load(Ordering::Acquire) {
                break;
            }
            if let Err(err) = arm_poll(&mut ring, handle.eventfd.as_raw_fd(), WAKE_TOKEN) {
                observe::error(format_args!("ublk worker arm wake poll: {err}"));
                break;
            }
        }
    }

    // Flush any completed commits buffered in the SQ before shutting down so
    // already-finished I/Os are committed cleanly prior to entering QUIESCED.
    let _ = submit_retry_eintr(&mut ring);

    // Mark stopped and drain any pending mailbox commands under the lock so no
    // concurrent caller can block forever waiting on a reply channel.
    {
        let mut q = lock_unpoison(&handle.mailbox);
        handle.stop.store(true, Ordering::Release);
        q.clear();
    }

    // Graceful shutdown: retire slots (unmapping `desc_map` and dropping the worker's
    // `Arc<UblkDeviceRuntime>` BEFORE signaling `queue_exited`). Closing `ring` and
    // `/dev/ublkcN` triggers kernel `USER_RECOVERY` -> `QUIESCED`.
    for slot in slots.slots.drain(..).flatten() {
        handle.queue_count.fetch_sub(1, Ordering::Relaxed);
        let QueueSlot { desc_map, dev, .. } = slot;
        let drain = dev.drain_signal();
        drop(desc_map);
        drop(dev);
        drain.queue_exited();
    }
    drop(ring);
}

/// Remove `slot_id` from `slots`, unmap its `MmapRegion` and drop the worker's
/// `Arc<UblkDeviceRuntime>` reference first, and only then signal `queue_exited`
/// so `wait_queues_drained` never wakes before worker teardown completes.
fn retire_slot(handle: &WorkerHandle, slots: &mut SlotTable, slot_id: usize) {
    if let Some(removed) = slots.remove(slot_id) {
        handle.queue_count.fetch_sub(1, Ordering::Relaxed);
        let QueueSlot { desc_map, dev, .. } = removed;
        let drain = dev.drain_signal();
        drop(desc_map);
        drop(dev);
        drain.queue_exited();
    }
}

fn drain_eventfd(fd: RawFd) {
    let mut val = 0u64;
    // SAFETY: `fd` is a non-blocking eventfd and `&mut val` is an 8-byte buffer.
    unsafe {
        libc::read(
            fd,
            (&mut val as *mut u64).cast(),
            std::mem::size_of::<u64>(),
        );
    }
}

fn process_mailbox(
    handle: &WorkerHandle,
    ring: &mut IoUring,
    slots: &mut SlotTable,
    timer: &mut LocalTimer,
    io_buf: &mut WorkerBuf,
    due_tokens: &mut Vec<u64>,
) {
    loop {
        let cmd = {
            let mut q = lock_unpoison(&handle.mailbox);
            q.pop_front()
        };
        let Some(cmd) = cmd else {
            break;
        };
        match cmd {
            WorkerCmd::RegisterQueue {
                dev,
                q_id,
                queue_depth,
                desc_map,
                reply,
            } => {
                let char_fd = dev.char_fd.as_raw_fd();
                let (slot_id, gen) = slots.insert(dev, q_id, desc_map, queue_depth);
                handle.queue_count.fetch_add(1, Ordering::Relaxed);
                let mut err_out = None;
                let mut submitted = 0u16;
                for tag in 0..queue_depth {
                    let token = encode_io_token(gen, slot_id as u32, tag);
                    if let Err(err) =
                        submit_io_cmd(ring, char_fd, UBLK_U_IO_FETCH_REQ, q_id, tag, 0, token)
                    {
                        err_out = Some(err);
                        break;
                    }
                    submitted += 1;
                }
                if err_out.is_none() {
                    if let Err(err) = submit_retry_eintr(ring) {
                        err_out = Some(err);
                    }
                }
                if let Some(err) = err_out {
                    if submitted > 0 {
                        cancel_fd_requests(ring, char_fd);
                    }
                    retire_slot(handle, slots, slot_id);
                    let _ = reply.send(Err(err));
                } else {
                    let _ = reply.send(Ok(()));
                }
            }
            WorkerCmd::DrainDevice { dev_id } => {
                due_tokens.clear();
                timer.drain_device(slots, dev_id, due_tokens);
                for &token in due_tokens.iter() {
                    retry_deferred_token(handle, ring, slots, timer, io_buf, token, false);
                }
                io_buf.submit(ring);
            }
            WorkerCmd::ForceDropDevice { dev_id, reply } => {
                due_tokens.clear();
                timer.drain_device(slots, dev_id, due_tokens);
                for &token in due_tokens.iter() {
                    let _ = timer.take_perf(token);
                }
                let matching: Vec<usize> = slots
                    .slots
                    .iter()
                    .enumerate()
                    .filter_map(|(idx, s)| {
                        s.as_ref()
                            .and_then(|q| (q.dev.dev_id == dev_id).then_some(idx))
                    })
                    .collect();
                if let Some(&first_idx) = matching.first() {
                    if let Some(slot) = slots.slots.get(first_idx).and_then(|s| s.as_ref()) {
                        cancel_fd_requests(ring, slot.dev.char_fd.as_raw_fd());
                    }
                }
                for idx in matching {
                    retire_slot(handle, slots, idx);
                }
                let _ = reply.send(());
            }
        }
    }
}

fn handle_io_cqe(
    handle: &WorkerHandle,
    ring: &mut IoUring,
    slots: &mut SlotTable,
    timer: &mut LocalTimer,
    io_buf: &mut WorkerBuf,
    token: u64,
    cqe_res: i32,
) {
    let (gen, slot_id, tag) = decode_io_token(token);
    let retire = {
        let Some(slot) = slots.slots.get_mut(slot_id).and_then(|s| s.as_mut()) else {
            return;
        };
        if slot.generation != gen {
            return;
        }
        if cqe_res < 0 {
            slot.in_flight = slot.in_flight.saturating_sub(1);
            slot.in_flight == 0
        } else {
            let desc = match slot.desc_map.read_desc(tag) {
                Some(d) => d,
                None => {
                    let _ = submit_io_cmd(
                        ring,
                        slot.dev.char_fd.as_raw_fd(),
                        UBLK_U_IO_COMMIT_AND_FETCH_REQ,
                        slot.q_id,
                        tag,
                        -libc::EIO,
                        token,
                    );
                    return;
                }
            };
            let allow_defer = !slot.dev.stopping.load(Ordering::Acquire);
            execute_and_commit(slot, ring, timer, token, desc, io_buf, allow_defer, None)
        }
    };

    if retire {
        io_buf.submit(ring);
        retire_slot(handle, slots, slot_id);
    }
}

fn retry_deferred_token(
    handle: &WorkerHandle,
    ring: &mut IoUring,
    slots: &mut SlotTable,
    timer: &mut LocalTimer,
    io_buf: &mut WorkerBuf,
    token: u64,
    allow_defer: bool,
) {
    let (gen, slot_id, tag) = decode_io_token(token);
    let prior_perf = timer.take_perf(token);
    let retire = {
        let Some(slot) = slots.slots.get_mut(slot_id).and_then(|s| s.as_mut()) else {
            return;
        };
        if slot.generation != gen {
            return;
        }
        let desc = match slot.desc_map.read_desc(tag) {
            Some(d) => d,
            None => return,
        };
        let defer = allow_defer && !slot.dev.stopping.load(Ordering::Acquire);
        execute_and_commit(slot, ring, timer, token, desc, io_buf, defer, prior_perf)
    };

    if retire {
        io_buf.submit(ring);
        retire_slot(handle, slots, slot_id);
    }
}

#[allow(clippy::too_many_arguments)]
fn execute_and_commit(
    slot: &mut QueueSlot,
    ring: &mut IoUring,
    timer: &mut LocalTimer,
    token: u64,
    desc: UblkIoDesc,
    io_buf: &mut WorkerBuf,
    allow_defer: bool,
    prior_perf: Option<crate::perf::DeferredPerf>,
) -> bool {
    let (_, _, tag) = decode_io_token(token);
    let sync = desc.op() == UBLK_IO_OP_FLUSH || desc.has_flag(UBLK_IO_F_FUA);
    let len = (desc.nr_sectors as usize).saturating_mul(512);
    if sync || (io_buf.used != 0 && len > io_buf.data.len().saturating_sub(io_buf.used)) {
        io_buf.submit(ring);
    }
    let mut perf_req =
        crate::perf::resume_request(crate::perf::op_from_ublk(desc.op()), prior_perf);
    if matches!(desc.op(), UBLK_IO_OP_READ | UBLK_IO_OP_WRITE)
        && len <= slot.dev.max_io_bytes as usize
        && len > io_buf.data.len()
    {
        io_buf.data.resize(len, 0);
    }
    let mut cache = None;
    let result = match execute_desc(
        &slot.dev,
        slot.q_id,
        tag,
        desc,
        &mut io_buf.data[io_buf.used..],
        allow_defer,
        &mut cache,
    ) {
        ExecOutcome::Done(result) => result,
        ExecOutcome::Throttle(wait) => {
            timer.schedule(token, wait, perf_req.suspend_for_throttle());
            return false;
        }
    };
    let commit = {
        let _proto = crate::perf::enter_stage(crate::perf::Stage::Proto);
        submit_io_cmd(
            ring,
            slot.dev.char_fd.as_raw_fd(),
            UBLK_U_IO_COMMIT_AND_FETCH_REQ,
            slot.q_id,
            tag,
            result,
            token,
        )
    };
    if let Err(err) = commit {
        perf_req.cancel();
        observe::error(format_args!(
            "ublk dev {} q {} tag {} commit failed: {err}",
            slot.dev.dev_id, slot.q_id, tag
        ));
        slot.in_flight = slot.in_flight.saturating_sub(1);
        return slot.in_flight == 0;
    }
    if let Some(fill) = cache {
        io_buf.retain_reply(len, Arc::clone(&slot.dev.session), fill);
    }
    perf_req.finish();
    if sync || ring.submission().len() >= COMMIT_SUBMIT_BATCH || io_buf.used >= io_buf.data.len() {
        io_buf.submit(ring);
    }
    false
}

enum ExecOutcome {
    Done(i32),
    Throttle(Duration),
}

fn execute_desc(
    dev: &UblkDeviceRuntime,
    q_id: u16,
    tag: u16,
    desc: UblkIoDesc,
    io_buf: &mut [u8],
    allow_defer: bool,
    cache: &mut Option<ReadCache>,
) -> ExecOutcome {
    let op = desc.op();
    let offset = desc.start_sector.saturating_mul(512);
    let len_u64 = u64::from(desc.nr_sectors).saturating_mul(512);
    let len = match u32::try_from(len_u64) {
        Ok(v) => v,
        Err(_) => return ExecOutcome::Done(-libc::EINVAL),
    };
    let mut flags = IoFlags::default();
    if desc.has_flag(UBLK_IO_F_FUA) {
        flags.insert(IoFlags::FUA);
    }
    if desc.has_flag(UBLK_IO_F_NOUNMAP) {
        flags.insert(IoFlags::NO_HOLE);
    }

    let started = if observe::metrics_enabled() {
        Some(Instant::now())
    } else {
        None
    };

    // While running normally, rate-limit shortages defer to `LocalTimer`.
    // When draining a stopping device (`allow_defer == false`), force-charge
    // instead of sleeping so other devices sharing this worker never stall.
    let (_defer, _force) = if allow_defer {
        (Some(DeferGuard::enter()), None)
    } else {
        (None, Some(ForceChargeGuard::enter()))
    };

    let (op_slot, result) = match op {
        UBLK_IO_OP_READ => {
            if len == 0 {
                (0, Ok(0))
            } else if len > dev.max_io_bytes {
                (
                    0,
                    Err(crate::core::Error::einval("read exceeds max_io_bytes")),
                )
            } else {
                let n = len as usize;
                let read = dev
                    .session
                    .pread_for_reply(&mut io_buf[..n], offset, flags)
                    .and_then(|fill| {
                        let _proto = crate::perf::enter_stage(crate::perf::Stage::Proto);
                        user_copy_write(
                            dev.char_fd.as_raw_fd(),
                            &io_buf[..n],
                            user_copy_offset(q_id, tag, 0),
                        )
                        .map_err(|err| crate::core::Error::from_io("ublk user_copy write", err))?;
                        *cache = fill;
                        Ok(len as i32)
                    });
                (0, read)
            }
        }
        UBLK_IO_OP_WRITE => {
            if dev.readonly {
                (1, Err(crate::core::Error::erofs("read-only ublk device")))
            } else if len == 0 {
                (1, Ok(0))
            } else if len > dev.max_io_bytes {
                (
                    1,
                    Err(crate::core::Error::einval("write exceeds max_io_bytes")),
                )
            } else if let Err(err) = dev.session.check_write_throttle(u64::from(len)) {
                (1, Err(err))
            } else {
                let n = len as usize;
                let copy_off = user_copy_offset(q_id, tag, 0);
                let copy_res = {
                    let _proto = crate::perf::enter_stage(crate::perf::Stage::Proto);
                    user_copy_read(dev.char_fd.as_raw_fd(), &mut io_buf[..n], copy_off)
                };
                match copy_res {
                    Ok(()) => match dev.session.pwrite(&io_buf[..n], offset, flags) {
                        Ok(()) => (1, Ok(len as i32)),
                        Err(err) => (1, Err(err)),
                    },
                    Err(err) => (
                        1,
                        Err(crate::core::Error::from_io("ublk user_copy read", err)),
                    ),
                }
            }
        }
        UBLK_IO_OP_FLUSH => match dev.session.flush() {
            Ok(()) => (2, Ok(0)),
            Err(err) => (2, Err(err)),
        },
        UBLK_IO_OP_WRITE_ZEROES => {
            if dev.readonly {
                (3, Err(crate::core::Error::erofs("read-only ublk device")))
            } else if len == 0 {
                (3, Ok(0))
            } else {
                match dev.session.write_zeroes(offset, len, flags) {
                    Ok(()) => (3, Ok(len as i32)),
                    Err(err) => (3, Err(err)),
                }
            }
        }
        _ => (4, Err(crate::core::Error::enotsup("unsupported ublk op"))),
    };

    match result {
        Ok(res) => {
            if let Some(t0) = started {
                observe::record_frontend(
                    "ublk",
                    dev.session.volume_stats(),
                    op_slot,
                    offset,
                    len,
                    t0.elapsed(),
                    0,
                );
            }
            ExecOutcome::Done(res)
        }
        Err(err) => {
            if let Some(wait) = err.throttle_wait() {
                if allow_defer {
                    return ExecOutcome::Throttle(wait);
                }
            }
            let errno = if err.errno > 0 { err.errno } else { libc::EIO };
            if let Some(t0) = started {
                observe::record_frontend(
                    "ublk",
                    dev.session.volume_stats(),
                    op_slot,
                    offset,
                    len,
                    t0.elapsed(),
                    errno,
                );
            }
            ExecOutcome::Done(-errno)
        }
    }
}

fn user_copy_read(fd: RawFd, buf: &mut [u8], mut offset: i64) -> io::Result<()> {
    let mut done = 0usize;
    while done < buf.len() {
        // SAFETY: `fd` is `/dev/ublkcN`; `buf[done..]` is a valid mutable slice.
        let n = unsafe {
            libc::pread(
                fd,
                buf[done..].as_mut_ptr().cast(),
                buf.len() - done,
                offset as libc::off_t,
            )
        };
        if n < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(err);
        }
        if n == 0 {
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "short pread from ublkc",
            ));
        }
        done += n as usize;
        offset += n as i64;
    }
    Ok(())
}

fn user_copy_write(fd: RawFd, buf: &[u8], mut offset: i64) -> io::Result<()> {
    let mut done = 0usize;
    while done < buf.len() {
        // SAFETY: `fd` is `/dev/ublkcN`; `buf[done..]` is a valid readable slice.
        let n = unsafe {
            libc::pwrite(
                fd,
                buf[done..].as_ptr().cast(),
                buf.len() - done,
                offset as libc::off_t,
            )
        };
        if n < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(err);
        }
        if n == 0 {
            return Err(io::Error::new(
                io::ErrorKind::WriteZero,
                "short pwrite to ublkc",
            ));
        }
        done += n as usize;
        offset += n as i64;
    }
    Ok(())
}

#[cfg(test)]
mod unit_tests {
    use super::*;
    use std::sync::atomic::AtomicBool;
    use std::time::Duration;

    #[test]
    fn batch_retains_distinct_aligned_replies_only_until_submission() {
        struct RecordingSession {
            seen: Mutex<Vec<(usize, u8)>>,
        }

        impl Session for RecordingSession {
            fn info(&self) -> crate::core::SessionInfo {
                unreachable!()
            }
            fn volume_stats(&self) -> &crate::stats::VolumeStats {
                unreachable!()
            }
            fn pread(&self, _: &mut [u8], _: u64, _: IoFlags) -> crate::core::Result<()> {
                unreachable!()
            }
            fn finish_read_cache(&self, cache: ReadCache, buf: &[u8]) {
                let (want_len, want_val) = cache.take::<(usize, u8)>().unwrap();
                assert_eq!(buf.len(), want_len);
                assert!(buf.iter().all(|&b| b == want_val));
                lock_unpoison(&self.seen).push((want_len, want_val));
            }
            fn pwrite(&self, _: &[u8], _: u64, _: IoFlags) -> crate::core::Result<()> {
                unreachable!()
            }
            fn flush(&self) -> crate::core::Result<()> {
                unreachable!()
            }
            fn flush_cache(&self) -> crate::core::Result<()> {
                unreachable!()
            }
            fn write_zeroes(&self, _: u64, _: u32, _: IoFlags) -> crate::core::Result<()> {
                unreachable!()
            }
            fn extents(
                &self,
                _: u64,
                _: u32,
                _: IoFlags,
                _: &mut Vec<crate::core::Extent>,
            ) -> crate::core::Result<()> {
                unreachable!()
            }
        }

        let session = Arc::new(RecordingSession {
            seen: Mutex::new(Vec::new()),
        });
        let dyn_session: Arc<dyn Session> = session.clone();
        let mut buf = WorkerBuf::new();
        for (len, value) in [(512, 1u8), (4096, 2), (4608, 3)] {
            let start = buf.used;
            assert_eq!(start % DIRECT_IO_ALIGN, 0);
            buf.data[start..start + len].fill(value);
            buf.retain_reply(len, Arc::clone(&dyn_session), ReadCache::new((len, value)));
        }
        assert!(lock_unpoison(&session.seen).is_empty());
        buf.finish_batch(true);
        assert_eq!(
            *lock_unpoison(&session.seen),
            vec![(512, 1), (4096, 2), (4608, 3)]
        );
        assert_eq!(buf.used, 0);
        buf.retain_reply(512, dyn_session, ReadCache::new((512usize, 9u8)));
        buf.finish_batch(false);
        assert_eq!(lock_unpoison(&session.seen).len(), 3);
        assert_eq!(buf.used, 0);
        assert!(buf.fills.is_empty());
    }

    #[test]
    fn drain_signal_waits_for_resource_drop_before_waking() {
        // Verifies the exact retire_slot ordering contract: worker-held
        // resources (desc_map + Arc<UblkDeviceRuntime>) are dropped BEFORE
        // QueueDrainSignal::queue_exited() wakes wait_drained().
        let signal = Arc::new(QueueDrainSignal::new(1));
        let resource_dropped = Arc::new(AtomicBool::new(false));

        struct DropOrderGuard {
            dropped: Arc<AtomicBool>,
        }
        impl Drop for DropOrderGuard {
            fn drop(&mut self) {
                self.dropped.store(true, Ordering::Release);
            }
        }

        let guard = Arc::new(DropOrderGuard {
            dropped: Arc::clone(&resource_dropped),
        });
        let worker_guard = Arc::clone(&guard);
        let worker_signal = Arc::clone(&signal);
        drop(guard);

        let handle = thread::spawn(move || {
            thread::sleep(Duration::from_millis(20));
            let drain = worker_signal;
            drop(worker_guard);
            drain.queue_exited();
        });

        assert!(signal.wait(Duration::from_secs(2)));
        assert!(
            resource_dropped.load(Ordering::Acquire),
            "wait_drained returned before worker-held resources were dropped"
        );
        handle.join().unwrap();
    }
}
