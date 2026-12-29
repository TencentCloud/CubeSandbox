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

//! Shared token buckets for volume and storage limits.
//!
//! A limit of zero is off. The fast path then reads one immutable flag and
//! returns. Read and write each have their own IOPS and bandwidth bucket.
//! Bandwidth is bytes per second. A full bucket holds one second of credit.
//!
//! A request that has already started storage I/O may drive a bucket negative.
//! That debt is bounded by the requests already in flight. The next request
//! waits until the debt is repaid. Defer mode never sleeps the caller.

use std::cell::Cell;
use std::sync::Mutex;
use std::thread;
use std::time::{Duration, Instant};

use crate::core::{Error, Result};

thread_local! {
    static DEFER: Cell<bool> = const { Cell::new(false) };
    static FORCE_CHARGE: Cell<bool> = const { Cell::new(false) };
    static NO_DEFER_DEPTH: Cell<u32> = const { Cell::new(0) };
    static BUDGET_DEPTH: Cell<u32> = const { Cell::new(0) };
    static IO_STARTED: Cell<bool> = const { Cell::new(false) };
}

/// While this guard is alive, a short token wait becomes `Error::throttle`
/// instead of sleeping the caller. Frontend workers use it so other
/// connections can run. Direct callers keep the sleeping behavior.
pub struct DeferGuard;

impl DeferGuard {
    pub fn enter() -> Self {
        DEFER.with(|flag| flag.set(true));
        Self
    }
}

impl Drop for DeferGuard {
    fn drop(&mut self) {
        DEFER.with(|flag| flag.set(false));
    }
}

fn deferring() -> bool {
    DEFER.with(|flag| flag.get())
}

/// While this guard is alive, `reserve` accounts tokens via `force_charge`
/// without sleeping or returning throttle. Used when draining a stopping
/// device on a shared worker thread so other devices are never stalled.
pub struct ForceChargeGuard;

impl ForceChargeGuard {
    pub fn enter() -> Self {
        FORCE_CHARGE.with(|flag| flag.set(true));
        Self
    }
}

impl Drop for ForceChargeGuard {
    fn drop(&mut self) {
        FORCE_CHARGE.with(|flag| flag.set(false));
    }
}

fn force_charging() -> bool {
    FORCE_CHARGE.with(|flag| flag.get())
}

/// Disables deferred shared-recovery retries for the remainder of a request
/// once local mutations have already begun, preventing partial-write replays.
pub(crate) struct NoDeferGuard;

impl NoDeferGuard {
    pub(crate) fn enter() -> Self {
        NO_DEFER_DEPTH.with(|depth| depth.set(depth.get().saturating_add(1)));
        Self
    }
}

impl Drop for NoDeferGuard {
    fn drop(&mut self) {
        NO_DEFER_DEPTH.with(|depth| depth.set(depth.get().saturating_sub(1)));
    }
}

/// Returns true when the current thread is inside a frontend worker's
/// `DeferGuard` and has not entered a non-replayable write phase.
#[inline]
pub(crate) fn can_defer_shared() -> bool {
    deferring() && !force_charging() && NO_DEFER_DEPTH.with(|depth| depth.get() == 0)
}

/// Returns true when draining a stopping device on a shared worker thread
/// (`ForceChargeGuard`). Shared recovery must fail fast instead of blocking.
#[inline]
pub(crate) fn is_force_charging() -> bool {
    force_charging()
}

/// One session request. The first storage charge may wait or return throttle.
/// Later charges in the same request record debt, so a frontend that retries
/// the whole request cannot livelock on a later page.
pub struct RequestBudget;

impl RequestBudget {
    pub fn enter() -> Self {
        let depth = BUDGET_DEPTH.with(|depth| {
            let next = depth.get().saturating_add(1);
            depth.set(next);
            next
        });
        if depth == 1 {
            IO_STARTED.with(|flag| flag.set(false));
        }
        Self
    }
}

impl Drop for RequestBudget {
    fn drop(&mut self) {
        let left = BUDGET_DEPTH.with(|depth| {
            let next = depth.get().saturating_sub(1);
            depth.set(next);
            next
        });
        if left == 0 {
            IO_STARTED.with(|flag| flag.set(false));
        }
    }
}

fn in_budget() -> bool {
    BUDGET_DEPTH.with(|depth| depth.get() != 0)
}

