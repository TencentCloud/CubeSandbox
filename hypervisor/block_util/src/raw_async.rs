// Copyright © 2021 Intel Corporation
//
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

use crate::async_io::{
    AsyncIo, AsyncIoError, AsyncIoResult, DiskFile, DiskFileError, DiskFileResult, DiskTopology,
};
use io_uring::{opcode, squeue, types, IoUring};
use std::fs::File;
use std::io::{self, Seek, SeekFrom};
use std::os::unix::io::{AsRawFd, RawFd};
use vmm_sys_util::eventfd::EventFd;

pub struct RawFileDisk {
    file: File,
    writebehind_disk: Option<String>,
}

impl RawFileDisk {
    pub fn new(file: File) -> Self {
        RawFileDisk {
            file,
            writebehind_disk: None,
        }
    }

    pub fn with_writebehind(mut self, disk_id: &str) -> Self {
        self.writebehind_disk = Some(disk_id.to_owned());
        self
    }
}

impl DiskFile for RawFileDisk {
    fn size(&mut self) -> DiskFileResult<u64> {
        self.file
            .seek(SeekFrom::End(0))
            .map_err(DiskFileError::Size)
    }

    fn new_async_io(&self, ring_depth: u32) -> DiskFileResult<Box<dyn AsyncIo>> {
        // Always create the ordinary guest queue first. Optional resources
        // must never be required to open a disk.
        let raw = RawFileAsync::new(self.file.as_raw_fd(), ring_depth)
            .map_err(DiskFileError::NewAsyncIo)?;
        if let Some(id) = &self.writebehind_disk {
            match Writeback::new(&self.file, ring_depth) {
                Ok(mut hints) => {
                    hints.disk_id = id.clone();
                    info!("disk_id={id} requested=writebehind effective=writebehind queues=1");
                    return Ok(Box::new(WriteBehindRaw {
                        raw,
                        hints: Some(hints),
                    }));
                }
                Err((reason, e)) => warn!(
                    "disk_id={id} requested=writebehind effective=buffered queues=1 \
                     reason={reason} error={e}"
                ),
            }
        }
        Ok(Box::new(raw))
    }

    fn topology(&mut self) -> DiskTopology {
        if let Ok(topology) = DiskTopology::probe(&mut self.file) {
            topology
        } else {
            warn!("Unable to get device topology. Using default topology");
            DiskTopology::default()
        }
    }
}

pub struct RawFileAsync {
    fd: RawFd,
    direct: bool,
    io_uring: IoUring,
    eventfd: EventFd,
}

impl RawFileAsync {
    pub fn new(fd: RawFd, ring_depth: u32) -> std::io::Result<Self> {
        let io_uring = IoUring::new(ring_depth)?;
        let eventfd = EventFd::new(libc::EFD_NONBLOCK)?;

        // Register the io_uring eventfd that will notify when something in
        // the completion queue is ready.
        io_uring.submitter().register_eventfd(eventfd.as_raw_fd())?;

        Ok(RawFileAsync {
            fd,
            direct: crate::async_io::direct_io(fd),
            io_uring,
            eventfd,
        })
    }
}

impl AsyncIo for RawFileAsync {
    fn requires_aligned_segments(&self) -> bool {
        self.direct
    }

    fn notifier(&self) -> &EventFd {
        &self.eventfd
    }

    fn read_vectored(
        &mut self,
        offset: libc::off_t,
        iovecs: Vec<libc::iovec>,
        user_data: u64,
    ) -> AsyncIoResult<()> {
        let (submitter, mut sq, _) = self.io_uring.split();

        // Safe because we know the file descriptor is valid and we
        // relied on vm-memory to provide the buffer address.
        let _ = unsafe {
            sq.push(
                &opcode::Readv::new(types::Fd(self.fd), iovecs.as_ptr(), iovecs.len() as u32)
                    .offset(offset)
                    .build()
                    .flags(squeue::Flags::ASYNC)
                    .user_data(user_data),
            )
        };

        // Update the submission queue and submit new operations to the
        // io_uring instance.
        sq.sync();
        submitter.submit().map_err(AsyncIoError::ReadVectored)?;

        Ok(())
    }

