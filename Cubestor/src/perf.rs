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

//! Per-worker I/O stage latency profiling with HDR-style log-linear histograms.
//!
//! Disabled by default (`PERF_ON == false`) so normal paths pay only one
//! relaxed atomic load. When enabled, each worker thread accumulates per-stage
//! durations in thread-local storage via a nesting-aware stage stack (preventing
//! double counting across nested stages) and commits one histogram sample per
//! hit stage when a request completes, using single-writer relaxed stores with
//! zero cross-thread lock contention.

use std::cell::RefCell;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

pub const STAGE_COUNT: usize = 9;
pub const OP_COUNT: usize = 4;

/// 3-bit sub-bucket precision (<= 6.25% max bucket width):
/// - Group 0 (indices 0..8): linear [0, 1024 ns), step 128 ns
/// - Groups 1..=25 (indices 8..208): [1024 * 2^(g-1), 1024 * 2^g) ns, 8 bins each
/// - Index 208: overflow >= 2^35 ns (~34.36 s)
pub const HIST_BUCKETS: usize = 209;
const MAX_GROUP: usize = 25;
const MAX_STAGE_DEPTH: usize = 8;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(u8)]
pub enum Stage {
    Proto = 0,
    Lock = 1,
    Meta = 2,
    Local = 3,
    Shared = 4,
    Copyup = 5,
    Flush = 6,
    Throttle = 7,
    Total = 8,
}

impl Stage {
    #[inline]
    pub const fn index(self) -> usize {
        self as usize
    }

    pub const fn name(self) -> &'static str {
        STAGE_NAMES[self as usize]
    }
}

pub const STAGE_NAMES: [&str; STAGE_COUNT] = [
    "proto", "lock", "meta", "local", "shared", "copyup", "flush", "throttle", "total",
];

pub const ALL_STAGES: [Stage; STAGE_COUNT] = [
    Stage::Proto,
    Stage::Lock,
    Stage::Meta,
    Stage::Local,
    Stage::Shared,
    Stage::Copyup,
    Stage::Flush,
    Stage::Throttle,
    Stage::Total,
];

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(u8)]
pub enum OpKind {
    Read = 0,
    Write = 1,
    Flush = 2,
    Other = 3,
}

impl OpKind {
    #[inline]
    pub const fn index(self) -> usize {
        self as usize
    }

    pub const fn name(self) -> &'static str {
        OP_NAMES[self as usize]
    }

    pub fn parse(raw: &str) -> Option<Self> {
        match raw {
            "read" => Some(Self::Read),
            "write" => Some(Self::Write),
            "flush" => Some(Self::Flush),
            "other" => Some(Self::Other),
            _ => None,
        }
    }
}

pub const OP_NAMES: [&str; OP_COUNT] = ["read", "write", "flush", "other"];

pub const ALL_OPS: [OpKind; OP_COUNT] = [OpKind::Read, OpKind::Write, OpKind::Flush, OpKind::Other];

static PERF_ON: AtomicBool = AtomicBool::new(false);
static RESET_EPOCH: AtomicU64 = AtomicU64::new(0);

pub fn set_enabled(on: bool) {
    PERF_ON.store(on, Ordering::Relaxed);
}

#[inline]
pub fn enabled() -> bool {
    PERF_ON.load(Ordering::Relaxed)
}

/// Map a duration in nanoseconds to its HDR-style log-linear bucket index.
#[inline]
pub fn bucket_index(ns: u64) -> usize {
    if ns < 1024 {
        (ns >> 7) as usize
    } else {
        let msb = 63 - ns.leading_zeros() as usize;
        let group = msb - 9;
        if group > MAX_GROUP {
            HIST_BUCKETS - 1
        } else {
            let sub = ((ns >> (msb - 3)) & 7) as usize;
            group * 8 + sub
        }
    }
}

