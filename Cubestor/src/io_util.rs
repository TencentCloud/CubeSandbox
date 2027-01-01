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

//! Low-level EINTR-safe Linux file, socket, flock, and atomic rename helpers.

use std::alloc::{alloc, alloc_zeroed, dealloc, handle_alloc_error, Layout};
use std::cell::RefCell;
use std::collections::VecDeque;
use std::ffi::CString;
use std::io;
use std::ops::{Deref, DerefMut};
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::path::Path;
use std::ptr::{self, NonNull};
use std::slice;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Condvar, Mutex, MutexGuard, RwLock, RwLockReadGuard, RwLockWriteGuard};
use std::time::Instant;

/// Default bounded pending-connection queue shared by control and frontend
/// accept loops (`control`, `ublk`, `nbd`, `nvme`).
pub const ACCEPT_QUEUE_CAPACITY: usize = 512;

/// Upper bound for configurable `accept-queue` capacity.
pub const MAX_ACCEPT_QUEUE_CAPACITY: usize = 65536;

/// Fixed worker pool bounds for control/handshake queues (`threads.clamp(MIN, MAX)`).
pub const ACCEPT_WORKERS_MIN: usize = 4;
pub const ACCEPT_WORKERS_MAX: usize = 16;

/// Compute the socket `listen(2)` backlog from the configured accept queue size.
///
/// Rust's `TcpListener::bind` and `UnixListener::bind` default to `listen(fd, 128)`.
/// Raising the backlog to match `queue_capacity` (clamped to `128..=65535`, and
/// further clamped by Linux `net.core.somaxconn`) keeps bursty control and
/// frontend connections from overflowing the kernel accept queue before the
/// accept loop drains them into `BoundedQueue`.
pub fn listen_backlog_for_queue(queue_capacity: usize) -> libc::c_int {
    queue_capacity.clamp(128, 65535) as libc::c_int
}

/// Alignment (bytes) required for Linux `O_DIRECT` data buffers and offsets.
pub const DIRECT_IO_ALIGN: usize = 4096;

/// Cap for thread-local `O_DIRECT` bounce and zero buffers so a single large
/// I/O does not retain megabytes of per-thread memory.
const DIRECT_BOUNCE_MAX: usize = 512 * 1024;
const DIRECT_ZERO_BUF_MAX: usize = 256 * 1024;

/// Owned byte buffer whose base pointer is always 4 KiB-aligned for zero-copy
/// `O_DIRECT` I/O.
pub struct AlignedBuf {
    ptr: NonNull<u8>,
    len: usize,
    cap: usize,
}

// SAFETY: `AlignedBuf` uniquely owns its heap allocation, just like `Vec<u8>`.
unsafe impl Send for AlignedBuf {}
// SAFETY: Shared references only allow immutable slice access, just like `Vec<u8>`.
unsafe impl Sync for AlignedBuf {}

impl AlignedBuf {
    /// Allocate a zero-initialized 4 KiB-aligned buffer of `len` bytes.
    pub fn new(len: usize) -> Self {
        Self::try_new(len)
            .unwrap_or_else(|| handle_alloc_error(Self::layout(Self::round_up_cap(len))))
    }

    /// Fallible allocation for bounded, peer-supplied request lengths.
    pub(crate) fn try_new(len: usize) -> Option<Self> {
        if len == 0 {
            return Some(Self::empty());
        }
        let layout = Layout::from_size_align(len, DIRECT_IO_ALIGN)
            .ok()?
            .pad_to_align();
        // SAFETY: `layout` is valid and nonempty.
        let ptr = NonNull::new(unsafe { alloc_zeroed(layout) })?;
        Some(Self {
            ptr,
            len,
            cap: layout.size(),
        })
    }

    /// Create an empty buffer without allocating.
    pub fn empty() -> Self {
        #[repr(align(4096))]
        struct Aligned;
        const _: () = assert!(std::mem::align_of::<Aligned>() == DIRECT_IO_ALIGN);
        Self {
            ptr: NonNull::<Aligned>::dangling().cast(),
            len: 0,
            cap: 0,
        }
    }

    #[inline]
    pub fn len(&self) -> usize {
        self.len
    }

    pub(crate) fn capacity(&self) -> usize {
        self.cap
    }

    #[inline]
    pub fn is_empty(&self) -> bool {
        self.len == 0
    }

    #[inline]
    pub fn as_slice(&self) -> &[u8] {
        // SAFETY: `self.ptr` is non-null, 4 KiB-aligned, and valid for `self.len`
        // initialized bytes (or `self.len == 0`).
        unsafe { slice::from_raw_parts(self.ptr.as_ptr(), self.len) }
    }

    #[inline]
    pub fn as_mut_slice(&mut self) -> &mut [u8] {
        // SAFETY: `self.ptr` is uniquely owned, 4 KiB-aligned, and valid for
        // `self.len` initialized bytes (or `self.len == 0`).
        unsafe { slice::from_raw_parts_mut(self.ptr.as_ptr(), self.len) }
    }

    /// Resize the buffer to `new_len`, filling any newly exposed bytes with `val`.
    pub fn resize(&mut self, new_len: usize, val: u8) {
        if new_len <= self.cap {
            if new_len > self.len {
                // SAFETY: `self.len..new_len` lies within the allocated `self.cap`.
                unsafe {
                    ptr::write_bytes(self.ptr.as_ptr().add(self.len), val, new_len - self.len);
                }
            }
            self.len = new_len;
            return;
        }

        let new_cap = Self::round_up_cap(new_len);
        let new_layout = Self::layout(new_cap);
        // SAFETY: `new_cap >= DIRECT_IO_ALIGN > 0` and `new_layout` is valid.
        let raw = unsafe { alloc(new_layout) };
        let Some(new_ptr) = NonNull::new(raw) else {
            handle_alloc_error(new_layout);
        };
        if self.len > 0 {
            // SAFETY: Old and new allocations do not overlap and both hold at
            // least `self.len` bytes.
            unsafe {
                ptr::copy_nonoverlapping(self.ptr.as_ptr(), new_ptr.as_ptr(), self.len);
            }
        }
        if new_len > self.len {
            // SAFETY: `self.len..new_len` lies within `new_cap`.
            unsafe {
                ptr::write_bytes(new_ptr.as_ptr().add(self.len), val, new_len - self.len);
            }
        }
        if self.cap > 0 {
            let old_layout = Self::layout(self.cap);
            // SAFETY: `self.ptr` was allocated with `old_layout`.
            unsafe {
                dealloc(self.ptr.as_ptr(), old_layout);
            }
        }
        self.ptr = new_ptr;
        self.cap = new_cap;
        self.len = new_len;
    }

    #[inline]
    fn round_up_cap(len: usize) -> usize {
        let mask = DIRECT_IO_ALIGN - 1;
        len.checked_add(mask)
            .map(|v| v & !mask)
            .expect("AlignedBuf capacity overflow")
    }

    #[inline]
    fn layout(cap: usize) -> Layout {
        Layout::from_size_align(cap, DIRECT_IO_ALIGN).expect("AlignedBuf layout overflow")
    }
}

impl Deref for AlignedBuf {
    type Target = [u8];

    #[inline]
    fn deref(&self) -> &[u8] {
        self.as_slice()
    }
}

impl DerefMut for AlignedBuf {
    #[inline]
    fn deref_mut(&mut self) -> &mut [u8] {
        self.as_mut_slice()
    }
}

impl Drop for AlignedBuf {
    fn drop(&mut self) {
        if self.cap > 0 {
            let layout = Self::layout(self.cap);
            // SAFETY: `self.ptr` was allocated with `layout`.
            unsafe {
                dealloc(self.ptr.as_ptr(), layout);
            }
        }
    }
}

thread_local! {
    static DIRECT_BOUNCE: RefCell<AlignedBuf> = RefCell::new(AlignedBuf::empty());
    static DIRECT_ZEROS: RefCell<AlignedBuf> = RefCell::new(AlignedBuf::empty());
}

