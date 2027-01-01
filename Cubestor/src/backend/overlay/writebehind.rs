// Copyright (C) 2026 Tencent. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//! Best-effort local data writeback. One worker owns each shard; it never
//! acquires an image or page lock. Only flush/FUA provides durability.

use super::write_error::WriteError;
use crate::io_util::{lock_unpoison, sync_file_range_wait_before, sync_file_range_write};
use crate::observe;
use std::collections::{BTreeSet, HashMap};
use std::io;
use std::os::fd::{AsRawFd, OwnedFd, RawFd};
use std::sync::{Arc, Condvar, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

const PAGE: u64 = 4096;
const REGION: u64 = 8 << 20;
/// Coalesce clean gaps up to 16 KiB within a region to reduce syscalls without
/// scanning across large untouched ranges.
const MERGE_GAP_PAGES: u64 = 4;
const DEFAULT_MAX_AGE_MS: u64 = 1000;
const MIN_MAX_AGE_MS: u64 = 1;
const MAX_MAX_AGE_MS: u64 = 3_600_000;
const DEFAULT_MAX_DIRTY_BYTES: u64 = 256 << 20;
const MIN_MAX_DIRTY_BYTES: u64 = REGION;
const MAX_MAX_DIRTY_BYTES: u64 = 64 << 30;

/// Startup settings shared by all local images in a backend.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct WriteBehindConfig {
    pub(crate) max_threads: usize,
    pub(crate) threshold_bytes: u64,
    pub(crate) max_age_ms: u64,
    pub(crate) max_dirty_bytes: u64,
}

impl Default for WriteBehindConfig {
    fn default() -> Self {
        Self {
            max_threads: 4,
            threshold_bytes: 4 << 20,
            max_age_ms: DEFAULT_MAX_AGE_MS,
            max_dirty_bytes: DEFAULT_MAX_DIRTY_BYTES,
        }
    }
}

impl WriteBehindConfig {
    pub fn new(max_threads: usize, threshold_bytes: u64) -> Result<Self, String> {
        Self::with_limits(
            max_threads,
            threshold_bytes,
            DEFAULT_MAX_AGE_MS,
            DEFAULT_MAX_DIRTY_BYTES,
        )
    }

    pub fn with_limits(
        max_threads: usize,
        threshold_bytes: u64,
        max_age_ms: u64,
        max_dirty_bytes: u64,
    ) -> Result<Self, String> {
        if !(1..=64).contains(&max_threads) {
            return Err("local-cache-writebehind-threads-max must be between 1 and 64".into());
        }
        Self::validate_threshold(threshold_bytes)?;
        Self::validate_max_age_ms(max_age_ms)?;
        Self::validate_max_dirty_bytes(max_dirty_bytes)?;
        Ok(Self {
            max_threads,
            threshold_bytes,
            max_age_ms,
            max_dirty_bytes,
        })
    }

    pub fn validate_threshold(bytes: u64) -> Result<(), String> {
        if !(PAGE..=REGION).contains(&bytes) || bytes % PAGE != 0 {
            return Err(
                "local-cache-writebehind-threshold must be a multiple of 4K from 4K to 8M".into(),
            );
        }
        Ok(())
    }

    pub fn validate_max_age_ms(ms: u64) -> Result<(), String> {
        if !(MIN_MAX_AGE_MS..=MAX_MAX_AGE_MS).contains(&ms) {
            return Err(format!(
                "local-cache-writebehind-max-age-ms must be between {MIN_MAX_AGE_MS} and {MAX_MAX_AGE_MS}"
            ));
        }
        Ok(())
    }

    pub fn validate_max_dirty_bytes(bytes: u64) -> Result<(), String> {
        if !(MIN_MAX_DIRTY_BYTES..=MAX_MAX_DIRTY_BYTES).contains(&bytes) || bytes % PAGE != 0 {
            return Err(
                "local-cache-writebehind-max-dirty must be a multiple of 4K from 8M to 64G".into(),
            );
        }
        Ok(())
    }

    fn max_age(self) -> Duration {
        Duration::from_millis(self.max_age_ms)
    }

    // Charge queued and in-flight hints in whole pages, not actual kernel
    // dirty bytes. Even the largest per-volume threshold must fit.
    fn queue_limit(self) -> u64 {
        (self.max_dirty_bytes / PAGE / self.max_threads as u64 * PAGE).max(REGION)
    }
}

pub(super) struct Pool {
    config: WriteBehindConfig,
    slots: Vec<Option<Worker>>,
}

impl Pool {
    pub fn new(config: WriteBehindConfig) -> Self {
        let slots = (0..config.max_threads).map(|_| None).collect();
        Self { config, slots }
    }

    pub fn configure(&mut self, config: WriteBehindConfig) -> io::Result<()> {
        if self.config != config {
            if self.slots.iter().any(Option::is_some) {
                return Err(io::Error::from_raw_os_error(libc::EBUSY));
            }
            *self = Self::new(config);
        }
        Ok(())
    }

    #[cfg(test)]
    pub(super) fn with_submit(
        submit: impl FnMut(RawFd, u64, u64) -> io::Result<()> + Send + 'static,
    ) -> Self {
        let config = WriteBehindConfig::new(1, PAGE).unwrap();
        let worker = Worker::start(0, config, submit, |_, _, _| Ok(())).unwrap();
        Self {
            config,
            slots: vec![Some(worker)],
        }
    }