/// Return the `[lo, hi)` nanosecond bounds of bucket `idx` (`lo == hi` for overflow).
#[inline]
pub fn bucket_bounds(idx: usize) -> (u64, u64) {
    if idx < 8 {
        let lo = (idx as u64) * 128;
        (lo, lo + 128)
    } else if idx < HIST_BUCKETS - 1 {
        let group = idx / 8;
        let sub = idx % 8;
        let shift = group + 6;
        let lo = ((8 + sub) as u64) << shift;
        (lo, lo + (1u64 << shift))
    } else {
        let lo = 1u64 << 35;
        (lo, lo)
    }
}

/// Estimate percentile `pct` (0.0..=100.0) in nanoseconds from a histogram bucket array
/// using linear interpolation within the target bucket.
pub fn percentile_ns(buckets: &[u64; HIST_BUCKETS], pct: f64) -> Option<u64> {
    let total: u64 = buckets.iter().sum();
    if total == 0 {
        return None;
    }
    let rank = (total as f64) * (pct / 100.0);
    let target = (rank.ceil() as u64).clamp(1, total);
    let mut cum = 0u64;
    for (idx, &cnt) in buckets.iter().enumerate() {
        if cnt == 0 {
            continue;
        }
        let prev = cum;
        cum += cnt;
        if cum >= target {
            let (lo, hi) = bucket_bounds(idx);
            if hi <= lo {
                return Some(lo);
            }
            let frac = ((rank - prev as f64).clamp(0.0, cnt as f64)) / (cnt as f64);
            return Some(lo + (((hi - lo) as f64) * frac) as u64);
        }
    }
    None
}

struct StageHist {
    count: AtomicU64,
    total_ns: AtomicU64,
    buckets: [AtomicU64; HIST_BUCKETS],
}

impl StageHist {
    fn new() -> Self {
        Self {
            count: AtomicU64::new(0),
            total_ns: AtomicU64::new(0),
            buckets: std::array::from_fn(|_| AtomicU64::new(0)),
        }
    }

    #[inline]
    fn record_single_writer(&self, ns: u64) {
        let c = self.count.load(Ordering::Relaxed);
        self.count.store(c.wrapping_add(1), Ordering::Relaxed);
        let t = self.total_ns.load(Ordering::Relaxed);
        self.total_ns.store(t.wrapping_add(ns), Ordering::Relaxed);
        let idx = bucket_index(ns);
        let b = self.buckets[idx].load(Ordering::Relaxed);
        self.buckets[idx].store(b.wrapping_add(1), Ordering::Relaxed);
    }

    fn reset(&self) {
        self.count.store(0, Ordering::Relaxed);
        self.total_ns.store(0, Ordering::Relaxed);
        for b in &self.buckets {
            b.store(0, Ordering::Relaxed);
        }
    }
}

struct OpHists {
    stages: [StageHist; STAGE_COUNT],
}

impl OpHists {
    fn new() -> Self {
        Self {
            stages: std::array::from_fn(|_| StageHist::new()),
        }
    }

    fn reset(&self) {
        for s in &self.stages {
            s.reset();
        }
    }
}

fn alloc_ops() -> Box<[OpHists; OP_COUNT]> {
    let mut ops = Vec::with_capacity(OP_COUNT);
    for _ in 0..OP_COUNT {
        ops.push(OpHists::new());
    }
    ops.into_boxed_slice()
        .try_into()
        .unwrap_or_else(|_| unreachable!("OP_COUNT elements"))
}

#[repr(align(64))]
pub struct WorkerPerf {
    pub name: String,
    seen_epoch: AtomicU64,
    ops: OnceLock<Box<[OpHists; OP_COUNT]>>,
}

impl WorkerPerf {
    fn new(name: String) -> Self {
        Self {
            name,
            seen_epoch: AtomicU64::new(RESET_EPOCH.load(Ordering::Acquire)),
            ops: OnceLock::new(),
        }
    }

    #[inline]
    fn ops_or_init(&self) -> &[OpHists; OP_COUNT] {
        self.ops.get_or_init(alloc_ops)
    }

