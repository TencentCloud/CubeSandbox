// Copyright 2019 Intel Corporation. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

use super::RateLimiterConfig;
use crate::seccomp_filters::Thread;
use crate::thread_helper::spawn_virtio_thread;
use crate::Error as DeviceError;
use crate::VirtioInterruptType;
use crate::{
    ActivateError, ActivateResult, EpollHelper, EpollHelperError, EpollHelperHandler,
    UserspaceMapping, VirtioCommon, VirtioDevice, VirtioDeviceType, VirtioInterrupt,
    VirtioSharedMemoryList, EPOLL_HELPER_EVENT_LAST, VIRTIO_F_IN_ORDER, VIRTIO_F_IOMMU_PLATFORM,
    VIRTIO_F_NOTIFICATION_DATA, VIRTIO_F_ORDER_PLATFORM, VIRTIO_F_RING_INDIRECT_DESC,
    VIRTIO_F_VERSION_1,
};
use crate::{GuestMemoryMmap, MmapRegion};
use anyhow::anyhow;
use rate_limiter::{BucketReduction, RateLimiter, TokenType};
use seccompiler::SeccompAction;
use serde::{Deserialize, Serialize};
use serde_with::{serde_as, Bytes};
use std::collections::{HashMap, VecDeque};
use std::convert::TryInto;
use std::fs;
use std::io;
use std::num::Wrapping;
use std::os::unix::io::{AsRawFd, RawFd};
use std::panic::{self, AssertUnwindSafe};
use std::result;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{mpsc, Arc, Barrier, Condvar, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};
use thiserror::Error;
use virtio_queue::{DescriptorChain, Queue, QueueOwnedT, QueueT};
use virtiofsd::{
    descriptor_utils::{Error as VufDescriptorError, Reader, Writer},
    filesystem::SerializableFileSystem,
    fs_cache_req_handler::FsCacheReqHandler,
    fuse::{InHeader, Opcode, OutHeader, ReadIn, RemovemappingOne},
    limits,
    passthrough::{
        self, read_only::PassthroughFsRo, xattrmap::XattrMap, CachePolicy, MigrationOnError,
        PassthroughFs,
    },
    server::Server,
    Error as VhostUserFsError,
};
use vm_memory::{ByteValued, GuestAddressSpace, GuestMemoryAtomic, GuestMemoryLoadGuard};
use vm_migration::{Migratable, MigratableError, Pausable, Snapshot, Snapshottable, Transportable};
use vmm_sys_util::eventfd::EventFd;

const NUM_QUEUE_OFFSET: usize = 1;
const DEFAULT_QUEUE_NUMBER: usize = 2;

#[derive(Error, Debug)]
pub enum Error {
    #[error("Processing queue failed: {0}")]
    ProcessQueue(VhostUserFsError),
    #[error("Creating a queue reader failed: {0}")]
    QueueReader(VufDescriptorError),
    #[error("Creating a queue writer failed: {0}")]
    QueueWriter(VufDescriptorError),
}

pub type Result<T> = result::Result<T, Error>;

pub const BACKEND_FS_CACHE_AUTO: u8 = 0;
pub const BACKEND_FS_CACHE_ALWAYS: u8 = 1;
pub const BACKEND_FS_CACHE_NEVER: u8 = 2;
pub const BACKEND_FS_CACHE_NONE: u8 = 3;
pub const DEFAULT_FS_LIMIT_NOFILE: u64 = 0;
pub const DEFAULT_FS_THREAD_POOL_SIZE: usize = 0;

pub fn default_fsconfig_cache() -> u8 {
    BACKEND_FS_CACHE_NEVER
}

pub fn default_fsconfig_no_readdirplus() -> bool {
    true
}

pub fn default_fsconfig_read_only() -> bool {
    true
}

pub fn default_fsconfig_rlimit_nofile() -> u64 {
    DEFAULT_FS_LIMIT_NOFILE
}

pub fn default_fsconfig_thread_pool_size() -> usize {
    DEFAULT_FS_THREAD_POOL_SIZE
}

pub fn default_fsconfig_xattr() -> bool {
    true
}

#[derive(Serialize, Deserialize)]
pub struct State {
    pub avail_features: u64,
    pub acked_features: u64,
    pub config: VirtioFsConfig,
    #[serde(default)]
    pub back_state: Vec<u8>,
}

#[serde_as]
#[derive(Copy, Clone, Serialize, Deserialize)]
#[repr(C, packed)]
pub struct VirtioFsConfig {
    #[serde_as(as = "Bytes")]
    pub tag: [u8; 36],
    pub num_request_queues: u32,
}

impl Default for VirtioFsConfig {
    fn default() -> Self {
        VirtioFsConfig {
            tag: [0; 36],
            num_request_queues: 0,
        }
    }
}

#[derive(Clone)]
pub struct FsCounters {
    total_bytes: Arc<AtomicU64>,
    total_ops: Arc<AtomicU64>,
    total_latency: Arc<AtomicU64>,
    min_latency: Arc<AtomicU64>,
    max_latency: Arc<AtomicU64>,
    limit_by_bytes: Arc<AtomicU64>,
    limit_by_ops: Arc<AtomicU64>,
}

impl Default for FsCounters {
    fn default() -> Self {
        Self {
            total_bytes: Arc::new(AtomicU64::new(0)),
            total_ops: Arc::new(AtomicU64::new(0)),
            total_latency: Arc::new(AtomicU64::new(0)),
            min_latency: Arc::new(AtomicU64::new(u64::MAX)),
            max_latency: Arc::new(AtomicU64::new(0)),
            limit_by_bytes: Arc::new(AtomicU64::new(0)),
            limit_by_ops: Arc::new(AtomicU64::new(0)),
        }
    }
}

impl FsCounters {
    fn record_op(&self, bytes: u64, latency_us: u64) {
        self.total_bytes.fetch_add(bytes, Ordering::Relaxed);
        self.total_latency.fetch_add(latency_us, Ordering::Relaxed);
        self.min_latency.fetch_min(latency_us, Ordering::Relaxed);
        self.max_latency.fetch_max(latency_us, Ordering::Relaxed);
        // Publish after min/max/total so Acquire readers never see total_ops > 0 with min_latency == u64::MAX.
        self.total_ops.fetch_add(1, Ordering::Release);
    }
}

#[derive(Clone)]
pub struct FsEvent {
    pub tx: std::sync::mpsc::Sender<bool>,
    pub backendfs_config: BackendFsConfig,
}

#[derive(Clone)]
struct CacheHandler {
    cache_size: u64,
    mmap_cache_addr: u64,
}

impl CacheHandler {
    // Make sure request is within cache range
    fn is_req_valid(&self, offset: u64, len: u64) -> bool {
        let end = match offset.checked_add(len) {
            Some(n) => n,
            None => return false,
        };

        !(offset >= self.cache_size || end > self.cache_size)
    }
}

impl FsCacheReqHandler for CacheHandler {
    fn map(
        &mut self,
        foffset: u64,
        moffset: u64,
        len: u64,
        flags: u64,
        fd: RawFd,
    ) -> result::Result<(), io::Error> {
        debug!("fs_slave_map");

        // Ignore if the length is 0.
        if len == 0 {
            return Ok(());
        }

        if !self.is_req_valid(moffset, len) {
            return Err(io::Error::from_raw_os_error(libc::EINVAL));
        }

        let addr = self.mmap_cache_addr + moffset;
        // SAFETY: FFI call with valid arguments
        let ret = unsafe {
            libc::mmap(
                addr as *mut libc::c_void,
                len as usize,
                flags as i32,
                libc::MAP_SHARED | libc::MAP_FIXED,
                fd.as_raw_fd(),
                foffset as libc::off_t,
            )
        };
        if ret == libc::MAP_FAILED {
            return Err(io::Error::last_os_error());
        }

        Ok(())
    }

