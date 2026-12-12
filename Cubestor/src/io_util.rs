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

use std::ffi::CString;
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::path::Path;
use std::sync::{Mutex, MutexGuard, RwLock, RwLockReadGuard, RwLockWriteGuard};

use std::alloc::{alloc_zeroed, dealloc, Layout};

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
    rw.read().unwrap_or_else(|e| e.into_inner())
}

#[inline]
pub fn write_unpoison<T>(rw: &RwLock<T>) -> RwLockWriteGuard<'_, T> {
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
pub fn pwrite_full(fd: RawFd, mut buf: &[u8], mut offset: u64) -> io::Result<()> {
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
            return Err(err);
        }
        if rc == 0 {
            return Err(io::Error::from_raw_os_error(libc::EIO));
        }
        let n = rc as usize;
        buf = &buf[n..];
        offset += n as u64;
    }
    Ok(())
}

/// Alignment `O_DIRECT` requires of the buffer, the file offset and the
/// length. 4 KiB matches the format's `block_size`, so a 4Kn disk never sees a
/// 512-byte-aligned request (which it rejects per I/O, after the open already
/// succeeded).
pub const DIRECT_IO_ALIGNMENT: usize = 4096;

/// Heap buffer aligned to [`DIRECT_IO_ALIGNMENT`].
///
/// The local overlay carries both 4 KiB data blocks and small metadata (a
/// 1-byte map entry, a 4-byte counter). The data blocks are naturally aligned;
/// the metadata is not, so those accesses bounce through a buffer the kernel
/// accepts.
pub struct AlignedBuf {
    ptr: *mut u8,
    layout: Layout,
    len: usize,
}

impl AlignedBuf {
    pub fn new(len: usize) -> Self {
        // `Layout::from_size_align(0, _)` is rejected by `alloc`, so a
        // zero-length request still reserves one byte.
        let size = len.max(1);
        let layout = Layout::from_size_align(size, DIRECT_IO_ALIGNMENT)
            .expect("aligned layout is always valid");
        // SAFETY: `layout` has a non-zero size.
        let ptr = unsafe { alloc_zeroed(layout) };
        assert!(!ptr.is_null(), "aligned allocation of {size} bytes failed");
        Self { ptr, layout, len }
    }

    pub fn as_slice(&self) -> &[u8] {
        // SAFETY: `ptr` owns `layout.size()` bytes and `len <= size`.
        unsafe { std::slice::from_raw_parts(self.ptr, self.len) }
    }

    pub fn as_mut_slice(&mut self) -> &mut [u8] {
        // SAFETY: as above, and `&mut self` makes the borrow exclusive.
        unsafe { std::slice::from_raw_parts_mut(self.ptr, self.len) }
    }
}

impl Drop for AlignedBuf {
    fn drop(&mut self) {
        // SAFETY: `ptr` came from `alloc_zeroed` with exactly this layout.
        unsafe { dealloc(self.ptr, self.layout) }
    }
}

#[inline]
fn direct_aligned(ptr: *const u8, len: usize, offset: u64) -> bool {
    let align = DIRECT_IO_ALIGNMENT;
    (ptr as usize).is_multiple_of(align)
        && (offset as usize).is_multiple_of(align)
        && len.is_multiple_of(align)
}

/// Read up to `buf.len()` bytes, returning a short count at EOF instead of
/// failing. `O_DIRECT` round-trips cannot extend past the file, and a bounce
/// read is deliberately rounded up, so the tail is expected to be short.
fn pread_short(fd: RawFd, mut buf: &mut [u8], mut offset: u64) -> io::Result<usize> {
    let mut total = 0;
    while !buf.is_empty() {
        // SAFETY: `buf` is valid for `buf.len()` bytes; kernel validates `fd`.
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
            break;
        }
        let n = rc as usize;
        total += n;
        buf = &mut buf[n..];
        offset += n as u64;
    }
    Ok(total)
}

// Keep one aligned block per I/O thread for small metadata and data requests.
// Multi-block requests retain no memory after completion.
thread_local! {
    static DIRECT_BLOCK: std::cell::RefCell<AlignedBuf> =
        std::cell::RefCell::new(AlignedBuf::new(DIRECT_IO_ALIGNMENT));
}