    fn reset_single_writer(&self) {
        if let Some(ops) = self.ops.get() {
            for op in ops.iter() {
                op.reset();
            }
        }
    }
}

fn registry() -> &'static Mutex<Vec<Arc<WorkerPerf>>> {
    static WORKERS: OnceLock<Mutex<Vec<Arc<WorkerPerf>>>> = OnceLock::new();
    WORKERS.get_or_init(|| Mutex::new(Vec::new()))
}

struct WorkerTls {
    worker: Option<Arc<WorkerPerf>>,
    active: bool,
    op: OpKind,
    stage_ns: [u64; STAGE_COUNT],
    stage_hit: [bool; STAGE_COUNT],
    stack: [(Stage, Instant); MAX_STAGE_DEPTH],
    depth: usize,
    exclusive_depth: u32,
}

impl WorkerTls {
    fn new() -> Self {
        let now = Instant::now();
        Self {
            worker: None,
            active: false,
            op: OpKind::Other,
            stage_ns: [0; STAGE_COUNT],
            stage_hit: [false; STAGE_COUNT],
            stack: [(Stage::Total, now); MAX_STAGE_DEPTH],
            depth: 0,
            exclusive_depth: 0,
        }
    }

    #[inline]
    fn start_request(&mut self, op: OpKind) -> bool {
        if self.worker.is_none() {
            return false;
        }
        self.active = true;
        self.op = op;
        self.stage_ns = [0; STAGE_COUNT];
        self.stage_hit = [false; STAGE_COUNT];
        self.depth = 0;
        self.exclusive_depth = 0;
        true
    }

    #[inline]
    fn add_stage_ns(&mut self, stage: Stage, ns: u64) {
        let idx = stage.index();
        self.stage_ns[idx] = self.stage_ns[idx].saturating_add(ns);
        self.stage_hit[idx] = true;
    }

    #[inline]
    fn push_stage(&mut self, stage: Stage, exclusive: bool) -> bool {
        if !self.active || self.exclusive_depth > 0 || self.depth >= MAX_STAGE_DEPTH {
            return false;
        }
        let now = Instant::now();
        if self.depth > 0 {
            let (parent, parent_start) = self.stack[self.depth - 1];
            let delta = now.saturating_duration_since(parent_start).as_nanos() as u64;
            self.add_stage_ns(parent, delta);
        }
        self.stack[self.depth] = (stage, now);
        self.depth += 1;
        if exclusive {
            self.exclusive_depth += 1;
        }
        true
    }

    #[inline]
    fn pop_stage(&mut self, exclusive: bool) {
        if exclusive {
            self.exclusive_depth = self.exclusive_depth.saturating_sub(1);
        }
        if !self.active || self.depth == 0 {
            return;
        }
        let now = Instant::now();
        self.depth -= 1;
        let (stage, start) = self.stack[self.depth];
        let delta = now.saturating_duration_since(start).as_nanos() as u64;
        self.add_stage_ns(stage, delta);
        if self.depth > 0 {
            self.stack[self.depth - 1].1 = now;
        }
    }

    fn finish_request(&mut self, total_ns: u64) {
        if !self.active {
            return;
        }
        let now = Instant::now();
        while self.depth > 0 {
            self.depth -= 1;
            let (stage, start) = self.stack[self.depth];
            let delta = now.saturating_duration_since(start).as_nanos() as u64;
            self.add_stage_ns(stage, delta);
        }
        self.exclusive_depth = 0;
        self.active = false;
        self.add_stage_ns(Stage::Total, total_ns);
        self.publish_stages();
    }