fn io_started() -> bool {
    IO_STARTED.with(|flag| flag.get())
}

fn mark_io_started() {
    IO_STARTED.with(|flag| flag.set(true));
}

const NANOS: u64 = 1_000_000_000;

#[derive(Debug)]
struct Bucket {
    last: Instant,
    /// Negative while an in-flight request has spent credit it did not have.
    iops_tokens: i128,
    bw_tokens: i128,
}

/// One direction (read or write). `enabled` is immutable after construction.
#[repr(C, align(64))]
pub struct DirectionLimit {
    enabled: bool,
    _pad: [u8; 63],
    iops: u64,
    bandwidth: u64,
    iops_cap: i128,
    bw_cap: i128,
    state: Mutex<Bucket>,
}

/// Configured rates. Zero means that bucket is off.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct RateSpec {
    pub read_iops: u64,
    pub read_bandwidth: u64,
    pub write_iops: u64,
    pub write_bandwidth: u64,
}

impl RateSpec {
    pub fn to_limit(self) -> RwLimit {
        RwLimit::new(
            self.read_iops,
            self.read_bandwidth,
            self.write_iops,
            self.write_bandwidth,
        )
    }
}

/// Independent read and write limits.
pub struct RwLimit {
    pub read: DirectionLimit,
    pub write: DirectionLimit,
}

/// Process-wide local and shared storage limits.
pub struct StorageRateLimit {
    pub local: RwLimit,
    pub shared: RwLimit,
}

impl DirectionLimit {
    pub fn new(iops: u64, bandwidth: u64) -> Self {
        let enabled = iops != 0 || bandwidth != 0;
        let iops_cap = i128::from(iops) * i128::from(NANOS);
        let bw_cap = i128::from(bandwidth) * i128::from(NANOS);
        Self {
            enabled,
            _pad: [0; 63],
            iops,
            bandwidth,
            iops_cap,
            bw_cap,
            state: Mutex::new(Bucket {
                last: Instant::now(),
                iops_tokens: iops_cap,
                bw_tokens: bw_cap,
            }),
        }
    }

    pub fn off() -> Self {
        Self::new(0, 0)
    }

    #[inline(always)]
    pub fn is_enabled(&self) -> bool {
        self.enabled
    }

    pub fn summary(&self) -> String {
        if !self.enabled {
            return "off".to_string();
        }
        format!("iops={} bandwidth={}", self.iops, self.bandwidth)
    }

    /// Same rates, full buckets. Volumes do not share one another's tokens.
    pub fn fresh(&self) -> Self {
        Self::new(self.iops, self.bandwidth)
    }

    /// `ops` is the operation count. `bytes` is the transfer size.
    /// A disabled limit returns without taking the bucket lock.
    #[inline(always)]
    pub fn acquire(&self, ops: u64, bytes: u64) {
        if self.enabled {
            let _ = self.reserve(ops, bytes);
        }
    }

    /// Take tokens, or report how long the caller must wait.
    /// In defer mode the wait is returned and this call does not sleep.
    /// A request larger than one second of budget, while the bucket is not
    /// already in debt, is charged in full. The next reserve waits it out.
    #[inline(always)]
    pub fn reserve(&self, ops: u64, bytes: u64) -> Result<()> {
        if !self.enabled {
            return Ok(());
        }
        if force_charging() {
            self.force_charge(ops, bytes);
            return Ok(());
        }
        if !self.fits(ops, bytes) {
            if deferring() {
                return self.reserve_oversized_defer(ops, bytes);
            }
            self.acquire_slow(ops, bytes);
            return Ok(());
        }
        loop {
            match self.try_take(ops, bytes) {
                Ok(()) => return Ok(()),
                Err(wait) if deferring() => return Err(Error::throttle(wait)),
                Err(wait) => thread::sleep(wait),
            }
        }
    }

    /// Take tokens only when they are already available. Never sleeps and
    /// never records debt. Cache fills use this so a full bucket skips the copy.
    #[inline(always)]
    pub fn try_reserve(&self, ops: u64, bytes: u64) -> Result<()> {
        if !self.enabled {
            return Ok(());
        }
        if !self.fits(ops, bytes) {
            return Err(Error::throttle(Duration::from_millis(1)));
        }
        match self.try_take(ops, bytes) {
            Ok(()) => Ok(()),
            Err(wait) => Err(Error::throttle(wait)),
        }
    }