use crate::backend::overlay::format::{
    apply_local_header, bitmap_bytes, decode_u32s, encode_u32s, header_load, local_header_written,
    metadata_begin, CubestorInfo, CUBESTOR_HEADER_SIZE,
};
use crate::core::{Error, Result};

#[inline]
pub fn lock_unpoison<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(|e| e.into_inner())
}

#[inline]
pub fn read_unpoison<T>(rw: &RwLock<T>) -> RwLockReadGuard<'_, T> {
    let _lock = crate::perf::enter_stage(crate::perf::Stage::Lock);
    rw.read().unwrap_or_else(|e| e.into_inner())
}

#[inline]
pub fn write_unpoison<T>(rw: &RwLock<T>) -> RwLockWriteGuard<'_, T> {
    let _lock = crate::perf::enter_stage(crate::perf::Stage::Lock);
    rw.write().unwrap_or_else(|e| e.into_inner())
}

#[inline]
pub fn pread_full(fd: RawFd, mut buf: &mut [u8], mut offset: u64) -> io::Result<()> {
    while !buf.is_empty() {
        // SAFETY: `buf` is a valid mutable byte slice for `buf.len()` bytes; kernel validates `fd`.
        let rc = unsafe {
            libc::pread(
                fd,
                buf.as_mut_ptr() as *mut libc::c_void,
                buf.len(),
                offset as libc::off_t,
            )
        };
        if rc < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(err);
        }
        if rc == 0 {
            return Err(io::Error::from_raw_os_error(libc::EIO));
        }
        let n = rc as usize;
        buf = &mut buf[n..];
        offset += n as u64;
    }
    Ok(())
}

#[inline]
pub fn pwrite_full_counted(
    fd: RawFd,
    mut buf: &[u8],
    mut offset: u64,
) -> std::result::Result<(), (usize, io::Error)> {
    let mut written = 0usize;
    while !buf.is_empty() {
        // SAFETY: `buf` is a valid byte slice for `buf.len()` bytes; kernel validates `fd`.
        let rc = unsafe {
            libc::pwrite(
                fd,
                buf.as_ptr() as *const libc::c_void,
                buf.len(),
                offset as libc::off_t,
            )
        };
        if rc < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err((written, err));
        }
        if rc == 0 {
            return Err((written, io::Error::from_raw_os_error(libc::EIO)));
        }
        let n = rc as usize;
        written += n;
        buf = &buf[n..];
        offset += n as u64;
    }
    Ok(())
}

#[inline]
pub fn pwrite_full(fd: RawFd, buf: &[u8], offset: u64) -> io::Result<()> {
    pwrite_full_counted(fd, buf, offset).map_err(|(_, err)| err)
}

#[inline]
pub fn pread_block(
    fd: RawFd,
    data_begin: u64,
    blk: u32,
    block_size: u32,
    buf: &mut [u8],
) -> io::Result<()> {
    debug_assert!(blk >= 1);
    let _local = crate::perf::enter_stage(crate::perf::Stage::Local);
    let off = data_begin + (blk as u64 - 1) * (block_size as u64);
    pread_full(fd, buf, off)
}

#[inline]
pub fn pread_blocks(
    fd: RawFd,
    data_begin: u64,
    start_blk: u32,
    block_count: u32,
    block_size: u32,
    buf: &mut [u8],
) -> io::Result<()> {
    debug_assert!(start_blk >= 1);
    debug_assert_eq!(buf.len(), (block_count as usize) * (block_size as usize));
    let _local = crate::perf::enter_stage(crate::perf::Stage::Local);
    let off = data_begin + (start_blk as u64 - 1) * (block_size as u64);
    pread_full(fd, buf, off)
}

#[inline]
pub fn pwrite_block(
    fd: RawFd,
    data_begin: u64,
    blk: u32,
    block_size: u32,
    buf: &[u8],
) -> io::Result<()> {
    debug_assert!(blk >= 1);
    let _local = crate::perf::enter_stage(crate::perf::Stage::Local);
    let off = data_begin + (blk as u64 - 1) * (block_size as u64);
    pwrite_full(fd, buf, off)
}

#[inline]
pub fn pwrite_blocks(
    fd: RawFd,
    data_begin: u64,
    start_blk: u32,
    block_count: u32,
    block_size: u32,
    buf: &[u8],
) -> io::Result<()> {
    debug_assert!(start_blk >= 1);
    debug_assert_eq!(buf.len(), (block_count as usize) * (block_size as usize));
    let _local = crate::perf::enter_stage(crate::perf::Stage::Local);
    let off = data_begin + (start_blk as u64 - 1) * (block_size as u64);
    pwrite_full(fd, buf, off)
}

/// Write `buf` at `off` to an `O_DIRECT` file descriptor.
///
/// Both `off` and `buf.len()` must be 4 KiB-aligned (guaranteed for block-aligned
/// writes on volumes with `block_size >= 4096`). If `buf.as_ptr()` is already
/// 4 KiB-aligned (e.g., an [`AlignedBuf`]), this issues `pwrite` directly with
/// zero copies; otherwise it copies through a thread-local 4 KiB-aligned bounce
/// buffer in chunks of up to 512 KiB.
pub fn pwrite_full_direct_counted(
    fd: RawFd,
    buf: &[u8],
    off: u64,
) -> std::result::Result<(), (usize, io::Error)> {
    if buf.is_empty() {
        return Ok(());
    }
    if !off.is_multiple_of(DIRECT_IO_ALIGN as u64) || !buf.len().is_multiple_of(DIRECT_IO_ALIGN) {
        return Err((
            0,
            io::Error::new(
                io::ErrorKind::InvalidInput,
                "direct write offset and length must be multiples of 4 KiB",
            ),
        ));
    }
    if (buf.as_ptr() as usize).is_multiple_of(DIRECT_IO_ALIGN) {
        return pwrite_full_counted(fd, buf, off);
    }
    DIRECT_BOUNCE.with(|cell| {
        let mut bounce = cell.borrow_mut();
        let target = buf.len().min(DIRECT_BOUNCE_MAX);
        if bounce.len() < target {
            bounce.resize(target, 0);
        }
        let mut written = 0usize;
        while written < buf.len() {
            let chunk = (buf.len() - written).min(DIRECT_BOUNCE_MAX);
            bounce[..chunk].copy_from_slice(&buf[written..written + chunk]);
            pwrite_full_counted(fd, &bounce[..chunk], off + written as u64)
                .map_err(|(n, err)| (written + n, err))?;
            written += chunk;
        }
        Ok(())
    })
}

#[cfg(test)]
pub fn pwrite_full_direct(fd: RawFd, buf: &[u8], off: u64) -> io::Result<()> {
    pwrite_full_direct_counted(fd, buf, off).map_err(|(_, err)| err)
}

/// Zero-fill `block_count` contiguous blocks starting at `start_blk` on an
/// `O_DIRECT` file descriptor using a thread-local 4 KiB-aligned zero buffer,
/// returning the number of bytes written before any error.
pub fn pwrite_zero_blocks_direct_counted(
    fd: RawFd,
    data_begin: u64,
    start_blk: u32,
    block_count: u32,
    block_size: u32,
) -> std::result::Result<(), (usize, io::Error)> {
    if block_count == 0 {
        return Ok(());
    }
    debug_assert!(start_blk >= 1);
    let bs = block_size as usize;
    let total = (block_count as usize) * bs;
    let max_chunk = (DIRECT_ZERO_BUF_MAX / bs).max(1) * bs;
    let target = total.min(max_chunk);
    let mut off = data_begin + (start_blk as u64 - 1) * (block_size as u64);
    DIRECT_ZEROS.with(|cell| {
        let mut zeros = cell.borrow_mut();
        if zeros.len() < target {
            zeros.resize(target, 0);
        }
        let mut written = 0usize;
        let mut rem = total;
        while rem > 0 {
            let chunk = rem.min(target);
            pwrite_full_direct_counted(fd, &zeros[..chunk], off)
                .map_err(|(n, err)| (written + n, err))?;
            written += chunk;
            off += chunk as u64;
            rem -= chunk;
        }
        Ok(())
    })
}