    fn publish_stages(&self) {
        if let Some(worker) = &self.worker {
            let epoch = RESET_EPOCH.load(Ordering::Acquire);
            let needs_reset = worker.seen_epoch.load(Ordering::Relaxed) != epoch;
            if needs_reset {
                worker.reset_single_writer();
            }
            let op_hists = &worker.ops_or_init()[self.op.index()];
            for s in 0..STAGE_COUNT {
                if self.stage_hit[s] {
                    op_hists.stages[s].record_single_writer(self.stage_ns[s]);
                }
            }
            if needs_reset {
                worker.seen_epoch.store(epoch, Ordering::Release);
            }
        }
    }

    fn cancel_request(&mut self) -> (u64, u64) {
        if !self.active {
            return (0, 0);
        }
        let now = Instant::now();
        while self.depth > 0 {
            self.depth -= 1;
            let (stage, start) = self.stack[self.depth];
            let delta = now.saturating_duration_since(start).as_nanos() as u64;
            self.add_stage_ns(stage, delta);
        }
        self.exclusive_depth = 0;
        self.active = false;
        (
            self.stage_ns[Stage::Proto.index()],
            self.stage_ns[Stage::Throttle.index()],
        )
    }
}

thread_local! {
    static TLS: RefCell<WorkerTls> = RefCell::new(WorkerTls::new());
}

/// A ublk batch has already finished each read's request guard. Record its
/// cache work without counting a second request or charging the next I/O.
pub(crate) fn record_batched_copyup(elapsed: std::time::Duration) {
    TLS.with(|cell| {
        let mut tls = cell.borrow_mut();
        if !tls.active && tls.start_request(OpKind::Read) {
            tls.add_stage_ns(Stage::Copyup, elapsed.as_nanos() as u64);
            tls.active = false;
            tls.publish_stages();
        }
    });
}

/// RAII registration of a worker thread in the global perf table.
pub struct WorkerGuard {
    worker: Arc<WorkerPerf>,
}

impl Drop for WorkerGuard {
    fn drop(&mut self) {
        let _ = TLS.try_with(|cell| {
            let mut tls = cell.borrow_mut();
            tls.active = false;
            tls.depth = 0;
            tls.exclusive_depth = 0;
            tls.worker = None;
        });
        let mut workers = registry().lock().unwrap_or_else(|e| e.into_inner());
        workers.retain(|w| !Arc::ptr_eq(w, &self.worker));
    }
}

/// Register the current thread as a perf-tracked worker.
pub fn register_worker(name: impl Into<String>) -> WorkerGuard {
    let worker = Arc::new(WorkerPerf::new(name.into()));
    {
        let mut workers = registry().lock().unwrap_or_else(|e| e.into_inner());
        workers.push(Arc::clone(&worker));
    }
    TLS.with(|cell| {
        let mut tls = cell.borrow_mut();
        tls.worker = Some(Arc::clone(&worker));
        tls.active = false;
        tls.depth = 0;
        tls.exclusive_depth = 0;
    });
    WorkerGuard { worker }
}

/// Saved timing state carried across a rate-limit defer or multi-PDU write.
#[derive(Clone, Copy, Debug)]
pub struct DeferredPerf {
    pub origin: Instant,
    pub proto_ns: u64,
    pub throttle_ns: u64,
    pub parked_at: Option<Instant>,
}

/// RAII guard for one frontend I/O request on the current worker thread.
pub struct RequestGuard {
    origin: Option<Instant>,
    done: bool,
}

impl RequestGuard {
    #[inline]
    pub fn inactive() -> Self {
        Self {
            origin: None,
            done: true,
        }
    }

    #[inline]
    pub fn set_op(&mut self, op: OpKind) {
        if self.origin.is_none() || self.done {
            return;
        }
        TLS.with(|cell| {
            let mut tls = cell.borrow_mut();
            if tls.active {
                tls.op = op;
            }
        });
    }

    #[inline]
    pub fn add_stage(&mut self, stage: Stage, dur: Duration) {
        if self.origin.is_none() || self.done {
            return;
        }
        TLS.with(|cell| {
            let mut tls = cell.borrow_mut();
            if tls.active {
                tls.add_stage_ns(stage, dur.as_nanos() as u64);
            }
        });
    }