    /// Non-consuming check used by deferring callers (such as ublk `USER_COPY`
    /// writes) to avoid copying payload bytes when the bucket is already empty.
    /// Does not sleep and never subtracts tokens.
    #[inline(always)]
    pub fn peek_defer(&self, ops: u64, bytes: u64) -> Result<()> {
        if !self.enabled || force_charging() || !deferring() {
            return Ok(());
        }
        let need_iops = self.iops_cost(ops);
        let need_bytes = self.byte_cost(bytes);
        if need_iops == 0 && need_bytes == 0 {
            return Ok(());
        }
        let mut bucket = self.state.lock().unwrap_or_else(|err| err.into_inner());
        bucket.refill(self.iops, self.iops_cap, self.bandwidth, self.bw_cap);
        if !self.fits(ops, bytes) {
            let in_debt = (self.iops != 0 && bucket.iops_tokens < 0)
                || (self.bandwidth != 0 && bucket.bw_tokens < 0);
            if in_debt {
                let wait = bucket.wait_until_solvent(self.iops, self.bandwidth);
                return Err(Error::throttle(Duration::from_nanos(wait)));
            }
            return Ok(());
        }
        let iops_ok = need_iops == 0 || bucket.iops_tokens >= need_iops;
        let bw_ok = need_bytes == 0 || bucket.bw_tokens >= need_bytes;
        if iops_ok && bw_ok {
            Ok(())
        } else {
            Err(Error::throttle(Duration::from_nanos(bucket.wait_ns(
                self.iops,
                self.bandwidth,
                need_iops,
                need_bytes,
            ))))
        }
    }

    /// Account a charge inside [`RequestBudget`]. The first charge may throttle
    /// before any I/O. Later charges subtract anyway, so the request can finish.
    #[inline(always)]
    pub fn charge_request(&self, ops: u64, bytes: u64) -> Result<()> {
        if !self.enabled {
            return Ok(());
        }
        if io_started() {
            self.force_charge(ops, bytes);
            return Ok(());
        }
        self.reserve(ops, bytes)?;
        if in_budget() {
            mark_io_started();
        }
        Ok(())
    }

    /// Subtract tokens even when the bucket is empty.
    pub fn force_charge(&self, ops: u64, bytes: u64) {
        if !self.enabled {
            return;
        }
        let need_iops = self.iops_cost(ops);
        let need_bytes = self.byte_cost(bytes);
        if need_iops == 0 && need_bytes == 0 {
            return;
        }
        let mut bucket = self.state.lock().unwrap_or_else(|err| err.into_inner());
        bucket.refill(self.iops, self.iops_cap, self.bandwidth, self.bw_cap);
        bucket.iops_tokens = bucket.iops_tokens.saturating_sub(need_iops);
        bucket.bw_tokens = bucket.bw_tokens.saturating_sub(need_bytes);
    }

    pub fn refund(&self, ops: u64, bytes: u64) {
        if !self.enabled {
            return;
        }
        let mut bucket = self.state.lock().unwrap_or_else(|err| err.into_inner());
        if self.iops != 0 && ops != 0 {
            let add = i128::from(ops) * i128::from(NANOS);
            bucket.iops_tokens = bucket.iops_tokens.saturating_add(add).min(self.iops_cap);
        }
        if self.bandwidth != 0 && bytes != 0 {
            let add = i128::from(bytes) * i128::from(NANOS);
            bucket.bw_tokens = bucket.bw_tokens.saturating_add(add).min(self.bw_cap);
        }
    }

    fn fits(&self, ops: u64, bytes: u64) -> bool {
        (self.iops == 0 || ops <= self.iops) && (self.bandwidth == 0 || bytes <= self.bandwidth)
    }

    fn iops_cost(&self, ops: u64) -> i128 {
        if self.iops == 0 || ops == 0 {
            0
        } else {
            i128::from(ops) * i128::from(NANOS)
        }
    }

    fn byte_cost(&self, bytes: u64) -> i128 {
        if self.bandwidth == 0 || bytes == 0 {
            0
        } else {
            i128::from(bytes) * i128::from(NANOS)
        }
    }