    fn write_vectored(
        &mut self,
        offset: libc::off_t,
        iovecs: Vec<libc::iovec>,
        user_data: u64,
    ) -> AsyncIoResult<()> {
        let (submitter, mut sq, _) = self.io_uring.split();

        // Safe because we know the file descriptor is valid and we
        // relied on vm-memory to provide the buffer address.
        let _ = unsafe {
            sq.push(
                &opcode::Writev::new(types::Fd(self.fd), iovecs.as_ptr(), iovecs.len() as u32)
                    .offset(offset)
                    .build()
                    .flags(squeue::Flags::ASYNC)
                    .user_data(user_data),
            )
        };

        // Update the submission queue and submit new operations to the
        // io_uring instance.
        sq.sync();
        submitter.submit().map_err(AsyncIoError::WriteVectored)?;

        Ok(())
    }

    fn fsync(&mut self, user_data: Option<u64>) -> AsyncIoResult<()> {
        if let Some(user_data) = user_data {
            let (submitter, mut sq, _) = self.io_uring.split();

            // Safe because we know the file descriptor is valid.
            let _ = unsafe {
                sq.push(
                    &opcode::Fsync::new(types::Fd(self.fd))
                        .build()
                        .flags(squeue::Flags::ASYNC)
                        .user_data(user_data),
                )
            };

            // Update the submission queue and submit new operations to the
            // io_uring instance.
            sq.sync();
            submitter.submit().map_err(AsyncIoError::Fsync)?;
        } else {
            loop {
                // SAFETY: `self.fd` is owned by this backend and remains valid.
                if unsafe { libc::fsync(self.fd) } == 0 {
                    break;
                }
                let error = std::io::Error::last_os_error();
                if error.kind() != std::io::ErrorKind::Interrupted {
                    return Err(AsyncIoError::Fsync(error));
                }
            }
        }

        Ok(())
    }

    fn complete(&mut self) -> Vec<(u64, i32)> {
        let mut completion_list = Vec::new();

        let cq = self.io_uring.completion();
        for cq_entry in cq {
            completion_list.push((cq_entry.user_data(), cq_entry.result()));
        }

        completion_list
    }
}

const BATCH_BYTES: i64 = 128 << 20;
const KEEP_BYTES: i64 = 32 << 20;
const MIN_RUN_BYTES: i64 = 16 << 20;
const MIN_WRITE_BYTES: u32 = 128 << 10;

// One contiguous run in completion order and at most one deferred hint.
// Missing progress on interleaved or out-of-order writes is intentional.
#[derive(Default)]
struct Progress {
    run: std::ops::Range<i64>,
    ready: Option<(i64, std::num::NonZeroU32)>,
}

impl Progress {
    fn offer(&mut self, end: i64) {
        // Never widen an earlier hint across a gap. A zero io_uring length
        // would mean "to EOF", so do not submit unrepresentable ranges.
        let start = match self.ready {
            None => self.run.start,
            Some((off, len)) if off.checked_add(i64::from(len.get())) == Some(self.run.start) => {
                off
            }
            Some(_) => return,
        };
        if let Some(len) = u32::try_from(end - start)
            .ok()
            .and_then(std::num::NonZeroU32::new)
        {
            self.ready = Some((start, len));
        }
    }

    fn extend(&mut self, offset: i64, len: u32) {
        let Some(end) = offset.checked_add(i64::from(len)) else {
            return;
        };
        if offset < 0 || len == 0 {
            return;
        }
        // Permit a split tail only when it finishes a 128 KiB unit
        // relative to this run. Never let adjacent small writes form a run.
        if len < MIN_WRITE_BYTES
            && (offset != self.run.end || (end - self.run.start) % i64::from(MIN_WRITE_BYTES) != 0)
        {
            return;
        }
        if offset != self.run.end {
            if offset > self.run.end && self.run.end - self.run.start >= MIN_RUN_BYTES {
                self.offer(self.run.end);
            }
            // Backward or overlapping writes discard the previous run.
            self.run.start = offset;
        }
        self.run.end = end;
        if end - self.run.start >= BATCH_BYTES {
            self.offer(end - KEEP_BYTES);
            // Forget the prefix even if we could not queue or merge it.
            self.run.start = end - KEEP_BYTES;
        }
    }
}

// No guest memory, eventfd or guest SQEs on this ring. Only this queue's
// owner submits, and at most one advisory WRITE may be outstanding.
struct Writeback {
    disk_id: String,
    ring: IoUring,
    // Virtio uses the descriptor head as its cookie. Keep the original
    // cookies on guest SQEs, including opaque cookies outside this table.
    lengths: Box<[u32]>,
    offsets: Box<[i64]>,
    progress: Progress,
    active: bool,
    submitted: u64,
    completed: u64,
    failures: u64,
    last_error: i32,
}