    /// Cancel this request without recording samples (e.g. connection closed or non-IO command).
    #[inline]
    pub fn cancel(&mut self) {
        if self.done {
            return;
        }
        self.done = true;
        if self.origin.is_some() {
            TLS.with(|cell| {
                cell.borrow_mut().cancel_request();
            });
        }
    }

    /// Suspend this request when parked by rate limiting (records throttle wait on resume).
    pub fn suspend_for_throttle(&mut self) -> Option<DeferredPerf> {
        if self.done {
            return None;
        }
        self.done = true;
        let origin = self.origin?;
        let (proto_ns, throttle_ns) = TLS.with(|cell| cell.borrow_mut().cancel_request());
        Some(DeferredPerf {
            origin,
            proto_ns,
            throttle_ns,
            parked_at: Some(Instant::now()),
        })
    }

    /// Merge saved timing from an earlier PDU of the same request (e.g. NVMe R2T/H2C).
    pub fn merge_deferred(&mut self, prior: DeferredPerf) {
        if self.origin.is_none() || self.done {
            return;
        }
        self.origin = Some(prior.origin);
        TLS.with(|cell| {
            let mut tls = cell.borrow_mut();
            if tls.active {
                if prior.proto_ns > 0 {
                    tls.add_stage_ns(Stage::Proto, prior.proto_ns);
                }
                if prior.throttle_ns > 0 {
                    tls.add_stage_ns(Stage::Throttle, prior.throttle_ns);
                }
            }
        });
    }

    /// Suspend a multi-PDU request (e.g. NVMe write waiting for H2CData) without marking throttle.
    pub fn suspend_for_data(&mut self) -> Option<DeferredPerf> {
        if self.done {
            return None;
        }
        self.done = true;
        let origin = self.origin?;
        let (proto_ns, throttle_ns) = TLS.with(|cell| cell.borrow_mut().cancel_request());
        Some(DeferredPerf {
            origin,
            proto_ns,
            throttle_ns,
            parked_at: None,
        })
    }

    /// Commit accumulated stage timings and total latency to this worker's histograms.
    #[inline]
    pub fn finish(mut self) {
        self.finish_inner();
    }

    #[inline]
    fn finish_inner(&mut self) {
        if self.done {
            return;
        }
        self.done = true;
        if let Some(origin) = self.origin {
            let total_ns = origin.elapsed().as_nanos() as u64;
            TLS.with(|cell| {
                cell.borrow_mut().finish_request(total_ns);
            });
        }
    }
}

impl Drop for RequestGuard {
    #[inline]
    fn drop(&mut self) {
        self.finish_inner();
    }
}

/// Begin profiling a frontend request on the current worker thread.
#[inline]
pub fn begin_request(op: OpKind) -> RequestGuard {
    if !enabled() {
        return RequestGuard::inactive();
    }
    let started = TLS.with(|cell| cell.borrow_mut().start_request(op));
    if !started {
        return RequestGuard::inactive();
    }
    RequestGuard {
        origin: Some(Instant::now()),
        done: false,
    }
}

/// Resume profiling a previously suspended request (after throttle defer or multi-PDU data).
pub fn resume_request(op: OpKind, deferred: Option<DeferredPerf>) -> RequestGuard {
    if !enabled() {
        return RequestGuard::inactive();
    }
    let started = TLS.with(|cell| cell.borrow_mut().start_request(op));
    if !started {
        return RequestGuard::inactive();
    }
    let origin = match deferred {
        Some(d) => {
            let wait_ns = d
                .parked_at
                .map(|t| t.elapsed().as_nanos() as u64)
                .unwrap_or(0);
            let total_throttle = d.throttle_ns.saturating_add(wait_ns);
            TLS.with(|cell| {
                let mut tls = cell.borrow_mut();
                if d.proto_ns > 0 {
                    tls.add_stage_ns(Stage::Proto, d.proto_ns);
                }
                if total_throttle > 0 {
                    tls.add_stage_ns(Stage::Throttle, total_throttle);
                }
            });
            d.origin
        }
        None => Instant::now(),
    };
    RequestGuard {
        origin: Some(origin),
        done: false,
    }
}