    fn try_take(&self, ops: u64, bytes: u64) -> std::result::Result<(), Duration> {
        let need_iops = self.iops_cost(ops);
        let need_bytes = self.byte_cost(bytes);
        if need_iops == 0 && need_bytes == 0 {
            return Ok(());
        }
        let mut bucket = self.state.lock().unwrap_or_else(|err| err.into_inner());
        bucket.refill(self.iops, self.iops_cap, self.bandwidth, self.bw_cap);
        let iops_ok = need_iops == 0 || bucket.iops_tokens >= need_iops;
        let bw_ok = need_bytes == 0 || bucket.bw_tokens >= need_bytes;
        if iops_ok && bw_ok {
            bucket.iops_tokens -= need_iops;
            bucket.bw_tokens -= need_bytes;
            return Ok(());
        }
        Err(Duration::from_nanos(bucket.wait_ns(
            self.iops,
            self.bandwidth,
            need_iops,
            need_bytes,
        )))
    }

    /// A request bigger than the one-second cap. Defer mode either charges it
    /// once while the bucket is solvent, or waits until existing debt is gone.
    fn reserve_oversized_defer(&self, ops: u64, bytes: u64) -> Result<()> {
        let need_iops = self.iops_cost(ops);
        let need_bytes = self.byte_cost(bytes);
        let mut bucket = self.state.lock().unwrap_or_else(|err| err.into_inner());
        bucket.refill(self.iops, self.iops_cap, self.bandwidth, self.bw_cap);
        let in_debt = (self.iops != 0 && bucket.iops_tokens < 0)
            || (self.bandwidth != 0 && bucket.bw_tokens < 0);
        if in_debt {
            let wait = bucket.wait_until_solvent(self.iops, self.bandwidth);
            return Err(Error::throttle(Duration::from_nanos(wait)));
        }
        bucket.iops_tokens = bucket.iops_tokens.saturating_sub(need_iops);
        bucket.bw_tokens = bucket.bw_tokens.saturating_sub(need_bytes);
        Ok(())
    }

    #[cold]
    #[inline(never)]
    fn acquire_slow(&self, mut ops: u64, mut bytes: u64) {
        let ops_step = if self.iops == 0 {
            ops
        } else {
            self.iops.max(1)
        };
        let bw_step = if self.bandwidth == 0 {
            bytes
        } else {
            self.bandwidth.max(1)
        };
        loop {
            let take_ops = if self.iops == 0 {
                ops
            } else {
                ops.min(ops_step)
            };
            let take_bytes = if self.bandwidth == 0 {
                bytes
            } else {
                bytes.min(bw_step)
            };
            if (self.iops == 0 || take_ops == 0) && (self.bandwidth == 0 || take_bytes == 0) {
                return;
            }
            self.take(take_ops, take_bytes);
            ops = ops.saturating_sub(take_ops);
            bytes = bytes.saturating_sub(take_bytes);
            if (self.iops == 0 || ops == 0) && (self.bandwidth == 0 || bytes == 0) {
                return;
            }
        }
    }

    fn take(&self, ops: u64, bytes: u64) {
        let need_iops = self.iops_cost(ops);
        let need_bytes = self.byte_cost(bytes);
        if need_iops == 0 && need_bytes == 0 {
            return;
        }
        loop {
            let wait_ns = {
                let mut bucket = self.state.lock().unwrap_or_else(|err| err.into_inner());
                bucket.refill(self.iops, self.iops_cap, self.bandwidth, self.bw_cap);
                let iops_ok = need_iops == 0 || bucket.iops_tokens >= need_iops;
                let bw_ok = need_bytes == 0 || bucket.bw_tokens >= need_bytes;
                if iops_ok && bw_ok {
                    bucket.iops_tokens -= need_iops;
                    bucket.bw_tokens -= need_bytes;
                    return;
                }
                bucket.wait_ns(self.iops, self.bandwidth, need_iops, need_bytes)
            };
            thread::sleep(Duration::from_nanos(wait_ns));
        }
    }
}

