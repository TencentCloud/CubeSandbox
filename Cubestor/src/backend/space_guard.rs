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

//! Local free-space reserve guard shared by `overlay` and `local` backends.
//!
//! Periodically probes `fstatvfs` on the local directory (1s while healthy,
//! 200ms while low, plus an early inline probe on large write bursts) and
//! defers incoming writes via `Error::throttle` when available space falls
//! below `local-space-reserve`, letting the frontend timer wheel retry until
//! space recovers, `local-nospace-retry-timeout` expires, or the device stops.

use std::io;
use std::os::fd::{AsRawFd, OwnedFd, RawFd};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Condvar, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use crate::core::{Error, Result};
use crate::observe;

/// Default `local-space-reserve` when omitted: 100 MiB (capped at 5% of
/// filesystem total capacity, and below `reclaim-low` when `reclaim = 2`).
pub const DEFAULT_LOCAL_SPACE_RESERVE_BYTES: u64 = 100 * 1024 * 1024;

const DEFAULT_RESERVE_MAX_PERCENT_DIVISOR: u64 = 20; // 5%
const NORMAL_POLL_INTERVAL: Duration = Duration::from_secs(1);
const LOW_POLL_INTERVAL: Duration = Duration::from_millis(200);
const MIN_DEFER_WAIT: Duration = Duration::from_millis(50);
const MAX_BURST_CHECK_BYTES: u64 = 32 * 1024 * 1024;
const MIN_BURST_CHECK_BYTES: u64 = 4096;

#[derive(Clone, Copy, Debug, PartialEq, Eq, Default)]
pub struct LocalSpaceReserveSettings {
    /// `None` uses the automatic default (`min(100 MiB, 5% of fs total)`,
    /// capped below `reclaim-low` when overlay `reclaim = 2` is active).
    /// `Some(0)` disables the guard explicitly.
    /// `Some(n)` enforces an exact reserve of `n` bytes.
    pub reserve_bytes: Option<u64>,
    /// Maximum seconds to keep deferring writes while space stays below the
    /// reserve. `0` retries until space recovers or shutdown/drain begins.
    pub retry_timeout_secs: u64,
}

impl LocalSpaceReserveSettings {
    pub fn disabled() -> Self {
        Self {
            reserve_bytes: Some(0),
            retry_timeout_secs: 0,
        }
    }

    pub(crate) fn validate_reclaim_low(self, low: u64) -> std::result::Result<(), String> {
        if let Some(reserve) = self.reserve_bytes {
            if reserve > 0 && reserve >= low {
                return Err(format!(
                    "local-space-reserve ({reserve} bytes) must be smaller than reclaim-low ({low} bytes) when reclaim=2"
                ));
            }
        }
        Ok(())
    }

    pub(crate) fn resolve(self, total_bytes: u64, reclaim_low_bytes: Option<u64>) -> Result<u64> {
        if self.reserve_bytes == Some(0) {
            return Ok(0);
        }
        if total_bytes == 0 {
            return Err(Error::einval(
                "could not determine the local filesystem size",
            ));
        }
        if let Some(reserve) = self.reserve_bytes {
            if reserve >= total_bytes {
                return Err(Error::einval(format!(
                    "local-space-reserve ({reserve} bytes) must be smaller than local filesystem capacity ({total_bytes} bytes)"
                )));
            }
            if let Some(low) = reclaim_low_bytes {
                self.validate_reclaim_low(low).map_err(Error::einval)?;
            }
            return Ok(reserve);
        }
        let default = DEFAULT_LOCAL_SPACE_RESERVE_BYTES
            .min(total_bytes / DEFAULT_RESERVE_MAX_PERCENT_DIVISOR);
        Ok(reclaim_low_bytes.map_or(default, |low| default.min(low / 2)))
    }
}

fn fstatvfs_fd(fd: RawFd) -> io::Result<libc::statvfs> {
    // SAFETY: `libc::statvfs` is a plain C struct initialized by `fstatvfs` below.
    let mut stat: libc::statvfs = unsafe { std::mem::zeroed() };
    // SAFETY: `fd` is an open directory descriptor owned by the caller.
    if unsafe { libc::fstatvfs(fd, &mut stat) } != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(stat)
}