impl Writeback {
    fn new(file: &File, depth: u32) -> Result<Self, (&'static str, io::Error)> {
        let ring = IoUring::new(1).map_err(|e| ("hint_ring_setup_failed", e))?;
        let mut probe = io_uring::Probe::new();
        ring.submitter()
            .register_probe(&mut probe)
            .map_err(|e| ("hint_probe_failed", e))?;
        if !probe.is_supported(opcode::SyncFileRange::CODE) {
            return Err((
                "sync_file_range_unsupported",
                io::Error::from_raw_os_error(libc::EOPNOTSUPP),
            ));
        }
        // Late kicks still target this open file if the original descriptor
        // has been closed and reused. Registration lasts until ring teardown.
        ring.submitter()
            .register_files(&[file.as_raw_fd()])
            .map_err(|e| ("hint_register_files_failed", e))?;
        Ok(Self {
            disk_id: String::new(),
            ring,
            lengths: vec![0; depth as usize].into_boxed_slice(),
            offsets: vec![0; depth as usize].into_boxed_slice(),
            progress: Progress::default(),
            active: false,
            submitted: 0,
            completed: 0,
            failures: 0,
            last_error: 0,
        })
    }

    fn record(&mut self, cookie: u64, offset: i64, len: usize) {
        if let Some(slot) = self.lengths.get_mut(cookie as usize) {
            *slot = u32::try_from(len).unwrap_or(0);
            self.offsets[cookie as usize] = offset;
        }
    }

    fn account(&mut self, completions: &[(u64, i32)]) {
        for &(cookie, result) in completions {
            if let Some(slot) = self.lengths.get_mut(cookie as usize) {
                let expected = std::mem::take(slot);
                if result > 0 && result as u32 == expected {
                    self.progress
                        .extend(self.offsets[cookie as usize], expected);
                }
            }
        }
    }

    fn reap(&mut self) -> io::Result<()> {
        if !self.active {
            return Ok(());
        }
        let Some(cqe) = self.ring.completion().next() else {
            return Ok(());
        };
        self.active = false;
        self.completed += 1;
        if cqe.result() < 0 {
            self.failures += 1;
            self.progress = Progress::default();
            match -cqe.result() {
                // Back off until the next full batch.
                libc::EAGAIN | libc::EINTR | libc::EBUSY => {}
                errno => return Err(io::Error::from_raw_os_error(errno)),
            }
        }
        Ok(())
    }

    fn on_completions(&mut self, completions: &[(u64, i32)]) -> io::Result<()> {
        self.reap()?;
        self.account(completions);
        let Some((offset, len)) = self.progress.ready else {
            return Ok(());
        };
        if self.active {
            return Ok(());
        }

        // WRITE alone initiates writeback. No WAIT flags, no fsync, and no
        // interaction with the guest's completion ordering or error stream.
        let hint = opcode::SyncFileRange::new(types::Fixed(0), len.get())
            .offset(offset)
            .flags(libc::SYNC_FILE_RANGE_WRITE)
            .build();
        // SAFETY: slot 0 is registered for the entire lifetime of this ring.
        // The operation references no userspace buffers.
        unsafe { self.ring.submission().push(&hint) }
            .map_err(|_| io::Error::from_raw_os_error(libc::EBUSY))?;
        // A failed or short enter retires this ring. Never resubmit it.
        if self.ring.submit()? != 1 {
            return Err(io::Error::from_raw_os_error(libc::EAGAIN));
        }
        self.progress.ready = None;
        self.active = true;
        self.submitted += 1;
        Ok(())
    }
}

impl Drop for Writeback {
    fn drop(&mut self) {
        // No wait or resubmission. Closing the independent ring releases
        // the fixed file even when no further guest completion arrives.
        if let Err(e) = self.reap() {
            self.last_error = e.raw_os_error().unwrap_or(libc::EIO);
            warn!("RAW writeback hint failed at teardown: {e}");
        }
        info!(
            "disk_id={} raw_writeback hints={} active={} error={} completed={} failures={}",
            self.disk_id,
            self.submitted,
            self.active as u8,
            self.last_error,
            self.completed,
            self.failures
        );
    }
}