    pub fn register(
        &mut self,
        id: u64,
        name: &str,
        fd: &Arc<OwnedFd>,
        threshold: u32,
        write_error: Arc<WriteError>,
    ) -> io::Result<Tracker> {
        let index = id as usize % self.slots.len();
        let slot = &mut self.slots[index];
        if slot.is_none() {
            *slot = Some(Worker::start(
                index,
                self.config,
                sync_file_range_write,
                sync_file_range_wait_before,
            )?);
        }
        Ok(slot
            .as_ref()
            .unwrap()
            .queue
            .register(id, name, fd, threshold, write_error))
    }
}

struct Region {
    due: Instant,
    first: u64,
    end: u64,
    bytes: u64,
    touched: [u64; (REGION / PAGE / 64) as usize],
}

impl Region {
    fn new(now: Instant, max_age: Duration) -> Self {
        Self {
            due: now + max_age,
            first: REGION,
            end: 0,
            bytes: 0,
            touched: [0; (REGION / PAGE / 64) as usize],
        }
    }

    fn mark(&mut self, start: u64, end: u64) -> u64 {
        self.first = self.first.min(start);
        self.end = self.end.max(end);
        let before = self.bytes;
        for page in start / PAGE..end.div_ceil(PAGE) {
            let word = &mut self.touched[page as usize / 64];
            let bit = 1 << (page % 64);
            if *word & bit == 0 {
                *word |= bit;
                self.bytes += PAGE;
            }
        }
        self.bytes - before
    }

    /// Collect touched page runs clamped to `[self.first, self.end)`, coalescing
    /// tiny clean gaps (`<= MERGE_GAP_PAGES`) while never bridging large holes.
    fn runs(&self, base: u64) -> Vec<(u64, u64)> {
        let mut out = Vec::new();
        let mut cur_start: Option<u64> = None;
        let mut cur_end: u64 = 0;

        let mut extend = |out: &mut Vec<(u64, u64)>, run_start: u64, run_end: u64| match cur_start {
            None => {
                cur_start = Some(run_start);
                cur_end = run_end;
            }
            Some(_) if run_start <= cur_end + MERGE_GAP_PAGES => {
                cur_end = cur_end.max(run_end);
            }
            Some(start) => {
                self.push_clamped_run(out, base, start, cur_end);
                cur_start = Some(run_start);
                cur_end = run_end;
            }
        };

        for (word_idx, &word) in self.touched.iter().enumerate() {
            if word == 0 {
                continue;
            }
            let word_base = (word_idx as u64) * 64;
            if word == u64::MAX {
                extend(&mut out, word_base, word_base + 64);
                continue;
            }
            let mut bits = word;
            while bits != 0 {
                let tz = bits.trailing_zeros() as u64;
                let page = word_base + tz;
                bits &= bits - 1;
                extend(&mut out, page, page + 1);
            }
        }
        if let Some(start) = cur_start {
            self.push_clamped_run(&mut out, base, start, cur_end);
        }
        out
    }

    fn push_clamped_run(
        &self,
        out: &mut Vec<(u64, u64)>,
        base: u64,
        start_page: u64,
        end_page: u64,
    ) {
        let start = (start_page * PAGE).max(self.first);
        let end = (end_page * PAGE).min(self.end);
        if end > start {
            out.push((base + start, end - start));
        }
    }
}

struct Volume {
    name: Arc<str>,
    fd: Arc<OwnedFd>,
    write_error: Arc<WriteError>,
    threshold: u64,
    regions: HashMap<u64, Region>,
    generation: u64,
    disabled: bool,
    warned: bool,
}

impl Volume {
    fn release_unused_capacity(&mut self) {
        // Do not retain a large sparse write's hash table on every idle image.
        if self.regions.is_empty() && self.regions.capacity() > 16 {
            self.regions = HashMap::new();
        }
    }
}

#[derive(Default)]
struct State {
    config: WriteBehindConfig,
    volumes: HashMap<u64, Volume>,
    // One deadline per (open image, chunk-relative region), never per write.
    deadlines: BTreeSet<(Instant, u64, u64)>,
    queued: u64,
    stop: bool,
}

impl State {
    fn clear(&mut self, id: u64) {
        let volume = self.volumes.get_mut(&id).unwrap();
        for (base, region) in volume.regions.drain() {
            self.deadlines.remove(&(region.due, id, base));
            self.queued -= region.bytes;
        }
        volume.release_unused_capacity();
    }

    fn record(&mut self, id: u64, data_begin: u64, mut off: u64, len: u64, now: Instant) -> bool {
        let limit = self.config.queue_limit();
        let max_age = self.config.max_age();
        let volume = self.volumes.get_mut(&id).unwrap();
        if self.stop || volume.disabled || len == 0 || self.queued == limit {
            return false;
        }
        volume.generation = volume.generation.wrapping_add(1);
        let old_head = self.deadlines.first().copied();
        let end = off + len;
        while off < end && self.queued < limit {
            // Each write is contained in one chunk. Never bridge metadata
            // between chunks or arbitrarily distant random writes.
            let base = off - (off - data_begin) % REGION;
            // A hint is optional. Bound even sparse or unaligned writes by
            // the remaining page budget; leave overflow to kernel writeback.
            // Never wait for this or another volume's pending I/O.
            let budget_end = (off - base) / PAGE * PAGE + (limit - self.queued);
            let next = end.min(base + REGION.min(budget_end));
            let region = volume
                .regions
                .entry(base)
                .or_insert_with(|| Region::new(now, max_age));
            let before = region.bytes;
            self.queued += region.mark(off - base, next - base);
            if before < volume.threshold && region.bytes >= volume.threshold {
                self.deadlines.remove(&(region.due, id, base));
                region.due = now;
                self.deadlines.insert((now, id, base));
            } else if before == 0 {
                self.deadlines.insert((region.due, id, base));
            }
            off = next;
        }
        self.queued == limit || self.deadlines.first().copied() != old_head
    }
}