#[allow(clippy::unnecessary_cast)]
fn statvfs_block_size(stat: &libc::statvfs) -> u64 {
    if stat.f_frsize > 0 {
        stat.f_frsize as u64
    } else {
        stat.f_bsize as u64
    }
}

#[allow(clippy::unnecessary_cast)]
pub(crate) fn fd_total_bytes(fd: RawFd) -> io::Result<u64> {
    let stat = fstatvfs_fd(fd)?;
    Ok((stat.f_blocks as u64).saturating_mul(statvfs_block_size(&stat)))
}

#[allow(clippy::unnecessary_cast)]
fn fd_available_bytes(fd: RawFd) -> io::Result<u64> {
    let stat = fstatvfs_fd(fd)?;
    Ok((stat.f_bavail as u64).saturating_mul(statvfs_block_size(&stat)))
}

type ProbeFn = Arc<dyn Fn() -> io::Result<u64> + Send + Sync>;

struct GuardState {
    low_since: Option<Instant>,
    last_avail: Option<u64>,
    next_probe_at: Instant,
    timed_out_logged: bool,
    probe_err_logged: bool,
    stop: bool,
}

struct GuardCore {
    label: String,
    reserve_bytes: u64,
    timeout: Option<Duration>,
    normal_interval: Duration,
    low_interval: Duration,
    burst_threshold: u64,
    is_low: AtomicBool,
    written_since_probe: AtomicU64,
    probe: ProbeFn,
    /// Serializes `(self.probe)()` + state commit so concurrent background and
    /// burst probes can never overwrite a newer sample with an older one.
    probe_lock: Mutex<()>,
    state: Mutex<GuardState>,
    wake: Condvar,
}

impl GuardCore {
    fn probe_once(&self) {
        let _probe_guard = self.probe_lock.lock().unwrap_or_else(|e| e.into_inner());
        self.written_since_probe.store(0, Ordering::Relaxed);
        let sampled = (self.probe)();
        let now = Instant::now();
        let mut entered_low = false;
        {
            let mut st = self.state.lock().unwrap_or_else(|e| e.into_inner());
            match sampled {
                Ok(avail) => {
                    st.last_avail = Some(avail);
                    st.probe_err_logged = false;
                    if avail < self.reserve_bytes {
                        st.next_probe_at = now + self.low_interval;
                        if st.low_since.is_none() {
                            st.low_since = Some(now);
                            st.timed_out_logged = false;
                            entered_low = true;
                            self.is_low.store(true, Ordering::Release);
                            observe::warn(format_args!(
                                "local space low on {}: available={} reserve={} timeout_secs={}",
                                self.label,
                                avail,
                                self.reserve_bytes,
                                self.timeout.map_or(0, |d| d.as_secs()),
                            ));
                        }
                    } else {
                        st.next_probe_at = now + self.normal_interval;
                        if let Some(since) = st.low_since.take() {
                            st.timed_out_logged = false;
                            self.is_low.store(false, Ordering::Release);
                            observe::info(format_args!(
                                "local space recovered on {}: available={} reserve={} paused_ms={}",
                                self.label,
                                avail,
                                self.reserve_bytes,
                                now.saturating_duration_since(since).as_millis(),
                            ));
                        }
                    }
                }
                Err(err) => {
                    let interval = if st.low_since.is_some() {
                        self.low_interval
                    } else {
                        self.normal_interval
                    };
                    st.next_probe_at = now + interval;
                    if !st.probe_err_logged {
                        st.probe_err_logged = true;
                        observe::warn(format_args!(
                            "local space probe failed on {}: {err}",
                            self.label
                        ));
                    }
                }
            }
        }
        if entered_low {
            self.wake.notify_all();
        }
    }

    fn run_probe_loop(self: Arc<Self>) {
        loop {
            {
                let mut st = self.state.lock().unwrap_or_else(|e| e.into_inner());
                loop {
                    if st.stop {
                        return;
                    }
                    let now = Instant::now();
                    if now >= st.next_probe_at {
                        break;
                    }
                    let wait = st.next_probe_at - now;
                    let (guard, _) = self
                        .wake
                        .wait_timeout(st, wait)
                        .unwrap_or_else(|e| e.into_inner());
                    st = guard;
                }
            }
            self.probe_once();
        }
    }