/// RAII guard for a single execution stage within an active request.
pub struct StageGuard {
    active: bool,
    exclusive: bool,
}

impl StageGuard {
    #[inline]
    const fn inactive() -> Self {
        Self {
            active: false,
            exclusive: false,
        }
    }
}

impl Drop for StageGuard {
    #[inline]
    fn drop(&mut self) {
        if !self.active {
            return;
        }
        let exclusive = self.exclusive;
        TLS.with(|cell| {
            cell.borrow_mut().pop_stage(exclusive);
        });
    }
}

/// Enter a stage on the current worker thread. Nested stages pause their parent so
/// durations stay mutually exclusive.
#[inline]
pub fn enter_stage(stage: Stage) -> StageGuard {
    if !enabled() {
        return StageGuard::inactive();
    }
    let active = TLS.with(|cell| cell.borrow_mut().push_stage(stage, false));
    StageGuard {
        active,
        exclusive: false,
    }
}

/// Enter an exclusive stage (such as `Copyup` or `Flush`). All inner stages entered
/// before this guard drops are ignored so the entire duration stays attributed here.
#[inline]
pub fn enter_exclusive_stage(stage: Stage) -> StageGuard {
    if !enabled() {
        return StageGuard::inactive();
    }
    let active = TLS.with(|cell| cell.borrow_mut().push_stage(stage, true));
    StageGuard {
        active,
        exclusive: true,
    }
}

pub fn reset_all() {
    RESET_EPOCH.fetch_add(1, Ordering::Release);
}

/// Render a control-socket snapshot of all workers' stage histograms.
pub fn control_snapshot(op_filter: Option<OpKind>) -> String {
    let epoch = RESET_EPOCH.load(Ordering::Acquire);
    let workers: Vec<Arc<WorkerPerf>> = {
        let guard = registry().lock().unwrap_or_else(|e| e.into_inner());
        guard.clone()
    };
    let mut out = String::with_capacity(4096);
    out.push_str("ok\n");
    out.push_str(if enabled() {
        "enabled 1\n"
    } else {
        "enabled 0\n"
    });
    for w in &workers {
        out.push_str("worker ");
        out.push_str(&w.name);
        out.push('\n');
        if w.seen_epoch.load(Ordering::Acquire) != epoch {
            continue;
        }
        let Some(ops) = w.ops.get() else {
            continue;
        };
        for op in ALL_OPS {
            if let Some(want) = op_filter {
                if op != want {
                    continue;
                }
            }
            let op_hists = &ops[op.index()];
            let mut emitted_op = false;
            for stage in ALL_STAGES {
                let hist = &op_hists.stages[stage.index()];
                let count = hist.count.load(Ordering::Relaxed);
                if count == 0 {
                    continue;
                }
                if !emitted_op {
                    out.push_str("op ");
                    out.push_str(op.name());
                    out.push('\n');
                    emitted_op = true;
                }
                let total_ns = hist.total_ns.load(Ordering::Relaxed);
                out.push_str("stage ");
                out.push_str(stage.name());
                out.push_str(" count=");
                out.push_str(&count.to_string());
                out.push_str(" total_ns=");
                out.push_str(&total_ns.to_string());
                out.push_str(" bins=");
                let mut first = true;
                for (idx, cell) in hist.buckets.iter().enumerate() {
                    let v = cell.load(Ordering::Relaxed);
                    if v == 0 {
                        continue;
                    }
                    if !first {
                        out.push(',');
                    }
                    first = false;
                    out.push_str(&idx.to_string());
                    out.push(':');
                    out.push_str(&v.to_string());
                }
                out.push('\n');
            }
        }
    }
    out.push_str("end\n");
    out
}