#[derive(Default)]
struct Queue {
    state: Mutex<State>,
    ready: Condvar,
}

impl Queue {
    fn new(config: WriteBehindConfig) -> Self {
        Self {
            state: Mutex::new(State {
                config,
                ..State::default()
            }),
            ..Self::default()
        }
    }

    fn register(
        self: &Arc<Self>,
        id: u64,
        name: &str,
        fd: &Arc<OwnedFd>,
        threshold: u32,
        write_error: Arc<WriteError>,
    ) -> Tracker {
        let mut threshold = u64::from(threshold);
        if threshold != 0 && WriteBehindConfig::validate_threshold(threshold).is_err() {
            observe::warn(format_args!(
                "{name}: invalid writebehind threshold {threshold}, using daemon default"
            ));
            threshold = 0;
        }
        let mut state = lock_unpoison(&self.state);
        if threshold == 0 {
            threshold = state.config.threshold_bytes;
        }
        state.volumes.insert(
            id,
            Volume {
                name: Arc::from(name),
                fd: Arc::clone(fd),
                write_error,
                threshold,
                regions: HashMap::new(),
                generation: 0,
                disabled: false,
                warned: false,
            },
        );
        Tracker(Some(Registration {
            queue: Arc::clone(self),
            id,
        }))
    }

    #[cfg(test)]
    fn run(&self, submit: impl FnMut(RawFd, u64, u64) -> io::Result<()>) {
        self.run_with_wait(submit, |_, _, _| Ok(()));
    }

    fn run_with_wait(
        &self,
        mut submit: impl FnMut(RawFd, u64, u64) -> io::Result<()>,
        mut wait_before: impl FnMut(RawFd, u64, u64) -> io::Result<()>,
    ) {
        struct InflightBatch {
            fd: Arc<OwnedFd>,
            name: Arc<str>,
            error: Arc<WriteError>,
            runs: Vec<(u64, u64)>,
        }
        let mut finish = |batch: InflightBatch| {
            for (off, len) in batch.runs {
                if let Err(err) = wait_before(batch.fd.as_raw_fd(), off, len) {
                    record_writeback_error(&batch.error, &batch.name, &batch.fd, &err);
                }
            }
        };
        // Return the hint budget on submission. Wait outside the queue lock
        // before the next submission, sleeping, or exiting the worker.
        let mut inflight = None;
        let mut state = lock_unpoison(&self.state);
        while !state.stop {
            let now = Instant::now();
            let next = state.deadlines.first().copied();
            let Some((_, id, base)) = next
                .filter(|&(due, _, _)| due <= now || state.queued >= state.config.queue_limit())
            else {
                if let Some(batch) = inflight.take() {
                    drop(state);
                    finish(batch);
                    state = lock_unpoison(&self.state);
                } else if let Some((due, _, _)) = next {
                    state = self
                        .ready
                        .wait_timeout(state, due - now)
                        .unwrap_or_else(|e| e.into_inner())
                        .0;
                } else {
                    state = self.ready.wait(state).unwrap_or_else(|e| e.into_inner());
                }
                continue;
            };
            state.deadlines.pop_first();
            let volume = state.volumes.get_mut(&id).unwrap();
            let region = volume.regions.remove(&base).unwrap();
            volume.release_unused_capacity();
            // Pin the file, not a raw descriptor number or the image/flock.
            // Concurrent writes to this region create a new independent batch.
            let fd = Arc::clone(&volume.fd);
            let name = Arc::clone(&volume.name);
            let error = Arc::clone(&volume.write_error);
            drop(state);

            if let Some(batch) = inflight.take() {
                finish(batch);
            }
            let mut runs = region.runs(base);
            let mut result = Ok(());
            for (i, &(off, len)) in runs.iter().enumerate() {
                if let Err(err) = submit(fd.as_raw_fd(), off, len) {
                    record_writeback_error(&error, &name, &fd, &err);
                    result = Err(err);
                    // Earlier runs still need their completion checked.
                    runs.truncate(i);
                    break;
                }
            }
            if !runs.is_empty() {
                inflight = Some(InflightBatch {
                    fd,
                    name,
                    error,
                    runs,
                });
            } else {
                drop(fd);
            }

            state = lock_unpoison(&self.state);
            state.queued -= region.bytes;
            if let Err(err) = result {
                let Some(volume) = state.volumes.get_mut(&id) else {
                    continue;
                };
                // EINVAL may be specific to this range, not the volume.
                let unsupported =
                    matches!(err.raw_os_error(), Some(libc::ENOSYS | libc::EOPNOTSUPP));
                let warn = unsupported || !volume.warned;
                volume.warned = true;
                volume.disabled = unsupported;
                let name = Arc::clone(&volume.name);
                if unsupported {
                    state.clear(id);
                }
                if warn {
                    drop(state);
                    let action = if unsupported {
                        "using kernel writeback"
                    } else {
                        "hint failed"
                    };
                    observe::warn(format_args!("{name}: writebehind {action}: {err}"));
                    state = lock_unpoison(&self.state);
                }
            }
        }
        drop(state);
        if let Some(batch) = inflight {
            finish(batch);
        }
    }
}