/// Zero-fill `block_count` contiguous blocks starting at `start_blk` on an
/// `O_DIRECT` file descriptor using a thread-local 4 KiB-aligned zero buffer.
#[cfg(test)]
pub fn pwrite_zero_blocks_direct(
    fd: RawFd,
    data_begin: u64,
    start_blk: u32,
    block_count: u32,
    block_size: u32,
) -> io::Result<()> {
    pwrite_zero_blocks_direct_counted(fd, data_begin, start_blk, block_count, block_size)
        .map_err(|(_, err)| err)
}

/// Start asynchronous writeback of dirty pages in `[offset, offset + len)`
/// without waiting for completion and without evicting the pages from cache.
pub fn sync_file_range_write(fd: RawFd, offset: u64, len: u64) -> io::Result<()> {
    if len == 0 {
        return Ok(());
    }
    sync_file_range_flags(fd, offset, len, libc::SYNC_FILE_RANGE_WRITE)
}

#[cfg(test)]
thread_local! {
    pub(crate) static FAIL_FILE_WRITEBACK: std::cell::Cell<Option<i32>> = const { std::cell::Cell::new(None) };
}

/// Linux interprets length zero as "through EOF", unlike our range helpers.
pub(crate) fn start_file_writeback(fd: RawFd) -> io::Result<()> {
    #[cfg(test)]
    if let Some(errno) = FAIL_FILE_WRITEBACK.take() {
        return Err(io::Error::from_raw_os_error(errno));
    }
    sync_file_range_flags(fd, 0, 0, libc::SYNC_FILE_RANGE_WRITE)
}

/// Wait for any in-flight writeback on `[offset, offset + len)` to finish
/// without initiating new writeback or waiting on later writes.
pub fn sync_file_range_wait_before(fd: RawFd, offset: u64, len: u64) -> io::Result<()> {
    if len == 0 {
        return Ok(());
    }
    sync_file_range_flags(fd, offset, len, libc::SYNC_FILE_RANGE_WAIT_BEFORE)
}