    fn note_local_alloc(&self, bytes: u64) {
        if bytes > 0 && !self.is_low.load(Ordering::Acquire) {
            let prev = self.written_since_probe.fetch_add(bytes, Ordering::Relaxed);
            if prev < self.burst_threshold && prev.saturating_add(bytes) >= self.burst_threshold {
                self.probe_once();
            }
        }
    }

    fn check_write(&self, bytes: u64) -> Result<()> {
        self.note_local_alloc(bytes);
        if !self.is_low.load(Ordering::Acquire) {
            return Ok(());
        }

        let wait = {
            let mut st = self.state.lock().unwrap_or_else(|e| e.into_inner());
            let Some(since) = st.low_since else {
                return Ok(());
            };
            if st.stop
                || crate::ratelimit::is_force_charging()
                || !crate::ratelimit::can_defer_shared()
            {
                return Err(Error::new(
                    libc::ENOSPC,
                    format!("local space below reserve ({} bytes)", self.reserve_bytes),
                ));
            }
            let now = Instant::now();
            let probe_wait = st
                .next_probe_at
                .saturating_duration_since(now)
                .clamp(MIN_DEFER_WAIT.min(self.low_interval), self.low_interval);
            let avail = st.last_avail.unwrap_or(0);
            if let Some(limit) = self.timeout {
                let elapsed = now.saturating_duration_since(since);
                if elapsed >= limit {
                    if !st.timed_out_logged {
                        st.timed_out_logged = true;
                        observe::warn(format_args!(
                            "local space retry timed out on {}: available={} reserve={} timeout_secs={}",
                            self.label,
                            avail,
                            self.reserve_bytes,
                            limit.as_secs(),
                        ));
                    }
                    return Err(Error::new(
                        libc::ENOSPC,
                        format!(
                            "local space below reserve (available={avail}, reserve={}) after {}s timeout",
                            self.reserve_bytes,
                            limit.as_secs()
                        ),
                    ));
                }
                let remaining_timeout = limit - elapsed;
                probe_wait
                    .min(remaining_timeout)
                    .max(Duration::from_millis(1))
            } else {
                probe_wait
            }
        };
        Err(Error::throttle(wait))
    }
}

pub(crate) struct LocalSpaceGuard {
    core: Arc<GuardCore>,
    handle: Mutex<Option<thread::JoinHandle<()>>>,
}

impl LocalSpaceGuard {
    pub fn start_for_dirfd(
        label: String,
        dirfd: &OwnedFd,
        reserve_bytes: u64,
        timeout: Option<Duration>,
    ) -> Result<Self> {
        let owned = dirfd
            .try_clone()
            .map_err(|e| Error::from_io("dup local-dir fd", e))?;
        let probe: ProbeFn = Arc::new(move || fd_available_bytes(owned.as_raw_fd()));
        let guard = Self::start_with_probe(
            label,
            reserve_bytes,
            timeout,
            NORMAL_POLL_INTERVAL,
            LOW_POLL_INTERVAL,
            probe,
        )?;
        observe::info(format_args!(
            "local space guard started dir={} reserve={} timeout_secs={}",
            guard.core.label,
            reserve_bytes,
            timeout.map_or(0, |d| d.as_secs()),
        ));
        Ok(guard)
    }

    pub(crate) fn start_with_probe(
        label: String,
        reserve_bytes: u64,
        timeout: Option<Duration>,
        normal_interval: Duration,
        low_interval: Duration,
        probe: ProbeFn,
    ) -> Result<Self> {
        let burst_threshold =
            (reserve_bytes / 4).clamp(MIN_BURST_CHECK_BYTES, MAX_BURST_CHECK_BYTES);
        let core = Arc::new(GuardCore {
            label,
            reserve_bytes,
            timeout,
            normal_interval,
            low_interval,
            burst_threshold,
            is_low: AtomicBool::new(false),
            written_since_probe: AtomicU64::new(0),
            probe,
            probe_lock: Mutex::new(()),
            state: Mutex::new(GuardState {
                low_since: None,
                last_avail: None,
                next_probe_at: Instant::now() + normal_interval,
                timed_out_logged: false,
                probe_err_logged: false,
                stop: false,
            }),
            wake: Condvar::new(),
        });
        // Run one initial probe synchronously so startup state is immediately known.
        core.probe_once();
        let bg = Arc::clone(&core);
        let handle = thread::Builder::new()
            .name("cubestor-space".into())
            .spawn(move || bg.run_probe_loop())
            .map_err(|e| Error::from_io("spawn cubestor-space probe thread", e))?;
        Ok(Self {
            core,
            handle: Mutex::new(Some(handle)),
        })
    }

