// Copyright (C) 2026 Tencent. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//! Best-effort local data writeback. One worker owns each shard; it never
//! acquires an image or page lock. Only flush/FUA provides durability.

use crate::io_util::{lock_unpoison, sync_file_range_write};
use crate::observe;
use std::collections::{BTreeSet, HashMap};
use std::io;
use std::os::fd::{AsRawFd, OwnedFd, RawFd};
use std::sync::{Arc, Condvar, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

const PAGE: u64 = 4096;
const REGION: u64 = 8 << 20;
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
        let worker = Worker::start(0, config, submit).unwrap();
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
    ) -> io::Result<Tracker> {
        let index = id as usize % self.slots.len();
        let slot = &mut self.slots[index];
        if slot.is_none() {
            *slot = Some(Worker::start(index, self.config, sync_file_range_write)?);
        }
        Ok(slot
            .as_ref()
            .unwrap()
            .queue
            .register(id, name, fd, threshold))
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
}

struct Volume {
    name: Arc<str>,
    fd: Arc<OwnedFd>,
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

    fn run(&self, mut submit: impl FnMut(RawFd, u64, u64) -> io::Result<()>) {
        let mut state = lock_unpoison(&self.state);
        while !state.stop {
            let Some(&(due, id, base)) = state.deadlines.first() else {
                state = self.ready.wait(state).unwrap_or_else(|e| e.into_inner());
                continue;
            };
            let now = Instant::now();
            if state.queued < state.config.queue_limit() && due > now {
                state = self
                    .ready
                    .wait_timeout(state, due - now)
                    .unwrap_or_else(|e| e.into_inner())
                    .0;
                continue;
            }
            state.deadlines.pop_first();
            let volume = state.volumes.get_mut(&id).unwrap();
            let region = volume.regions.remove(&base).unwrap();
            volume.release_unused_capacity();
            // Pin the file, not a raw descriptor number or the image/flock.
            // Concurrent writes to this region create a new independent batch.
            let fd = Arc::clone(&volume.fd);
            drop(state);
            // Linux rounds the byte range to host pages. PAGE is our
            // accounting unit, not necessarily the host page size.
            let result = submit(
                fd.as_raw_fd(),
                base + region.first,
                region.end - region.first,
            );
            drop(fd);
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
    ) -> io::Result<Self> {
        let queue = Arc::new(Queue::new(config));
        let run = Arc::clone(&queue);
        let handle = thread::Builder::new()
            .name(format!("cubestor-wb-{index}"))
            .spawn(move || run.run(submit))?;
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

    pub fn expedite(&self) {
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

    #[test]
    fn distinct_units_trigger_early_without_extending_the_first_deadline() {
        let queue = Arc::new(Queue::default());
        let _tracker = queue.register(1, "test", &file(), 0);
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
        let tracker = queue.register(1, "test", &file(), 0);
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
        let a = queue.register(1, "a", &file(), 0);
        let b = queue.register(2, "b", &file(), 0);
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
        let tracker = queue.register(1, "test", &fd, 0);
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
        let a = pool.register(1, "a", &file(), 0).unwrap();
        assert_eq!(active(&pool), 1);
        pool.configure(config).unwrap();
        assert!(pool.configure(WriteBehindConfig::default()).is_err());
        let b = pool.register(2, "b", &file(), 0).unwrap();
        let c = pool.register(3, "c", &file(), 0).unwrap();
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
        let reopened = pool.register(5, "a", &file(), 0).unwrap();
        assert!(Arc::ptr_eq(&queue, &reopened.0.as_ref().unwrap().queue));
        drop(reopened);
        drop(pool);
        assert!(lock_unpoison(&queue.state).stop);
    }

    #[test]
    fn shared_shard_keeps_separate_volume_thresholds() {
        let config = WriteBehindConfig::new(64, 2 << 20).unwrap();
        let queue = Arc::new(Queue::new(config));
        let inherited = queue.register(1, "default", &file(), 0);
        let small = queue.register(2, "small", &file(), 8192);
        let large = queue.register(3, "large", &file(), 8 << 20);
        let invalid = queue.register(4, "invalid", &file(), 4097);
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
        let tracker = queue.register(1, "test", &file(), PAGE as u32);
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
        let a = queue.register(1, "a", &file(), 8 << 20);
        let b = queue.register(2, "b", &file(), 0);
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
        let _tracker = queue.register(1, "custom", &file(), 0);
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
        let tracker = queue.register(1, "fast-age", &file(), 0);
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
            elapsed < Duration::from_millis(90),
            "expected custom 20ms max-age to fire before default 1000ms, got {elapsed:?}"
        );
        drop(tracker);
        handle.join().unwrap();
    }
}