struct Worker {
    queue: Arc<Queue>,
    handle: Option<JoinHandle<()>>,
}

impl Worker {
    fn start(
        index: usize,
        config: WriteBehindConfig,
        submit: impl FnMut(RawFd, u64, u64) -> io::Result<()> + Send + 'static,
        wait_before: impl FnMut(RawFd, u64, u64) -> io::Result<()> + Send + 'static,
    ) -> io::Result<Self> {
        let queue = Arc::new(Queue::new(config));
        let run = Arc::clone(&queue);
        let handle = thread::Builder::new()
            .name(format!("cubestor-wb-{index}"))
            .spawn(move || run.run_with_wait(submit, wait_before))?;
        Ok(Self {
            queue,
            handle: Some(handle),
        })
    }
}

impl Drop for Worker {
    fn drop(&mut self) {
        lock_unpoison(&self.queue.state).stop = true;
        self.queue.ready.notify_one();
        if let Some(handle) = self.handle.take() {
            let _ = handle.join();
        }
    }
}

pub(super) fn record_writeback_error(
    state: &WriteError,
    name: &str,
    fd: &OwnedFd,
    err: &io::Error,
) {
    // Unsupported or rejected writeback hints are not failed device writes.
    if matches!(
        err.raw_os_error(),
        Some(libc::EIO | libc::ENOSPC | libc::EDQUOT)
    ) {
        state.record(fd, name, err);
    }
}

struct Registration {
    queue: Arc<Queue>,
    id: u64,
}

impl Drop for Registration {
    fn drop(&mut self) {
        let mut state = lock_unpoison(&self.queue.state);
        state.clear(self.id);
        state.volumes.remove(&self.id);
    }
}

/// Empty on read-only opens, writeback and writearound.
#[derive(Default)]
pub(super) struct Tracker(Option<Registration>);

impl Tracker {
    #[cfg(test)]
    pub(super) fn threshold(&self) -> Option<u64> {
        self.0
            .as_ref()
            .map(|reg| lock_unpoison(&reg.queue.state).volumes[&reg.id].threshold)
    }

    pub fn record(&self, data_begin: u64, off: u64, len: u64) {
        let Some(reg) = &self.0 else { return };
        let mut state = lock_unpoison(&reg.queue.state);
        if state.record(reg.id, data_begin, off, len, Instant::now()) {
            reg.queue.ready.notify_one();
        }
    }

    pub fn snapshot_gen(&self) -> u64 {
        let Some(reg) = &self.0 else { return 0 };
        lock_unpoison(&reg.queue.state).volumes[&reg.id].generation
    }

    pub fn clear_if_unchanged(&self, generation: u64) {
        let Some(reg) = &self.0 else { return };
        let mut state = lock_unpoison(&reg.queue.state);
        if state.volumes[&reg.id].generation == generation {
            state.clear(reg.id);
        }
    }