impl Bucket {
    fn refill(&mut self, iops: u64, iops_cap: i128, bandwidth: u64, bw_cap: i128) {
        let now = Instant::now();
        let elapsed = now.saturating_duration_since(self.last).as_nanos() as u64;
        self.last = now;
        if elapsed == 0 {
            return;
        }
        if iops != 0 {
            let add = (iops as u128).saturating_mul(elapsed as u128);
            let add = i128::try_from(add).unwrap_or(i128::MAX);
            self.iops_tokens = self.iops_tokens.saturating_add(add).min(iops_cap);
        }
        if bandwidth != 0 {
            let add = (bandwidth as u128).saturating_mul(elapsed as u128);
            let add = i128::try_from(add).unwrap_or(i128::MAX);
            self.bw_tokens = self.bw_tokens.saturating_add(add).min(bw_cap);
        }
    }

    fn wait_until_solvent(&self, iops: u64, bandwidth: u64) -> u64 {
        self.wait_ns(
            iops,
            bandwidth,
            if self.iops_tokens < 0 {
                0
            } else {
                self.iops_tokens
            },
            if self.bw_tokens < 0 {
                0
            } else {
                self.bw_tokens
            },
        )
    }

    fn wait_ns(&self, iops: u64, bandwidth: u64, need_iops: i128, need_bytes: i128) -> u64 {
        let mut wait = 1_000u64;
        if iops != 0 && need_iops > self.iops_tokens {
            let deficit = need_iops.saturating_sub(self.iops_tokens).max(0) as u128;
            let nanos = deficit.div_ceil(u128::from(iops));
            wait = wait.max(nanos.min(u128::from(u64::MAX)) as u64);
        }
        if bandwidth != 0 && need_bytes > self.bw_tokens {
            let deficit = need_bytes.saturating_sub(self.bw_tokens).max(0) as u128;
            let nanos = deficit.div_ceil(u128::from(bandwidth));
            wait = wait.max(nanos.min(u128::from(u64::MAX)) as u64);
        }
        wait
    }
}

impl RwLimit {
    pub fn new(read_iops: u64, read_bandwidth: u64, write_iops: u64, write_bandwidth: u64) -> Self {
        Self {
            read: DirectionLimit::new(read_iops, read_bandwidth),
            write: DirectionLimit::new(write_iops, write_bandwidth),
        }
    }

    pub fn unlimited() -> Self {
        Self::new(0, 0, 0, 0)
    }

    pub fn fresh(&self) -> Self {
        Self {
            read: self.read.fresh(),
            write: self.write.fresh(),
        }
    }

    pub fn any(&self) -> bool {
        self.read.is_enabled() || self.write.is_enabled()
    }

    #[inline(always)]
    pub fn charge_read(&self, bytes: u64) {
        self.read.acquire(1, bytes);
    }

    #[inline(always)]
    pub fn charge_write(&self, bytes: u64) {
        self.write.acquire(1, bytes);
    }

    /// One write operation and no bytes. Flush does not move payload data.
    #[inline(always)]
    pub fn charge_flush(&self) {
        self.write.acquire(1, 0);
    }
}