/// Map NBD command opcode onto `OpKind`.
#[inline]
pub fn op_from_nbd(cmd: u16) -> OpKind {
    match cmd {
        0 => OpKind::Read,
        1 => OpKind::Write,
        3 => OpKind::Flush,
        _ => OpKind::Other,
    }
}

/// Map NVMe I/O opcode onto `OpKind`.
#[inline]
pub fn op_from_nvme(opcode: u8) -> OpKind {
    match opcode {
        0x02 => OpKind::Read,
        0x01 => OpKind::Write,
        0x00 => OpKind::Flush,
        _ => OpKind::Other,
    }
}

/// Map ublk I/O op onto `OpKind`.
#[inline]
pub fn op_from_ublk(op: u32) -> OpKind {
    match op {
        0 => OpKind::Read,
        1 => OpKind::Write,
        2 => OpKind::Flush,
        _ => OpKind::Other,
    }
}

#[cfg(test)]
pub(crate) fn test_lock() -> std::sync::MutexGuard<'static, ()> {
    static LOCK: OnceLock<Mutex<()>> = OnceLock::new();
    LOCK.get_or_init(|| Mutex::new(()))
        .lock()
        .unwrap_or_else(|e| e.into_inner())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn bucket_index_and_bounds_are_consistent_across_range() {
        for &ns in &[
            0u64,
            1,
            127,
            128,
            1023,
            1024,
            1151,
            1152,
            2047,
            2048,
            10_000,
            100_000,
            1_000_000,
            50_000_000,
            (1u64 << 35) - 1,
        ] {
            let idx = bucket_index(ns);
            assert!(idx < HIST_BUCKETS - 1, "ns={ns} idx={idx}");
            let (lo, hi) = bucket_bounds(idx);
            assert!(ns >= lo && ns < hi, "ns={ns} idx={idx} bounds=[{lo}, {hi})");
        }
        assert_eq!(bucket_index(1u64 << 35), HIST_BUCKETS - 1);
        assert_eq!(bucket_index(u64::MAX), HIST_BUCKETS - 1);
        let (lo, hi) = bucket_bounds(HIST_BUCKETS - 1);
        assert_eq!(lo, 1u64 << 35);
        assert_eq!(hi, lo);
    }

    #[test]
    fn percentile_tracks_known_distribution_and_is_monotonic() {
        let mut buckets = [0u64; HIST_BUCKETS];
        for i in 1..=1000u64 {
            // 1us..=1000us
            buckets[bucket_index(i * 1000)] += 1;
        }
        let p50 = percentile_ns(&buckets, 50.0).unwrap();
        let p90 = percentile_ns(&buckets, 90.0).unwrap();
        let p99 = percentile_ns(&buckets, 99.0).unwrap();
        assert!(p50 <= p90 && p90 <= p99, "p50={p50} p90={p90} p99={p99}");
        // Within 7% of true 500us, 900us, 990us.
        assert!((465_000..=535_000).contains(&p50), "p50={p50}");
        assert!((840_000..=960_000).contains(&p90), "p90={p90}");
        assert!((925_000..=1_055_000).contains(&p99), "p99={p99}");
    }

    #[test]
    fn nested_and_exclusive_stages_stay_mutually_exclusive() {
        let _guard = test_lock();
        let prev = enabled();
        set_enabled(true);
        let _worker = register_worker("test-w0");
        {
            let _req = begin_request(OpKind::Read);
            {
                let _meta = enter_stage(Stage::Meta);
                std::thread::sleep(Duration::from_millis(2));
                {
                    let _shared = enter_stage(Stage::Shared);
                    std::thread::sleep(Duration::from_millis(2));
                }
            }
            {
                let _copyup = enter_exclusive_stage(Stage::Copyup);
                {
                    // Must be ignored while inside exclusive Copyup stage.
                    let _ignored_lock = enter_stage(Stage::Lock);
                    let _ignored_local = enter_stage(Stage::Local);
                    std::thread::sleep(Duration::from_millis(2));
                }
            }
        }
        let snap = control_snapshot(Some(OpKind::Read));
        assert!(snap.contains("worker test-w0\n"), "{snap}");
        assert!(snap.contains("stage meta count=1 "), "{snap}");
        assert!(snap.contains("stage shared count=1 "), "{snap}");
        assert!(snap.contains("stage copyup count=1 "), "{snap}");
        assert!(snap.contains("stage total count=1 "), "{snap}");
        assert!(!snap.contains("stage lock "), "{snap}");
        assert!(!snap.contains("stage local "), "{snap}");
        set_enabled(prev);
    }

    #[test]
    fn suspended_throttle_records_wait_on_resume() {
        let _guard = test_lock();
        let prev = enabled();
        set_enabled(true);
        let _worker = register_worker("test-w-throttle");
        let deferred = {
            let mut req = begin_request(OpKind::Write);
            req.add_stage(Stage::Proto, Duration::from_micros(50));
            req.suspend_for_throttle()
        };
        assert!(deferred.is_some());
        std::thread::sleep(Duration::from_millis(2));
        {
            let _req = resume_request(OpKind::Write, deferred);
            let _local = enter_stage(Stage::Local);
            std::thread::sleep(Duration::from_millis(1));
        }
        let snap = control_snapshot(Some(OpKind::Write));
        assert!(snap.contains("stage proto count=1 "), "{snap}");
        assert!(snap.contains("stage throttle count=1 "), "{snap}");
        assert!(snap.contains("stage local count=1 "), "{snap}");
        assert!(snap.contains("stage total count=1 "), "{snap}");
        set_enabled(prev);
    }

    #[test]
    fn reset_all_clears_idle_and_active_workers_without_resurrection() {
        let _guard = test_lock();
        let prev = enabled();
        set_enabled(true);
        let _worker = register_worker("test-w-reset");
        for _ in 0..5 {
            let _req = begin_request(OpKind::Read);
            let _local = enter_stage(Stage::Local);
        }
        let before = control_snapshot(Some(OpKind::Read));
        assert!(before.contains("stage total count=5 "), "{before}");

        reset_all();
        // Idle worker immediately reports empty after epoch bump.
        let cleared = control_snapshot(Some(OpKind::Read));
        assert!(cleared.contains("worker test-w-reset\n"), "{cleared}");
        assert!(!cleared.contains("stage total "), "{cleared}");

        // Next request lazily zeroes old bins on the owning worker thread,
        // so pre-reset counts are never resurrected.
        {
            let _req = begin_request(OpKind::Read);
            let _local = enter_stage(Stage::Local);
        }
        let after = control_snapshot(Some(OpKind::Read));
        assert!(after.contains("stage local count=1 "), "{after}");
        assert!(after.contains("stage total count=1 "), "{after}");
        set_enabled(prev);
    }

    #[test]
    fn worker_histograms_are_lazily_allocated_only_when_perf_records() {
        let _guard = test_lock();
        let prev = enabled();
        set_enabled(false);
        let worker = register_worker("test-w-lazy");
        {
            let _req = begin_request(OpKind::Read);
            let _local = enter_stage(Stage::Local);
        }
        assert!(worker.worker.ops.get().is_none());
        let off_snap = control_snapshot(None);
        assert!(off_snap.contains("worker test-w-lazy\n"), "{off_snap}");
        assert!(!off_snap.contains("stage total "), "{off_snap}");

        set_enabled(true);
        {
            let _req = begin_request(OpKind::Read);
            let _local = enter_stage(Stage::Local);
        }
        assert!(worker.worker.ops.get().is_some());
        let on_snap = control_snapshot(Some(OpKind::Read));
        assert!(on_snap.contains("stage local count=1 "), "{on_snap}");
        assert!(on_snap.contains("stage total count=1 "), "{on_snap}");
        set_enabled(prev);
    }
}