fn with_direct_buffer<T>(len: usize, op: impl FnOnce(&mut [u8]) -> T) -> T {
    if len == DIRECT_IO_ALIGNMENT {
        DIRECT_BLOCK.with(|block| op(block.borrow_mut().as_mut_slice()))
    } else {
        op(AlignedBuf::new(len).as_mut_slice())
    }
}

/// `pread_full` for a descriptor that may be opened with `O_DIRECT`.
///
/// An aligned request goes straight to `pread_full`. Otherwise the read is
/// widened to [`DIRECT_IO_ALIGNMENT`] and the requested range is copied out.
pub fn pread_full_direct(fd: RawFd, buf: &mut [u8], offset: u64) -> io::Result<()> {
    if buf.is_empty() {
        return Ok(());
    }
    if direct_aligned(buf.as_ptr(), buf.len(), offset) {
        return pread_full(fd, buf, offset);
    }
    let align = DIRECT_IO_ALIGNMENT as u64;
    let aligned_offset = offset - offset % align;
    let head = usize::try_from(offset - aligned_offset).expect("head is below the alignment");
    let aligned_len = (head + buf.len()).div_ceil(DIRECT_IO_ALIGNMENT) * DIRECT_IO_ALIGNMENT;
    with_direct_buffer(aligned_len, |bounce| {
        let got = pread_short(fd, bounce, aligned_offset)?;
        if got < head + buf.len() {
            return Err(io::Error::from_raw_os_error(libc::EIO));
        }
        buf.copy_from_slice(&bounce[head..head + buf.len()]);
        Ok(())
    })
}

fn read_partial_block(fd: RawFd, block: &mut [u8], offset: u64) -> io::Result<()> {
    let got = pread_short(fd, block, offset)?;
    // A reused buffer may contain data from another volume beyond EOF.
    block[got..].fill(0);
    Ok(())
}

/// `pwrite_full` for a descriptor that may be opened with `O_DIRECT`.
///
/// An aligned request goes straight to `pwrite_full`. Otherwise the write is
/// widened to [`DIRECT_IO_ALIGNMENT`], the neighbours are read back so a
/// partial block is not replaced with zeros, and the whole block is written.
pub fn pwrite_full_direct(fd: RawFd, buf: &[u8], offset: u64) -> io::Result<()> {
    if buf.is_empty() {
        return Ok(());
    }
    if direct_aligned(buf.as_ptr(), buf.len(), offset) {
        return pwrite_full(fd, buf, offset);
    }
    let align = DIRECT_IO_ALIGNMENT as u64;
    let aligned_offset = offset - offset % align;
    let head = usize::try_from(offset - aligned_offset).expect("head is below the alignment");
    let aligned_len = (head + buf.len()).div_ceil(DIRECT_IO_ALIGNMENT) * DIRECT_IO_ALIGNMENT;
    with_direct_buffer(aligned_len, |bounce| {
        // Read each partially overwritten edge once, even for a single block.
        if head != 0 {
            read_partial_block(fd, &mut bounce[..DIRECT_IO_ALIGNMENT], aligned_offset)?;
        }
        let tail = aligned_len - DIRECT_IO_ALIGNMENT;
        if head + buf.len() < aligned_len && (head == 0 || tail != 0) {
            read_partial_block(fd, &mut bounce[tail..], aligned_offset + tail as u64)?;
        }
        bounce[head..head + buf.len()].copy_from_slice(buf);
        pwrite_full(fd, bounce, aligned_offset)
    })
}

