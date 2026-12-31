// Copyright (C) 2026 Tencent. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//! Sticky integrity state shared by foreground I/O and the writebehind worker.

use super::format::{CubestorInfo, CUBESTOR_LOCAL_OFF_FLAGS, CUBESTOR_L_F_WRITE_ERROR_SEEN};
use crate::core::Error;
use crate::io_util::{fdatasync_fd, lock_unpoison, pread_full, pwrite_full};
use crate::observe;
use std::io;
use std::os::fd::{AsRawFd, OwnedFd};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Mutex;

/// Live `sync` cannot take the image flock held by the daemon. Serialize its
/// final local header read/modify/write with delayed writeback errors using
/// an independent byte-range lock. Never hold this across shared I/O or sync.
pub struct LocalFlagsLock<'a> {
    fd: &'a OwnedFd,
    range: libc::flock,
}

impl<'a> LocalFlagsLock<'a> {
    pub fn acquire(fd: &'a OwnedFd, header_begin: u64) -> io::Result<Self> {
        // SAFETY: zero is valid for every field, including l_pid for OFD locks.
        let mut range: libc::flock = unsafe { std::mem::zeroed() };
        range.l_type = libc::F_WRLCK as _;
        range.l_whence = libc::SEEK_SET as _;
        range.l_start = (header_begin + CUBESTOR_LOCAL_OFF_FLAGS as u64) as _;
        range.l_len = 8;
        Self::apply(fd, &range)?;
        Ok(Self { fd, range })
    }

    fn apply(fd: &OwnedFd, range: &libc::flock) -> io::Result<()> {
        loop {
            // SAFETY: the kernel validates fd and reads the supplied flock.
            if unsafe { libc::fcntl(fd.as_raw_fd(), libc::F_OFD_SETLKW, range) } == 0 {
                return Ok(());
            }
            let err = io::Error::last_os_error();
            if err.kind() != io::ErrorKind::Interrupted {
                return Err(err);
            }
        }
    }
}

impl Drop for LocalFlagsLock<'_> {
    fn drop(&mut self) {
        self.range.l_type = libc::F_UNLCK as _;
        let _ = Self::apply(self.fd, &self.range);
    }
}

pub fn persist_write_error(fd: &OwnedFd, header_begin: u64) -> io::Result<()> {
    let offset = header_begin + CUBESTOR_LOCAL_OFF_FLAGS as u64;
    {
        let _lock = LocalFlagsLock::acquire(fd, header_begin)?;
        let mut raw = [0; 8];
        pread_full(fd.as_raw_fd(), &mut raw, offset)?;
        let flags = u64::from_ne_bytes(raw) | CUBESTOR_L_F_WRITE_ERROR_SEEN;
        pwrite_full(fd.as_raw_fd(), &flags.to_ne_bytes(), offset)?;
    }
    fdatasync_fd(fd.as_raw_fd())
}

pub(super) struct WriteError {
    header_begin: u64,
    failed: AtomicBool,
    // Serializes flag read-modify-write with normal policy flag changes.
    // A failed persistence attempt leaves the in-memory bit set for retry.
    pub persisted: Mutex<bool>,
    device_writes: AtomicBool,
}

impl WriteError {
    pub fn new(info: &CubestorInfo) -> Self {
        let failed = info.local_flags & CUBESTOR_L_F_WRITE_ERROR_SEEN != 0;
        Self {
            header_begin: info.local_header_begin,
            failed: AtomicBool::new(failed),
            persisted: Mutex::new(failed),
            device_writes: AtomicBool::new(false),
        }
    }

    pub fn active(&self) -> bool {
        self.failed.load(Ordering::Acquire)
    }

    /// A live CLI sync can also set the marker through a different descriptor.
    pub fn check(&self, fd: &OwnedFd, name: &str) -> crate::core::Result<()> {
        if self.active() {
            return Err(Error::volume_write_error_seen(name));
        }
        let mut raw = [0; 8];
        let offset = self.header_begin + CUBESTOR_LOCAL_OFF_FLAGS as u64;
        pread_full(fd.as_raw_fd(), &mut raw, offset)?;
        if self.active() || u64::from_ne_bytes(raw) & CUBESTOR_L_F_WRITE_ERROR_SEEN != 0 {
            return Err(Error::volume_write_error_seen(name));
        }
        Ok(())
    }

    pub fn begin_device_write(&self) {
        if !self.device_writes.load(Ordering::Relaxed) {
            self.device_writes.store(true, Ordering::Release);
        }
    }

    pub fn record(&self, fd: &OwnedFd, name: &str, cause: &dyn std::fmt::Display) {
        // Read cache copy-up alone has no authoritative device data to lose.
        if !self.device_writes.load(Ordering::Acquire) {
            return;
        }
        if !self.failed.swap(true, Ordering::AcqRel) {
            observe::error(format_args!(
                "{name}: write failed: {cause}; setting WRITE_ERROR_SEEN"
            ));
        }
        self.persist(fd, name);
    }

    pub fn persist(&self, fd: &OwnedFd, name: &str) {
        if !self.active() {
            return;
        }
        let mut persisted = lock_unpoison(&self.persisted);
        if !*persisted {
            match persist_write_error(fd, self.header_begin) {
                Ok(()) => *persisted = true,
                Err(err) => observe::error(format_args!(
                    "{name}: cannot persist WRITE_ERROR_SEEN: {err}"
                )),
            }
        }
    }
}