    fn unmap(&mut self, requests: Vec<RemovemappingOne>) -> std::result::Result<(), io::Error> {
        debug!("fs_slave_unmap");

        for req in requests {
            let mut offset = req.moffset;
            let mut len = req.len;

            // Ignore if the length is 0.
            if len == 0 {
                continue;
            }

            // Need to handle a special case where the slave ask for the unmapping
            // of the entire mapping.
            if len == 0xffff_ffff_ffff_ffff {
                len = self.cache_size;
                offset = 0;
            }

            if !self.is_req_valid(offset, len) {
                return Err(io::Error::from_raw_os_error(libc::EINVAL));
            }

            let addr = self.mmap_cache_addr + offset;
            // SAFETY: FFI call with valid arguments
            let ret = unsafe {
                libc::mmap(
                    addr as *mut libc::c_void,
                    len as usize,
                    libc::PROT_NONE,
                    libc::MAP_ANONYMOUS | libc::MAP_PRIVATE | libc::MAP_FIXED,
                    -1,
                    0,
                )
            };
            if ret == libc::MAP_FAILED {
                return Err(io::Error::last_os_error());
            }
        }

        Ok(())
    }
}

struct RequestPeek {
    unique: u64,
    read_size: Option<u32>,
}

enum RateLimitAction {
    Allow,
    AllowAndStop,
    Throttle,
}

struct FsJob {
    desc_chain: DescriptorChain<GuestMemoryLoadGuard<GuestMemoryMmap>>,
    unique: u64,
}

#[derive(Clone)]
struct FsWorkContext {
    queue: Arc<Mutex<Queue>>,
    queue_index: u16,
    interrupt_cb: Arc<dyn VirtioInterrupt>,
    server: Arc<ServerType>,
    cache_handler: Option<CacheHandler>,
    counters: FsCounters,
}

impl FsWorkContext {
    fn signal_used_queue(&self) -> result::Result<(), DeviceError> {
        self.interrupt_cb
            .trigger(VirtioInterruptType::Queue(self.queue_index))
            .map_err(|e| {
                error!("Failed to signal used queue: {:?}", e);
                DeviceError::FailedSignalingUsedQueue(e)
            })
    }

    fn return_descriptor(queue: &mut Queue, mem: &GuestMemoryMmap, head_index: u16, len: usize) {
        let used_len = u32::try_from(len).unwrap_or_else(|_| {
            warn!("virtio-fs: response length {len} exceeds u32::MAX, reporting 0");
            0
        });
        if queue.add_used(mem, head_index, used_len).is_err() {
            warn!("Couldn't return used descriptors to the ring");
        }
    }

    fn try_write_fuse_eio(
        mem: &GuestMemoryMmap,
        desc_chain: DescriptorChain<GuestMemoryLoadGuard<GuestMemoryMmap>>,
        unique: u64,
    ) -> usize {
        let Ok(mut writer) = Writer::new(mem, desc_chain) else {
            return 0;
        };
        if writer.available_bytes() < std::mem::size_of::<OutHeader>() {
            return 0;
        }
        let header = OutHeader {
            len: std::mem::size_of::<OutHeader>() as u32,
            error: -libc::EIO,
            unique,
        };
        writer
            .write_obj(header)
            .map_or(0, |_| writer.bytes_written())
    }

    fn execute(
        &self,
        desc_chain: &DescriptorChain<GuestMemoryLoadGuard<GuestMemoryMmap>>,
        unique: u64,
    ) -> usize {
        let mem = desc_chain.memory();
        let reader = match Reader::new(mem, desc_chain.clone()) {
            Ok(r) => r,
            Err(e) => {
                warn!("virtio-fs: failed to build Reader (unique={unique}): {e:?}; replying -EIO");
                return Self::try_write_fuse_eio(mem, desc_chain.clone(), unique);
            }
        };
        let writer = match Writer::new(mem, desc_chain.clone()) {
            Ok(w) => w,
            Err(e) => {
                warn!(
                    "virtio-fs: failed to build Writer (unique={unique}): {e:?}; returning len=0"
                );
                return 0;
            }
        };

        let mut cache_handler = self.cache_handler.clone();
        let mut rl_res = BucketReduction::Success;
        let mut rl_type = TokenType::Ops;
        let start = Instant::now();
        let len = match self.server.handle_message(
            reader,
            writer,
            cache_handler.as_mut(),
            &mut None,
            &mut rl_res,
            &mut rl_type,
        ) {
            Ok(n) => n,
            Err(e) => {
                warn!("virtio-fs: handle_message failed (unique={unique}): {e:?}; replying -EIO");
                return Self::try_write_fuse_eio(mem, desc_chain.clone(), unique);
            }
        };

        let latency = start.elapsed().as_micros() as u64;
        self.counters.record_op(len as u64, latency);
        if latency > 20_000 {
            warn!("Virtio-fs IO latency too long {latency}");
        }
        len
    }

    fn execute_or_eio(
        &self,
        desc_chain: &DescriptorChain<GuestMemoryLoadGuard<GuestMemoryMmap>>,
        unique: u64,
    ) -> usize {
        match panic::catch_unwind(AssertUnwindSafe(|| self.execute(desc_chain, unique))) {
            Ok(len) => len,
            Err(payload) => {
                let msg = payload
                    .downcast_ref::<&str>()
                    .copied()
                    .or_else(|| payload.downcast_ref::<String>().map(String::as_str))
                    .unwrap_or("<non-string panic>");
                error!(
                    "virtio-fs: panicked while handling request (unique={unique}): {msg}; replying -EIO"
                );
                Self::try_write_fuse_eio(desc_chain.memory(), desc_chain.clone(), unique)
            }
        }
    }

    fn complete_job(&self, job: FsJob) {
        let head = job.desc_chain.head_index();
        let len = self.execute_or_eio(&job.desc_chain, job.unique);
        {
            let mut queue = self.queue.lock().unwrap();
            Self::return_descriptor(&mut queue, job.desc_chain.memory(), head, len);
        }
        let _ = self.signal_used_queue();
    }
}

struct PoolQueue<T> {
    jobs: VecDeque<T>,
    inflight: usize,
    shutdown: bool,
}

struct PoolState<T> {
    mu: Mutex<PoolQueue<T>>,
    work_cv: Condvar,
    idle_cv: Condvar,
}

struct InflightGuard<'a, T>(&'a PoolState<T>);

impl<T> Drop for InflightGuard<'_, T> {
    fn drop(&mut self) {
        let mut st = self.0.mu.lock().unwrap();
        st.inflight -= 1;
        if st.inflight == 0 {
            self.0.idle_cv.notify_all();
        }
    }
}

struct WorkerPool<T: Send + 'static> {
    state: Arc<PoolState<T>>,
    workers: Vec<JoinHandle<()>>,
}

impl<T: Send + 'static> WorkerPool<T> {
    fn new_with<I, F>(name_prefix: &str, size: usize, init: I, run_job: F) -> io::Result<Self>
    where
        I: Fn() -> io::Result<()> + Send + Clone + 'static,
        F: Fn(T) + Send + Clone + 'static,
    {
        // Construct Self before spawning so Drop always shuts down and joins
        // already-spawned workers if a later spawn or init fails.
        let mut pool = Self {
            state: Arc::new(PoolState {
                mu: Mutex::new(PoolQueue {
                    jobs: VecDeque::new(),
                    inflight: 0,
                    shutdown: false,
                }),
                work_cv: Condvar::new(),
                idle_cv: Condvar::new(),
            }),
            workers: Vec::with_capacity(size),
        };

        for idx in 0..size {
            let state = pool.state.clone();
            let init = init.clone();
            let run_job = run_job.clone();
            let name = format!("{name_prefix}_w{idx}");
            let (ready_tx, ready_rx) = mpsc::sync_channel::<io::Result<()>>(1);
            let handle = thread::Builder::new().name(name.clone()).spawn(move || {
                if let Err(err) = init() {
                    error!("{name} init failed: {err}");
                    let _ = ready_tx.send(Err(err));
                    return;
                }
                let _ = ready_tx.send(Ok(()));

                loop {
                    let job = {
                        let mut st = state.mu.lock().unwrap();
                        while st.jobs.is_empty() && !st.shutdown {
                            st = state.work_cv.wait(st).unwrap();
                        }
                        match st.jobs.pop_front() {
                            Some(j) => j,
                            None => break,
                        }
                    };
                    let _guard = InflightGuard(&state);
                    run_job(job);
                }
            })?;
            pool.workers.push(handle);
            ready_rx.recv().map_err(|_| {
                io::Error::other(format!("{name_prefix}_w{idx} exited during init"))
            })??;
        }
        Ok(pool)
    }

    fn submit(&self, job: T) {
        let mut st = self.state.mu.lock().unwrap();
        st.inflight += 1;
        st.jobs.push_back(job);
        self.state.work_cv.notify_one();
    }

    fn drain(&self, timeout: Duration) -> result::Result<(), usize> {
        let deadline = Instant::now() + timeout;
        let mut st = self.state.mu.lock().unwrap();
        while st.inflight > 0 {
            let Some(remaining) = deadline.checked_duration_since(Instant::now()) else {
                return Err(st.inflight);
            };
            let (guard, wait_res) = self.state.idle_cv.wait_timeout(st, remaining).unwrap();
            st = guard;
            if wait_res.timed_out() && st.inflight > 0 {
                return Err(st.inflight);
            }
        }
        Ok(())
    }
}