    #[cfg(test)]
    fn expedite(&self) {
        let Some(reg) = &self.0 else { return };
        let mut state = lock_unpoison(&reg.queue.state);
        let State {
            volumes, deadlines, ..
        } = &mut *state;
        let now = Instant::now();
        for (&base, region) in &mut volumes.get_mut(&reg.id).unwrap().regions {
            deadlines.remove(&(region.due, reg.id, base));
            region.due = now;
            deadlines.insert((now, reg.id, base));
        }
        reg.queue.ready.notify_one();
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::mpsc;

    fn file() -> Arc<OwnedFd> {
        Arc::new(std::fs::File::open("/dev/null").unwrap().into())
    }

    fn write_error() -> Arc<WriteError> {
        let info = super::super::format::CubestorInfo::new_empty(1 << 20, "vol", "").unwrap();
        Arc::new(WriteError::new(&info))
    }

    #[test]
    fn distinct_units_trigger_early_without_extending_the_first_deadline() {
        let queue = Arc::new(Queue::default());
        let _tracker = queue.register(1, "test", &file(), 0, write_error());
        let mut state = lock_unpoison(&queue.state);
        let start = Instant::now();
        let later = start + Duration::from_millis(20);
        let base = 128 * 1024;
        let max_age = state.config.max_age();
        assert!(state.record(1, base, base, 512, start));
        for _ in 0..2048 {
            assert!(!state.record(1, base, base + 512, 512, later));
        }
        assert_eq!(state.queued, PAGE);
        assert_eq!(state.deadlines.first(), Some(&(start + max_age, 1, base)));
        let threshold = state.config.threshold_bytes;
        assert!(state.record(1, base, base + PAGE, threshold - PAGE, later));
        assert_eq!(state.queued, threshold);
        assert_eq!(state.deadlines.len(), 1);
        assert_eq!(state.deadlines.first(), Some(&(later, 1, base)));
    }

    #[test]
    fn split_at_regions_and_never_bridge_chunk_metadata() {
        let queue = Arc::new(Queue::default());
        let tracker = queue.register(1, "test", &file(), 0, write_error());
        let base = 128 * 1024;
        tracker.record(base, base + REGION - PAGE, 2 * PAGE);
        let generation = tracker.snapshot_gen();
        let second = base + REGION + 3 * PAGE;
        tracker.record(second, second, PAGE);
        tracker.clear_if_unchanged(generation);
        {
            let state = lock_unpoison(&queue.state);
            let regions = &state.volumes[&1].regions;
            assert_eq!(regions.len(), 3);
            assert_eq!(regions[&base].first, REGION - PAGE);
            assert_eq!(regions[&(base + REGION)].end, PAGE);
            assert_eq!(regions[&second].end, PAGE);
            assert_eq!(state.queued, 3 * PAGE);
        }
        tracker.clear_if_unchanged(tracker.snapshot_gen());
        assert!(lock_unpoison(&queue.state).deadlines.is_empty());
        assert_eq!(lock_unpoison(&queue.state).queued, 0);
    }

    #[test]
    fn queue_budget_is_bounded_and_reclaimed_by_flush_or_last_close() {
        let queue = Arc::new(Queue::default());
        let a = queue.register(1, "a", &file(), 0, write_error());
        let b = queue.register(2, "b", &file(), 0, write_error());
        let limit = WriteBehindConfig::default().queue_limit();
        a.record(0, 0, limit - PAGE);
        b.record(0, PAGE - 512, 2 * REGION);
        {
            let state = lock_unpoison(&queue.state);
            assert_eq!(state.queued, limit);
            let regions = &state.volumes[&2].regions;
            assert_eq!(regions.len(), 1);
            assert_eq!(regions[&0].end, PAGE);
        }
        a.clear_if_unchanged(a.snapshot_gen());
        assert_eq!(lock_unpoison(&queue.state).queued, PAGE);
        a.record(0, 0, limit);
        assert_eq!(lock_unpoison(&queue.state).queued, limit);
        drop(b);
        assert_eq!(lock_unpoison(&queue.state).queued, limit - PAGE);
        drop(a);
        let state = lock_unpoison(&queue.state);
        assert!(state.volumes.is_empty() && state.deadlines.is_empty());
        assert_eq!(state.queued, 0);
    }

    #[test]
    fn timer_submits_without_queue_lock_and_pins_fd_across_close() {
        let config = WriteBehindConfig::with_limits(4, 4 << 20, 50, 64 << 20).unwrap();
        let queue = Arc::new(Queue::new(config));
        let fd = file();
        let weak = Arc::downgrade(&fd);
        let tracker = queue.register(1, "test", &fd, 0, write_error());
        drop(fd);
        let (tx, rx) = mpsc::channel();
        let (resume, blocked) = mpsc::channel();
        let run = Arc::clone(&queue);
        let handle = thread::spawn(move || {
            run.run(|_, off, len| {
                tx.send((off, len)).unwrap();
                blocked.recv_timeout(Duration::from_secs(5)).unwrap();
                lock_unpoison(&run.state).stop = true;
                Ok(())
            })
        });
        let start = Instant::now();
        tracker.record(0, PAGE, PAGE);
        assert_eq!(
            rx.recv_timeout(Duration::from_secs(5)).unwrap(),
            (PAGE, PAGE)
        );
        assert!(start.elapsed() >= config.max_age());
        // Submit is still blocked. A write to the same region must get its
        // own batch and closing the image must not close the in-use fd.
        tracker.record(0, PAGE, PAGE);
        assert_eq!(lock_unpoison(&queue.state).queued, 2 * PAGE);
        drop(tracker);
        assert!(weak.upgrade().is_some());
        resume.send(()).unwrap();
        handle.join().unwrap();
        assert_eq!(lock_unpoison(&queue.state).queued, 0);
        assert!(weak.upgrade().is_none());
    }

    #[test]
    fn pool_starts_lazily_and_shares_workers_by_open_id() {
        let config = WriteBehindConfig::new(2, 2 * PAGE).unwrap();
        let mut pool = Pool::new(WriteBehindConfig::default());
        pool.configure(config).unwrap();
        let active = |pool: &Pool| pool.slots.iter().flatten().count();
        assert_eq!(active(&pool), 0);
        let a = pool.register(1, "a", &file(), 0, write_error()).unwrap();
        assert_eq!(active(&pool), 1);
        pool.configure(config).unwrap();
        assert!(pool.configure(WriteBehindConfig::default()).is_err());
        let b = pool.register(2, "b", &file(), 0, write_error()).unwrap();
        let c = pool.register(3, "c", &file(), 0, write_error()).unwrap();
        assert_eq!(active(&pool), 2);
        let a_queue = &a.0.as_ref().unwrap().queue;
        assert!(Arc::ptr_eq(a_queue, &c.0.as_ref().unwrap().queue));
        assert!(!Arc::ptr_eq(a_queue, &b.0.as_ref().unwrap().queue));
        let mut state = lock_unpoison(&a_queue.state);
        let now = Instant::now();
        let max_age = state.config.max_age();
        state.record(1, 0, 0, PAGE, now);
        state.record(3, 0, 0, PAGE, now);
        assert_eq!(state.deadlines.first().unwrap().0, now + max_age);
        state.record(1, 0, PAGE, PAGE, now);
        assert_eq!(state.deadlines.first(), Some(&(now, 1, 0)));
        assert_eq!(state.volumes[&3].regions[&0].due, now + max_age);
        drop(state);
        let queue = Arc::clone(a_queue);
        drop((a, b, c));
        assert!(lock_unpoison(&queue.state).volumes.is_empty());
        assert_eq!(active(&pool), 2);
        let reopened = pool.register(5, "a", &file(), 0, write_error()).unwrap();
        assert!(Arc::ptr_eq(&queue, &reopened.0.as_ref().unwrap().queue));
        drop(reopened);
        drop(pool);
        assert!(lock_unpoison(&queue.state).stop);
    }

    #[test]
    fn shared_shard_keeps_separate_volume_thresholds() {
        let config = WriteBehindConfig::new(64, 2 << 20).unwrap();
        let queue = Arc::new(Queue::new(config));
        let inherited = queue.register(1, "default", &file(), 0, write_error());
        let small = queue.register(2, "small", &file(), 8192, write_error());
        let large = queue.register(3, "large", &file(), 8 << 20, write_error());
        let invalid = queue.register(4, "invalid", &file(), 4097, write_error());
        assert_eq!(inherited.threshold(), Some(2 << 20));
        assert_eq!(invalid.threshold(), inherited.threshold());
        {
            let mut state = lock_unpoison(&queue.state);
            let now = Instant::now();
            let max_age = state.config.max_age();
            for id in 1..=3 {
                state.record(id, 0, 0, 8192, now);
            }
            assert_eq!(state.deadlines.first(), Some(&(now, 2, 0)));
            assert_eq!(state.volumes[&1].regions[&0].due, now + max_age);
            state.record(3, 0, 0, 4 << 20, now);
            assert_eq!(state.volumes[&3].regions[&0].due, now + max_age);
            assert_eq!(state.config.queue_limit(), REGION);
        }
        drop(small);
        inherited.record(0, 0, 2 << 20);
        drop(large);
        assert_eq!(lock_unpoison(&queue.state).queued, 2 << 20);
        drop(inherited);
        assert_eq!(lock_unpoison(&queue.state).queued, 0);
    }

    #[test]
    fn invalid_range_does_not_disable_later_hints() {
        let queue = Arc::new(Queue::default());
        let tracker = queue.register(1, "test", &file(), PAGE as u32, write_error());
        tracker.record(0, 512, 512);
        tracker.record(0, REGION, PAGE);
        // Stop after one attempt so a regression cannot hang the test.
        queue.run(|_, off, len| {
            assert_eq!((off, len), (512, 512));
            lock_unpoison(&queue.state).stop = true;
            Err(io::Error::from_raw_os_error(libc::EINVAL))
        });
        let state = lock_unpoison(&queue.state);
        assert!(!state.volumes[&1].disabled);
        assert_eq!(state.queued, PAGE);
        assert_eq!(state.deadlines.len(), 1);
    }

    #[test]
    fn unsupported_hints_disable_only_the_affected_volume() {
        let queue = Arc::new(Queue::new(WriteBehindConfig::new(64, 2 << 20).unwrap()));
        let a = queue.register(1, "a", &file(), 8 << 20, write_error());
        let b = queue.register(2, "b", &file(), 0, write_error());
        a.record(0, 0, PAGE);
        a.record(0, REGION, PAGE);
        a.expedite();
        b.record(0, 0, 2 << 20);
        queue.run(|_, _, _| {
            lock_unpoison(&queue.state).stop = true;
            Err(io::Error::from_raw_os_error(libc::EOPNOTSUPP))
        });
        a.record(0, 0, PAGE);
        b.record(0, 0, PAGE);
        let state = lock_unpoison(&queue.state);
        assert!(state.volumes[&1].disabled);
        assert!(!state.volumes[&2].disabled);
        assert_eq!(state.deadlines.len(), 1);
        assert_eq!(state.queued, 2 << 20);
    }

    #[test]
    fn custom_max_age_and_max_dirty_control_deadline_and_queue_limit() {
        let config = WriteBehindConfig::with_limits(2, 4 << 20, 25, 40 << 20).unwrap();
        assert_eq!(config.max_age(), Duration::from_millis(25));
        assert_eq!(config.queue_limit(), 20 << 20);

        let queue = Arc::new(Queue::new(config));
        let _tracker = queue.register(1, "custom", &file(), 0, write_error());
        let mut state = lock_unpoison(&queue.state);
        let now = Instant::now();
        assert!(state.record(1, 0, 0, PAGE, now));
        assert_eq!(
            state.deadlines.first(),
            Some(&(now + Duration::from_millis(25), 1, 0))
        );
        // Filling the 20 MiB per-shard queue limit stops queueing further hints.
        assert!(state.record(1, 0, REGION, 8 << 20, now));
        assert!(!state.record(1, 0, 2 * REGION, 8 << 20, now));
        assert!(state.record(1, 0, 3 * REGION, 8 << 20, now));
        assert_eq!(state.queued, 20 << 20);
        assert!(!state.record(1, 0, 4 * REGION, PAGE, now));

        // Shard floor stays at REGION (8 MiB) when max_dirty / max_threads < REGION.
        let floored = WriteBehindConfig::with_limits(8, 4 << 20, 50, 16 << 20).unwrap();
        assert_eq!(floored.queue_limit(), REGION);

        // Validation rejects out-of-range and unaligned values.
        assert!(WriteBehindConfig::with_limits(4, 4 << 20, 0, 64 << 20).is_err());
        assert!(WriteBehindConfig::with_limits(4, 4 << 20, MAX_MAX_AGE_MS + 1, 64 << 20).is_err());
        assert!(WriteBehindConfig::with_limits(4, 4 << 20, 100, REGION - PAGE).is_err());
        assert!(WriteBehindConfig::with_limits(4, 4 << 20, 100, (16 << 20) + 512).is_err());
        assert!(
            WriteBehindConfig::with_limits(4, 4 << 20, 100, MAX_MAX_DIRTY_BYTES + PAGE).is_err()
        );
    }

    #[test]
    fn custom_max_age_timer_submits_at_configured_interval() {
        let config = WriteBehindConfig::with_limits(1, 4 << 20, 20, 16 << 20).unwrap();
        let queue = Arc::new(Queue::new(config));
        let tracker = queue.register(1, "fast-age", &file(), 0, write_error());
        let (tx, rx) = mpsc::channel();
        let run = Arc::clone(&queue);
        let handle = thread::spawn(move || {
            run.run(|_, off, len| {
                tx.send((off, len)).unwrap();
                lock_unpoison(&run.state).stop = true;
                Ok(())
            })
        });
        let start = Instant::now();
        tracker.record(0, PAGE, PAGE);
        assert_eq!(
            rx.recv_timeout(Duration::from_secs(2)).unwrap(),
            (PAGE, PAGE)
        );
        let elapsed = start.elapsed();
        assert!(elapsed >= Duration::from_millis(20));
        assert!(
            elapsed < Duration::from_millis(500),
            "expected custom 20ms max-age to fire before default 1000ms, got {elapsed:?}"
        );
        drop(tracker);
        handle.join().unwrap();
    }

    #[test]
    fn region_runs_split_large_holes_coalesce_small_gaps_and_clamp_subpage() {
        let now = Instant::now();
        let max_age = Duration::from_millis(100);

        // 1. Sub-page single write preserves exact byte bounds.
        let mut r = Region::new(now, max_age);
        r.mark(512, 1024);
        assert_eq!(r.runs(0), vec![(512, 512)]);

        // 2. Small gap (<= MERGE_GAP_PAGES = 4 pages) coalesces; larger gap splits.
        let mut r = Region::new(now, max_age);
        r.mark(0, PAGE); // page 0
        r.mark(5 * PAGE, 6 * PAGE); // page 5 (gap = 4 pages -> coalesced)
        r.mark(11 * PAGE, 12 * PAGE); // page 11 (gap = 5 pages -> split)
        r.mark(1000 * PAGE, 1000 * PAGE + 512); // far tail sub-page
        assert_eq!(
            r.runs(128 * 1024),
            vec![
                (128 * 1024, 6 * PAGE),
                (128 * 1024 + 11 * PAGE, PAGE),
                (128 * 1024 + 1000 * PAGE, 512),
            ]
        );

        // 3. Full contiguous region collapses to one 8 MiB run via u64::MAX fast path.
        let mut full = Region::new(now, max_age);
        full.mark(0, REGION);
        assert_eq!(full.runs(REGION), vec![(REGION, REGION)]);
    }

    #[test]
    fn delayed_writeback_failure_marks_previous_volume_not_next_submitter() {
        let queue = Arc::new(Queue::new(WriteBehindConfig::new(1, PAGE).unwrap()));
        let mut volumes = Vec::new();
        for id in 1..=2 {
            let name = format!("vol{id}");
            let error = write_error();
            let tracker = queue.register(id, &name, &file(), 0, Arc::clone(&error));
            error.begin_device_write();
            tracker.record(0, 0, PAGE);
            volumes.push((tracker, error));
        }
        // Queue both before starting the worker, so it cannot go idle between
        // batches. The second hint is unsupported, not a data error.
        let mut first = true;
        queue.run_with_wait(
            |_, _, _| {
                if first {
                    first = false;
                    return Ok(());
                }
                lock_unpoison(&queue.state).stop = true;
                Err(io::Error::from_raw_os_error(libc::EOPNOTSUPP))
            },
            |_, _, _| Err(io::Error::from_raw_os_error(libc::ENOSPC)),
        );
        assert!(volumes[0].1.active());
        assert!(!volumes[1].1.active());
    }

    #[test]
    fn delayed_error_is_persisted_without_waiting_for_the_next_deadline() {
        use crate::backend::local;
        use crate::backend::overlay::CUBESTOR_L_F_WRITE_ERROR_SEEN;
        use crate::io_util::read_header;
        use std::fs;

        let dir = std::env::temp_dir().join(format!("cubestor-wb-last-{}", std::process::id()));
        fs::create_dir(&dir).unwrap();
        local::create(&dir, "vol", 1 << 20, 0, 4096).unwrap();
        let path = dir.join("vol");
        let fd: Arc<OwnedFd> = Arc::new(
            fs::OpenOptions::new()
                .read(true)
                .write(true)
                .open(&path)
                .unwrap()
                .into(),
        );
        let error = Arc::new(WriteError::new(&read_header(fd.as_raw_fd()).unwrap()));
        error.begin_device_write();
        let (tx, rx) = mpsc::channel();
        let config = WriteBehindConfig::with_limits(1, 2 * PAGE, 60_000, 2 * REGION).unwrap();
        let worker = Worker::start(
            0,
            config,
            |_, _, _| Ok(()),
            move |_, off, len| {
                tx.send((off, len)).unwrap();
                Err(io::Error::from_raw_os_error(libc::EDQUOT))
            },
        )
        .unwrap();
        let tracker = worker.queue.register(1, "vol", &fd, 0, error);
        tracker.record(0, REGION, PAGE); // Not due for another minute.
        tracker.record(0, 0, 2 * PAGE);
        assert_eq!(
            rx.recv_timeout(Duration::from_secs(5)).unwrap(),
            (0, 2 * PAGE)
        );
        drop(worker);
        drop((tracker, fd));
        let info = read_header(fs::File::open(&path).unwrap().as_raw_fd()).unwrap();
        assert_ne!(info.local_flags & CUBESTOR_L_F_WRITE_ERROR_SEEN, 0);
        fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn last_batch_checks_delayed_failure_even_when_stopping_or_partially_submitted() {
        for partial in [false, true] {
            let queue = Arc::new(Queue::default());
            let error = write_error();
            error.begin_device_write();
            let tracker = queue.register(1, "vol", &file(), 0, Arc::clone(&error));
            tracker.record(0, 0, PAGE);
            if partial {
                tracker.record(0, 20 * PAGE, PAGE);
            }
            tracker.expedite();
            let mut waited = Vec::new();
            queue.run_with_wait(
                |_, off, _| {
                    lock_unpoison(&queue.state).stop = true;
                    if off == 0 {
                        Ok(())
                    } else {
                        Err(io::Error::from_raw_os_error(libc::EINVAL))
                    }
                },
                |_, off, len| {
                    assert_eq!(queue.state.try_lock().unwrap().queued, 0);
                    waited.push((off, len));
                    Err(io::Error::from_raw_os_error(libc::EIO))
                },
            );
            assert_eq!(waited, [(0, PAGE)]);
            assert!(error.active());
        }
    }

    #[test]
    fn pipelined_wait_before_bounds_inflight_batches_and_releases_fd_when_idle() {
        let config = WriteBehindConfig::with_limits(1, 4 * PAGE, 1000, 16 << 20).unwrap();
        let queue = Arc::new(Queue::new(config));
        let fd = file();
        let weak = Arc::downgrade(&fd);
        let error = write_error();
        error.begin_device_write();
        let tracker = queue.register(1, "pipe", &fd, 0, Arc::clone(&error));
        drop(fd);

        let events = Arc::new(Mutex::new(Vec::<(&'static str, u64, u64)>::new()));
        let ev_sub = Arc::clone(&events);
        let ev_wait = Arc::clone(&events);
        let (done_tx, done_rx) = mpsc::channel();
        let run = Arc::clone(&queue);
        let handle = thread::spawn(move || {
            let mut submitted = 0usize;
            run.run_with_wait(
                move |_, off, len| {
                    lock_unpoison(&ev_sub).push(("write", off, len));
                    submitted += 1;
                    // 3 regions * 2 disjoint runs each = 6 submit calls.
                    if submitted == 6 {
                        done_tx.send(()).unwrap();
                    }
                    Ok(())
                },
                move |_, off, len| {
                    lock_unpoison(&ev_wait).push(("wait", off, len));
                    if off == 2 * REGION + 20 * PAGE {
                        return Err(io::Error::from_raw_os_error(libc::ENOSPC));
                    }
                    Ok(())
                },
            );
        });

        // Submit 3 back-to-back threshold-sized regions (each with two disjoint runs).
        // Batch 2 must wait for batch 1's runs before starting, and batch 3 must wait
        // for batch 2's runs before starting.
        for r in 0..3u64 {
            let base = r * REGION;
            tracker.record(0, base, 2 * PAGE);
            tracker.record(0, base + 20 * PAGE, 2 * PAGE);
        }
        done_rx.recv_timeout(Duration::from_secs(2)).unwrap();

        // The idle worker must check the last batch and release the fd
        // without another submission or shutdown.
        drop(tracker);
        for _ in 0..100 {
            if weak.upgrade().is_none() {
                break;
            }
            thread::sleep(Duration::from_millis(5));
        }
        assert!(
            weak.upgrade().is_none(),
            "idle worker must not retain fd after volume close"
        );
        assert!(error.active());

        lock_unpoison(&queue.state).stop = true;
        queue.ready.notify_one();
        handle.join().unwrap();

        let got = lock_unpoison(&events).clone();
        assert_eq!(
            got,
            vec![
                ("write", 0, 2 * PAGE),
                ("write", 20 * PAGE, 2 * PAGE),
                ("wait", 0, 2 * PAGE),
                ("wait", 20 * PAGE, 2 * PAGE),
                ("write", REGION, 2 * PAGE),
                ("write", REGION + 20 * PAGE, 2 * PAGE),
                ("wait", REGION, 2 * PAGE),
                ("wait", REGION + 20 * PAGE, 2 * PAGE),
                ("write", 2 * REGION, 2 * PAGE),
                ("write", 2 * REGION + 20 * PAGE, 2 * PAGE),
                ("wait", 2 * REGION, 2 * PAGE),
                ("wait", 2 * REGION + 20 * PAGE, 2 * PAGE),
            ]
        );
    }
}
