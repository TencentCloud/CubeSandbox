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

/// Drop the byte range. A filesystem that cannot punch holes is rewritten with zeros.
pub fn punch_hole_or_zero(fd: RawFd, offset: u64, len: u64) -> io::Result<()> {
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
            return write_zeros(fd, offset, len);
        }
        return Err(err);
    }
}

pub fn read_header(fd: RawFd) -> Result<CubestorInfo> {
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    pread_full(fd, &mut raw, 0).map_err(|e| Error::from_io("read header", e))?;
    let mut info = header_load(&raw)?;
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    if pread_full(fd, &mut local, info.local_header_begin).is_ok() && local_header_written(&local) {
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
    use super::{next_file_extent, pwrite_full, FileExtentKind};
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
}