impl<T: Send + 'static> Drop for WorkerPool<T> {
    fn drop(&mut self) {
        {
            let mut st = self.state.mu.lock().unwrap();
            st.shutdown = true;
            let dropped = st.jobs.len();
            st.jobs.clear();
            st.inflight -= dropped;
            self.state.work_cv.notify_all();
        }
        for worker in self.workers.drain(..) {
            let _ = worker.join();
        }
    }
}

type FsWorkerPool = WorkerPool<FsJob>;

impl FsWorkerPool {
    fn new(
        name_prefix: &str,
        size: usize,
        needs_cwd_isolation: bool,
        ctx: FsWorkContext,
    ) -> io::Result<Self> {
        Self::new_with(
            name_prefix,
            size,
            move || {
                if needs_cwd_isolation && unsafe { libc::unshare(libc::CLONE_FS) } < 0 {
                    return Err(io::Error::last_os_error());
                }
                Ok(())
            },
            move |job| ctx.complete_job(job),
        )
    }
}

struct FsEpollHandler {
    queue_evt: EventFd,
    mem: GuestMemoryAtomic<GuestMemoryMmap>,
    kill_evt: EventFd,
    pause_evt: EventFd,
    dev_evt: EventFd,
    pending_dev_message: Arc<Mutex<Vec<FsEvent>>>,
    rate_limiter: Option<RateLimiter>,
    rate_limited: std::sync::Once,
    id: String,
    // xattr / security_label / xattrmap use fchdir via procfs, so each worker needs CLONE_FS.
    needs_cwd_isolation: bool,
    thread_pool_size: usize,
    ctx: FsWorkContext,
    pool: Option<FsWorkerPool>,
    drain_failed: Arc<AtomicBool>,
}

// Maximum time we wait for inflight worker-pool requests to drain per device
// when paused. Aligned with virtio-blk's PAUSE_DRAIN_TIMEOUT (20s) and below
// Cubelet's 30s taskPauseTimeout (leaving headroom for other devices and
// teardown/snapshot steps). If this expires we mark drain as failed so pause()
// aborts instead of hanging indefinitely or capturing a snapshot with
// inconsistent queue state.
const PAUSE_DRAIN_TIMEOUT: Duration = Duration::from_secs(20);

// New descriptors are pending on the virtio queue.
const QUEUE_AVAIL_EVENT: u16 = EPOLL_HELPER_EVENT_LAST + 1;
// New 'wake up' event from the rate limiter
const RATE_LIMITER_EVENT: u16 = EPOLL_HELPER_EVENT_LAST + 3;
// New event to backend device.
const DEVICE_EVENT: u16 = EPOLL_HELPER_EVENT_LAST + 4;

impl FsEpollHandler {
    fn init_epoll(
        &mut self,
        initial_paused: bool,
    ) -> result::Result<EpollHelper, EpollHelperError> {
        if self.needs_cwd_isolation && unsafe { libc::unshare(libc::CLONE_FS) } < 0 {
            let os_err = io::Error::last_os_error();
            error!("{} unshare(CLONE_FS) failed: {}", self.id, os_err);
            return Err(EpollHelperError::IoError(os_err));
        }

        if self.thread_pool_size > 0 {
            let prefix = format!("{}_q{}", self.id, self.ctx.queue_index);
            self.pool = Some(
                FsWorkerPool::new(
                    &prefix,
                    self.thread_pool_size,
                    self.needs_cwd_isolation,
                    self.ctx.clone(),
                )
                .map_err(EpollHelperError::IoError)?,
            );
        }

        let mut helper = EpollHelper::new(&self.kill_evt, &self.pause_evt)?;
        helper.set_initial_paused(initial_paused);
        helper.add_event(self.queue_evt.as_raw_fd(), QUEUE_AVAIL_EVENT)?;
        if let Some(rate_limiter) = &self.rate_limiter {
            helper.add_event(rate_limiter.as_raw_fd(), RATE_LIMITER_EVENT)?;
        }
        // Only queue 0 listens for DEVICE_EVENT.
        if self.ctx.queue_index == 0 {
            helper.add_event(self.dev_evt.as_raw_fd(), DEVICE_EVENT)?;
        }
        Ok(helper)
    }

    fn run(
        &mut self,
        paused: Arc<AtomicBool>,
        paused_sync: Arc<Barrier>,
        initial_paused: bool,
        ready_tx: mpsc::SyncSender<result::Result<(), String>>,
    ) -> result::Result<(), EpollHelperError> {
        let mut helper = match self.init_epoll(initial_paused) {
            Ok(helper) => {
                let _ = ready_tx.send(Ok(()));
                helper
            }
            Err(err) => {
                let _ = ready_tx.send(Err(err.to_string()));
                return Ok(());
            }
        };
        helper.run(paused, paused_sync, self)
    }

    fn peek_request(
        mem: &GuestMemoryMmap,
        desc_chain: DescriptorChain<GuestMemoryLoadGuard<GuestMemoryMmap>>,
        parse_read: bool,
    ) -> RequestPeek {
        let Ok(mut reader) = Reader::new(mem, desc_chain) else {
            return RequestPeek {
                unique: 0,
                read_size: None,
            };
        };
        let Ok(in_header) = reader.read_obj::<InHeader>() else {
            return RequestPeek {
                unique: 0,
                read_size: None,
            };
        };
        let read_size = if parse_read && in_header.opcode == Opcode::Read as u32 {
            reader.read_obj::<ReadIn>().ok().map(|r| r.size)
        } else {
            None
        };
        RequestPeek {
            unique: in_header.unique,
            read_size,
        }
    }

    fn record_rate_limit(&self, token: TokenType) {
        match token {
            TokenType::Ops => {
                self.ctx
                    .counters
                    .limit_by_ops
                    .fetch_add(1, Ordering::AcqRel);
                self.rate_limited
                    .call_once(|| info!("{} fs ops ratelimit fired", self.id));
            }
            TokenType::Bytes => {
                self.ctx
                    .counters
                    .limit_by_bytes
                    .fetch_add(1, Ordering::AcqRel);
                self.rate_limited
                    .call_once(|| info!("{} fs bw ratelimit fired", self.id));
            }
        }
    }

    fn consume_read_rate_limit(&mut self, read_size: Option<u32>) -> RateLimitAction {
        let (Some(rl), Some(size)) = (self.rate_limiter.as_mut(), read_size) else {
            return RateLimitAction::Allow;
        };
        let ops_res = rl.consume(1, TokenType::Ops);
        if ops_res == BucketReduction::Failure {
            self.record_rate_limit(TokenType::Ops);
            return RateLimitAction::Throttle;
        }
        let bytes_res = rl.consume(size as u64, TokenType::Bytes);
        if bytes_res == BucketReduction::Failure {
            rl.manual_replenish(1, TokenType::Ops);
            self.record_rate_limit(TokenType::Bytes);
            return RateLimitAction::Throttle;
        }
        if ops_res != BucketReduction::Success {
            self.record_rate_limit(TokenType::Ops);
            return RateLimitAction::AllowAndStop;
        }
        if bytes_res != BucketReduction::Success {
            self.record_rate_limit(TokenType::Bytes);
            return RateLimitAction::AllowAndStop;
        }
        RateLimitAction::Allow
    }