// A transparent wrapper around the upstream backend. A hint error can
// retire the optimization, but only the guest operation supplies its result.
struct WriteBehindRaw {
    raw: RawFileAsync,
    hints: Option<Writeback>,
}

impl AsyncIo for WriteBehindRaw {
    fn notifier(&self) -> &EventFd {
        self.raw.notifier()
    }

    fn read_vectored(
        &mut self,
        offset: i64,
        iovecs: Vec<libc::iovec>,
        cookie: u64,
    ) -> AsyncIoResult<()> {
        self.raw.read_vectored(offset, iovecs, cookie)
    }

    fn write_vectored(
        &mut self,
        offset: i64,
        iovecs: Vec<libc::iovec>,
        cookie: u64,
    ) -> AsyncIoResult<()> {
        if let Some(hints) = &mut self.hints {
            let len = iovecs
                .iter()
                .fold(0usize, |n, v| n.saturating_add(v.iov_len));
            self.raw.write_vectored(offset, iovecs, cookie)?;
            hints.record(cookie, offset, len);
            Ok(())
        } else {
            self.raw.write_vectored(offset, iovecs, cookie)
        }
    }

    fn fsync(&mut self, user_data: Option<u64>) -> AsyncIoResult<()> {
        if let Some(hints) = &mut self.hints {
            // Discard speculative accounting at the existing sync boundary.
            // Writethrough invokes fsync(None) after each completed write.
            hints.progress = Progress::default();
            // Ignore later completions of writes accepted before either sync.
            hints.lengths.fill(0);
        }
        self.raw.fsync(user_data)
    }

