// Copyright (C) 2026 Tencent. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//! Local capacity protection is independent of shared storage and reclaim level.

use super::{reclaim::ReclaimSettings, CubestorState};
use crate::core::{Error, Result};
use crate::observe;
use std::io;
use std::os::fd::{AsRawFd, RawFd};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{mpsc, Arc};
use std::thread::{self, JoinHandle};
use std::time::Duration;

fn space(fd: RawFd) -> io::Result<(u64, u64)> {
    let mut stat = std::mem::MaybeUninit::uninit();
    // SAFETY: fd is the open local directory; fstatvfs initializes stat on success.
    if unsafe { libc::fstatvfs(fd, stat.as_mut_ptr()) } != 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: fstatvfs succeeded.
    let stat = unsafe { stat.assume_init() };
    let bytes = |blocks: libc::fsblkcnt_t| blocks.saturating_mul(stat.f_frsize);
    Ok((bytes(stat.f_blocks), bytes(stat.f_bavail)))
}

fn threshold(
    total: u64,
    configured: Option<u64>,
    reclaim: Option<&ReclaimSettings>,
) -> Result<u64> {
    let limit = match reclaim {
        Some(settings) if settings.level == 2 => {
            settings.resolve(total).map_err(Error::einval)?.low_bytes
        }
        _ => total,
    };
    let value = configured.unwrap_or_else(|| (total / 20).min(limit / 4));
    if value >= limit {
        return Err(Error::einval(format!(
            "local-space-emergency-threshold must be below filesystem capacity and, at reclaim level 2, reclaim-low (bytes: threshold={value}, limit={limit})"
        )));
    }
    Ok(value)
}

#[derive(Default)]
pub(super) struct Emergency {
    pub active: AtomicBool,
    threshold: AtomicU64,
    available: AtomicU64,
    total: AtomicU64,
}

impl Emergency {
    fn update(&self, sample: io::Result<(u64, u64)>) -> bool {
        let threshold = self.threshold.load(Ordering::Relaxed);
        // An unknown free-space count suspends optional allocations, but is
        // not evidence of a failed device write.
        let active = match sample {
            Ok((total, available)) => {
                self.total.store(total, Ordering::Relaxed);
                self.available.store(available, Ordering::Relaxed);
                available < threshold
            }
            Err(err) => {
                if !self.active.load(Ordering::Relaxed) {
                    observe::warn(format_args!("fstatvfs local directory: {err}"));
                }
                true
            }
        };
        let changed = self.active.swap(active, Ordering::Relaxed) != active;
        if changed {
            observe::info(format_args!(
                "local space emergency active={active} threshold={threshold}"
            ));
        }
        changed && active
    }

    pub(super) fn stats(&self, out: &mut String, fills_paused: bool) {
        use std::fmt::Write;
        let active = self.active.load(Ordering::Relaxed);
        if self.threshold.load(Ordering::Relaxed) != 0 {
            let _ = writeln!(
                out,
                "local_total_bytes {}",
                self.total.load(Ordering::Relaxed)
            );
            let _ = writeln!(
                out,
                "local_available_bytes {}",
                self.available.load(Ordering::Relaxed)
            );
        }
        let _ = writeln!(
            out,
            "local_space_emergency_threshold_bytes {}",
            self.threshold.load(Ordering::Relaxed)
        );
        let _ = writeln!(out, "local_space_emergency_active {}", u8::from(active));
        let _ = writeln!(
            out,
            "local_cache_fill_paused {}",
            u8::from(active || fills_paused)
        );
        let _ = writeln!(out, "local_prealloc_paused {}", u8::from(active));
    }
}

pub(crate) struct Monitor {
    stop: mpsc::Sender<()>,
    handle: JoinHandle<()>,
}

impl Monitor {
    pub(crate) fn start(
        state: Arc<CubestorState>,
        configured: Option<u64>,
        reclaim: Option<&ReclaimSettings>,
    ) -> Result<Option<Self>> {
        if configured == Some(0) {
            return Ok(None);
        }
        let fd = state.local_dirfd.as_raw_fd();
        let initial = space(fd).map_err(|e| Error::from_io("fstatvfs local directory", e))?;
        let bytes = threshold(initial.0, configured, reclaim)?;
        state.emergency.threshold.store(bytes, Ordering::Relaxed);
        state.emergency.update(Ok(initial));
        let (stop, rx) = mpsc::channel();
        let handle = thread::Builder::new()
            .name("local-space".into())
            .spawn(move || {
                let mut retry = false;
                while let Err(mpsc::RecvTimeoutError::Timeout) =
                    rx.recv_timeout(Duration::from_secs(1))
                {
                    let entered = state.emergency.update(space(fd));
                    if entered || retry {
                        retry = state.emergency.active.load(Ordering::Relaxed)
                            && state.release_unused_prealloc();
                    }
                }
            })
            .map_err(|e| Error::from_io("start local space monitor", e))?;
        Ok(Some(Self { stop, handle }))
    }

    pub(crate) fn stop(self) {
        let _ = self.stop.send(());
        let _ = self.handle.join();
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::backend::overlay::reclaim::GIB;

    #[test]
    fn emergency_respects_explicit_reclaim_and_disabled_reclaim() {
        let mut settings = ReclaimSettings::default();
        assert_eq!(threshold(100 * GIB, None, None).unwrap(), 5 * GIB);
        settings.low_bytes = Some(4 * GIB);
        assert_eq!(threshold(100 * GIB, None, Some(&settings)).unwrap(), GIB);
        assert!(threshold(100 * GIB, Some(4 * GIB), Some(&settings)).is_err());
        for level in [0, 1] {
            settings.level = level;
            assert_eq!(
                threshold(100 * GIB, None, Some(&settings)).unwrap(),
                5 * GIB
            );
        }
        assert!(threshold(GIB, Some(GIB), None).is_err());
    }

    #[test]
    fn single_threshold_and_probe_failure() {
        let state = Emergency::default();
        state.threshold.store(50, Ordering::Relaxed);
        assert!(state.update(Ok((1000, 49))));
        assert!(!state.update(Ok((1000, 30))));
        assert!(state.active.load(Ordering::Relaxed));
        state.update(Ok((1000, 50)));
        assert!(!state.active.load(Ordering::Relaxed));
        assert!(state.update(Err(io::Error::from_raw_os_error(libc::EIO))));
    }
}