    #[inline]
    pub fn is_low(&self) -> bool {
        self.core.is_low.load(Ordering::Acquire)
    }

    #[inline]
    pub fn check_write(&self, bytes: u64) -> Result<()> {
        self.core.check_write(bytes)
    }

    /// Account for non-guest local allocations (such as overlay shared-cache
    /// fills) toward the burst probe threshold so sustained read-miss fills
    /// also trigger early space checks.
    #[inline]
    pub fn note_local_alloc(&self, bytes: u64) {
        self.core.note_local_alloc(bytes);
    }

    pub fn begin_shutdown(&self) {
        {
            let mut st = self.core.state.lock().unwrap_or_else(|e| e.into_inner());
            st.stop = true;
        }
        self.core.wake.notify_all();
    }

    pub fn stop(&self) {
        self.begin_shutdown();
        if let Some(handle) = self.handle.lock().unwrap_or_else(|e| e.into_inner()).take() {
            let _ = handle.join();
        }
    }
}

impl Drop for LocalSpaceGuard {
    fn drop(&mut self) {
        self.stop();
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::ratelimit::{DeferGuard, ForceChargeGuard};
    use std::sync::atomic::AtomicUsize;

    const MIB: u64 = 1024 * 1024;
    const GIB: u64 = 1024 * MIB;

    #[test]
    fn resolve_defaults_and_reclaim_low_constraints() {
        let def = LocalSpaceReserveSettings::default();
        assert_eq!(def.resolve(100 * GIB, None).unwrap(), 100 * MIB);
        assert_eq!(def.resolve(100 * MIB, None).unwrap(), 5 * MIB);
        assert_eq!(def.resolve(100 * GIB, Some(MIB)).unwrap(), MIB / 2);
        assert!(def.resolve(0, None).is_err());
        assert_eq!(
            LocalSpaceReserveSettings::disabled()
                .resolve(0, None)
                .unwrap(),
            0
        );

        let explicit = LocalSpaceReserveSettings {
            reserve_bytes: Some(95 * GIB),
            ..def
        };
        assert_eq!(explicit.resolve(100 * GIB, None).unwrap(), 95 * GIB);
        assert_eq!(
            explicit.resolve(100 * GIB, Some(96 * GIB)).unwrap(),
            95 * GIB
        );
        assert!(explicit.resolve(100 * GIB, Some(95 * GIB)).is_err());
        assert!(explicit.resolve(100 * GIB, Some(10 * GIB)).is_err());
        assert!(explicit.resolve(95 * GIB, None).is_err());
        assert!(explicit.resolve(64 * GIB, None).is_err());
    }

    #[test]
    fn guard_defers_recovers_and_honors_force_charge_and_shutdown() {
        let avail = Arc::new(AtomicU64::new(500 * MIB));
        let probes = Arc::new(AtomicUsize::new(0));
        let avail_c = Arc::clone(&avail);
        let probes_c = Arc::clone(&probes);
        let guard = LocalSpaceGuard::start_with_probe(
            "test-local".into(),
            100 * MIB,
            None,
            Duration::from_millis(50),
            Duration::from_millis(20),
            Arc::new(move || {
                probes_c.fetch_add(1, Ordering::Relaxed);
                Ok(avail_c.load(Ordering::Relaxed))
            }),
        )
        .unwrap();

        assert!(!guard.is_low());
        {
            let _defer = DeferGuard::enter();
            assert!(guard.check_write(4096).is_ok());
        }

        // Drop available space below reserve and wait for the background probe.
        avail.store(50 * MIB, Ordering::Relaxed);
        let deadline = Instant::now() + Duration::from_secs(2);
        while !guard.is_low() && Instant::now() < deadline {
            thread::sleep(Duration::from_millis(10));
        }
        assert!(guard.is_low());

        // Inside DeferGuard: returns Error::throttle (non-blocking frontend retry).
        {
            let _defer = DeferGuard::enter();
            let err = guard.check_write(4096).unwrap_err();
            assert!(err.is_throttle(), "expected throttle error, got: {err:?}");
            assert!(err.throttle_wait().unwrap() <= Duration::from_millis(20));
        }

        // Outside DeferGuard: fails fast with ENOSPC.
        let err = guard.check_write(4096).unwrap_err();
        assert!(!err.is_throttle());
        assert_eq!(err.errno, libc::ENOSPC);

        // Under ForceChargeGuard (device stopping/draining): fails fast with ENOSPC.
        {
            let _defer = DeferGuard::enter();
            let _force = ForceChargeGuard::enter();
            let err = guard.check_write(4096).unwrap_err();
            assert!(!err.is_throttle());
            assert_eq!(err.errno, libc::ENOSPC);
        }

        // Recover space -> background probe clears low state automatically.
        avail.store(200 * MIB, Ordering::Relaxed);
        let deadline = Instant::now() + Duration::from_secs(2);
        while guard.is_low() && Instant::now() < deadline {
            thread::sleep(Duration::from_millis(10));
        }
        assert!(!guard.is_low());
        {
            let _defer = DeferGuard::enter();
            assert!(guard.check_write(4096).is_ok());
        }

        // Shutdown while low immediately returns ENOSPC even inside DeferGuard.
        avail.store(10 * MIB, Ordering::Relaxed);
        let deadline = Instant::now() + Duration::from_secs(2);
        while !guard.is_low() && Instant::now() < deadline {
            thread::sleep(Duration::from_millis(10));
        }
        assert!(guard.is_low());
        guard.begin_shutdown();
        {
            let _defer = DeferGuard::enter();
            let err = guard.check_write(4096).unwrap_err();
            assert!(!err.is_throttle());
            assert_eq!(err.errno, libc::ENOSPC);
        }
        guard.stop();
        assert!(probes.load(Ordering::Relaxed) >= 3);
    }

    #[test]
    fn guard_times_out_to_enospc_and_recovers_when_space_returns() {
        let avail = Arc::new(AtomicU64::new(10 * MIB));
        let avail_c = Arc::clone(&avail);
        let guard = LocalSpaceGuard::start_with_probe(
            "test-timeout".into(),
            100 * MIB,
            Some(Duration::from_secs(30)),
            Duration::from_secs(60),
            Duration::from_secs(60),
            Arc::new(move || match avail_c.load(Ordering::Relaxed) {
                u64::MAX => Err(io::Error::from_raw_os_error(libc::EIO)),
                bytes => Ok(bytes),
            }),
        )
        .unwrap();
        assert!(guard.is_low());

        {
            let _defer = DeferGuard::enter();
            let err = guard.check_write(4096).unwrap_err();
            assert!(err.is_throttle());
        }

        // A failed probe must neither release parked writes nor reset the timeout.
        guard.core.state.lock().unwrap().low_since = Some(Instant::now() - Duration::from_secs(31));
        avail.store(u64::MAX, Ordering::Relaxed);
        guard.core.probe_once();
        {
            let _defer = DeferGuard::enter();
            let err = guard.check_write(4096).unwrap_err();
            assert!(!err.is_throttle());
            assert_eq!(err.errno, libc::ENOSPC);
        }

        // Exactly at the reserve is healthy. A new episode gets a fresh timeout.
        avail.store(100 * MIB, Ordering::Relaxed);
        guard.core.probe_once();
        assert!(!guard.is_low());
        {
            let _defer = DeferGuard::enter();
            assert!(guard.check_write(4096).is_ok());
            avail.store(100 * MIB - 1, Ordering::Relaxed);
            guard.core.probe_once();
            assert!(guard.check_write(4096).unwrap_err().is_throttle());
        }
        guard.stop();
    }

    #[test]
    fn burst_writes_trigger_immediate_inline_probe() {
        let avail = Arc::new(AtomicU64::new(500 * MIB));
        let avail_c = Arc::clone(&avail);
        // Very long normal poll interval so only the burst write triggers probing.
        let guard = LocalSpaceGuard::start_with_probe(
            "test-burst".into(),
            4 * MIB,
            None,
            Duration::from_secs(60),
            Duration::from_millis(50),
            Arc::new(move || Ok(avail_c.load(Ordering::Relaxed))),
        )
        .unwrap();
        assert!(!guard.is_low());

        // Drop available space below 4 MiB; burst threshold is 1 MiB.
        avail.store(2 * MIB, Ordering::Relaxed);
        {
            let _defer = DeferGuard::enter();
            assert!(guard.check_write(512 * 1024).is_ok());
            assert!(!guard.is_low());
            // Crossing 1 MiB triggers an immediate inline probe and defers this write.
            let err = guard.check_write(512 * 1024).unwrap_err();
            assert!(err.is_throttle());
            assert!(guard.is_low());
        }
        guard.stop();
    }

    #[test]
    fn cache_fill_allocations_trigger_burst_probe_and_pause_fills() {
        let avail = Arc::new(AtomicU64::new(500 * MIB));
        let avail_c = Arc::clone(&avail);
        let guard = LocalSpaceGuard::start_with_probe(
            "test-cache-fill-burst".into(),
            4 * MIB,
            None,
            Duration::from_secs(60),
            Duration::from_millis(50),
            Arc::new(move || Ok(avail_c.load(Ordering::Relaxed))),
        )
        .unwrap();
        assert!(!guard.is_low());

        avail.store(2 * MIB, Ordering::Relaxed);
        guard.note_local_alloc(512 * 1024);
        assert!(!guard.is_low());
        guard.note_local_alloc(512 * 1024);
        assert!(guard.is_low());
        guard.stop();
    }

    #[test]
    fn concurrent_probes_are_serialized_and_preserve_latest_state() {
        let seq = Arc::new(AtomicUsize::new(0));
        let in_flight = Arc::new(AtomicUsize::new(0));
        let max_concurrent = Arc::new(AtomicUsize::new(0));
        let seq_c = Arc::clone(&seq);
        let in_flight_c = Arc::clone(&in_flight);
        let max_c = Arc::clone(&max_concurrent);

        // Probe 0 (startup): healthy (200 MiB).
        // Probe 1 (slow): healthy (120 MiB), sleeps 40ms to try to finish after Probe 2.
        // Probe 2 (fast): low (80 MiB).
        // Because `probe_lock` serializes sampling + state commit, Probe 2 cannot
        // run until Probe 1 commits, so the final state is guaranteed to be Probe 2 (low).
        let guard = LocalSpaceGuard::start_with_probe(
            "test-probe-order".into(),
            100 * MIB,
            None,
            Duration::from_secs(60),
            Duration::from_secs(60),
            Arc::new(move || {
                let active = in_flight_c.fetch_add(1, Ordering::SeqCst) + 1;
                max_c.fetch_max(active, Ordering::SeqCst);
                let n = seq_c.fetch_add(1, Ordering::SeqCst);
                let val = match n {
                    0 => 200 * MIB,
                    1 => {
                        thread::sleep(Duration::from_millis(40));
                        120 * MIB
                    }
                    _ => 80 * MIB,
                };
                in_flight_c.fetch_sub(1, Ordering::SeqCst);
                Ok(val)
            }),
        )
        .unwrap();
        assert!(!guard.is_low());

        let c1 = Arc::clone(&guard.core);
        let c2 = Arc::clone(&guard.core);
        let t1 = thread::spawn(move || c1.probe_once());
        thread::sleep(Duration::from_millis(10));
        let t2 = thread::spawn(move || c2.probe_once());
        t1.join().unwrap();
        t2.join().unwrap();

        assert_eq!(max_concurrent.load(Ordering::SeqCst), 1);
        assert!(guard.is_low());
        assert!(guard.core.state.lock().unwrap().low_since.is_some());
        guard.stop();
    }
}