    fn complete(&mut self) -> Vec<(u64, i32)> {
        let ready = self.raw.complete();
        if let Some(hints) = &mut self.hints {
            if let Err(e) = hints.on_completions(&ready) {
                hints.last_error = e.raw_os_error().unwrap_or(libc::EIO);
                warn!(
                    "disk_id={} requested=writebehind effective=buffered queues=1 \
                     reason=hint_io_failed error={e}",
                    hints.disk_id
                );
                self.hints = None;
            }
        }
        ready
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::io::FromRawFd;

    fn memory_file() -> File {
        // SAFETY: NUL-terminated name and unique ownership of the new fd.
        let fd = unsafe { libc::memfd_create(b"raw-backend\0".as_ptr().cast(), 0) };
        assert!(fd >= 0);
        unsafe { File::from_raw_fd(fd) }
    }

    fn queue(file: &File) -> WriteBehindRaw {
        WriteBehindRaw {
            raw: RawFileAsync::new(file.as_raw_fd(), 8).unwrap(),
            hints: Some(Writeback::new(file, 8).unwrap()),
        }
    }

    fn write(q: &mut WriteBehindRaw, buf: &mut [u8], cookie: u64) {
        let v = libc::iovec {
            iov_base: buf.as_mut_ptr().cast(),
            iov_len: buf.len(),
        };
        q.write_vectored(0, vec![v], cookie).unwrap();
        q.raw.io_uring.submit_and_wait(1).unwrap();
        assert_eq!(q.complete(), [(cookie, buf.len() as i32)]);
    }

    fn delayed_hint(q: &mut WriteBehindRaw, gate: &EventFd) {
        let h = q.hints.as_mut().unwrap();
        let entry = opcode::PollAdd::new(types::Fd(gate.as_raw_fd()), libc::POLLIN as _).build();
        // SAFETY: gate lives through submission. PollAdd has no user buffer.
        unsafe { h.ring.submission().push(&entry).unwrap() };
        assert_eq!(h.ring.submit().unwrap(), 1);
        h.active = true;
        h.submitted += 1;
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn account_only_full_writes_with_descriptor_cookies() {
        let mut h = Writeback::new(&memory_file(), 8).unwrap();
        let n = MIN_WRITE_BYTES as i32;
        for id in 0..4 {
            h.record(id, i64::from(n) + 1, n as usize);
        }
        h.record(4, 0, (n - 1) as usize);
        h.record(5, 0, usize::MAX);
        h.record(6, 0, (n + 1) as usize);
        h.record(u64::MAX, 0, n as usize);
        h.account(&[
            (2, -libc::EIO),
            (6, n + 1),
            (1, n - 1),
            (7, n),
            (4, n - 1),
            (0, n),
            (3, 0),
            (5, n),
            (u64::MAX, n),
        ]);
        assert_eq!(h.progress.run, 0..2 * i64::from(n) + 1);
        assert!(h.lengths.iter().all(|len| *len == 0));
        h.record(1, 0, BATCH_BYTES as usize);
        h.account(&[(1, BATCH_BYTES as i32)]);
        assert!(h.progress.ready.is_some());
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn repeated_overwrites_and_reads_use_only_guest_completions() {
        let file = memory_file();
        let mut q = queue(&file);
        let mut data = vec![42; 1 << 20];
        for _ in 1..=(BATCH_BYTES >> 20) {
            write(&mut q, &mut data, 3);
            assert_eq!(q.hints.as_ref().unwrap().submitted, 0);
        }
        assert_eq!(q.hints.as_ref().unwrap().progress.run, 0..1 << 20);
        data.fill(0);
        let v = libc::iovec {
            iov_base: data.as_mut_ptr().cast(),
            iov_len: data.len(),
        };
        q.read_vectored(0, vec![v], u64::MAX).unwrap();
        q.raw.io_uring.submit_and_wait(1).unwrap();
        assert_eq!(q.complete(), [(u64::MAX, data.len() as i32)]);
        assert!(data.iter().all(|&b| b == 42));
        assert_eq!(q.hints.as_ref().unwrap().progress.run, 0..1 << 20);
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn slow_hint_neither_delays_sync_nor_signals_guest() {
        let file = memory_file();
        let gate = EventFd::new(libc::EFD_NONBLOCK).unwrap();
        let mut q = queue(&file);
        delayed_hint(&mut q, &gate);
        let mut data = vec![0; MIN_WRITE_BYTES as usize];
        write(&mut q, &mut data, 0);
        assert_eq!(
            q.hints.as_ref().unwrap().progress.run,
            0..i64::from(MIN_WRITE_BYTES)
        );
        q.fsync(None).unwrap();
        assert_eq!(q.hints.as_ref().unwrap().progress.run, 0..0);
        q.fsync(Some(u64::MAX)).unwrap();
        q.raw.io_uring.submit_and_wait(1).unwrap();
        assert_eq!(q.complete(), [(u64::MAX, 0)]);
        assert!(q.hints.as_ref().unwrap().active);
        q.notifier().read().unwrap();
        gate.write(1).unwrap();
        q.hints.as_ref().unwrap().ring.submit_and_wait(1).unwrap();
        assert!(q.complete().is_empty());
        assert_eq!(
            q.notifier().read().unwrap_err().kind(),
            io::ErrorKind::WouldBlock
        );
        assert!(!q.hints.as_ref().unwrap().active);
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn full_hint_sq_cannot_fail_a_guest_write_or_flush() {
        let file = memory_file();
        let mut q = queue(&file);
        let h = q.hints.as_mut().unwrap();
        h.progress.extend(0, BATCH_BYTES as u32);
        // SAFETY: this unsubmitted NOP carries no pointers.
        unsafe {
            h.ring
                .submission()
                .push(&opcode::Nop::new().build())
                .unwrap()
        };
        write(&mut q, &mut vec![0; MIN_WRITE_BYTES as usize], 1);
        assert!(q.hints.is_none());
        write(&mut q, &mut [0; 512], 2);
        q.fsync(Some(3)).unwrap();
        q.raw.io_uring.submit_and_wait(1).unwrap();
        assert_eq!(q.complete(), [(3, 0)]);
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn failing_hint_does_not_replace_guest_sync_result() {
        let file = memory_file();
        let bad = EventFd::new(libc::EFD_NONBLOCK).unwrap();
        let mut q = queue(&file);
        let h = q.hints.as_mut().unwrap();
        let invalid = opcode::Fsync::new(types::Fd(bad.as_raw_fd())).build();
        // SAFETY: bad is a live eventfd. Fsync takes no user pointer.
        unsafe { h.ring.submission().push(&invalid).unwrap() };
        h.ring.submit_and_wait(1).unwrap();
        h.active = true;
        q.fsync(Some(4)).unwrap();
        q.raw.io_uring.submit_and_wait(1).unwrap();
        assert_eq!(q.complete(), [(4, 0)]);
        assert!(q.hints.is_none());
        q.fsync(None).unwrap();
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn guest_sync_errors_are_preserved() {
        let file = memory_file();
        let bad = EventFd::new(libc::EFD_NONBLOCK).unwrap();
        let mut q = queue(&file);
        q.raw = RawFileAsync::new(bad.as_raw_fd(), 8).unwrap();
        q.fsync(Some(5)).unwrap();
        q.raw.io_uring.submit_and_wait(1).unwrap();
        assert_eq!(q.complete(), [(5, -libc::EINVAL)]);
        assert!(
            matches!(q.fsync(None), Err(AsyncIoError::Fsync(e)) if e.raw_os_error() == Some(libc::EINVAL))
        );
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn late_hint_uses_registered_file_after_fd_reuse() {
        let file = memory_file();
        let mut h = Writeback::new(&file, 8).unwrap();
        let other = EventFd::new(libc::EFD_NONBLOCK).unwrap();
        // SAFETY: both descriptors are owned here. The replacement eventfd
        // cannot perform SyncFileRange. The registered file still can.
        assert_eq!(
            unsafe { libc::dup2(other.as_raw_fd(), file.as_raw_fd()) },
            file.as_raw_fd()
        );
        h.progress.extend(0, BATCH_BYTES as u32);
        h.on_completions(&[]).unwrap();
        h.ring.submit_and_wait(1).unwrap();
        h.reap().unwrap();
        assert_eq!((h.submitted, h.completed, h.failures), (1, 1, 0));
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn busy_hint_coalesces_and_teardown_does_not_wait_for_cqe() {
        let file = memory_file();
        let gate = EventFd::new(libc::EFD_NONBLOCK).unwrap();
        let mut q = queue(&file);
        delayed_hint(&mut q, &gate);
        let h = q.hints.as_mut().unwrap();
        h.progress.extend(0, BATCH_BYTES as u32);
        for _ in 0..8 {
            h.on_completions(&[]).unwrap();
        }
        assert_eq!(
            (h.progress.ready.unwrap().1.get(), h.submitted),
            ((BATCH_BYTES - KEEP_BYTES) as u32, 1)
        );
        let start = std::time::Instant::now();
        drop(q);
        assert!(start.elapsed().as_secs() < 1);
        gate.write(1).unwrap();
        let mut next = queue(&file);
        write(&mut next, &mut [0; 512], 1);
        assert_eq!(next.hints.as_ref().unwrap().submitted, 0);
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn both_sync_boundaries_retire_late_writes_and_permit_cookie_reuse() {
        let file = memory_file();
        let mut q = queue(&file);
        let n = 1 << 20;
        let mut data = vec![0x5au8; n];
        for flush in [None, Some(7)] {
            q.hints
                .as_mut()
                .unwrap()
                .progress
                .extend(0, BATCH_BYTES as u32);
            let iov = libc::iovec {
                iov_base: data.as_mut_ptr().cast(),
                iov_len: n,
            };
            q.write_vectored(0, vec![iov], 2).unwrap();
            // A live guest cookie may be reused only after its CQE is returned.
            // Delay delivery of that CQE until after issuing the real sync.
            q.fsync(flush).unwrap();
            let count = 1 + usize::from(flush.is_some());
            q.raw.io_uring.submit_and_wait(count).unwrap();
            let mut seen = q.complete();
            seen.sort_unstable();
            assert_eq!(seen.len(), count);
            assert_eq!(seen[0], (2, n as i32));
            if let Some(cookie) = flush {
                assert_eq!(seen[1], (cookie, 0));
            }
            let h = q.hints.as_ref().unwrap();
            assert!(h.progress.ready.is_none());
            assert_eq!((h.progress.run.clone(), h.submitted), (0..0, 0));
            write(&mut q, &mut data, 2);
            assert_eq!(q.hints.as_ref().unwrap().progress.run, 0..n as i64);
        }
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn small_writes_should_not_trigger_at_threshold() {
        let file = memory_file();
        let mut q = queue(&file);
        q.hints.as_mut().unwrap().progress.run = 0..BATCH_BYTES - 1;
        for i in 0..64 {
            write(&mut q, &mut [0; 4096], i % 8);
        }
        let h = q.hints.as_ref().unwrap();
        assert_eq!(
            (h.progress.run.clone(), h.submitted),
            (0..BATCH_BYTES - 1, 0)
        );
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn full_pending_is_retained_while_only_hint_is_busy() {
        let file = memory_file();
        let gate = EventFd::new(libc::EFD_NONBLOCK).unwrap();
        let mut q = queue(&file);
        delayed_hint(&mut q, &gate);
        q.hints
            .as_mut()
            .unwrap()
            .progress
            .extend(0, BATCH_BYTES as u32);
        let mut data = vec![1; 1 << 20];
        write(&mut q, &mut data, 1);
        write(&mut q, &mut data, 1);
        let h = q.hints.as_ref().unwrap();
        assert_eq!(
            (h.progress.ready.unwrap().1.get(), h.submitted),
            ((BATCH_BYTES - KEEP_BYTES) as u32, 1)
        );
        gate.write(1).unwrap();
        q.hints.as_mut().unwrap().ring.submit_and_wait(1).unwrap();
        assert!(q.complete().is_empty());
        let h = q.hints.as_mut().unwrap();
        assert_eq!((h.progress.ready, h.submitted, h.completed), (None, 2, 1));
        h.ring.submit_and_wait(1).unwrap();
        h.reap().unwrap();
        assert_eq!(h.completed, 2);
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn unaligned_cross_boundary_vectored_write_keeps_guest_data() {
        use std::os::unix::fs::FileExt;
        let file = memory_file();
        let mut q = queue(&file);
        let offset = BATCH_BYTES as i64 - 4097;
        let mut data = vec![0x7e; MIN_WRITE_BYTES as usize];
        let v = data
            .chunks_mut(4096)
            .map(|part| libc::iovec {
                iov_base: part.as_mut_ptr().cast(),
                iov_len: part.len(),
            })
            .collect();
        q.write_vectored(offset, v, 1).unwrap();
        q.raw.io_uring.submit_and_wait(1).unwrap();
        assert_eq!(q.complete(), [(1, MIN_WRITE_BYTES as i32)]);
        assert_eq!(
            q.hints.as_ref().unwrap().progress.run,
            offset..offset + i64::from(MIN_WRITE_BYTES)
        );
        q.fsync(None).unwrap();
        let mut check = vec![0; data.len()];
        file.read_exact_at(&mut check, offset as u64).unwrap();
        assert_eq!(check, data);
    }

    #[test]
    fn only_adjacent_writes_extend_and_forward_gaps_close_runs() {
        let mut p = Progress::default();
        let start = 135 << 20;
        for i in 0..128 {
            p.extend(start + i * (1 << 20), 1 << 20);
            p.extend(0, 4096);
        }
        let split = BATCH_BYTES - KEEP_BYTES;
        assert_eq!(
            p.ready.take().map(|(o, n)| (o, n.get())),
            Some((start, split as u32))
        );
        assert_eq!(p.run, start + split..start + BATCH_BYTES);
        p.extend(start + BATCH_BYTES + 4096, MIN_WRITE_BYTES);
        let ready = p.ready.unwrap();
        assert_eq!((ready.0, ready.1.get()), (start + split, KEEP_BYTES as u32));
        p.extend(1 << 30, BATCH_BYTES as u32);
        assert_eq!(p.ready, Some(ready));
        assert_eq!(p.run, (1 << 30) + split..(1 << 30) + BATCH_BYTES);
    }

    #[test]
    fn no_ranges_from_repeats_small_gaps_backtracking_or_overflow() {
        let mut p = Progress::default();
        p.extend(-1, MIN_WRITE_BYTES);
        p.extend(i64::MAX, MIN_WRITE_BYTES);
        assert_eq!(p.run, 0..0);
        for _ in 0..16 {
            p.extend(0, MIN_RUN_BYTES as u32);
            p.extend(MIN_RUN_BYTES - 1, MIN_RUN_BYTES as u32 - 1);
            p.extend(2 * MIN_RUN_BYTES, MIN_WRITE_BYTES);
            assert!(p.ready.is_none());
        }
        let start = i64::MAX - MIN_RUN_BYTES;
        p.extend(start, MIN_RUN_BYTES as u32);
        assert_eq!(p.run, start..i64::MAX);
        assert!(p.ready.is_none());
        p.extend(0, MIN_RUN_BYTES as u32);
        p.extend(MIN_RUN_BYTES + 1, MIN_WRITE_BYTES);
        let ready = p.ready.unwrap();
        assert_eq!((ready.0, ready.1.get()), (0, MIN_RUN_BYTES as u32));
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn adjacent_successes_submit_a_range_without_changing_results() {
        let f = memory_file();
        let mut q = queue(&f);
        let mut buf = vec![0x77u8; 1 << 20];
        for i in 0..128 {
            let v = libc::iovec {
                iov_base: buf.as_mut_ptr().cast(),
                iov_len: buf.len(),
            };
            q.write_vectored(4096 + (i << 20), vec![v], 5).unwrap();
            q.raw.io_uring.submit_and_wait(1).unwrap();
            assert_eq!(q.complete(), [(5, 1 << 20)]);
        }
        let h = q.hints.as_mut().unwrap();
        assert_eq!(h.submitted, 1);
        assert!(h.progress.ready.is_none());
        h.ring.submit_and_wait(1).unwrap();
        h.reap().unwrap();
        assert_eq!((h.completed, h.failures), (1, 0));
    }

    #[test]
    fn small_fragments_only_extend_an_existing_adjacent_run() {
        let mut p = Progress::default();
        for i in 0..32768 {
            p.extend(i * 4096, 4096);
        }
        assert_eq!(p.run, 0..0);
        assert!(p.ready.is_none());
        let base = 135 << 20;
        for i in 0..128 {
            let off = base + (i << 20);
            p.extend(off, 504 << 10);
            p.extend(off + (504 << 10), 504 << 10);
            p.extend(off + (1008 << 10) + 4096, 16 << 10);
            p.extend(off + (1008 << 10), 16 << 10);
        }
        assert_eq!(p.ready.unwrap().0, base);
        assert_eq!(p.ready.unwrap().1.get(), 96 << 20);
        assert_eq!(p.run, base + (96 << 20)..base + (128 << 20));
    }

    #[test]
    fn deferred_ranges_merge_forward_only_and_never_wrap() {
        let mut p = Progress::default();
        p.extend(0, 128 << 20);
        p.extend(128 << 20, 96 << 20);
        assert_eq!(p.ready.unwrap().1.get(), 192 << 20);
        p.extend(256 << 20, 128 << 20);
        assert_eq!(p.ready.unwrap().1.get(), 224 << 20);
        p.extend(0, 128 << 20);
        assert_eq!(p.ready.unwrap().1.get(), 224 << 20);
        p.ready = Some((0, std::num::NonZeroU32::new(u32::MAX).unwrap()));
        p.run = i64::from(u32::MAX)..i64::from(u32::MAX) + 4096;
        p.offer(p.run.end);
        assert_eq!(p.ready.unwrap().1.get(), u32::MAX);
        let mut edge = Progress::default();
        edge.extend(i64::MAX - 131072, 131072);
        edge.extend(i64::MAX, 1);
        assert_eq!(edge.run.end, i64::MAX);
        assert!(edge.ready.is_none());
    }

    #[test]
    #[ignore = "requires io_uring"]
    fn short_or_failed_fragment_never_bridges_a_hole() {
        let mut h = Writeback::new(&memory_file(), 8).unwrap();
        h.record(0, 0, 504 << 10);
        h.account(&[(0, 504 << 10)]);
        for result in [0, 4095, -libc::EIO] {
            h.record(1, 504 << 10, 8192);
            h.account(&[(1, result)]);
            assert_eq!(h.progress.run, 0..504 << 10);
        }
        h.record(1, 508 << 10, 4096);
        h.account(&[(1, 4096)]);
        assert_eq!(h.progress.run, 0..504 << 10);
        h.record(1, 504 << 10, 8192);
        h.account(&[(1, 8192)]);
        assert_eq!(h.progress.run, 0..512 << 10);
    }

    #[test]
    fn adjacent_small_stream_cannot_extend_a_completed_run() {
        let mut p = Progress::default();
        let start = 648 << 20;
        p.extend(start, 80 << 20);
        for n in 0..16384 {
            p.extend((728 << 20) + n * 4096, 4096);
        }
        assert_eq!(p.run, start..728 << 20);
        assert!(p.ready.is_none());
        p.extend(820 << 20, 1 << 20);
        let (off, len) = p.ready.unwrap();
        assert_eq!((off, len.get()), (start, 80 << 20));
    }

    #[test]
    fn tail_must_complete_a_run_relative_unit_even_at_unaligned_offsets() {
        let mut p = Progress::default();
        let start = 123;
        let split = start + (508 << 10);
        p.extend(start, 508 << 10);
        p.extend(split, 4095);
        p.extend(split, 4097);
        p.extend(split + 1, 4095);
        assert_eq!(p.run, start..split);
        p.extend(split, 4096);
        assert_eq!(p.run, start..split + 4096);
        p.extend(split + 4096, 4096);
        assert_eq!(p.run, start..split + 4096);
    }
}