    fn process_queue(&mut self) -> Result<bool> {
        let mut used_descs = false;
        let has_rl = self.rate_limiter.is_some();

        loop {
            let Some(desc_chain) = self
                .ctx
                .queue
                .lock()
                .unwrap()
                .pop_descriptor_chain(self.mem.memory())
            else {
                break;
            };
            let peek = Self::peek_request(desc_chain.memory(), desc_chain.clone(), has_rl);
            let stop_after = match self.consume_read_rate_limit(peek.read_size) {
                RateLimitAction::Allow => false,
                RateLimitAction::AllowAndStop => true,
                RateLimitAction::Throttle => {
                    self.ctx.queue.lock().unwrap().go_to_previous_position();
                    break;
                }
            };

            if let Some(pool) = &self.pool {
                pool.submit(FsJob {
                    desc_chain,
                    unique: peek.unique,
                });
            } else {
                let head = desc_chain.head_index();
                let len = self.ctx.execute_or_eio(&desc_chain, peek.unique);
                let mut queue = self.ctx.queue.lock().unwrap();
                FsWorkContext::return_descriptor(&mut queue, desc_chain.memory(), head, len);
                used_descs = true;
            }

            if stop_after {
                break;
            }
        }

        Ok(used_descs)
    }

    fn handle_event_impl(&mut self) -> result::Result<(), EpollHelperError> {
        let needs_notification = self.process_queue().map_err(|e| {
            EpollHelperError::HandleEvent(anyhow!("Failed to process queue (submit): {:?}", e))
        })?;

        if needs_notification {
            self.ctx.signal_used_queue().map_err(|e| {
                EpollHelperError::HandleEvent(anyhow!("Failed to signal used queue: {:?}", e))
            })?;
        }

        Ok(())
    }
}

impl EpollHelperHandler for FsEpollHandler {
    // Drain inflight worker-pool requests before the pause barrier. Any
    // timeout is reported via `drain_failed` rather than `Err`, because
    // returning Err here would skip `paused_sync.wait()` and deadlock the
    // pausing thread.
    fn before_pause(&mut self, _helper: &mut EpollHelper) -> result::Result<(), EpollHelperError> {
        if let Some(pool) = &self.pool {
            if let Err(remaining) = pool.drain(PAUSE_DRAIN_TIMEOUT) {
                error!(
                    "virtio-fs {} (queue {}): pause drain timed out after {:?}, {} request(s) still inflight",
                    self.id, self.ctx.queue_index, PAUSE_DRAIN_TIMEOUT, remaining
                );
                self.drain_failed.store(true, Ordering::SeqCst);
            }
        }
        Ok(())
    }

    fn handle_event(
        &mut self,
        _helper: &mut EpollHelper,
        event: &epoll::Event,
    ) -> result::Result<(), EpollHelperError> {
        let ev_type = event.data as u16;
        match ev_type {
            QUEUE_AVAIL_EVENT => {
                self.queue_evt.read().map_err(|e| {
                    EpollHelperError::HandleEvent(anyhow!("Failed to get queue event: {:?}", e))
                })?;
                let rate_limit_reached =
                    self.rate_limiter.as_ref().map_or(false, |r| r.is_blocked());

                // Process the queue only when the rate limit is not reached
                if !rate_limit_reached {
                    self.handle_event_impl()?
                }
            }
            RATE_LIMITER_EVENT => {
                if let Some(rate_limiter) = &mut self.rate_limiter {
                    rate_limiter.event_handler().map_err(|e| {
                        EpollHelperError::HandleEvent(anyhow!(
                            "Failed to process rate limiter event: {:?}",
                            e
                        ))
                    })?;

                    self.handle_event_impl()?
                } else {
                    return Err(EpollHelperError::HandleEvent(anyhow!(
                        "Unexpected 'RATE_LIMITER_EVENT' when rate_limiter is not enabled."
                    )));
                }
            }
            DEVICE_EVENT => {
                self.dev_evt.read().map_err(|e| {
                    EpollHelperError::HandleEvent(anyhow!("Failed to get queue event: {:?}", e))
                })?;
                for event in self.pending_dev_message.lock().unwrap().drain(..) {
                    info!(
                        "Fs device update with configuration {:?}",
                        event.backendfs_config
                    );
                    let ret = self
                        .ctx
                        .server
                        .update_filter(&event.backendfs_config.allowed_dirs)
                        .map_or_else(
                            |e| {
                                info!("Failed to update filter: {:?}", e);
                                false
                            },
                            |_| true,
                        );
                    let _ = event.tx.send(ret);
                }
            }
            _ => {
                return Err(EpollHelperError::HandleEvent(anyhow!(
                    "Unexpected event: {}",
                    ev_type
                )));
            }
        }
        Ok(())
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct BackendFsConfig {
    #[serde(default)]
    pub shared_dir: String,
    #[serde(default = "default_fsconfig_thread_pool_size")]
    pub thread_pool_size: usize,
    #[serde(default = "default_fsconfig_xattr")]
    pub xattr: bool,
    #[serde(default)]
    pub posix_acl: bool,
    #[serde(default)]
    pub xattrmap: Option<String>,
    #[serde(default)]
    pub announce_submounts: bool,
    #[serde(default = "default_fsconfig_cache")]
    pub cache: u8,
    #[serde(default = "default_fsconfig_no_readdirplus")]
    pub no_readdirplus: bool,
    #[serde(default)]
    pub writeback: bool,
    #[serde(default)]
    pub allow_direct_io: bool,
    #[serde(default = "default_fsconfig_read_only")]
    pub read_only: bool,
    #[serde(default = "default_fsconfig_rlimit_nofile")]
    pub rlimit_nofile: u64,
    #[serde(default)]
    pub killpriv_v2: bool,
    #[serde(default)]
    pub security_label: bool,
    #[serde(default)]
    pub allowed_dirs: Option<Vec<String>>,
    #[serde(default)]
    pub remap_filter: bool,
}

impl Default for BackendFsConfig {
    fn default() -> Self {
        BackendFsConfig {
            shared_dir: "".to_owned(),
            thread_pool_size: default_fsconfig_thread_pool_size(),
            xattr: default_fsconfig_xattr(),
            posix_acl: false,
            xattrmap: None,
            announce_submounts: false,
            cache: default_fsconfig_cache(),
            no_readdirplus: default_fsconfig_no_readdirplus(),
            writeback: false,
            allow_direct_io: false,
            read_only: default_fsconfig_read_only(),
            rlimit_nofile: default_fsconfig_rlimit_nofile(),
            killpriv_v2: false,
            security_label: false,
            allowed_dirs: None,
            remap_filter: false,
        }
    }
}

// SAFETY: only a series of integers
unsafe impl ByteValued for VirtioFsConfig {}

enum ServerType {
    PassthroughFs(Server<PassthroughFs>),
    PassthroughFsRo(Server<PassthroughFsRo>),
}

#[must_use]
struct BackendSerializationGuard<'a> {
    pre_serialization: &'a AtomicBool,
}

impl<'a> BackendSerializationGuard<'a> {
    fn new(pre_serialization: &'a AtomicBool) -> Self {
        Self { pre_serialization }
    }
}

impl Drop for BackendSerializationGuard<'_> {
    fn drop(&mut self) {
        self.pre_serialization.store(false, Ordering::Release);
    }
}

