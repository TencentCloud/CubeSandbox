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

//! Bounded, lazily-started background preload pool for `hotpages`.
//!
//! Shared across all frontends (`nvme`, `nbd`, `ublk`) and explicit control
//! commands (`PRELOAD` / `PRELOAD_STATUS` / `PRELOAD_CANCEL`).

use std::collections::{BTreeMap, VecDeque};
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicU8, AtomicUsize, Ordering};
use std::sync::{Arc, Condvar, Mutex, Weak};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use crate::core::{Error, Result};
use crate::io_util::lock_unpoison;
use crate::observe;

use super::hotpages::HotpageEntry;
use super::store::{CubestorState, ExportSession, ImageEntry};

pub const DEFAULT_PRELOAD_THREADS: usize = 4;
pub const MAX_PRELOAD_THREADS: usize = 64;
/// Maximum logical blocks per preload work unit (256 * 4 KiB = 1 MiB).
pub const PRELOAD_CHUNK_BLOCKS: u16 = 256;
const SCRATCH_SHRINK_THRESHOLD: usize = 4 * 1024 * 1024;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct HotpagesPreloadConfig {
    /// Automatically submit async preload on `open_session` (`attach`) when
    /// the volume has `CUBESTOR_G_F_HOTPAGES` set.
    pub auto: bool,
    /// Fixed upper bound on lazily-started preload worker threads (`1..=64`).
    pub threads: usize,
    /// Maximum `tier` included in preloading (`0` = critical tier only; `255` = all).
    pub max_tier: u8,
}

impl Default for HotpagesPreloadConfig {
    fn default() -> Self {
        Self {
            auto: false,
            threads: DEFAULT_PRELOAD_THREADS,
            max_tier: 0,
        }
    }
}

impl HotpagesPreloadConfig {
    pub fn normalized(mut self) -> Self {
        self.threads = self.threads.clamp(1, MAX_PRELOAD_THREADS);
        self
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(u8)]
pub enum PreloadState {
    Idle = 0,
    Running = 1,
    Done = 2,
    Cancelled = 3,
    Failed = 4,
}

impl PreloadState {
    pub fn from_u8(v: u8) -> Self {
        match v {
            1 => Self::Running,
            2 => Self::Done,
            3 => Self::Cancelled,
            4 => Self::Failed,
            _ => Self::Idle,
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Self::Idle => "idle",
            Self::Running => "running",
            Self::Done => "done",
            Self::Cancelled => "cancelled",
            Self::Failed => "failed",
        }
    }