/// `pwrite_blocks` for a descriptor that may be opened with `O_DIRECT`.
///
/// The offset is block-aligned, but the slice address is not guaranteed to
/// be, so `direct` still has to be carried through to the bounce layer.
#[inline]
pub fn pwrite_blocks_direct(
    fd: RawFd,
    data_begin: u64,
    start_blk: u32,
    block_count: u32,
    block_size: u32,
    buf: &[u8],
    direct: bool,
) -> io::Result<()> {
    debug_assert!(start_blk >= 1);
    debug_assert_eq!(buf.len(), (block_count as usize) * (block_size as usize));
    let off = data_begin + (start_blk as u64 - 1) * (block_size as u64);
    if direct {
        pwrite_full_direct(fd, buf, off)
    } else {
        pwrite_full(fd, buf, off)
    }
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
    let off = data_begin + (start_blk as u64 - 1) * (block_size as u64);
    pwrite_full(fd, buf, off)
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

pub fn write_zeros(fd: RawFd, offset: u64, len: u64) -> io::Result<()> {
    write_zeros_direct(fd, offset, len, false)
}

fn write_zeros_direct(fd: RawFd, mut offset: u64, mut len: u64, direct: bool) -> io::Result<()> {
    let buf = [0u8; 65536];
    while len > 0 {
        let n = len.min(buf.len() as u64) as usize;
        if direct {
            pwrite_full_direct(fd, &buf[..n], offset)?;
        } else {
            pwrite_full(fd, &buf[..n], offset)?;
        }
        offset += n as u64;
        len -= n as u64;
    }
    Ok(())
}

/// Drop the byte range. A filesystem that cannot punch holes is rewritten with zeros.
pub fn punch_hole_or_zero(fd: RawFd, offset: u64, len: u64) -> io::Result<()> {
    punch_hole_or_zero_direct(fd, offset, len, false)
}

/// `punch_hole_or_zero` for a descriptor that may be opened with `O_DIRECT`.
///
/// `fallocate` takes no buffer, but its zero-fill fallback does, and that
/// fallback is exactly the path a filesystem without `PUNCH_HOLE` takes.
pub fn punch_hole_or_zero_direct(fd: RawFd, offset: u64, len: u64, direct: bool) -> io::Result<()> {
    if len == 0 {
        return Ok(());
    }
    let mode = libc::FALLOC_FL_PUNCH_HOLE | libc::FALLOC_FL_KEEP_SIZE;
    loop {
        // SAFETY: Kernel validates `fd`, `mode`, `offset`, and `len`.
        let rc = unsafe { libc::fallocate(fd, mode, offset as libc::off_t, len as libc::off_t) };
        if rc == 0 {
            return Ok(());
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
            return write_zeros_direct(fd, offset, len, direct);
        }
        return Err(err);
    }
}

pub fn read_header(fd: RawFd) -> Result<CubestorInfo> {
    read_header_direct(fd, false)
}

/// `read_header` for a descriptor that may be opened with `O_DIRECT`.
///
/// The header blocks are 4 KiB and therefore aligned, but the caller must
/// still route through the bounce layer when the descriptor is `O_DIRECT`:
/// the stack buffer is not, and the kernel checks the buffer address, not only
/// the offset.
pub fn read_header_direct(fd: RawFd, direct: bool) -> Result<CubestorInfo> {
    let read = |fd: RawFd, buf: &mut [u8], off: u64| -> io::Result<()> {
        if direct {
            pread_full_direct(fd, buf, off)
        } else {
            pread_full(fd, buf, off)
        }
    };
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    read(fd, &mut raw, 0).map_err(|e| Error::from_io("read header", e))?;
    let mut info = header_load(&raw)?;
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    if read(fd, &mut local, info.local_header_begin).is_ok() && local_header_written(&local) {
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

#[cfg(target_arch = "x86_64")]
const SYS_RENAMEAT2: libc::c_long = 316;
#[cfg(target_arch = "aarch64")]
const SYS_RENAMEAT2: libc::c_long = 276;
#[cfg(not(any(target_arch = "x86_64", target_arch = "aarch64")))]
const SYS_RENAMEAT2: libc::c_long = -1;

const RENAME_NOREPLACE: libc::c_uint = 1;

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
    let cold = CString::new(old.to_string_lossy().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "invalid path"))?;
    let cnew = CString::new(new.to_string_lossy().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "invalid path"))?;

    if SYS_RENAMEAT2 >= 0 {
        // SAFETY: `cold` and `cnew` are valid NUL-terminated path strings.
        let rc = unsafe {
            libc::syscall(
                SYS_RENAMEAT2,
                libc::AT_FDCWD,
                cold.as_ptr(),
                libc::AT_FDCWD,
                cnew.as_ptr(),
                RENAME_NOREPLACE,
            )
        };
        if rc == 0 {
            return Ok(());
        }
        let err = io::Error::last_os_error();
        if !matches!(err.raw_os_error(), Some(libc::EINVAL | libc::ENOSYS)) {
            return Err(err);
        }
    }

    // SAFETY: `cnew` and `cold` are valid NUL-terminated path strings.
    if unsafe { libc::access(cnew.as_ptr(), libc::F_OK) } == 0 {
        return Err(io::Error::from_raw_os_error(libc::EEXIST));
    }
    // SAFETY: `cold` and `cnew` are valid NUL-terminated path strings.
    if unsafe { libc::rename(cold.as_ptr(), cnew.as_ptr()) } < 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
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

#[cfg(test)]
mod tests {
    use super::{
        next_file_extent, pread_full_direct, pwrite_full, pwrite_full_direct, FileExtentKind,
        DIRECT_IO_ALIGNMENT,
    };
    use std::fs::OpenOptions;
    use std::os::fd::AsRawFd;
    use std::os::unix::fs::OpenOptionsExt;

    /// `O_DIRECT` is rejected by tmpfs and by a FUSE mount, and accepted by
    /// the XFS/ext4 data disks the daemon runs on. The test skips rather than
    /// asserting on a filesystem that cannot express the case.
    fn open_direct_temp(name: &str, len: u64) -> Option<std::fs::File> {
        let path =
            std::env::temp_dir().join(format!("cubestor-direct-io-{name}-{}", std::process::id()));
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .custom_flags(libc::O_DIRECT)
            .open(&path);
        let file = match file {
            Ok(file) => file,
            Err(e) if e.raw_os_error() == Some(libc::EINVAL) => {
                eprintln!("{}: O_DIRECT unsupported, skipping", path.display());
                let _ = std::fs::remove_file(&path);
                return None;
            }
            Err(e) => panic!("open {}: {e}", path.display()),
        };
        // Unlinking keeps the file alive through the descriptor only, so the
        // test never leaves a file behind.
        let _ = std::fs::remove_file(&path);
        file.set_len(len).expect("truncate direct file");
        Some(file)
    }

    #[test]
    fn direct_write_only_reads_partial_blocks() {
        let Some(file) = open_direct_temp("write-only", DIRECT_IO_ALIGNMENT as u64) else {
            return;
        };
        // Reopen write-only so any attempt to preserve neighbours fails.
        let writer = OpenOptions::new()
            .write(true)
            .custom_flags(libc::O_DIRECT)
            .open(format!("/proc/self/fd/{}", file.as_raw_fd()))
            .unwrap();
        let payload = vec![0x42; DIRECT_IO_ALIGNMENT + 1];
        let start = usize::from((payload.as_ptr() as usize).is_multiple_of(DIRECT_IO_ALIGNMENT));
        let src = &payload[start..start + DIRECT_IO_ALIGNMENT];
        pwrite_full_direct(writer.as_raw_fd(), src, 0).unwrap();
        for offset in [0, 3] {
            let err = pwrite_full_direct(writer.as_raw_fd(), &[0x77], offset).unwrap_err();
            assert_eq!(err.raw_os_error(), Some(libc::EBADF));
        }
        let mut result = vec![0; DIRECT_IO_ALIGNMENT];
        pread_full_direct(file.as_raw_fd(), &mut result, 0).unwrap();
        assert_eq!(result, src);
    }

    #[test]
    fn direct_write_preserves_both_edges_across_blocks() {
        let n = DIRECT_IO_ALIGNMENT;
        let Some(file) = open_direct_temp("edges", (3 * n) as u64) else {
            return;
        };
        let fd = file.as_raw_fd();
        let mut expected = vec![0xaa; 3 * n];
        pwrite_full_direct(fd, &expected, 0).unwrap();
        expected[3..2 * n + 5].fill(0x55);
        pwrite_full_direct(fd, &expected[3..2 * n + 5], 3).unwrap();
        let mut got = vec![0; expected.len()];
        pread_full_direct(fd, &mut got, 0).unwrap();
        assert_eq!(got, expected);
    }

    #[test]
    fn direct_write_preserves_neighbouring_bytes() {
        let Some(file) = open_direct_temp("neighbours", 3 * DIRECT_IO_ALIGNMENT as u64) else {
            return;
        };
        let fd = file.as_raw_fd();
        // The stack buffer is not `DIRECT_IO_ALIGNMENT`-aligned even for an
        // aligned offset, so every access goes through the bounce layer.
        pwrite_full_direct(fd, &[0xaa; DIRECT_IO_ALIGNMENT], DIRECT_IO_ALIGNMENT as u64)
            .expect("fill");

        // An unaligned write must not zero the head/tail of the block it
        // lands in: O_DIRECT has no partial-block write.
        let payload = vec![0x5au8; 100];
        pwrite_full_direct(fd, &payload, DIRECT_IO_ALIGNMENT as u64 + 3).expect("direct write");

        let mut block = [0u8; DIRECT_IO_ALIGNMENT];
        pread_full_direct(fd, &mut block, DIRECT_IO_ALIGNMENT as u64).expect("read back");
        assert_eq!(&block[..3], &[0xaa; 3], "head must keep its old bytes");
        assert_eq!(
            &block[3..103],
            &payload[..],
            "payload must land at offset 3"
        );
        assert_eq!(
            &block[103..],
            &[0xaa; DIRECT_IO_ALIGNMENT - 103],
            "tail must keep its old bytes"
        );
    }

    #[test]
    fn direct_read_returns_unaligned_range() {
        let Some(file) = open_direct_temp("read", 2 * DIRECT_IO_ALIGNMENT as u64) else {
            return;
        };
        let fd = file.as_raw_fd();
        let mut block = [0u8; DIRECT_IO_ALIGNMENT];
        for (i, byte) in block.iter_mut().enumerate() {
            *byte = (i % 251) as u8;
        }
        pwrite_full_direct(fd, &block, 0).expect("fill");

        // Offset 4093 is unaligned and the 7-byte range crosses the block
        // boundary: three bytes from block 0, four from block 1 (a hole, so
        // zeros).
        let mut expected = [0u8; 7];
        expected[..3].copy_from_slice(&block[4093..]);
        let mut got = [0u8; 7];
        pread_full_direct(fd, &mut got, 4093).expect("direct read");
        assert_eq!(got, expected, "cross-block read must return the file bytes");
    }

    #[test]
    fn direct_reuse_does_not_copy_data_between_files() {
        let Some(first) = open_direct_temp("first", 0) else {
            return;
        };
        let second = open_direct_temp("second", 0).unwrap();
        pwrite_full_direct(first.as_raw_fd(), &[0xab; 512], 0).unwrap();
        pwrite_full_direct(second.as_raw_fd(), &[0xcd], 42).unwrap();
        let mut expected = [0; DIRECT_IO_ALIGNMENT];
        expected[42] = 0xcd;
        let mut got = [0; DIRECT_IO_ALIGNMENT];
        pread_full_direct(second.as_raw_fd(), &mut got, 0).unwrap();
        assert_eq!(got, expected);
    }

    #[test]
    fn direct_partial_eof_preserves_data_and_zero_fills_extension() {
        let Some(file) = open_direct_temp("partial-eof", 0) else {
            return;
        };
        let fd = file.as_raw_fd();
        pwrite_full_direct(fd, &[0xab; DIRECT_IO_ALIGNMENT], 0).unwrap();
        file.set_len(513).unwrap();
        let mut got = [0; 2];
        pread_full_direct(fd, &mut got, 511).unwrap();
        assert_eq!(got, [0xab; 2]);
        let err = pread_full_direct(fd, &mut got, 512).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        pwrite_full_direct(fd, &[0xcd], 515).unwrap();
        let mut data = [0; 516];
        pread_full_direct(fd, &mut data, 0).unwrap();
        assert_eq!(&data[..513], &[0xab; 513]);
        assert_eq!(&data[513..], &[0, 0, 0xcd]);
    }

    #[test]
    fn direct_read_past_eof_fails_like_pread_full() {
        let Some(file) = open_direct_temp("eof", DIRECT_IO_ALIGNMENT as u64) else {
            return;
        };
        let fd = file.as_raw_fd();
        let mut got = [0u8; 8];
        assert!(
            pread_full_direct(fd, &mut got, DIRECT_IO_ALIGNMENT as u64 + 8).is_err(),
            "a read fully past EOF must fail"
        );
    }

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
}