// Macro to forward method calls to the underlying server variant
// Supports both explicit parameter passing and automatic forwarding
macro_rules! forward_to_server {
    // Pattern: forward method with explicit arguments
    ($self:expr, $method:ident $(, $args:expr)*) => {
        match $self {
            ServerType::PassthroughFs(server) => server.$method($($args),*),
            ServerType::PassthroughFsRo(server) => server.$method($($args),*),
        }
    };
}

// Macro to define a method that forwards to the server with automatic parameter passing
macro_rules! impl_forward_method {
    // Pattern: method without generic parameters
    (
        $(#[$attr:meta])*
        $vis:vis fn $method:ident
        ( &$self:ident $(, $param:ident: $param_ty:ty)* ) -> $ret:ty
    ) => {
        $(#[$attr])*
        $vis fn $method ( &$self $(, $param: $param_ty)* ) -> $ret
        {
            forward_to_server!($self, $method $(, $param)*)
        }
    };

    // Pattern: method with generic parameters (using where clause)
    (
        $(#[$attr:meta])*
        $vis:vis fn $method:ident <$($gen:ident),+>
        ( &$self:ident $(, $param:ident: $param_ty:ty)* ) -> $ret:ty
        where $($bounds:tt)+
    ) => {
        $(#[$attr])*
        $vis fn $method <$($gen),+> ( &$self $(, $param: $param_ty)* ) -> $ret
        where $($bounds)+
        {
            forward_to_server!($self, $method $(, $param)*)
        }
    };
}

impl ServerType {
    impl_forward_method! {
        #[allow(dead_code)] // Used by virtiofsd migration (not yet enabled in open branch)
        fn prepare_serialization(&self, cancel: Arc<AtomicBool>) -> io::Result<()>
    }

    impl_forward_method! {
        #[allow(dead_code)] // Used by virtiofsd migration (not yet enabled in open branch)
        fn serialize_data(&self) -> io::Result<Vec<u8>>
    }

    impl_forward_method! {
        fn deserialize_and_apply_data(&self, data: &Vec<u8>) -> io::Result<()>
    }

    impl_forward_method! {
        fn update_filter(&self, whitelist: &Option<Vec<String>>) -> virtiofsd::Result<()>
    }

    impl_forward_method! {
        #[allow(clippy::cognitive_complexity)]
        pub fn handle_message<T>(
            &self,
            r: Reader,
            w: Writer,
            vu_req: Option<&mut T>,
            rl: &mut Option<RateLimiter>,
            rlret: &mut BucketReduction,
            rltyp: &mut TokenType
        ) -> virtiofsd::Result<usize>
        where T: FsCacheReqHandler
    }
}

pub struct Fs {
    common: VirtioCommon,
    id: String,
    config: VirtioFsConfig,
    seccomp_action: SeccompAction,
    exit_evt: EventFd,
    backendfs_config: BackendFsConfig,
    cache: Option<(VirtioSharedMemoryList, MmapRegion)>,
    rate_limiter_config: Option<RateLimiterConfig>,
    dev_evt: EventFd,
    pending_dev_message: Arc<Mutex<Vec<FsEvent>>>,
    counters: FsCounters,
    server: Option<Arc<ServerType>>,
    back_state: Vec<u8>,
    restore: bool,
    #[allow(dead_code)] // Used by virtiofsd migration (not yet enabled in open branch)
    pre_serialization: AtomicBool,
    /// Set by an epoll thread's `before_pause` if draining the worker pool
    /// timed out within `PAUSE_DRAIN_TIMEOUT`; checked by `pause()` after the
    /// pause barrier returns.
    drain_failed: Arc<AtomicBool>,
}

impl Fs {
    /// Create a new virtio-fs device.
    #[allow(clippy::too_many_arguments)]
    pub fn new(
        id: String,
        tag: &str,
        req_num_queues: usize,
        queue_size: u16,
        seccomp_action: SeccompAction,
        exit_evt: EventFd,
        iommu: bool,
        state: Option<State>,
        backendfs_config: &BackendFsConfig,
        cache: Option<(VirtioSharedMemoryList, MmapRegion)>,
        rate_limiter_config: Option<RateLimiterConfig>,
        dev_evt: EventFd,
        pending_dev_message: Arc<Mutex<Vec<FsEvent>>>,
    ) -> io::Result<Fs> {
        let mut back_state = Vec::new();
        // Calculate the actual number of queues needed.
        let num_queues = NUM_QUEUE_OFFSET + req_num_queues;
        if num_queues > DEFAULT_QUEUE_NUMBER {
            error!(
                "virtio-fs requested too many queues ({}) since the backend only supports {}\n",
                num_queues, DEFAULT_QUEUE_NUMBER
            );
            return Err(io::Error::new(
                io::ErrorKind::Other,
                format!("requested too many queues"),
            ));
        }

        let (avail_features, acked_features, config, paused) = if let Some(state) = state {
            debug!("Restoring virtio-fs {}", id);
            back_state = state.back_state;

            (
                state.avail_features,
                state.acked_features,
                state.config,
                true,
            )
        } else {
            // Do not promise IN_ORDER: serial execution is a host policy, not a device guarantee.
            let mut avail_features: u64 = 1 << VIRTIO_F_RING_INDIRECT_DESC
                | 1 << VIRTIO_F_VERSION_1
                | 1 << VIRTIO_F_ORDER_PLATFORM
                | 1 << VIRTIO_F_NOTIFICATION_DATA;

            if iommu {
                avail_features |= 1 << VIRTIO_F_IOMMU_PLATFORM;
            }

            // Create virtio-fs device configuration.
            let mut config = VirtioFsConfig::default();
            config.tag = crate::fill_virtiofs_tag(&tag.to_string())?;
            config.num_request_queues = req_num_queues as u32;

            (avail_features, 0, config, false)
        };
        Ok(Fs {
            common: VirtioCommon {
                device_type: VirtioDeviceType::Fs as u32,
                avail_features,
                acked_features,
                queue_sizes: vec![queue_size; num_queues],
                paused_sync: Some(Arc::new(Barrier::new(num_queues + 1))),
                min_queues: 1,
                paused: Arc::new(AtomicBool::new(paused)),
                ..Default::default()
            },
            id,
            config,
            seccomp_action,
            exit_evt,
            backendfs_config: backendfs_config.clone(),
            cache,
            rate_limiter_config,
            dev_evt,
            pending_dev_message,
            counters: FsCounters::default(),
            server: None,
            back_state,
            restore: paused,
            pre_serialization: AtomicBool::new(false),
            drain_failed: Arc::new(AtomicBool::new(false)),
        })
    }

    fn state(&self) -> State {
        State {
            avail_features: self.common.avail_features,
            acked_features: self.common.acked_features,
            config: self.config,
            back_state: Vec::new(),
        }
    }

    fn init_backend_fs_server(
        &self,
        backendfs_config: &BackendFsConfig,
    ) -> result::Result<Arc<ServerType>, ActivateError> {
        let shared_dir = &backendfs_config.shared_dir;
        let shared_dir_rp =
            fs::canonicalize(shared_dir).map_err(ActivateError::ActivateVirtioFs)?;
        let shared_dir_rp_str = shared_dir_rp
            .to_str()
            .ok_or_else(|| io::Error::from_raw_os_error(libc::EINVAL))
            .map_err(ActivateError::ActivateVirtioFs)?;

        let xattrmap = backendfs_config
            .xattrmap
            .as_ref()
            .map(|s| XattrMap::try_from(s.as_str()).unwrap());

        let cache = match backendfs_config.cache {
            BACKEND_FS_CACHE_AUTO => CachePolicy::Auto,
            BACKEND_FS_CACHE_ALWAYS => CachePolicy::Always,
            BACKEND_FS_CACHE_NEVER => CachePolicy::Never,
            BACKEND_FS_CACHE_NONE => CachePolicy::None,
            num => {
                return Err(ActivateError::ActivateVirtioFs(io::Error::other(format!(
                    "unknown cache policy: {}, valid input: 0(auto), 1(always), 2(never), 3(none)",
                    num
                ))))
            }
        };
        let cache_enabled = matches!(cache, CachePolicy::Auto | CachePolicy::Always);
        let readdirplus = cache_enabled && !backendfs_config.no_readdirplus;
        let writeback = cache_enabled && !backendfs_config.read_only && backendfs_config.writeback;

        limits::setup_rlimit_nofile(Some(backendfs_config.rlimit_nofile))
            .map_err(|error| io::Error::other(format!("setup rlimit nofile error {:?}", error)))
            .map_err(ActivateError::ActivateVirtioFs)?;

        let fs_cfg = passthrough::Config {
            cache_policy: cache,
            root_dir: shared_dir_rp_str.into(),
            mountinfo_prefix: None,
            xattr: backendfs_config.xattr,
            xattrmap,
            proc_sfd_rawfd: None,
            proc_mountinfo_rawfd: None,
            announce_submounts: backendfs_config.announce_submounts,
            readdirplus,
            writeback,
            allow_direct_io: backendfs_config.allow_direct_io,
            killpriv_v2: backendfs_config.killpriv_v2,
            security_label: backendfs_config.security_label,
            posix_acl: backendfs_config.posix_acl,
            // Hardcoded override (not driven by BackendFsConfig): surface
            // per-inode restore failures to the guest instead of aborting
            // the whole live migration. Upstream default is `Abort`.
            migration_on_error: MigrationOnError::GuestError,
            ..Default::default()
        };

        if backendfs_config.read_only {
            let fs = PassthroughFsRo::new(fs_cfg).map_err(|e| {
                ActivateError::ActivateVirtioFs(io::Error::other(format!(
                    "Failed to create internal ro filesystem representation: {e:?}",
                )))
            })?;
            let server = Server::new(fs, &self.backendfs_config.allowed_dirs)
                .map_err(ActivateError::InvalidServerConfig)?;
            server.set_remap_filter_enabled(self.backendfs_config.remap_filter);
            Ok(Arc::new(ServerType::PassthroughFsRo(server)))
        } else {
            let fs = PassthroughFs::new(fs_cfg).map_err(|e| {
                ActivateError::ActivateVirtioFs(io::Error::other(format!(
                    "Failed to create internal filesystem representation: {e:?}",
                )))
            })?;
            let server = Server::new(fs, &self.backendfs_config.allowed_dirs)
                .map_err(ActivateError::InvalidServerConfig)?;
            server.set_remap_filter_enabled(self.backendfs_config.remap_filter);
            Ok(Arc::new(ServerType::PassthroughFs(server)))
        }
    }

    fn prepare_backend_serialization(
        &self,
        server: &ServerType,
    ) -> std::result::Result<(), MigratableError> {
        let start = Instant::now();
        let cancel = Arc::new(AtomicBool::new(false));
        debug!("serialize prepare");
        server.prepare_serialization(cancel).map_err(|e| {
            warn!("{} preserialization failed ({:?})", self.id, e);
            MigratableError::Snapshot(anyhow!("serialize prepare failed: {:?}", e))
        })?;
        self.pre_serialization.store(true, Ordering::Release);
        info!(
            "{} preserialization success after {}(us)",
            self.id,
            start.elapsed().as_micros()
        );
        Ok(())
    }

    fn prepare_backend_serialization_if_needed(
        &self,
        server: &ServerType,
    ) -> std::result::Result<(), MigratableError> {
        if self.pre_serialization.load(Ordering::Acquire) {
            return Ok(());
        }
        self.prepare_backend_serialization(server)
    }
}

impl Drop for Fs {
    fn drop(&mut self) {
        if let Some(kill_evt) = self.common.kill_evt.take() {
            // Ignore the result because there is nothing we can do about it.
            let _ = kill_evt.write(1);
        }
    }
}

impl VirtioDevice for Fs {
    fn device_type(&self) -> u32 {
        self.common.device_type
    }

    fn queue_max_sizes(&self) -> &[u16] {
        &self.common.queue_sizes
    }

    fn features(&self) -> u64 {
        self.common.avail_features
    }

    fn ack_features(&mut self, value: u64) {
        self.common.ack_features(value)
    }

    fn read_config(&self, offset: u64, data: &mut [u8]) {
        self.read_config_from_slice(self.config.as_slice(), offset, data);
    }

    fn activate(
        &mut self,
        mem: GuestMemoryAtomic<GuestMemoryMmap>,
        interrupt_cb: Arc<dyn VirtioInterrupt>,
        mut queues: Vec<(usize, Queue, EventFd)>,
    ) -> ActivateResult {
        self.common.activate(&queues, &interrupt_cb)?;
        let server = self.init_backend_fs_server(&self.backendfs_config)?;
        if self.restore {
            if !self.back_state.is_empty() {
                let start = Instant::now();
                server
                    .deserialize_and_apply_data(self.back_state.as_ref())
                    .map_err(|e| {
                        warn!("{} deserialization failed ({:?})", self.id, e);
                        ActivateError::InvalidVirtioFsState(e)
                    })?;
                info!(
                    "{} deserialization success after {}(us)",
                    self.id,
                    start.elapsed().as_micros()
                );
            }
            self.restore = false;
        }
        self.server = Some(server.clone());
        // Fall back to serial when a restored guest already negotiated IN_ORDER.
        let in_order = (self.common.acked_features & (1 << VIRTIO_F_IN_ORDER)) != 0;
        let needs_cwd_isolation = self.backendfs_config.xattr
            || self.backendfs_config.security_label
            || self.backendfs_config.xattrmap.is_some();
        let initial_paused = self.common.paused.load(Ordering::SeqCst);
        let mut epoll_threads = Vec::new();
        for i in 0..queues.len() {
            let (_, queue, queue_evt) = queues.remove(0);
            let (kill_evt, pause_evt) = self.common.dup_eventfds();

            let rate_limiter: Option<RateLimiter> = self
                .rate_limiter_config
                .map(RateLimiterConfig::try_into)
                .transpose()
                .map_err(ActivateError::CreateRateLimiter)?;

            let cache_handler = self.cache.as_ref().map(|cache| CacheHandler {
                cache_size: cache.0.len,
                mmap_cache_addr: cache.0.host_addr,
            });
            // Only request queues (index >= 1) use the pool; queue 0 is hiprio.
            let thread_pool_size = if i > 0 && !in_order {
                self.backendfs_config.thread_pool_size
            } else {
                0
            };
            let mut handler = FsEpollHandler {
                queue_evt,
                mem: mem.clone(),
                kill_evt,
                pause_evt,
                dev_evt: self.dev_evt.try_clone().unwrap(),
                pending_dev_message: self.pending_dev_message.clone(),
                rate_limiter,
                rate_limited: std::sync::Once::new(),
                id: self.id.clone(),
                needs_cwd_isolation,
                thread_pool_size,
                ctx: FsWorkContext {
                    queue: Arc::new(Mutex::new(queue)),
                    queue_index: i as u16,
                    interrupt_cb: interrupt_cb.clone(),
                    server: server.clone(),
                    cache_handler,
                    counters: self.counters.clone(),
                },
                pool: None,
                drain_failed: self.drain_failed.clone(),
            };

            let paused = self.common.paused.clone();
            let paused_sync = self.common.paused_sync.clone();
            let (ready_tx, ready_rx) = mpsc::sync_channel::<result::Result<(), String>>(1);

            let init_res = spawn_virtio_thread(
                &format!("{}_q{}", self.id.clone(), i),
                &self.seccomp_action,
                Thread::VirtioFs,
                &mut epoll_threads,
                &self.exit_evt,
                move || handler.run(paused, paused_sync.unwrap(), initial_paused, ready_tx),
            )
            .and_then(|()| {
                ready_rx
                    .recv()
                    .map_err(|_| {
                        ActivateError::ActivateVirtioFs(io::Error::other(format!(
                            "{}_q{} exited during init",
                            self.id, i
                        )))
                    })?
                    .map_err(|e| ActivateError::ActivateVirtioFs(io::Error::other(e)))
            });

            if let Err(err) = init_res {
                self.common.epoll_threads = Some(epoll_threads);
                self.common.reset();
                return Err(err);
            }
        }

        self.common.epoll_threads = Some(epoll_threads);
        event!("virtio-device", "activated", "id", &self.id);

        Ok(())
    }

    fn reset(&mut self) -> Option<Arc<dyn VirtioInterrupt>> {
        let result = self.common.reset();
        event!("virtio-device", "reset", "id", &self.id);
        result
    }

    fn get_shm_regions(&self) -> Option<VirtioSharedMemoryList> {
        self.cache.as_ref().map(|cache| cache.0.clone())
    }

    fn set_shm_regions(
        &mut self,
        shm_regions: VirtioSharedMemoryList,
    ) -> std::result::Result<(), crate::Error> {
        if let Some(cache) = self.cache.as_mut() {
            cache.0 = shm_regions;
            Ok(())
        } else {
            Err(crate::Error::SetShmRegionsNotSupported)
        }
    }

    fn userspace_mappings(&self) -> Vec<UserspaceMapping> {
        let mut mappings = Vec::new();
        if let Some(cache) = self.cache.as_ref() {
            mappings.push(UserspaceMapping {
                host_addr: cache.0.host_addr,
                mem_slot: cache.0.mem_slot,
                addr: cache.0.addr,
                len: cache.0.len,
                mergeable: false,
            })
        }

        mappings
    }

    fn counters(&self) -> Option<HashMap<&'static str, Wrapping<u64>>> {
        let mut counters = HashMap::new();
        let ops = self.counters.total_ops.load(Ordering::Acquire);
        let (min_latency, avg_latency) = if ops > 0 {
            (
                self.counters.min_latency.load(Ordering::Acquire),
                self.counters.total_latency.load(Ordering::Acquire) / ops,
            )
        } else {
            (0, 0)
        };

        counters.insert(
            "total_bytes",
            Wrapping(self.counters.total_bytes.load(Ordering::Acquire)),
        );
        counters.insert("total_ops", Wrapping(ops));
        counters.insert("min_latency", Wrapping(min_latency));
        counters.insert(
            "max_latency",
            Wrapping(self.counters.max_latency.load(Ordering::Acquire)),
        );
        counters.insert("avg_latency", Wrapping(avg_latency));
        counters.insert(
            "limit_by_bytes",
            Wrapping(self.counters.limit_by_bytes.load(Ordering::Acquire)),
        );
        counters.insert(
            "limit_by_ops",
            Wrapping(self.counters.limit_by_ops.load(Ordering::Acquire)),
        );

        Some(counters)
    }
}

impl Pausable for Fs {
    fn pause(&mut self) -> result::Result<(), MigratableError> {
        self.common.pause()?;

        // After common.pause() returns, every per-queue epoll thread has
        // executed its `before_pause` hook and crossed the barrier. Any
        // queue that failed to drain its worker pool within
        // `PAUSE_DRAIN_TIMEOUT` will have set this flag. Aborting pause here
        // propagates upward and prevents a snapshot from being captured in an
        // inconsistent state.
        if self.drain_failed.swap(false, Ordering::SeqCst) {
            return Err(MigratableError::Pause(anyhow!(
                "Failed to drain inflight requests for fs device {} within {:?}",
                self.id,
                PAUSE_DRAIN_TIMEOUT
            )));
        }

        Ok(())
    }

    fn resume(&mut self) -> result::Result<(), MigratableError> {
        self.common.resume()
    }
}

impl Snapshottable for Fs {
    fn id(&self) -> String {
        self.id.clone()
    }

    fn snapshot(&mut self) -> std::result::Result<Snapshot, MigratableError> {
        let mut state = self.state();
        if let Some(server) = &self.server {
            self.prepare_backend_serialization_if_needed(server)?;
            let _serialization_cleanup = BackendSerializationGuard::new(&self.pre_serialization);
            let start = Instant::now();
            let result = server
                .serialize_data()
                .map_err(|e| {
                    warn!("{} serialization failed ({:?})", self.id, e);
                    MigratableError::Snapshot(anyhow!("serialize process failed: {:?}", e))
                })
                .map(|data| {
                    state.back_state = data;
                });
            result?;
            info!(
                "{} serialization success after {}(us)",
                self.id,
                start.elapsed().as_micros()
            );
        }
        Snapshot::new_from_state(&self.id(), &state)
    }
}

impl Transportable for Fs {}

impl Migratable for Fs {
    fn start_migration(&mut self) -> std::result::Result<(), MigratableError> {
        if let Some(server) = &self.server {
            self.prepare_backend_serialization(server)?;
        }

        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs;
    use std::path::{Path, PathBuf};
    use std::time::{SystemTime, UNIX_EPOCH};

    struct TestDir {
        path: PathBuf,
    }

    impl TestDir {
        fn new(name: &str) -> Self {
            let unique = SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap()
                .as_nanos();
            let path = std::env::temp_dir().join(format!(
                "virtio-devices-fs-{name}-{}-{unique}",
                std::process::id()
            ));
            fs::create_dir_all(&path).unwrap();
            Self { path }
        }

        fn path(&self) -> &Path {
            &self.path
        }
    }

    impl Drop for TestDir {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.path);
        }
    }

    #[test]
    fn backend_serialization_guard_clears_marker_on_drop() {
        let pre_serialization = AtomicBool::new(true);

        {
            let _guard = BackendSerializationGuard::new(&pre_serialization);
            assert!(pre_serialization.load(Ordering::Acquire));
        }

        assert!(!pre_serialization.load(Ordering::Acquire));
    }

    fn new_test_fs_with_pool(root: &Path, thread_pool_size: usize) -> Fs {
        let backendfs_config = BackendFsConfig {
            shared_dir: root.to_string_lossy().into_owned(),
            read_only: false,
            cache: BACKEND_FS_CACHE_NONE,
            thread_pool_size,
            ..Default::default()
        };
        let mut fs = Fs::new(
            "testfs".to_string(),
            "testfs",
            1,
            128,
            SeccompAction::Allow,
            EventFd::new(libc::EFD_NONBLOCK).unwrap(),
            false,
            None,
            &backendfs_config,
            None,
            None,
            EventFd::new(libc::EFD_NONBLOCK).unwrap(),
            Arc::new(Mutex::new(Vec::new())),
        )
        .unwrap();

        let passthrough = PassthroughFs::new(passthrough::Config {
            root_dir: root.to_string_lossy().into_owned(),
            ..Default::default()
        })
        .unwrap();
        passthrough.open_root_node().unwrap();
        fs.server = Some(Arc::new(ServerType::PassthroughFs(
            Server::new(passthrough, &Option::<Vec<String>>::None).unwrap(),
        )));
        fs
    }

    fn new_test_fs(root: &Path) -> Fs {
        new_test_fs_with_pool(root, 0)
    }

    #[test]
    fn new_devices_do_not_offer_in_order() {
        let root = TestDir::new("in-order-feature");
        for size in [0, 4] {
            let fs = new_test_fs_with_pool(root.path(), size);
            assert_eq!(fs.features() & (1 << VIRTIO_F_IN_ORDER), 0);
        }
    }

    #[test]
    fn counters_compute_min_max_avg() {
        let root = TestDir::new("counters");
        let fs = new_test_fs(root.path());

        let empty = fs.counters().unwrap();
        assert_eq!(empty["total_ops"].0, 0);
        assert_eq!(empty["min_latency"].0, 0);
        assert_eq!(empty["avg_latency"].0, 0);

        fs.counters.record_op(100, 30);
        fs.counters.record_op(200, 10);
        fs.counters.record_op(300, 50);

        let snap = fs.counters().unwrap();
        assert_eq!(snap["total_ops"].0, 3);
        assert_eq!(snap["total_bytes"].0, 600);
        assert_eq!(snap["min_latency"].0, 10);
        assert_eq!(snap["max_latency"].0, 50);
        assert_eq!(snap["avg_latency"].0, 30);
    }

    #[test]
    fn consume_read_rate_limit_handles_allow_overconsume_and_throttle() {
        let root = TestDir::new("ratelimit");
        let fs = new_test_fs(root.path());
        struct NoopInterrupt;
        impl VirtioInterrupt for NoopInterrupt {
            fn trigger(&self, _: VirtioInterruptType) -> result::Result<(), io::Error> {
                Ok(())
            }
        }
        // Bytes: 100 B/s (100 B burst), Ops: 10/s (10 burst).
        let rl = RateLimiter::new(100, 0, 1000, 10, 0, 1000).unwrap();
        let mem = GuestMemoryAtomic::new(GuestMemoryMmap::new());
        let mut handler = FsEpollHandler {
            queue_evt: EventFd::new(libc::EFD_NONBLOCK).unwrap(),
            mem,
            kill_evt: EventFd::new(libc::EFD_NONBLOCK).unwrap(),
            pause_evt: EventFd::new(libc::EFD_NONBLOCK).unwrap(),
            dev_evt: EventFd::new(libc::EFD_NONBLOCK).unwrap(),
            pending_dev_message: Arc::new(Mutex::new(Vec::new())),
            rate_limiter: Some(rl),
            rate_limited: std::sync::Once::new(),
            id: "testfs".to_string(),
            needs_cwd_isolation: false,
            thread_pool_size: 0,
            ctx: FsWorkContext {
                queue: Arc::new(Mutex::new(Queue::new(16).unwrap())),
                queue_index: 1,
                interrupt_cb: Arc::new(NoopInterrupt),
                server: fs.server.clone().unwrap(),
                cache_handler: None,
                counters: fs.counters.clone(),
            },
            pool: None,
            drain_failed: Arc::new(AtomicBool::new(false)),
        };

        assert!(matches!(
            handler.consume_read_rate_limit(None),
            RateLimitAction::Allow
        ));
        assert!(matches!(
            handler.consume_read_rate_limit(Some(60)),
            RateLimitAction::Allow
        ));
        // Requesting > bucket size (150 > 100) triggers OverConsumption -> AllowAndStop.
        assert!(matches!(
            handler.consume_read_rate_limit(Some(150)),
            RateLimitAction::AllowAndStop
        ));
        // Timer is now active -> next read throttles immediately.
        assert!(matches!(
            handler.consume_read_rate_limit(Some(10)),
            RateLimitAction::Throttle
        ));
        assert_eq!(fs.counters.limit_by_bytes.load(Ordering::Acquire), 1);
        assert_eq!(fs.counters.limit_by_ops.load(Ordering::Acquire), 1);
    }

    #[test]
    fn snapshot_prepares_backend_serialization_when_needed() {
        let root = TestDir::new("snapshot-prepare");
        let mut fs = new_test_fs(root.path());

        let snapshot = fs.snapshot().unwrap();
        let state: State = snapshot.to_state("testfs").unwrap();

        assert!(!state.back_state.is_empty());
        assert!(!fs.pre_serialization.load(Ordering::Acquire));
    }

    #[test]
    fn snapshot_reuses_started_migration_and_clears_marker() {
        let root = TestDir::new("snapshot-reuse");
        let mut fs = new_test_fs(root.path());

        fs.start_migration().unwrap();
        assert!(fs.pre_serialization.load(Ordering::Acquire));

        let snapshot = fs.snapshot().unwrap();
        let state: State = snapshot.to_state("testfs").unwrap();

        assert!(!state.back_state.is_empty());
        assert!(!fs.pre_serialization.load(Ordering::Acquire));
    }

    #[test]
    fn worker_pool_panic_does_not_leak_inflight_or_hang_drain() {
        let completed = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let completed_job = completed.clone();
        let pool = WorkerPool::new_with(
            "test_panic",
            2,
            || Ok(()),
            move |should_panic: bool| {
                if should_panic {
                    panic!("simulated guest-triggered virtiofsd panic");
                }
                completed_job.fetch_add(1, Ordering::AcqRel);
            },
        )
        .unwrap();

        pool.submit(true);
        pool.submit(false);
        pool.drain(Duration::from_secs(2)).unwrap();
        assert_eq!(completed.load(Ordering::Acquire), 1);

        // Surviving worker continues processing subsequent jobs cleanly.
        pool.submit(false);
        pool.drain(Duration::from_secs(2)).unwrap();
        assert_eq!(completed.load(Ordering::Acquire), 2);
    }

    #[test]
    fn worker_pool_drain_timeout_returns_remaining_inflight() {
        let gate = Arc::new((Mutex::new(false), Condvar::new()));
        let gate_worker = gate.clone();
        let pool = WorkerPool::new_with(
            "test_drain_timeout",
            1,
            || Ok(()),
            move |(): ()| {
                let (mu, cv) = &*gate_worker;
                let mut released = mu.lock().unwrap();
                while !*released {
                    released = cv.wait(released).unwrap();
                }
            },
        )
        .unwrap();

        pool.submit(());
        pool.submit(());

        let err = pool.drain(Duration::from_millis(50)).unwrap_err();
        assert!(err >= 1 && err <= 2, "expected 1..=2 inflight, got {err}");

        {
            let (mu, cv) = &*gate;
            *mu.lock().unwrap() = true;
            cv.notify_all();
        }

        assert!(pool.drain(Duration::from_secs(2)).is_ok());
    }

    #[test]
    fn fs_pause_returns_error_when_drain_failed_and_clears_flag() {
        let root = TestDir::new("pause-drain-failed");
        let mut fs = new_test_fs(root.path());

        fs.drain_failed.store(true, Ordering::SeqCst);
        assert!(matches!(fs.pause(), Err(MigratableError::Pause(_))));
        // Post-barrier swap(false) clears the flag so a subsequent pause succeeds.
        assert!(!fs.drain_failed.load(Ordering::SeqCst));
        assert!(fs.pause().is_ok());
    }

    #[test]
    fn worker_pool_init_failure_returns_err_and_cleans_up_workers() {
        let attempts = Arc::new(std::sync::atomic::AtomicUsize::new(0));
        let attempts_init = attempts.clone();
        let res = WorkerPool::<()>::new_with(
            "test_init_fail",
            4,
            move || {
                if attempts_init.fetch_add(1, Ordering::AcqRel) == 2 {
                    return Err(io::Error::new(
                        io::ErrorKind::PermissionDenied,
                        "mock unshare(CLONE_FS) failed",
                    ));
                }
                Ok(())
            },
            |_| {},
        );
        let err = match res {
            Ok(_) => panic!("expected WorkerPool::new_with to fail"),
            Err(err) => err,
        };
        assert_eq!(err.kind(), io::ErrorKind::PermissionDenied);
        assert_eq!(attempts.load(Ordering::Acquire), 3);
        // Drop must have shut down and joined all already-spawned workers.
        assert_eq!(Arc::strong_count(&attempts), 1);
    }

    #[test]
    fn activate_immediate_pause_resume_and_reset_with_pool() {
        struct NoopInterrupt;
        impl VirtioInterrupt for NoopInterrupt {
            fn trigger(&self, _: VirtioInterruptType) -> result::Result<(), io::Error> {
                Ok(())
            }
        }

        let root = TestDir::new("activate-pause-reset");
        let mut fs = new_test_fs_with_pool(root.path(), 4);
        fs.backendfs_config.xattr = false;
        fs.backendfs_config.security_label = false;
        fs.backendfs_config.xattrmap = None;
        let mem = GuestMemoryAtomic::new(GuestMemoryMmap::new());
        let queues = vec![
            (
                0,
                Queue::new(16).unwrap(),
                EventFd::new(libc::EFD_NONBLOCK).unwrap(),
            ),
            (
                1,
                Queue::new(16).unwrap(),
                EventFd::new(libc::EFD_NONBLOCK).unwrap(),
            ),
        ];

        fs.activate(mem, Arc::new(NoopInterrupt), queues).unwrap();
        // Immediate pause right after activate must not deadlock with pool startup.
        fs.pause().unwrap();
        fs.resume().unwrap();
        assert!(fs.reset().is_some());
        assert!(fs.common.epoll_threads.is_none());
    }
}