fn sync_file_range_flags(fd: RawFd, offset: u64, len: u64, flags: u32) -> io::Result<()> {
    loop {
        // SAFETY: Kernel validates `fd`, `offset`, `len`, and flags.
        let rc = unsafe {
            libc::sync_file_range(fd, offset as libc::off64_t, len as libc::off64_t, flags)
        };
        if rc == 0 {
            return Ok(());
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

/// Advise the kernel to disable sequential readahead on `fd`.
pub fn fadvise_random(fd: RawFd) -> io::Result<()> {
    // SAFETY: Kernel validates `fd` and returns a positive errno on failure.
    let rc = unsafe { libc::posix_fadvise(fd, 0, 0, libc::POSIX_FADV_RANDOM) };
    if rc == 0 {
        Ok(())
    } else {
        Err(io::Error::from_raw_os_error(rc))
    }
}

pub fn fdatasync_fd(fd: RawFd) -> io::Result<()> {
    loop {
        // SAFETY: Kernel validates `fd` and returns EBADF if invalid.
        if unsafe { libc::fdatasync(fd) } == 0 {
            return Ok(());
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

pub fn fsync_fd(fd: RawFd) -> io::Result<()> {
    loop {
        // SAFETY: Kernel validates `fd` and returns EBADF if invalid.
        if unsafe { libc::fsync(fd) } == 0 {
            return Ok(());
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

pub fn fsync_dir(dir: &Path) -> io::Result<()> {
    let fd = open_path(dir, libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC, 0)?;
    fsync_fd(fd.as_raw_fd())
}

pub fn ftruncate_fd(fd: RawFd, len: u64) -> io::Result<()> {
    loop {
        // SAFETY: Kernel validates `fd`; `len` is passed as `off_t`.
        if unsafe { libc::ftruncate(fd, len as libc::off_t) } == 0 {
            return Ok(());
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

pub fn fstat_fd(fd: RawFd) -> io::Result<libc::stat> {
    // SAFETY: `libc::stat` is a plain C struct initialized by `fstat` below.
    let mut st: libc::stat = unsafe { std::mem::zeroed() };
    // SAFETY: `st` is valid for writes; kernel validates `fd`.
    if unsafe { libc::fstat(fd, &mut st) } < 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(st)
    }
}

pub fn stat_path(path: &Path) -> io::Result<libc::stat> {
    let cpath = CString::new(path.to_string_lossy().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "path contains NUL"))?;
    // SAFETY: `libc::stat` is a plain C struct initialized by `stat` below.
    let mut st: libc::stat = unsafe { std::mem::zeroed() };
    // SAFETY: `cpath` is a valid NUL-terminated path and `st` is valid for writes.
    if unsafe { libc::stat(cpath.as_ptr(), &mut st) } < 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(st)
    }
}

pub fn open_path(path: &Path, flags: libc::c_int, mode: libc::mode_t) -> io::Result<OwnedFd> {
    let cpath = CString::new(path.to_string_lossy().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "path contains NUL"))?;
    loop {
        // SAFETY: `cpath` is a valid NUL-terminated path string.
        let fd = unsafe { libc::open(cpath.as_ptr(), flags, mode as libc::c_uint) };
        if fd >= 0 {
            // SAFETY: `fd >= 0` is a freshly opened descriptor exclusively owned here.
            return Ok(unsafe { OwnedFd::from_raw_fd(fd) });
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

pub fn openat_fd(
    dirfd: RawFd,
    name: &str,
    flags: libc::c_int,
    mode: libc::mode_t,
) -> io::Result<OwnedFd> {
    let cname = CString::new(name)
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "name contains NUL"))?;
    loop {
        // SAFETY: `cname` is a valid NUL-terminated string; kernel validates `dirfd`.
        let fd = unsafe { libc::openat(dirfd, cname.as_ptr(), flags, mode as libc::c_uint) };
        if fd >= 0 {
            // SAFETY: `fd >= 0` is a freshly opened descriptor exclusively owned here.
            return Ok(unsafe { OwnedFd::from_raw_fd(fd) });
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

pub fn unlinkat_name(dirfd: RawFd, name: &str) {
    if let Ok(cname) = CString::new(name) {
        // SAFETY: `cname` is a valid NUL-terminated string; kernel validates `dirfd`.
        unsafe { libc::unlinkat(dirfd, cname.as_ptr(), 0) };
    }
}

pub fn lock_file_ex(fd: RawFd) -> io::Result<()> {
    loop {
        // SAFETY: Kernel validates `fd` and applies advisory flock.
        if unsafe { libc::flock(fd, libc::LOCK_EX) } == 0 {
            return Ok(());
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

/// Non-blocking `flock(LOCK_EX | LOCK_NB)`: returns `Ok(true)` if acquired,
/// `Ok(false)` on `EWOULDBLOCK`, or `Err` on other errors.
pub fn lock_file_try(fd: RawFd) -> io::Result<bool> {
    loop {
        // SAFETY: Kernel validates `fd` and attempts non-blocking exclusive flock.
        if unsafe { libc::flock(fd, libc::LOCK_EX | libc::LOCK_NB) } == 0 {
            return Ok(true);
        }
        let err = io::Error::last_os_error();
        if err.kind() == io::ErrorKind::Interrupted {
            continue;
        }
        if err.raw_os_error() == Some(libc::EWOULDBLOCK) || err.raw_os_error() == Some(libc::EAGAIN)
        {
            return Ok(false);
        }
        return Err(err);
    }
}

/// Non-blocking `flock(LOCK_SH | LOCK_NB)`: returns `Ok(true)` if acquired,
/// `Ok(false)` when an exclusive holder exists, or `Err` on other errors.
pub fn lock_file_try_shared(fd: RawFd) -> io::Result<bool> {
    loop {
        // SAFETY: Kernel validates `fd` and attempts non-blocking shared flock.
        if unsafe { libc::flock(fd, libc::LOCK_SH | libc::LOCK_NB) } == 0 {
            return Ok(true);
        }
        let err = io::Error::last_os_error();
        if err.kind() == io::ErrorKind::Interrupted {
            continue;
        }
        if err.raw_os_error() == Some(libc::EWOULDBLOCK) || err.raw_os_error() == Some(libc::EAGAIN)
        {
            return Ok(false);
        }
        return Err(err);
    }
}

pub fn write_zeros(fd: RawFd, mut offset: u64, mut len: u64) -> io::Result<()> {
    let buf = [0u8; 65536];
    while len > 0 {
        let n = len.min(buf.len() as u64) as usize;
        pwrite_full(fd, &buf[..n], offset)?;
        offset += n as u64;
        len -= n as u64;
    }
    Ok(())
}

/// Preallocate physical extents for `[offset, offset + len)` without changing
/// the file's logical size.
pub fn fallocate_keep_size(fd: RawFd, offset: u64, len: u64) -> io::Result<()> {
    if len == 0 {
        return Ok(());
    }
    let off =
        libc::off_t::try_from(offset).map_err(|_| io::Error::from_raw_os_error(libc::EINVAL))?;
    let size =
        libc::off_t::try_from(len).map_err(|_| io::Error::from_raw_os_error(libc::EINVAL))?;
    loop {
        // SAFETY: Kernel validates `fd`, `mode`, `off`, and `size`.
        let rc = unsafe { libc::fallocate(fd, libc::FALLOC_FL_KEEP_SIZE, off, size) };
        if rc == 0 {
            return Ok(());
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

/// Best-effort hole punch that never falls back to writing zeroes.
pub fn punch_hole_best_effort(fd: RawFd, offset: u64, len: u64) {
    if len == 0 {
        return;
    }
    let (Ok(off), Ok(size)) = (libc::off_t::try_from(offset), libc::off_t::try_from(len)) else {
        return;
    };
    let mode = libc::FALLOC_FL_PUNCH_HOLE | libc::FALLOC_FL_KEEP_SIZE;
    loop {
        // SAFETY: Kernel validates `fd`, `mode`, `off`, and `size`.
        if unsafe { libc::fallocate(fd, mode, off, size) } == 0 {
            return;
        }
        if io::Error::last_os_error().kind() != io::ErrorKind::Interrupted {
            return;
        }
    }
}

/// Drop the byte range. A filesystem that cannot punch holes is rewritten with zeros.
pub fn punch_hole_or_zero(fd: RawFd, offset: u64, len: u64) -> io::Result<()> {
    if !try_punch_hole(fd, offset, len)? {
        write_zeros(fd, offset, len)?;
    }
    Ok(())
}

/// Return false when the caller must supply a policy-specific zero fill.
pub(crate) fn try_punch_hole(fd: RawFd, offset: u64, len: u64) -> io::Result<bool> {
    if len == 0 {
        return Ok(true);
    }
    let mode = libc::FALLOC_FL_PUNCH_HOLE | libc::FALLOC_FL_KEEP_SIZE;
    loop {
        // SAFETY: Kernel validates `fd`, `mode`, `offset`, and `len`.
        let rc = unsafe { libc::fallocate(fd, mode, offset as libc::off_t, len as libc::off_t) };
        if rc == 0 {
            return Ok(true);
        }
        let err = io::Error::last_os_error();
        if err.kind() == io::ErrorKind::Interrupted {
            continue;
        }
        let code = err.raw_os_error();
        if code == Some(libc::EOPNOTSUPP)
            || code == Some(libc::ENOSYS)
            || code == Some(libc::EINVAL)
        {
            return Ok(false);
        }
        return Err(err);
    }
}

pub fn read_header(fd: RawFd) -> Result<CubestorInfo> {
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    pread_full(fd, &mut raw, 0).map_err(|e| Error::from_io("read header", e))?;
    let mut info = header_load(&raw)?;
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    // Only a fully read zero page denotes an absent local header. Treating
    // I/O errors as absence would let prepare replace a published image.
    pread_full(fd, &mut local, info.local_header_begin)
        .map_err(|e| Error::from_io("read local header", e))?;
    if local_header_written(&local) {
        apply_local_header(&mut info, &local)?;
    }
    Ok(info)
}

pub fn load_map(fd: RawFd, nentries: u32, block_size: u32) -> io::Result<Vec<u32>> {
    let base = read_header(fd)
        .ok()
        .map(|info| info.chunk_meta_offset)
        .unwrap_or_else(|| metadata_begin(block_size));
    load_map_at(fd, nentries, block_size, base)
}

pub fn load_map_at(fd: RawFd, nentries: u32, _block_size: u32, base: u64) -> io::Result<Vec<u32>> {
    let total = nentries as usize;
    let mut map = vec![0u32; total];
    let mut buf = [0u8; 65536];
    let mut done = 0usize;
    while done < total {
        let n = (total - done).min(buf.len() / 4);
        let bytes = n * 4;
        let off = base + (done as u64) * 4;
        pread_full(fd, &mut buf[..bytes], off)?;
        decode_u32s(&buf[..bytes], &mut map[done..done + n]);
        done += n;
    }
    Ok(map)
}

pub fn store_map(fd: RawFd, map: &[u32], block_size: u32) -> io::Result<()> {
    let base = read_header(fd)
        .ok()
        .map(|info| info.chunk_meta_offset)
        .unwrap_or_else(|| metadata_begin(block_size));
    store_map_at(fd, map, block_size, base)
}

pub fn store_map_at(fd: RawFd, map: &[u32], _block_size: u32, base: u64) -> io::Result<()> {
    let mut buf = [0u8; 65536];
    let total = map.len();
    let mut done = 0usize;
    while done < total {
        let n = (total - done).min(buf.len() / 4);
        encode_u32s(&mut buf[..n * 4], &map[done..done + n]);
        let off = base + (done as u64) * 4;
        pwrite_full(fd, &buf[..n * 4], off)?;
        done += n;
    }
    Ok(())
}

pub fn load_alloc_bitmap(fd: RawFd, start: u64, nentries: u32) -> io::Result<Vec<u8>> {
    let bytes = bitmap_bytes(nentries) as usize;
    let mut bitmap = vec![0u8; bytes.max(1)];
    if bytes > 0 {
        pread_full(fd, &mut bitmap[..bytes], start)?;
    }
    Ok(bitmap)
}

pub fn load_delta(fd: RawFd, bitmap_begin: u64, nentries: u32) -> io::Result<Vec<u8>> {
    let bytes = bitmap_bytes(nentries) as usize;
    let mut delta = vec![0u8; bytes.max(1)];
    if bytes > 0 {
        pread_full(fd, &mut delta[..bytes], bitmap_begin)?;
    }
    Ok(delta)
}

pub fn store_delta(fd: RawFd, bitmap_begin: u64, delta: &[u8]) -> io::Result<()> {
    if !delta.is_empty() {
        pwrite_full(fd, delta, bitmap_begin)?;
    }
    Ok(())
}

pub fn file_block_count(fd: RawFd, data_begin: u64, block_size: u32) -> io::Result<u32> {
    let st = fstat_fd(fd)?;
    if (st.st_size as u64) < data_begin {
        return Ok(0);
    }
    let blocks = ((st.st_size as u64) - data_begin) / (block_size as u64);
    u32::try_from(blocks).map_err(|_| io::Error::from_raw_os_error(libc::EFBIG))
}

#[cfg(target_arch = "x86_64")]
const SYS_COPY_FILE_RANGE: libc::c_long = 326;
#[cfg(target_arch = "aarch64")]
const SYS_COPY_FILE_RANGE: libc::c_long = 285;
#[cfg(not(any(target_arch = "x86_64", target_arch = "aarch64")))]
const SYS_COPY_FILE_RANGE: libc::c_long = -1;

/// Copy `len` bytes from `in_fd` at `offset` to the same offset of `out_fd`.
pub fn copy_file_at(in_fd: RawFd, out_fd: RawFd, offset: u64, len: u64) -> io::Result<bool> {
    let mut in_off: libc::loff_t = offset as libc::loff_t;
    let mut out_off: libc::loff_t = offset as libc::loff_t;
    let mut left = len;
    let mut fallback = SYS_COPY_FILE_RANGE < 0;
    let mut buf: Vec<u8> = Vec::new();

    const COPY_FILE_RANGE_CHUNK: u64 = 0x7fff_f000;

    while left > 0 {
        if !fallback {
            let chunk = left.min(COPY_FILE_RANGE_CHUNK) as usize;
            // SAFETY: `in_off` and `out_off` point to valid local `loff_t` values;
            // `SYS_COPY_FILE_RANGE` is guarded by `!fallback` (`>= 0`).
            let rc = unsafe {
                libc::syscall(
                    SYS_COPY_FILE_RANGE,
                    in_fd,
                    &mut in_off as *mut libc::loff_t,
                    out_fd,
                    &mut out_off as *mut libc::loff_t,
                    chunk,
                    0u32,
                )
            };
            if rc < 0 {
                let err = io::Error::last_os_error();
                if err.kind() == io::ErrorKind::Interrupted {
                    continue;
                }
                if matches!(
                    err.raw_os_error(),
                    Some(libc::EXDEV | libc::ENOSYS | libc::EINVAL | libc::EOPNOTSUPP)
                ) {
                    fallback = true;
                    continue;
                }
                return Err(err);
            }
            if rc == 0 {
                return Err(io::Error::from_raw_os_error(libc::EIO));
            }
            left -= rc as u64;
        } else {
            if buf.is_empty() {
                buf = vec![0u8; 1024 * 1024];
            }
            let n = left.min(buf.len() as u64) as usize;
            pread_full(in_fd, &mut buf[..n], in_off as u64)?;
            pwrite_full(out_fd, &buf[..n], out_off as u64)?;
            in_off += n as libc::loff_t;
            out_off += n as libc::loff_t;
            left -= n as u64;
        }
    }
    Ok(!fallback)
}

/// Atomically rename `old` to `new` without replacing an existing destination.
pub fn rename_noreplace(old: &Path, new: &Path) -> io::Result<()> {
    renameat_noreplace(libc::AT_FDCWD, old, new)
}

pub(crate) fn renameat_noreplace(dirfd: RawFd, old: &Path, new: &Path) -> io::Result<()> {
    use std::os::unix::ffi::OsStrExt;
    let cold = CString::new(old.as_os_str().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "invalid path"))?;
    let cnew = CString::new(new.as_os_str().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "invalid path"))?;
    // SAFETY: `cold` and `cnew` are valid NUL-terminated path strings.
    let rc = unsafe {
        libc::syscall(
            libc::SYS_renameat2,
            dirfd,
            cold.as_ptr(),
            dirfd,
            cnew.as_ptr(),
            libc::RENAME_NOREPLACE,
        )
    };
    if rc == 0 {
        return Ok(());
    }
    // A separate existence check and plain rename could overwrite a concurrent winner.
    let err = io::Error::last_os_error();
    match err.raw_os_error() {
        Some(libc::EINVAL | libc::ENOSYS) => Err(io::Error::from_raw_os_error(libc::ENOTSUP)),
        _ => Err(err),
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum FileExtentKind {
    Data,
    Hole,
}

fn lseek_off(fd: RawFd, offset: u64, whence: i32) -> io::Result<u64> {
    loop {
        // SAFETY: Kernel validates `fd`, `offset`, and `whence`.
        let rc = unsafe { libc::lseek(fd, offset as i64, whence) };
        if rc >= 0 {
            return Ok(rc as u64);
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

/// Next data or hole run inside `[pos, end)`. `ENXIO` from `SEEK_DATA` means
/// the remainder is a hole. Callers treat `EINVAL` / `ENOSYS` / `EOPNOTSUPP`
/// as "extents are unavailable" and copy the range themselves.
pub fn next_file_extent(
    fd: RawFd,
    pos: u64,
    end: u64,
) -> io::Result<Option<(FileExtentKind, u64)>> {
    if pos >= end {
        return Ok(None);
    }
    match lseek_off(fd, pos, libc::SEEK_DATA) {
        Err(err) if err.raw_os_error() == Some(libc::ENXIO) => {
            Ok(Some((FileExtentKind::Hole, end - pos)))
        }
        Err(err) => Err(err),
        Ok(data_at) if data_at > pos => Ok(Some((FileExtentKind::Hole, data_at.min(end) - pos))),
        Ok(data_at) if data_at < pos => Ok(Some((FileExtentKind::Data, end - pos))),
        Ok(_) => match lseek_off(fd, pos, libc::SEEK_HOLE) {
            Err(err) if err.raw_os_error() == Some(libc::ENXIO) => {
                Ok(Some((FileExtentKind::Data, end - pos)))
            }
            Err(err) => Err(err),
            Ok(hole_at) => {
                let stop = if hole_at <= pos {
                    end
                } else {
                    hole_at.min(end)
                };
                let n = stop - pos;
                if n == 0 {
                    Ok(Some((FileExtentKind::Data, end - pos)))
                } else {
                    Ok(Some((FileExtentKind::Data, n)))
                }
            }
        },
    }
}

/// Linux `FS_IOC_FIEMAP` (`_IOWR('f', 11, struct fiemap)` where `sizeof(struct fiemap) == 32`).
const FS_IOC_FIEMAP: libc::c_ulong = 0xC020_660B;
const FIEMAP_EXTENT_UNWRITTEN: u32 = 0x0800;
const FIEMAP_EXTENT_SHARED: u32 = 0x2000;

#[repr(C)]
#[derive(Clone, Copy, Default)]
struct FiemapExtent {
    fe_logical: u64,
    fe_physical: u64,
    fe_length: u64,
    fe_reserved64: [u64; 2],
    fe_flags: u32,
    fe_reserved: [u32; 3],
}

#[repr(C)]
struct FiemapBatch {
    fm_start: u64,
    fm_length: u64,
    fm_flags: u32,
    fm_mapped_extents: u32,
    fm_extent_count: u32,
    fm_reserved: u32,
    extents: [FiemapExtent; 8],
}

/// Extent-level summary for a byte range obtained via `FS_IOC_FIEMAP`.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct RangeExtents {
    /// At least one byte in the range is a sparse hole (or could not be proved allocated).
    pub has_hole: bool,
    /// At least one covering extent carries `FIEMAP_EXTENT_SHARED` (reflink-shared).
    pub has_shared: bool,
    /// At least one covering extent carries `FIEMAP_EXTENT_UNWRITTEN`.
    pub has_unwritten: bool,
}

impl RangeExtents {
    /// Every byte is backed by private (non-reflink-shared), written extents.
    #[inline]
    pub fn is_private_written(self) -> bool {
        !self.has_hole && !self.has_shared && !self.has_unwritten
    }

    /// Every byte is backed by private (non-reflink-shared) allocated extents,
    /// including unwritten preallocated extents (`FIEMAP_EXTENT_UNWRITTEN`).
    #[inline]
    pub fn is_private_allocated(self) -> bool {
        !self.has_hole && !self.has_shared
    }
}

/// Probe `[offset, offset + len)` via `FS_IOC_FIEMAP` (without `FIEMAP_FLAG_SYNC`)
/// to distinguish sparse holes, reflink-shared extents, unwritten preallocated
/// extents, and already-written private extents.
///
/// Falls back to `SEEK_DATA`/`SEEK_HOLE` when `FIEMAP` is unavailable.
pub fn probe_range_extents(fd: RawFd, offset: u64, len: u64) -> RangeExtents {
    if len == 0 {
        return RangeExtents::default();
    }
    let Some(end) = offset.checked_add(len) else {
        return RangeExtents {
            has_hole: true,
            ..RangeExtents::default()
        };
    };
    let mut out = RangeExtents::default();
    let mut cursor = offset;
    while cursor < end {
        let mut req = FiemapBatch {
            fm_start: cursor,
            fm_length: end - cursor,
            fm_flags: 0,
            fm_mapped_extents: 0,
            fm_extent_count: 8,
            fm_reserved: 0,
            extents: [FiemapExtent::default(); 8],
        };
        // SAFETY: `FiemapBatch` matches Linux's `struct fiemap` header followed
        // by 8 `struct fiemap_extent` entries matching `fm_extent_count == 8`.
        let rc = loop {
            let rc = unsafe { libc::ioctl(fd, FS_IOC_FIEMAP as _, &mut req) };
            if rc != 0 && io::Error::last_os_error().raw_os_error() == Some(libc::EINTR) {
                continue;
            }
            break rc;
        };
        if rc != 0 {
            let fully_data = matches!(
                next_file_extent(fd, offset, end),
                Ok(Some((FileExtentKind::Data, run_len))) if run_len >= len
            );
            return RangeExtents {
                has_hole: !fully_data,
                ..RangeExtents::default()
            };
        }
        let n = (req.fm_mapped_extents as usize).min(req.extents.len());
        if n == 0 {
            out.has_hole = true;
            break;
        }
        let mut advanced = false;
        for ext in &req.extents[..n] {
            let ext_end = ext.fe_logical.saturating_add(ext.fe_length);
            if ext_end <= cursor {
                continue;
            }
            if ext.fe_logical >= end {
                out.has_hole = true;
                cursor = end;
                break;
            }
            if ext.fe_logical > cursor {
                out.has_hole = true;
            }
            if (ext.fe_flags & FIEMAP_EXTENT_SHARED) != 0 {
                out.has_shared = true;
            }
            if (ext.fe_flags & FIEMAP_EXTENT_UNWRITTEN) != 0 {
                out.has_unwritten = true;
            }
            cursor = ext_end.min(end);
            advanced = true;
            if cursor >= end {
                break;
            }
        }
        if cursor < end && !advanced {
            out.has_hole = true;
            break;
        }
    }
    if cursor < end {
        out.has_hole = true;
    }
    out
}

/// Returns `true` when every byte in `[offset, offset + len)` is already backed
/// by private (non-reflink-shared), written extents with no holes or unwritten
/// extents.
pub fn range_is_private_written(fd: RawFd, offset: u64, len: u64) -> bool {
    probe_range_extents(fd, offset, len).is_private_written()
}

/// Raise the kernel accept backlog on an already-listening TCP or Unix socket.
///
/// Rust's `TcpListener::bind` and `UnixListener::bind` hardcode `listen(fd, 128)`.
/// On Linux, calling `listen(2)` again on a listening socket updates
/// `sk_max_ack_backlog` in place (clamped to `net.core.somaxconn`).
pub fn raise_listen_backlog(fd: RawFd, backlog: libc::c_int) -> io::Result<()> {
    // SAFETY: `fd` is an open listening socket descriptor.
    if unsafe { libc::listen(fd, backlog) } < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
}

/// Rate-limit repeated warnings (powers of two and every 100th occurrence).
pub fn should_log_rate_limited(total: u64) -> bool {
    total > 0 && (total.is_power_of_two() || total % 100 == 0)
}

/// Action an accept loop should take after `accept(2)` returns an `io::Error`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AcceptErrorAction {
    /// Non-blocking accept queue drained (`EAGAIN`/`EWOULDBLOCK`); return to `poll()`.
    Break,
    /// Interrupted or transient per-connection error (`EINTR`/`ECONNABORTED`/`EPROTO`/`ECONNRESET`); retry immediately.
    Retry,
    /// Process/system descriptor or buffer exhaustion (`EMFILE`/`ENFILE`/`ENOBUFS`/`ENOMEM`); warn and back off briefly.
    Backoff,
    /// Fatal listener error (e.g. `EBADF`/`EINVAL`); terminate the accept loop.
    Fatal,
}

/// Classify an `accept(2)` error so accept loops handle transient errors and
/// `EMFILE`/`ENFILE` backoff uniformly without spinning or dying.
pub fn classify_accept_error(err: &io::Error) -> AcceptErrorAction {
    match err.kind() {
        io::ErrorKind::WouldBlock => return AcceptErrorAction::Break,
        io::ErrorKind::Interrupted => return AcceptErrorAction::Retry,
        _ => {}
    }
    match err.raw_os_error() {
        Some(
            libc::ECONNABORTED
            | libc::ECONNRESET
            | libc::EPROTO
            | libc::ENETDOWN
            | libc::ENOPROTOOPT
            | libc::EHOSTDOWN
            | libc::ENONET
            | libc::EHOSTUNREACH
            | libc::EOPNOTSUPP
            | libc::ENETUNREACH,
        ) => AcceptErrorAction::Retry,
        Some(libc::EMFILE | libc::ENFILE | libc::ENOBUFS | libc::ENOMEM) => {
            AcceptErrorAction::Backoff
        }
        _ => AcceptErrorAction::Fatal,
    }
}

/// Wait up to `timeout_ms` while backing off an accept loop on `EMFILE`/`ENFILE`,
/// waking immediately if the shutdown wake pipe becomes readable or `stop` is set.
pub fn wait_accept_backoff(wake_fd: RawFd, stop: &AtomicBool, timeout_ms: libc::c_int) {
    if stop.load(Ordering::Acquire) {
        return;
    }
    let mut pfd = libc::pollfd {
        fd: wake_fd,
        events: libc::POLLIN,
        revents: 0,
    };
    // SAFETY: `&mut pfd` points to a single valid `libc::pollfd`.
    let _ = unsafe { libc::poll(&mut pfd, 1, timeout_ms) };
}

fn poll_event_until(
    fd: RawFd,
    events: libc::c_short,
    deadline: Instant,
    stop: &AtomicBool,
) -> io::Result<bool> {
    let mut pfd = libc::pollfd {
        fd,
        events,
        revents: 0,
    };
    loop {
        if stop.load(Ordering::Acquire) {
            return Ok(false);
        }
        let now = Instant::now();
        if now >= deadline {
            return Ok(false);
        }
        let wait_ms = deadline
            .saturating_duration_since(now)
            .as_millis()
            .clamp(1, 50) as libc::c_int;
        pfd.revents = 0;
        // SAFETY: `&mut pfd` points to a single valid `libc::pollfd`.
        let rc = unsafe { libc::poll(&mut pfd, 1, wait_ms) };
        if rc > 0 {
            return Ok(true);
        }
        if rc < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(err);
        }
    }
}

/// Wait until `fd` becomes readable (or the peer closes/errors), waking early
/// if `stop` is set or `deadline` expires.
///
/// Returns `Ok(true)` when `fd` is ready for `read()`, and `Ok(false)` when
/// `stop` was set or `deadline` elapsed.
pub fn poll_readable_until(fd: RawFd, deadline: Instant, stop: &AtomicBool) -> io::Result<bool> {
    poll_event_until(fd, libc::POLLIN, deadline, stop)
}

/// Wait until `fd` becomes writable (or the peer closes/errors), waking early
/// if `stop` is set or `deadline` expires.
///
/// Returns `Ok(true)` when `fd` is ready for `write()`, and `Ok(false)` when
/// `stop` was set or `deadline` elapsed.
pub fn poll_writable_until(fd: RawFd, deadline: Instant, stop: &AtomicBool) -> io::Result<bool> {
    poll_event_until(fd, libc::POLLOUT, deadline, stop)
}

/// Bounded FIFO queue shared between an accept loop and a fixed pool of worker
/// threads (`control`, `ublk`, `nbd`, `nvme`).
pub struct BoundedQueue<T> {
    capacity: usize,
    state: Mutex<BoundedQueueState<T>>,
    cv: Condvar,
}

struct BoundedQueueState<T> {
    pending: VecDeque<T>,
    closed: bool,
}

impl<T> BoundedQueue<T> {
    pub fn new(capacity: usize) -> Self {
        let capacity = capacity.max(1);
        Self {
            capacity,
            state: Mutex::new(BoundedQueueState {
                pending: VecDeque::with_capacity(capacity.min(64)),
                closed: false,
            }),
            cv: Condvar::new(),
        }
    }

    pub fn capacity(&self) -> usize {
        self.capacity
    }

    #[cfg(test)]
    pub fn len(&self) -> usize {
        lock_unpoison(&self.state).pending.len()
    }

    #[cfg(test)]
    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    /// Enqueue `item` without blocking. Returns `Err(item)` if the queue is
    /// closed or already at capacity so the caller can reject the connection.
    pub fn push(&self, item: T) -> std::result::Result<(), T> {
        let mut guard = lock_unpoison(&self.state);
        if guard.closed || guard.pending.len() >= self.capacity {
            return Err(item);
        }
        guard.pending.push_back(item);
        drop(guard);
        self.cv.notify_one();
        Ok(())
    }

    /// Block until an item is available or the queue is closed and drained.
    pub fn pop(&self) -> Option<T> {
        let mut guard = lock_unpoison(&self.state);
        loop {
            if let Some(item) = guard.pending.pop_front() {
                return Some(item);
            }
            if guard.closed {
                return None;
            }
            guard = self.cv.wait(guard).unwrap_or_else(|e| e.into_inner());
        }
    }

    /// Close the queue, drop all unstarted pending items outside the lock, and
    /// wake every waiting worker thread.
    pub fn close(&self) {
        let drained = {
            let mut guard = lock_unpoison(&self.state);
            guard.closed = true;
            std::mem::take(&mut guard.pending)
        };
        drop(drained);
        self.cv.notify_all();
    }
}

#[cfg(test)]
mod tests {
    use super::{
        fallocate_keep_size, fdatasync_fd, fstat_fd, next_file_extent, pread_full,
        probe_range_extents, punch_hole_best_effort, pwrite_full, range_is_private_written,
        FileExtentKind,
    };
    use std::fs::OpenOptions;
    use std::os::fd::AsRawFd;

    #[test]
    fn sparse_file_splits_into_hole_and_data() {
        let path = std::env::temp_dir().join(format!(
            "cubestor-extent-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .expect("clock")
                .as_nanos()
        ));
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&path)
            .expect("create sparse file");
        file.set_len(12288).expect("truncate");
        pwrite_full(file.as_raw_fd(), &[0xab; 4096], 4096).expect("write middle");
        let mut pos = 0u64;
        let end = 12288u64;
        let mut runs = Vec::new();
        while let Some((kind, len)) = next_file_extent(file.as_raw_fd(), pos, end).expect("extent")
        {
            assert!(len > 0);
            runs.push((kind, len));
            pos += len;
        }
        let _ = std::fs::remove_file(&path);
        assert_eq!(
            runs,
            vec![
                (FileExtentKind::Hole, 4096),
                (FileExtentKind::Data, 4096),
                (FileExtentKind::Hole, 4096),
            ]
        );
    }

    #[test]
    fn fallocate_keep_size_and_reclaim_preserve_written_data() {
        let path = std::env::temp_dir().join(format!(
            "cubestor-falloc-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .expect("clock")
                .as_nanos()
        ));
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&path)
            .expect("create sparse file");
        let fd = file.as_raw_fd();
        file.set_len(64 * 4096).expect("truncate");

        if let Err(err) = fallocate_keep_size(fd, 0, 16 * 4096) {
            let code = err.raw_os_error();
            let _ = std::fs::remove_file(&path);
            if matches!(code, Some(libc::EOPNOTSUPP | libc::ENOSYS)) {
                return;
            }
            panic!("fallocate_keep_size failed unexpectedly: {err}");
        }

        let st_pre = fstat_fd(fd).expect("fstat after fallocate");
        assert_eq!(st_pre.st_size, 64 * 4096);
        assert!(
            st_pre.st_blocks * 512 >= 16 * 4096,
            "expected preallocated blocks, got {} bytes",
            st_pre.st_blocks * 512
        );

        // Write the first block and reclaim the remaining unused preallocated blocks.
        pwrite_full(fd, &[0x5a; 4096], 0).expect("write first block");
        punch_hole_best_effort(fd, 4096, 15 * 4096);

        let mut got = [0u8; 4096];
        pread_full(fd, &mut got, 0).expect("read back first block");
        assert_eq!(got, [0x5a; 4096]);

        let st_post = fstat_fd(fd).expect("fstat after reclaim");
        assert_eq!(st_post.st_size, 64 * 4096);
        assert!(
            st_post.st_blocks < st_pre.st_blocks,
            "expected reclaim to drop blocks: before={} after={}",
            st_pre.st_blocks,
            st_post.st_blocks
        );

        let _ = std::fs::remove_file(&path);
    }

    #[test]
    fn fiemap_distinguishes_sparse_unwritten_and_written_extents() {
        let path = std::env::temp_dir().join(format!(
            "cubestor-fiemap-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .expect("clock")
                .as_nanos()
        ));
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&path)
            .expect("create test file");
        let fd = file.as_raw_fd();
        let band = 64 * 1024u64;
        file.set_len(band).expect("truncate");

        // Pure sparse hole must report a hole and neither written nor allocated.
        let sparse = probe_range_extents(fd, 0, band);
        assert!(sparse.has_hole);
        assert!(!sparse.is_private_written());
        assert!(!sparse.is_private_allocated());
        assert!(!range_is_private_written(fd, 0, band));

        // Partial data leaves a hole inside the band.
        pwrite_full(fd, &[0x11; 4096], 0).expect("write first page");
        fdatasync_fd(fd).expect("fdatasync partial");
        let partial = probe_range_extents(fd, 0, band);
        assert!(partial.has_hole);
        assert!(!partial.is_private_allocated());
        assert!(!range_is_private_written(fd, 0, band));

        // Unwritten preallocation via fallocate must report allocated (not a
        // hole) so single-block discard zero-fills in place, while remaining
        // non-written so metadata bands still materialize as written extents.
        punch_hole_best_effort(fd, 0, band);
        if fallocate_keep_size(fd, 0, band).is_ok() {
            fdatasync_fd(fd).expect("fdatasync unwritten");
            let unwritten = probe_range_extents(fd, 0, band);
            assert!(!unwritten.has_hole);
            assert!(!unwritten.has_shared);
            assert!(unwritten.has_unwritten);
            assert!(unwritten.is_private_allocated());
            assert!(!unwritten.is_private_written());
            assert!(!range_is_private_written(fd, 0, band));
        }

        // Contiguous written range reports private written and allocated.
        let zeros = vec![0u8; band as usize];
        pwrite_full(fd, &zeros, 0).expect("write full band");
        fdatasync_fd(fd).expect("fdatasync written");
        let written = probe_range_extents(fd, 0, band);
        assert!(written.is_private_written());
        assert!(written.is_private_allocated());
        assert!(range_is_private_written(fd, 0, band));

        let _ = std::fs::remove_file(&path);
    }

    #[test]
    fn aligned_buf_preserves_alignment_and_contents_across_resizes() {
        assert!(super::AlignedBuf::try_new(usize::MAX).is_none());
        let odd = super::AlignedBuf::try_new(4097).unwrap();
        assert_eq!(odd.capacity(), 8192);
        assert_eq!(odd.len(), 4097);
        assert!(odd.iter().all(|&byte| byte == 0));
        let mut buf = super::AlignedBuf::empty();
        assert_eq!(buf.len(), 0);
        assert!(buf.is_empty());
        assert_eq!((buf.as_ptr() as usize) % super::DIRECT_IO_ALIGN, 0);

        buf.resize(128, 0x5a);
        assert_eq!(buf.len(), 128);
        assert_eq!((buf.as_ptr() as usize) % super::DIRECT_IO_ALIGN, 0);
        assert!(buf.iter().all(|&b| b == 0x5a));

        // Grow within the first 4 KiB page.
        buf.resize(4096, 0xa5);
        assert_eq!((buf.as_ptr() as usize) % super::DIRECT_IO_ALIGN, 0);
        assert!(buf[..128].iter().all(|&b| b == 0x5a));
        assert!(buf[128..].iter().all(|&b| b == 0xa5));

        // Grow beyond initial capacity and verify data preservation + alignment.
        buf.resize(20 * 1024, 0x33);
        assert_eq!((buf.as_ptr() as usize) % super::DIRECT_IO_ALIGN, 0);
        assert!(buf[..128].iter().all(|&b| b == 0x5a));
        assert!(buf[128..4096].iter().all(|&b| b == 0xa5));
        assert!(buf[4096..].iter().all(|&b| b == 0x33));

        // Shrink and re-grow within capacity.
        buf.resize(64, 0);
        assert_eq!(buf.len(), 64);
        assert!(buf.iter().all(|&b| b == 0x5a));
        buf.resize(128, 0x77);
        assert!(buf[..64].iter().all(|&b| b == 0x5a));
        assert!(buf[64..].iter().all(|&b| b == 0x77));
    }

    #[test]
    fn direct_writes_reject_misaligned_ranges_before_io() {
        let buf = super::AlignedBuf::new(4096);
        for (offset, len) in [(512, 4096), (0, 512)] {
            let err = super::pwrite_full_direct(-1, &buf[..len], offset).unwrap_err();
            assert_eq!(err.kind(), std::io::ErrorKind::InvalidInput);
        }
    }

    #[test]
    fn whole_file_writeback_does_not_skip_the_kernel_like_an_empty_range() {
        super::sync_file_range_write(-1, 0, 0).unwrap();
        super::sync_file_range_wait_before(-1, 0, 0).unwrap();
        assert!(super::start_file_writeback(-1).is_err());
    }

    #[test]
    fn direct_pwrite_and_cache_hints_handle_aligned_and_unaligned_buffers() {
        use std::os::unix::fs::OpenOptionsExt;

        let path = std::env::temp_dir().join(format!(
            "cubestor-direct-io-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .expect("clock")
                .as_nanos()
        ));
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&path)
            .expect("create test file");
        let fd = file.as_raw_fd();
        let total = 600 * 1024usize; // > DIRECT_BOUNCE_MAX (512 KiB) to test multi-chunk loop
        file.set_len(total as u64).expect("set_len");

        // Test sync_file_range_write + sync_file_range_wait_before + fadvise_random on regular file.
        super::fadvise_random(fd).expect("fadvise_random");
        super::sync_file_range_write(fd, 0, 0).expect("empty sync_file_range");
        super::sync_file_range_wait_before(fd, 0, 0).expect("empty sync_file_range wait");
        let _ = super::sync_file_range_write(fd, 0, 4096);
        let _ = super::sync_file_range_wait_before(fd, 0, 4096);

        // Open O_DIRECT write fd when the temp filesystem supports it; otherwise
        // still exercise pwrite_full_direct/pwrite_zero_blocks_direct on `fd`.
        let direct_file = OpenOptions::new()
            .write(true)
            .custom_flags(libc::O_DIRECT)
            .open(&path)
            .ok();
        let wfd = direct_file.as_ref().map_or(fd, |f| f.as_raw_fd());

        // 1) Aligned zero-copy write.
        let mut aligned = super::AlignedBuf::new(8192);
        aligned.fill(0xab);
        super::pwrite_full_direct(wfd, &aligned, 0).expect("aligned direct write");

        // 2) Deliberately unaligned slice (> DIRECT_BOUNCE_MAX) via bounce buffer.
        let mut backing = vec![0u8; total + 17];
        for (i, b) in backing[17..].iter_mut().enumerate() {
            *b = ((i / 4096) as u8).wrapping_mul(7).wrapping_add(1);
        }
        let unaligned = &backing[17..17 + total];
        assert_ne!((unaligned.as_ptr() as usize) % super::DIRECT_IO_ALIGN, 0);
        super::pwrite_full_direct(wfd, unaligned, 0).expect("unaligned direct write");

        let mut readback = vec![0u8; total];
        pread_full(fd, &mut readback, 0).expect("pread back");
        assert_eq!(readback, unaligned);

        // 3) Zero-fill across multiple chunks.
        super::pwrite_zero_blocks_direct(wfd, 0, 1, (total / 4096) as u32, 4096)
            .expect("direct zero fill");
        pread_full(fd, &mut readback, 0).expect("pread zeros");
        assert!(readback.iter().all(|&b| b == 0));

        drop(direct_file);
        drop(file);
        let _ = std::fs::remove_file(&path);
    }

    #[test]
    fn raise_listen_backlog_succeeds_on_tcp_and_unix_listeners() {
        let backlog = super::listen_backlog_for_queue(super::ACCEPT_QUEUE_CAPACITY);
        assert_eq!(backlog, 512);
        assert_eq!(super::listen_backlog_for_queue(4), 128);
        assert_eq!(super::listen_backlog_for_queue(2048), 2048);

        let tcp = std::net::TcpListener::bind("127.0.0.1:0").expect("bind tcp");
        super::raise_listen_backlog(tcp.as_raw_fd(), backlog).expect("raise tcp backlog");

        let dir = std::env::temp_dir().join(format!(
            "cubestor-backlog-test-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .expect("clock")
                .as_nanos()
        ));
        std::fs::create_dir_all(&dir).expect("mkdir");
        let sock_path = dir.join("test.sock");
        let unix = std::os::unix::net::UnixListener::bind(&sock_path).expect("bind unix");
        super::raise_listen_backlog(unix.as_raw_fd(), backlog).expect("raise unix backlog");
        drop(unix);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn bounded_queue_enforces_capacity_fifo_and_close() {
        let q = super::BoundedQueue::new(3);
        assert_eq!(q.capacity(), 3);
        assert!(q.push(10).is_ok());
        assert!(q.push(20).is_ok());
        assert!(q.push(30).is_ok());
        assert_eq!(q.len(), 3);
        assert_eq!(q.push(40), Err(40));

        assert_eq!(q.pop(), Some(10));
        assert_eq!(q.pop(), Some(20));
        assert_eq!(q.len(), 1);
        assert!(q.push(40).is_ok());

        q.close();
        assert_eq!(q.len(), 0);
        assert_eq!(q.push(50), Err(50));
        assert_eq!(q.pop(), None);
    }

    #[test]
    fn accept_error_classification_and_rate_limit_cover_key_cases() {
        use super::{classify_accept_error, should_log_rate_limited, AcceptErrorAction};

        assert_eq!(
            classify_accept_error(&std::io::Error::from_raw_os_error(libc::EAGAIN)),
            AcceptErrorAction::Break
        );
        assert_eq!(
            classify_accept_error(&std::io::Error::from_raw_os_error(libc::EINTR)),
            AcceptErrorAction::Retry
        );
        for errno in [libc::ECONNABORTED, libc::ECONNRESET, libc::EPROTO] {
            assert_eq!(
                classify_accept_error(&std::io::Error::from_raw_os_error(errno)),
                AcceptErrorAction::Retry
            );
        }
        for errno in [libc::EMFILE, libc::ENFILE, libc::ENOBUFS, libc::ENOMEM] {
            assert_eq!(
                classify_accept_error(&std::io::Error::from_raw_os_error(errno)),
                AcceptErrorAction::Backoff
            );
        }
        assert_eq!(
            classify_accept_error(&std::io::Error::from_raw_os_error(libc::EBADF)),
            AcceptErrorAction::Fatal
        );

        assert!(!should_log_rate_limited(0));
        assert!(should_log_rate_limited(1));
        assert!(should_log_rate_limited(2));
        assert!(!should_log_rate_limited(3));
        assert!(should_log_rate_limited(4));
        assert!(should_log_rate_limited(100));
        assert!(!should_log_rate_limited(101));
        assert!(should_log_rate_limited(200));
    }

    #[test]
    fn poll_writable_until_respects_readiness_stop_and_deadline() {
        use std::sync::atomic::{AtomicBool, Ordering};
        use std::time::{Duration, Instant};

        let (a, _b) = std::os::unix::net::UnixStream::pair().expect("unix pair");
        let stop = AtomicBool::new(false);

        // Fresh socket is immediately writable.
        assert!(super::poll_writable_until(
            a.as_raw_fd(),
            Instant::now() + Duration::from_secs(1),
            &stop
        )
        .unwrap());

        // Already-set stop flag returns false immediately.
        stop.store(true, Ordering::Release);
        assert!(!super::poll_writable_until(
            a.as_raw_fd(),
            Instant::now() + Duration::from_secs(1),
            &stop
        )
        .unwrap());

        // Expired deadline returns false immediately.
        stop.store(false, Ordering::Release);
        assert!(!super::poll_writable_until(a.as_raw_fd(), Instant::now(), &stop).unwrap());
    }
}