    pub fn is_terminal(self) -> bool {
        matches!(self, Self::Done | Self::Cancelled | Self::Failed)
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct PreloadStatus {
    pub export: String,
    pub state: PreloadState,
    pub total_blocks: u64,
    pub done_blocks: u64,
    pub loaded_blocks: u64,
    pub skipped_blocks: u64,
    pub elapsed_ms: u64,
    pub error: Option<String>,
}

impl PreloadStatus {
    pub fn idle(export: impl Into<String>) -> Self {
        Self {
            export: export.into(),
            state: PreloadState::Idle,
            total_blocks: 0,
            done_blocks: 0,
            loaded_blocks: 0,
            skipped_blocks: 0,
            elapsed_ms: 0,
            error: None,
        }
    }
}

#[derive(Copy, Clone, Debug, PartialEq, Eq)]
pub(super) struct PreloadChunk {
    pub start_block: u32,
    pub block_count: u16,
    pub tier: u8,
    pub flags: u8,
}

/// Split `HotpageEntry` records (already stably sorted by `tier` ascending)
/// up to `max_tier` into bounded `PreloadChunk` work units.
pub(super) fn build_preload_chunks(
    entries: &[HotpageEntry],
    max_tier: u8,
) -> (Vec<PreloadChunk>, u64) {
    let mut chunks = Vec::new();
    let mut total_blocks = 0u64;
    for &entry in entries {
        if entry.tier > max_tier {
            break;
        }
        let mut pos = entry.start_block;
        let mut rem = entry.block_count;
        while rem > 0 {
            let take = rem.min(PRELOAD_CHUNK_BLOCKS);
            chunks.push(PreloadChunk {
                start_block: pos,
                block_count: take,
                tier: entry.tier,
                flags: entry.flags,
            });
            total_blocks += u64::from(take);
            pos = pos.saturating_add(u32::from(take));
            rem -= take;
        }
    }
    (chunks, total_blocks)
}

pub(super) struct PreloadJob {
    pub export: String,
    state_ref: Weak<CubestorState>,
    img: Weak<ImageEntry>,
    /// Present only for explicit `PRELOAD` on an unattached volume; dropped as
    /// soon as the job finishes or is cancelled so `flock` is released promptly.
    owned_session: Mutex<Option<ExportSession>>,
    chunks: Vec<PreloadChunk>,
    total_blocks: u64,
    next_idx: AtomicUsize,
    inflight_chunks: AtomicUsize,
    done_blocks: AtomicU64,
    loaded_blocks: AtomicU64,
    skipped_blocks: AtomicU64,
    pub cancel: Arc<AtomicBool>,
    state: AtomicU8,
    started: Instant,
    finished_ms: AtomicU64,
    error: Mutex<Option<String>>,
    done_mu: Mutex<()>,
    done_cv: Condvar,
}

impl PreloadJob {
    #[allow(clippy::too_many_arguments)]
    fn new(
        export: String,
        state_ref: Weak<CubestorState>,
        img: Weak<ImageEntry>,
        owned_session: Option<ExportSession>,
        chunks: Vec<PreloadChunk>,
        total_blocks: u64,
        cancel: Arc<AtomicBool>,
    ) -> Arc<Self> {
        let initial_state = if chunks.is_empty() {
            PreloadState::Done as u8
        } else {
            PreloadState::Running as u8
        };
        let job = Arc::new(Self {
            export,
            state_ref,
            img,
            owned_session: Mutex::new(owned_session),
            chunks,
            total_blocks,
            next_idx: AtomicUsize::new(0),
            inflight_chunks: AtomicUsize::new(0),
            done_blocks: AtomicU64::new(0),
            loaded_blocks: AtomicU64::new(0),
            skipped_blocks: AtomicU64::new(0),
            cancel,
            state: AtomicU8::new(initial_state),
            started: Instant::now(),
            finished_ms: AtomicU64::new(0),
            error: Mutex::new(None),
            done_mu: Mutex::new(()),
            done_cv: Condvar::new(),
        });
        if initial_state == PreloadState::Done as u8 {
            // Drop any temporary session immediately when there are 0 chunks.
            let _ = lock_unpoison(&job.owned_session).take();
        }
        job
    }

    pub fn status(&self) -> PreloadStatus {
        let st = PreloadState::from_u8(self.state.load(Ordering::Acquire));
        let elapsed_ms = if st.is_terminal() {
            self.finished_ms.load(Ordering::Acquire)
        } else {
            self.started.elapsed().as_millis() as u64
        };
        PreloadStatus {
            export: self.export.clone(),
            state: st,
            total_blocks: self.total_blocks,
            done_blocks: self.done_blocks.load(Ordering::Acquire),
            loaded_blocks: self.loaded_blocks.load(Ordering::Acquire),
            skipped_blocks: self.skipped_blocks.load(Ordering::Acquire),
            elapsed_ms,
            error: lock_unpoison(&self.error).clone(),
        }
    }

    pub fn wait(&self, timeout: Option<Duration>) -> PreloadStatus {
        let mut guard = lock_unpoison(&self.done_mu);
        let deadline = timeout.map(|d| Instant::now() + d);
        while !PreloadState::from_u8(self.state.load(Ordering::Acquire)).is_terminal() {
            match deadline {
                Some(dl) => {
                    let now = Instant::now();
                    if now >= dl {
                        break;
                    }
                    let (g, _) = self
                        .done_cv
                        .wait_timeout(guard, dl - now)
                        .unwrap_or_else(|e| e.into_inner());
                    guard = g;
                }
                None => {
                    guard = self.done_cv.wait(guard).unwrap_or_else(|e| e.into_inner());
                }
            }
        }
        self.status()
    }

    fn finish_if_terminal(&self, target_state: PreloadState, err: Option<String>) {
        if self
            .state
            .compare_exchange(
                PreloadState::Running as u8,
                target_state as u8,
                Ordering::AcqRel,
                Ordering::Acquire,
            )
            .is_err()
        {
            return;
        }
        if let Some(msg) = err {
            let mut slot = lock_unpoison(&self.error);
            if slot.is_none() {
                *slot = Some(msg);
            }
        }
        let elapsed = self.started.elapsed().as_millis() as u64;
        self.finished_ms.store(elapsed, Ordering::Release);
        // Release any temporary owned session before notifying waiters so the
        // file lock is already released when `wait()` returns.
        let session = lock_unpoison(&self.owned_session).take();
        drop(session);
        if let Some(entry) = self.img.upgrade() {
            entry.finish_preload(target_state == PreloadState::Done);
        }
        let _g = lock_unpoison(&self.done_mu);
        self.done_cv.notify_all();
    }
}

struct PoolInner {
    stop: bool,
    active: VecDeque<Arc<PreloadJob>>,
    jobs: BTreeMap<String, Arc<PreloadJob>>,
}

struct PoolShared {
    inner: Mutex<PoolInner>,
    cv: Condvar,
}

pub(super) struct PreloadPool {
    config: HotpagesPreloadConfig,
    shared: Arc<PoolShared>,
    workers: Vec<JoinHandle<()>>,
}

impl PreloadPool {
    pub fn new(config: HotpagesPreloadConfig) -> Self {
        Self {
            config: config.normalized(),
            shared: Arc::new(PoolShared {
                inner: Mutex::new(PoolInner {
                    stop: false,
                    active: VecDeque::new(),
                    jobs: BTreeMap::new(),
                }),
                cv: Condvar::new(),
            }),
            workers: Vec::new(),
        }
    }

    pub fn config(&self) -> HotpagesPreloadConfig {
        self.config
    }

    pub fn set_config(&mut self, config: HotpagesPreloadConfig) {
        self.config = config.normalized();
    }

    fn ensure_workers(&mut self) -> Result<()> {
        if !self.workers.is_empty() {
            return Ok(());
        }
        let count = self.config.threads.clamp(1, MAX_PRELOAD_THREADS);
        for i in 0..count {
            let shared = Arc::clone(&self.shared);
            let handle = thread::Builder::new()
                .name(format!("cubestor-preload-{i}"))
                .spawn(move || preload_worker(i, shared))
                .map_err(|e| Error::from_io("spawn preload worker", e))?;
            self.workers.push(handle);
        }
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    pub fn submit(
        &mut self,
        export: String,
        state_ref: Weak<CubestorState>,
        img: Weak<ImageEntry>,
        owned_session: Option<ExportSession>,
        entries: &[HotpageEntry],
        max_tier: u8,
        cancel: Arc<AtomicBool>,
    ) -> Result<Arc<PreloadJob>> {
        let (chunks, total_blocks) = build_preload_chunks(entries, max_tier);
        let mut guard = lock_unpoison(&self.shared.inner);
        if guard.stop {
            return Err(Error::eio("preload pool is shutting down"));
        }
        if let Some(existing) = guard.jobs.get(&export) {
            if !PreloadState::from_u8(existing.state.load(Ordering::Acquire)).is_terminal() {
                if let Some(sess) = owned_session {
                    let mut slot = lock_unpoison(&existing.owned_session);
                    if slot.is_none() {
                        *slot = Some(sess);
                    }
                }
                return Ok(Arc::clone(existing));
            }
        }
        let job = PreloadJob::new(
            export.clone(),
            state_ref,
            img,
            owned_session,
            chunks,
            total_blocks,
            cancel,
        );
        guard.jobs.insert(export, Arc::clone(&job));
        let needs_workers = !job.chunks.is_empty();
        if needs_workers {
            guard.active.push_back(Arc::clone(&job));
        }
        drop(guard);

        if needs_workers {
            self.ensure_workers()?;
            self.shared.cv.notify_all();
        }
        Ok(job)
    }

    pub fn status(&self, export: &str) -> PreloadStatus {
        let guard = lock_unpoison(&self.shared.inner);
        guard
            .jobs
            .get(export)
            .map(|j| j.status())
            .unwrap_or_else(|| PreloadStatus::idle(export))
    }

    pub fn cancel(&self, export: &str) -> bool {
        let job = {
            let mut guard = lock_unpoison(&self.shared.inner);
            let job = guard
                .jobs
                .get(export)
                .filter(|j| !PreloadState::from_u8(j.state.load(Ordering::Acquire)).is_terminal())
                .cloned();
            if let Some(ref j) = job {
                j.cancel.store(true, Ordering::Release);
                guard.active.retain(|a| !Arc::ptr_eq(a, j));
            }
            job
        };
        if let Some(j) = job {
            // Release any temporary owned session immediately (without waiting
            // for slow in-flight remote reads) so `flock` is freed promptly for
            // `delete` or `reclaim`.
            let session = lock_unpoison(&j.owned_session).take();
            drop(session);
            if j.inflight_chunks.load(Ordering::Acquire) == 0 {
                j.finish_if_terminal(PreloadState::Cancelled, None);
            }
            self.shared.cv.notify_all();
            true
        } else {
            false
        }
    }

    pub fn cancel_all(&self) {
        let jobs: Vec<Arc<PreloadJob>> = {
            let mut guard = lock_unpoison(&self.shared.inner);
            guard.active.clear();
            let list: Vec<Arc<PreloadJob>> = guard
                .jobs
                .values()
                .filter(|j| !PreloadState::from_u8(j.state.load(Ordering::Acquire)).is_terminal())
                .cloned()
                .collect();
            for j in &list {
                j.cancel.store(true, Ordering::Release);
            }
            list
        };
        for j in jobs {
            let session = lock_unpoison(&j.owned_session).take();
            drop(session);
            if j.inflight_chunks.load(Ordering::Acquire) == 0 {
                j.finish_if_terminal(PreloadState::Cancelled, None);
            }
        }
        self.shared.cv.notify_all();
    }

    pub fn stop(&mut self) {
        self.cancel_all();
        {
            let mut guard = lock_unpoison(&self.shared.inner);
            guard.stop = true;
        }
        self.shared.cv.notify_all();
        for handle in self.workers.drain(..) {
            let _ = handle.join();
        }
    }
}

impl Drop for PreloadPool {
    fn drop(&mut self) {
        self.stop();
    }
}

fn preload_worker(worker_id: usize, shared: Arc<PoolShared>) {
    let _perf_worker = crate::perf::register_worker(format!("preload-w{worker_id}"));
    let mut scratch: Vec<u8> = Vec::new();
    loop {
        let (job, chunk) = {
            let mut guard = lock_unpoison(&shared.inner);
            loop {
                if guard.stop {
                    return;
                }
                let mut picked = None;
                let mut n = guard.active.len();
                while n > 0 {
                    n -= 1;
                    let Some(job) = guard.active.pop_front() else {
                        break;
                    };
                    if job.cancel.load(Ordering::Acquire) {
                        if job.inflight_chunks.load(Ordering::Acquire) == 0 {
                            job.finish_if_terminal(PreloadState::Cancelled, None);
                        }
                        continue;
                    }
                    let idx = job.next_idx.fetch_add(1, Ordering::AcqRel);
                    if idx < job.chunks.len() {
                        job.inflight_chunks.fetch_add(1, Ordering::AcqRel);
                        let chunk = job.chunks[idx];
                        if idx + 1 < job.chunks.len() {
                            guard.active.push_back(Arc::clone(&job));
                        }
                        picked = Some((job, chunk));
                        break;
                    } else if job.inflight_chunks.load(Ordering::Acquire) == 0 {
                        job.finish_if_terminal(PreloadState::Done, None);
                    }
                }
                if let Some(work) = picked {
                    break work;
                }
                if scratch.capacity() > SCRATCH_SHRINK_THRESHOLD {
                    scratch = Vec::new();
                }
                guard = shared.cv.wait(guard).unwrap_or_else(|e| e.into_inner());
            }
        };

        let mut fatal_err: Option<String> = None;
        let mut cancelled = job.cancel.load(Ordering::Acquire);
        if !cancelled {
            if let Some(state) = job.state_ref.upgrade() {
                match state.preload_chunk(&job.img, chunk, &job.cancel, &mut scratch) {
                    Ok((loaded, skipped, hit_watermark)) => {
                        job.loaded_blocks.fetch_add(loaded, Ordering::AcqRel);
                        job.skipped_blocks.fetch_add(skipped, Ordering::AcqRel);
                        job.done_blocks
                            .fetch_add(u64::from(chunk.block_count), Ordering::AcqRel);
                        if hit_watermark {
                            observe::warn(format_args!(
                                "hotpages preload {}: stopping early due to local disk watermark",
                                job.export
                            ));
                            job.cancel.store(true, Ordering::Release);
                            cancelled = true;
                        }
                    }
                    Err(err) => {
                        observe::warn(format_args!(
                            "hotpages preload {} block {}+{}: {}",
                            job.export, chunk.start_block, chunk.block_count, err.message
                        ));
                        fatal_err = Some(err.message);
                        job.cancel.store(true, Ordering::Release);
                    }
                }
            } else {
                cancelled = true;
                job.cancel.store(true, Ordering::Release);
            }
        }

        let prev_inflight = job.inflight_chunks.fetch_sub(1, Ordering::AcqRel);
        if prev_inflight == 1 {
            let exhausted = job.next_idx.load(Ordering::Acquire) >= job.chunks.len();
            if let Some(msg) = fatal_err {
                job.finish_if_terminal(PreloadState::Failed, Some(msg));
            } else if cancelled || job.cancel.load(Ordering::Acquire) {
                job.finish_if_terminal(PreloadState::Cancelled, None);
            } else if exhausted {
                job.finish_if_terminal(PreloadState::Done, None);
            }
        } else if let Some(msg) = fatal_err {
            let mut slot = lock_unpoison(&job.error);
            if slot.is_none() {
                *slot = Some(msg);
            }
        }
    }
}