impl StorageRateLimit {
    pub fn unlimited() -> Self {
        Self {
            local: RwLimit::unlimited(),
            shared: RwLimit::unlimited(),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::hint::black_box;

    #[test]
    fn disabled_acquire_does_not_wait() {
        let limit = DirectionLimit::off();
        let started = Instant::now();
        for _ in 0..100_000 {
            black_box(&limit).acquire(1, 4096);
        }
        assert!(started.elapsed() < Duration::from_millis(500));
    }

    #[test]
    fn iops_burst_then_steady_rate() {
        let limit = DirectionLimit::new(100, 0);
        let burst = Instant::now();
        for _ in 0..100 {
            limit.acquire(1, 0);
        }
        assert!(burst.elapsed() < Duration::from_millis(300));
        let paced = Instant::now();
        for _ in 0..100 {
            limit.acquire(1, 0);
        }
        let elapsed = paced.elapsed();
        assert!(elapsed >= Duration::from_millis(700), "{elapsed:?}");
        assert!(elapsed < Duration::from_secs(3), "{elapsed:?}");
    }

    #[test]
    fn bandwidth_limits_bytes() {
        let limit = DirectionLimit::new(0, 64 * 1024);
        limit.acquire(0, 64 * 1024);
        let started = Instant::now();
        limit.acquire(0, 64 * 1024);
        let elapsed = started.elapsed();
        assert!(elapsed >= Duration::from_millis(700), "{elapsed:?}");
        assert!(elapsed < Duration::from_secs(3), "{elapsed:?}");
    }

    #[test]
    fn read_and_write_buckets_are_independent() {
        let limit = RwLimit::new(20, 0, 0, 0);
        for _ in 0..20 {
            limit.charge_read(4096);
        }
        let started = Instant::now();
        for _ in 0..20 {
            limit.charge_write(4096);
        }
        assert!(started.elapsed() < Duration::from_millis(200));
    }

    #[test]
    fn fresh_volume_has_its_own_tokens() {
        let template = RwLimit::new(10, 0, 0, 0);
        let first = template.fresh();
        let second = template.fresh();
        for _ in 0..10 {
            first.charge_read(0);
        }
        let started = Instant::now();
        second.charge_read(0);
        assert!(started.elapsed() < Duration::from_millis(100));
    }

    #[test]
    fn flush_uses_write_iops_and_ignores_bandwidth() {
        let limit = RwLimit::new(0, 0, 20, 1024);
        let burst = Instant::now();
        for _ in 0..20 {
            limit.charge_flush();
        }
        assert!(burst.elapsed() < Duration::from_millis(300));
        let paced = Instant::now();
        for _ in 0..20 {
            limit.charge_flush();
        }
        let elapsed = paced.elapsed();
        assert!(elapsed >= Duration::from_millis(700), "{elapsed:?}");
    }

    #[test]
    fn defer_does_not_sleep_or_take_the_token() {
        let limit = DirectionLimit::new(10, 0);
        for _ in 0..10 {
            limit.acquire(1, 0);
        }
        let _guard = DeferGuard::enter();
        let started = Instant::now();
        let err = limit.reserve(1, 0).unwrap_err();
        assert!(
            started.elapsed() < Duration::from_millis(50),
            "{:?}",
            started.elapsed()
        );
        let wait = err.throttle_wait().unwrap();
        assert!(wait > Duration::from_millis(50), "{wait:?}");
        assert!(wait < Duration::from_millis(180), "{wait:?}");
        let again = limit.reserve(1, 0).unwrap_err().throttle_wait().unwrap();
        assert!(
            again < Duration::from_millis(180),
            "a refused wait must leave the token in the bucket, next wait {again:?}"
        );
    }

    #[test]
    fn defer_oversized_debts_once_then_waits() {
        let limit = DirectionLimit::new(0, 1024);
        let _guard = DeferGuard::enter();
        let started = Instant::now();
        limit.reserve(0, 4096).unwrap();
        assert!(started.elapsed() < Duration::from_millis(50));
        let wait = limit.reserve(0, 8192).unwrap_err().throttle_wait().unwrap();
        assert!(
            wait > Duration::from_millis(500),
            "an in-debt bucket must not take another oversized request, wait {wait:?}"
        );
    }

    #[test]
    fn refund_restores_oversized_debt() {
        let limit = DirectionLimit::new(0, 1024);
        let _guard = DeferGuard::enter();
        limit.reserve(0, 4096).unwrap();
        limit.refund(0, 4096);
        limit.reserve(0, 1024).unwrap();
        let wait = limit.reserve(0, 1).unwrap_err().throttle_wait().unwrap();
        assert!(
            wait > Duration::from_micros(500) && wait < Duration::from_millis(5),
            "refund should leave an empty bucket, one byte waits about 1ms, got {wait:?}"
        );
    }

    #[test]
    fn try_reserve_does_not_sleep_or_create_debt() {
        let limit = DirectionLimit::new(1, 0);
        let _guard = DeferGuard::enter();
        limit.try_reserve(1, 0).unwrap();
        let first = limit
            .try_reserve(1, 0)
            .unwrap_err()
            .throttle_wait()
            .unwrap();
        let again = limit
            .try_reserve(1, 0)
            .unwrap_err()
            .throttle_wait()
            .unwrap();
        assert!(first > Duration::from_millis(500), "{first:?}");
        assert!(first < Duration::from_millis(1500), "{first:?}");
        assert!(again < Duration::from_millis(1500), "{again:?}");
        let oversized = DirectionLimit::new(0, 1024);
        oversized.try_reserve(0, 4096).unwrap_err();
        oversized.reserve(0, 1024).unwrap();
    }

    #[test]
    fn charge_request_without_budget_still_defers() {
        let limit = DirectionLimit::new(4, 0);
        let _guard = DeferGuard::enter();
        for _ in 0..4 {
            limit.charge_request(1, 0).unwrap();
        }
        assert!(limit.charge_request(1, 0).unwrap_err().is_throttle());
    }

    #[test]
    fn request_budget_finishes_one_request_then_waits() {
        let limit = DirectionLimit::new(4, 0);
        let _guard = DeferGuard::enter();
        let started = Instant::now();
        {
            let _budget = RequestBudget::enter();
            for _ in 0..16 {
                limit.charge_request(1, 0).unwrap();
            }
        }
        assert!(started.elapsed() < Duration::from_millis(50));
        let wait = limit
            .charge_request(1, 0)
            .unwrap_err()
            .throttle_wait()
            .unwrap();
        assert!(
            wait > Duration::from_secs(2),
            "the next request must wait out the debt, wait {wait:?}"
        );
    }

    #[test]
    fn force_charge_guard_never_sleeps_or_throttles() {
        let limit = DirectionLimit::new(2, 0);
        for _ in 0..2 {
            limit.acquire(1, 0);
        }
        let started = Instant::now();
        {
            let _guard = ForceChargeGuard::enter();
            for _ in 0..10 {
                limit.reserve(1, 0).unwrap();
            }
        }
        assert!(
            started.elapsed() < Duration::from_millis(50),
            "force charge must not sleep, elapsed {:?}",
            started.elapsed()
        );
        let _defer = DeferGuard::enter();
        assert!(limit.reserve(1, 0).unwrap_err().is_throttle());
    }

    #[test]
    fn peek_defer_checks_without_consuming_tokens() {
        let limit = DirectionLimit::new(2, 8192);
        // Outside DeferGuard, peek_defer is a no-op.
        limit.peek_defer(1, 4096).unwrap();

        let _defer = DeferGuard::enter();
        // Repeated peeks must not consume tokens.
        for _ in 0..10 {
            limit.peek_defer(1, 4096).unwrap();
        }
        // Full 2-IOPS / 8192-byte budget is still available to reserve.
        limit.reserve(1, 4096).unwrap();
        limit.reserve(1, 4096).unwrap();
        // Now empty: peek_defer reports throttle without sleeping.
        let wait = limit
            .peek_defer(1, 4096)
            .unwrap_err()
            .throttle_wait()
            .unwrap();
        assert!(wait > Duration::ZERO);

        // Under ForceChargeGuard (detach drain), peek_defer never throttles.
        {
            let _force = ForceChargeGuard::enter();
            limit.peek_defer(1, 4096).unwrap();
        }

        // Oversized request: solvent bucket allows peek; indebted bucket throttles.
        let oversized = DirectionLimit::new(0, 1024);
        oversized.peek_defer(1, 4096).unwrap();
        oversized.reserve(1, 4096).unwrap();
        assert!(oversized.peek_defer(1, 4096).unwrap_err().is_throttle());
    }

    #[test]
    fn low_bandwidth_high_frequency_polling_does_not_starve() {
        // At 1 MiB/s, one byte takes ~953 ns. Tight polling with peek_defer and
        // try_reserve calls Bucket::refill at sub-microsecond intervals; sub-byte
        // credit must accumulate instead of being truncated to zero.
        let bw = 1024 * 1024;
        let limit = DirectionLimit::new(0, bw);
        limit.reserve(0, bw).unwrap();

        let _defer = DeferGuard::enter();
        let target = 128 * 1024; // ~125 ms at 1 MiB/s
        let started = Instant::now();
        let mut polls = 0u64;
        loop {
            polls += 1;
            let _ = limit.peek_defer(0, target);
            if limit.try_reserve(0, target).is_ok() {
                break;
            }
            assert!(
                started.elapsed() < Duration::from_secs(1),
                "low-bandwidth bucket starved under high-frequency polling after {polls} polls"
            );
        }
        let elapsed = started.elapsed();
        assert!(
            elapsed >= Duration::from_millis(80),
            "refilled too fast: {elapsed:?}"
        );
        assert!(
            elapsed < Duration::from_secs(1),
            "refilled too slowly: {elapsed:?}"
        );
    }

    #[test]
    fn low_bandwidth_concurrent_reserve_does_not_starve() {
        use std::sync::atomic::{AtomicBool, Ordering};
        use std::sync::Arc;

        let bw = 1024 * 1024;
        let limit = Arc::new(DirectionLimit::new(0, bw));
        limit.reserve(0, bw).unwrap();

        let stop_poller = Arc::new(AtomicBool::new(false));
        let poller_limit = Arc::clone(&limit);
        let poller_stop = Arc::clone(&stop_poller);
        let poller = thread::spawn(move || {
            let _defer = DeferGuard::enter();
            while !poller_stop.load(Ordering::Relaxed) {
                let _ = poller_limit.peek_defer(0, 4096);
            }
        });

        let started = Instant::now();
        let mut workers = Vec::new();
        for _ in 0..4 {
            let worker_limit = Arc::clone(&limit);
            workers.push(thread::spawn(move || {
                for _ in 0..8 {
                    worker_limit.reserve(0, 4096).unwrap();
                }
            }));
        }
        for worker in workers {
            worker.join().unwrap();
        }
        stop_poller.store(true, Ordering::Relaxed);
        poller.join().unwrap();

        // 4 workers * 8 * 4 KiB = 128 KiB -> ~125 ms at 1 MiB/s.
        let elapsed = started.elapsed();
        assert!(
            elapsed >= Duration::from_millis(80),
            "concurrent reserve finished too fast: {elapsed:?}"
        );
        assert!(
            elapsed < Duration::from_secs(2),
            "concurrent reserve starved under contention: {elapsed:?}"
        );
    }

    #[test]
    fn high_bandwidth_above_20_gbps_does_not_overflow() {
        let bw = 25 * 1024 * 1024 * 1024u64; // 25 GiB/s > u64::MAX / NANOS
        let limit = DirectionLimit::new(0, bw);
        assert_eq!(limit.bw_cap, i128::from(bw) * i128::from(NANOS));

        limit.try_reserve(0, bw).unwrap();
        limit.refund(0, bw);
        limit.try_reserve(0, bw).unwrap();

        // Extreme values must not panic or overflow in new/refill/refund/wait_ns.
        let extreme = DirectionLimit::new(u64::MAX, u64::MAX);
        assert_eq!(extreme.iops_cap, i128::from(u64::MAX) * i128::from(NANOS));
        assert_eq!(extreme.bw_cap, i128::from(u64::MAX) * i128::from(NANOS));
        extreme.try_reserve(u64::MAX, u64::MAX).unwrap();
        extreme.refund(u64::MAX, u64::MAX);
        extreme.try_reserve(1, 1).unwrap();
    }

    #[test]
    fn reserve_oversized_ops_chunks_without_infinite_loop() {
        fn reserve_bounded(label: &str, limit: DirectionLimit, ops: u64, bytes: u64) -> Duration {
            let (tx, rx) = std::sync::mpsc::sync_channel(1);
            let started = Instant::now();
            let handle = thread::spawn(move || {
                let res = limit.reserve(ops, bytes);
                let elapsed = started.elapsed();
                let _ = tx.send(res.map(|()| elapsed));
            });
            let timeout = Duration::from_secs(3);
            let elapsed = rx
                .recv_timeout(timeout)
                .unwrap_or_else(|_| {
                    panic!("{label} timed out after {timeout:?} (infinite loop in acquire_slow)")
                })
                .unwrap();
            handle.join().unwrap();
            elapsed
        }

        // IOPS-only limit with non-zero bytes and ops > self.iops:
        // 10 ops from initial burst + 5 ops paced (~500 ms).
        let elapsed = reserve_bounded("iops-only", DirectionLimit::new(10, 0), 15, 4096);
        assert!(elapsed >= Duration::from_millis(300), "{elapsed:?}");
        assert!(elapsed < Duration::from_secs(2), "{elapsed:?}");

        // Both IOPS and bandwidth exceeded simultaneously:
        // 10 ops / 1024 bytes from initial burst + 5 ops / 512 bytes paced (~500 ms).
        let elapsed = reserve_bounded("combined", DirectionLimit::new(10, 1024), 15, 1536);
        assert!(elapsed >= Duration::from_millis(300), "{elapsed:?}");
        assert!(elapsed < Duration::from_secs(2), "{elapsed:?}");
    }
}
