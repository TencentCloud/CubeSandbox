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

//! Replace a file descriptor after the FUSE daemon behind it has restarted.
//!
//! JuiceFS keeps the mount and starts a new process on the same `/dev/fuse`
//! connection. Descriptors opened by the old process then fail with `EBADF`,
//! `ENOTCONN`, or `ESTALE`, while the path and `(st_dev, st_ino)` stay valid.
//! The next I/O opens that path and retries. The fast path only clones an
//! `Arc` under a read lock and does not hold the lock across `pread`.

use std::ffi::CString;
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, RwLock};
use std::thread;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

pub const MATERIALIZE_TMP_PREFIX: &str = ".cubestor.materialize.";
pub const STALE_MATERIALIZE_TMP_MAX_AGE: Duration = Duration::from_secs(3600);
const FICLONE: libc::c_ulong = 0x4004_9409;
static MATERIALIZE_PUBLISH_LOCK: Mutex<()> = Mutex::new(());
static MATERIALIZE_TMP_SEQ: AtomicU64 = AtomicU64::new(1);
static LAST_STALE_TMP_SWEEP_SEC: AtomicU64 = AtomicU64::new(0);

pub fn is_materialize_tmp(name: &str) -> bool {
    name.starts_with(MATERIALIZE_TMP_PREFIX)
}

/// Best-effort sweep of stale `.cubestor.materialize.*` staging files left by
/// crashed processes whose mtime is at least `max_age` old. Never follows
/// symlinks and never touches fresh in-flight staging files or regular volumes.
pub fn cleanup_stale_materialize_temps(dir: &Path, max_age: Duration) -> usize {
    let Ok(entries) = std::fs::read_dir(dir) else {
        return 0;
    };
    let mut removed = 0usize;
    for entry in entries.flatten() {
        let name = entry.file_name();
        let Some(name_str) = name.to_str() else {
            continue;
        };
        if !is_materialize_tmp(name_str) {
            continue;
        }
        let path = entry.path();
        let Ok(meta) = std::fs::symlink_metadata(&path) else {
            continue;
        };
        if !meta.file_type().is_file() {
            continue;
        }
        let Ok(modified) = meta.modified() else {
            continue;
        };
        let Ok(age) = modified.elapsed() else {
            continue;
        };
        if age >= max_age && std::fs::remove_file(&path).is_ok() {
            removed += 1;
        }
    }
    removed
}

/// Rate-limited periodic sweep for long-running `.so` / gRPC processes.
fn maybe_cleanup_stale_materialize_temps(dir: &Path, max_age: Duration, min_interval: Duration) {
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs();
    let last = LAST_STALE_TMP_SWEEP_SEC.load(Ordering::Relaxed);
    if now.saturating_sub(last) < min_interval.as_secs() {
        return;
    }
    if LAST_STALE_TMP_SWEEP_SEC
        .compare_exchange(last, now, Ordering::AcqRel, Ordering::Relaxed)
        .is_ok()
    {
        let _ = cleanup_stale_materialize_temps(dir, max_age);
    }
}

fn materialize_tmp_name(volume: &str, pid: u32, seq: u64) -> String {
    let suffix = format!(".{pid}.{seq}");
    let max_vol = 250usize.saturating_sub(MATERIALIZE_TMP_PREFIX.len() + suffix.len());
    let mut cut = volume.len().min(max_vol);
    while cut > 0 && !volume.is_char_boundary(cut) {
        cut -= 1;
    }
    format!("{MATERIALIZE_TMP_PREFIX}{}{suffix}", &volume[..cut])
}

/// How long a stale descriptor may wait for the mount to accept a new open.
/// NBD's default kernel timeout and the NVMe default I/O timeout are also 30s.
const REOPEN_BUDGET: Duration = Duration::from_secs(30);
const REOPEN_BACKOFF: Duration = Duration::from_millis(20);
const REOPEN_BACKOFF_MAX: Duration = Duration::from_millis(200);

struct FdSlot {
    fd: Arc<OwnedFd>,
    epoch: u64,
}

/// An open file or directory that can be replaced when its FUSE daemon restarts.
pub struct StableFd {
    slot: RwLock<FdSlot>,
    path: PathBuf,
    reopen_flags: i32,
    expect_dir: bool,
    dev: u64,
    ino: u64,
    exclusive: AtomicBool,
}

fn is_stale_io(err: &io::Error) -> bool {
    matches!(
        err.raw_os_error(),
        Some(libc::EBADF) | Some(libc::ENOTCONN) | Some(libc::ESTALE)
    )
}

fn is_reopen_wait(err: &io::Error) -> bool {
    matches!(
        err.raw_os_error(),
        Some(libc::ENOTCONN)
            | Some(libc::ENODEV)
            | Some(libc::EIO)
            | Some(libc::EAGAIN)
            | Some(libc::EINTR)
            | Some(libc::ETIMEDOUT)
    )
}

fn check_fd_type(st: &libc::stat, expect_dir: bool) -> io::Result<()> {
    let kind = st.st_mode & libc::S_IFMT;
    let want = if expect_dir {
        libc::S_IFDIR
    } else {
        libc::S_IFREG
    };
    if kind != want {
        return Err(io::Error::from_raw_os_error(libc::EINVAL));
    }
    Ok(())
}

fn check_fd_writable_nlink(st: &libc::stat, flags: i32, expect_dir: bool) -> io::Result<()> {
    if !expect_dir && (flags & libc::O_ACCMODE) != libc::O_RDONLY && st.st_nlink > 1 {
        return Err(io::Error::from_raw_os_error(libc::EMLINK));
    }
    Ok(())
}

fn read_unpoison<T>(rw: &RwLock<T>) -> std::sync::RwLockReadGuard<'_, T> {
    rw.read().unwrap_or_else(|err| err.into_inner())
}

fn write_unpoison<T>(rw: &RwLock<T>) -> std::sync::RwLockWriteGuard<'_, T> {
    rw.write().unwrap_or_else(|err| err.into_inner())
}

fn fstat_fd(fd: RawFd) -> io::Result<libc::stat> {
    // SAFETY: `libc::stat` is a plain C struct initialized by `fstat` below.
    let mut st: libc::stat = unsafe { std::mem::zeroed() };
    // SAFETY: The kernel validates `fd`; `st` is valid for the call.
    if unsafe { libc::fstat(fd, &mut st) } < 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(st)
    }
}

/// Open `name` relative to `dirfd`, retrying `EINTR`.
pub fn open_at(dirfd: RawFd, name: &str, flags: i32, mode: u32) -> io::Result<OwnedFd> {
    let cname = std::ffi::CString::new(name)
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "name contains NUL"))?;
    loop {
        // SAFETY: `cname` is NUL-terminated. The kernel validates `dirfd`.
        let fd = unsafe { libc::openat(dirfd, cname.as_ptr(), flags, mode) };
        if fd >= 0 {
            // SAFETY: `fd >= 0` is a freshly opened descriptor owned exclusively here.
            return Ok(unsafe { OwnedFd::from_raw_fd(fd) });
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

impl StableFd {
    /// Open `path` and remember it so a later stale error can open it again.
    pub fn open(path: PathBuf, flags: i32, mode: u32, expect_dir: bool) -> io::Result<Self> {
        let cpath = std::ffi::CString::new(path.to_string_lossy().as_bytes())
            .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "path contains NUL"))?;
        let fd = loop {
            // SAFETY: `cpath` is a valid NUL-terminated path string.
            let fd = unsafe { libc::open(cpath.as_ptr(), flags, mode) };
            if fd >= 0 {
                break fd;
            }
            let err = io::Error::last_os_error();
            if err.kind() != io::ErrorKind::Interrupted {
                return Err(err);
            }
        };
        // SAFETY: `fd >= 0` is a freshly opened descriptor owned exclusively here.
        let owned = unsafe { OwnedFd::from_raw_fd(fd) };
        Self::adopt(owned, path, flags, expect_dir)
    }

    /// Take ownership of an already opened descriptor. `O_CREAT`, `O_EXCL`, and
    /// `O_TRUNC` are stripped so a later reopen does not create or empty the file.
    pub fn adopt(fd: OwnedFd, path: PathBuf, flags: i32, expect_dir: bool) -> io::Result<Self> {
        let st = fstat_fd(fd.as_raw_fd())?;
        check_fd_type(&st, expect_dir)?;
        check_fd_writable_nlink(&st, flags, expect_dir)?;
        Ok(Self {
            slot: RwLock::new(FdSlot {
                fd: Arc::new(fd),
                epoch: 1,
            }),
            path,
            reopen_flags: flags & !(libc::O_CREAT | libc::O_EXCL | libc::O_TRUNC),
            expect_dir,
            dev: st.st_dev as u64,
            ino: st.st_ino as u64,
            exclusive: AtomicBool::new(false),
        })
    }

    pub fn path(&self) -> &Path {
        &self.path
    }

    fn current(&self) -> (Arc<OwnedFd>, u64) {
        let slot = read_unpoison(&self.slot);
        (Arc::clone(&slot.fd), slot.epoch)
    }

    /// Pin one directory for both validated names. Unlike a read, a rename
    /// may already have committed when FUSE reports an error; never replay it.
    pub fn rename_noreplace(&self, src: &std::ffi::CStr, dst: &std::ffi::CStr) -> io::Result<()> {
        let (dir, _) = self.current();
        // SAFETY: Both strings are NUL-terminated and `dir` stays open for the call.
        let rc = unsafe {
            libc::syscall(
                libc::SYS_renameat2,
                dir.as_raw_fd(),
                src.as_ptr(),
                dir.as_raw_fd(),
                dst.as_ptr(),
                libc::RENAME_NOREPLACE,
            )
        };
        if rc == 0 {
            return Ok(());
        }
        let err = io::Error::last_os_error();
        match err.raw_os_error() {
            Some(libc::EINVAL | libc::ENOSYS) => Err(io::Error::from_raw_os_error(libc::ENOTSUP)),
            _ => Err(err),
        }
    }

    /// Run `op` on the current descriptor. A stale error reopens `path` and
    /// retries until the budget passes. Any other error is returned as-is, so a
    /// short read (`EIO`) does not wait.
    pub fn with_fd<T>(&self, mut op: impl FnMut(RawFd) -> io::Result<T>) -> io::Result<T> {
        let deadline = Instant::now() + REOPEN_BUDGET;
        let mut backoff = REOPEN_BACKOFF;
        let mut last;
        let mut spins = 0u32;
        loop {
            let (fd, epoch) = self.current();
            match op(fd.as_raw_fd()) {
                Ok(value) => return Ok(value),
                Err(err) if is_stale_io(&err) => last = err,
                Err(err) => return Err(err),
            }
            if Instant::now() >= deadline {
                return Err(last);
            }
            match self.reopen(epoch) {
                Ok(()) => {
                    spins += 1;
                    if spins > 1 {
                        thread::sleep(backoff);
                        backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                    }
                }
                Err(err) if is_reopen_wait(&err) => {
                    last = err;
                    if Instant::now() >= deadline {
                        return Err(last);
                    }
                    thread::sleep(backoff);
                    backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                }
                Err(err) => return Err(err),
            }
        }
    }

    /// Open `path` again. `seen` is the epoch observed by the failed I/O, so a
    /// thread that already replaced the descriptor is not swapped in a second time.
    fn reopen(&self, seen: u64) -> io::Result<()> {
        let opened = Self::open_raw(&self.path, self.reopen_flags)?;
        let st = fstat_fd(opened.as_raw_fd())?;
        check_fd_type(&st, self.expect_dir)?;
        check_fd_writable_nlink(&st, self.reopen_flags, self.expect_dir)?;
        if st.st_dev as u64 != self.dev || st.st_ino as u64 != self.ino {
            return Err(io::Error::new(
                io::ErrorKind::Other,
                "shared path identity changed",
            ));
        }
        let mut slot = write_unpoison(&self.slot);
        if slot.epoch != seen {
            return Ok(());
        }
        if self.exclusive.load(Ordering::Acquire) {
            let old = slot.fd.as_raw_fd();
            // flock is per open file description and does not follow the new fd.
            // SAFETY: `old` is the descriptor currently stored in the slot.
            let _ = unsafe { libc::flock(old, libc::LOCK_UN) };
            // SAFETY: `opened` is a freshly opened descriptor owned by this function.
            if unsafe { libc::flock(opened.as_raw_fd(), libc::LOCK_EX) } != 0 {
                let err = io::Error::last_os_error();
                let _ = unsafe { libc::flock(old, libc::LOCK_EX) };
                return Err(err);
            }
        }
        slot.fd = Arc::new(opened);
        slot.epoch = slot.epoch.wrapping_add(1);
        Ok(())
    }

    fn open_raw(path: &Path, flags: i32) -> io::Result<OwnedFd> {
        let cpath = std::ffi::CString::new(path.to_string_lossy().as_bytes())
            .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "path contains NUL"))?;
        loop {
            // SAFETY: `cpath` is a valid NUL-terminated path string.
            let fd = unsafe { libc::open(cpath.as_ptr(), flags, 0) };
            if fd >= 0 {
                // SAFETY: `fd >= 0` is a freshly opened descriptor owned exclusively here.
                return Ok(unsafe { OwnedFd::from_raw_fd(fd) });
            }
            let err = io::Error::last_os_error();
            if err.kind() != io::ErrorKind::Interrupted {
                return Err(err);
            }
        }
    }

    pub fn lock_exclusive(&self, nonblock: bool) -> io::Result<bool> {
        let flags = if nonblock {
            libc::LOCK_EX | libc::LOCK_NB
        } else {
            libc::LOCK_EX
        };
        let acquired = self.with_fd(|fd| {
            // SAFETY: `fd` is the descriptor currently held by this `StableFd`.
            if unsafe { libc::flock(fd, flags) } == 0 {
                return Ok(true);
            }
            let err = io::Error::last_os_error();
            if nonblock && err.raw_os_error() == Some(libc::EAGAIN) {
                return Ok(false);
            }
            Err(err)
        })?;
        if acquired {
            self.exclusive.store(true, Ordering::Release);
        }
        Ok(acquired)
    }

    pub fn unlock(&self) -> io::Result<()> {
        self.exclusive.store(false, Ordering::Release);
        self.with_fd(|fd| {
            // SAFETY: `fd` is the descriptor currently held by this `StableFd`.
            if unsafe { libc::flock(fd, libc::LOCK_UN) } != 0 {
                return Err(io::Error::last_os_error());
            }
            Ok(())
        })
    }

    /// Replace the live descriptor with `O_PATH`. `pread` and `fsync` then
    /// return `EBADF`, which is how tests simulate a restarted FUSE daemon.
    #[cfg(test)]
    pub fn poison(&self) -> io::Result<()> {
        let fd = Self::open_raw(&self.path, libc::O_PATH | libc::O_CLOEXEC)?;
        let mut slot = write_unpoison(&self.slot);
        slot.fd = Arc::new(fd);
        slot.epoch = slot.epoch.wrapping_add(1);
        Ok(())
    }
}

fn sync_dir_fd(dir: &StableFd) -> io::Result<()> {
    dir.with_fd(|fd| loop {
        // SAFETY: `fd` is the live directory descriptor held by `dir`.
        if unsafe { libc::fsync(fd) } == 0 {
            return Ok(());
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    })
}

fn fdatasync_raw(fd: RawFd) -> io::Result<()> {
    loop {
        // SAFETY: `fd` is an open descriptor owned by the caller.
        if unsafe { libc::fdatasync(fd) } == 0 {
            return Ok(());
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

fn pread_exact_raw(fd: RawFd, mut buf: &mut [u8], mut offset: u64) -> io::Result<()> {
    while !buf.is_empty() {
        // SAFETY: `buf` is valid for writes and `fd` is open.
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

fn pwrite_exact_raw(fd: RawFd, mut buf: &[u8], mut offset: u64) -> io::Result<()> {
    while !buf.is_empty() {
        // SAFETY: `buf` is valid for reads and `fd` is open.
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

fn try_ficlone(src_fd: RawFd, dst_fd: RawFd) -> io::Result<bool> {
    // SAFETY: `FICLONE` takes `src_fd` by value as an `int` argument on `dst_fd`.
    let rc = unsafe { libc::ioctl(dst_fd, FICLONE as _, src_fd as libc::c_int) };
    if rc == 0 {
        return Ok(true);
    }
    let err = io::Error::last_os_error();
    if matches!(
        err.raw_os_error(),
        Some(libc::EOPNOTSUPP | libc::ENOSYS | libc::EXDEV | libc::EINVAL | libc::ENOTTY)
    ) {
        return Ok(false);
    }
    Err(err)
}

fn lseek_fd(fd: RawFd, off: u64, whence: libc::c_int) -> io::Result<u64> {
    // SAFETY: `fd` is a live open regular file descriptor.
    let rc = unsafe { libc::lseek(fd, off as libc::off_t, whence) };
    if rc < 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(rc as u64)
    }
}

/// Return the next allocated data span `[start, end)` at or after `pos` within
/// `[0, len)`. Returns `Ok(None)` when the remainder of the file is a hole.
/// Falls back to `Ok(Some((pos, len)))` when `SEEK_DATA`/`SEEK_HOLE` is
/// unsupported by the filesystem.
fn next_data_span(fd: RawFd, pos: u64, len: u64) -> io::Result<Option<(u64, u64)>> {
    if pos >= len {
        return Ok(None);
    }
    let data_start = match lseek_fd(fd, pos, libc::SEEK_DATA) {
        Ok(off) if off >= len => return Ok(None),
        Ok(off) => off.max(pos),
        Err(err) if err.raw_os_error() == Some(libc::ENXIO) => return Ok(None),
        Err(err)
            if matches!(
                err.raw_os_error(),
                Some(libc::EINVAL | libc::ENOSYS | libc::EOPNOTSUPP)
            ) =>
        {
            return Ok(Some((pos, len)));
        }
        Err(err) => return Err(err),
    };
    let data_end = match lseek_fd(fd, data_start, libc::SEEK_HOLE) {
        Ok(off) if off > data_start => off.min(len),
        Ok(_) => len,
        Err(err)
            if matches!(
                err.raw_os_error(),
                Some(libc::ENXIO | libc::EINVAL | libc::ENOSYS | libc::EOPNOTSUPP)
            ) =>
        {
            len
        }
        Err(err) => return Err(err),
    };
    Ok(Some((data_start, data_end)))
}

fn ftruncate_raw(fd: RawFd, len: u64) -> io::Result<()> {
    // SAFETY: `fd` is an open writable regular file descriptor.
    if unsafe { libc::ftruncate(fd, len as libc::off_t) } != 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(())
    }
}

fn fast_clone_fd(src_fd: RawFd, dst_fd: RawFd, len: u64) -> io::Result<bool> {
    if try_ficlone(src_fd, dst_fd)? {
        return Ok(true);
    }
    ftruncate_raw(dst_fd, len)?;
    let mut pos = 0u64;
    let mut copied_any = false;
    while let Some((start, end)) = next_data_span(src_fd, pos, len)? {
        let mut off_in = start as libc::loff_t;
        let mut off_out = start as libc::loff_t;
        let mut rem = end - start;
        while rem > 0 {
            let chunk = rem.min(0x7fff_f000) as usize;
            // SAFETY: Valid fds and valid mutable offset pointers for `copy_file_range`.
            let n = unsafe {
                libc::syscall(
                    libc::SYS_copy_file_range,
                    src_fd,
                    &mut off_in as *mut libc::loff_t,
                    dst_fd,
                    &mut off_out as *mut libc::loff_t,
                    chunk,
                    0 as libc::c_uint,
                )
            };
            if n > 0 {
                copied_any = true;
                rem -= n as u64;
                continue;
            }
            if n == 0 {
                return Err(io::Error::new(
                    io::ErrorKind::UnexpectedEof,
                    "short copy_file_range",
                ));
            }
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            if !copied_any
                && matches!(
                    err.raw_os_error(),
                    Some(libc::ENOSYS | libc::EOPNOTSUPP | libc::EXDEV | libc::EINVAL)
                )
            {
                return Ok(false);
            }
            return Err(err);
        }
        pos = end;
    }
    Ok(true)
}

fn copy_file_contents(src_fd: RawFd, dst_fd: RawFd, len: u64) -> io::Result<()> {
    if try_ficlone(src_fd, dst_fd)? {
        return Ok(());
    }
    ftruncate_raw(dst_fd, len)?;
    let mut pos = 0u64;
    let mut fallback = false;
    let mut buf = Vec::new();
    const CHUNK: u64 = 0x7fff_f000;
    while let Some((start, end)) = next_data_span(src_fd, pos, len)? {
        let mut in_off = start as libc::loff_t;
        let mut out_off = start as libc::loff_t;
        let mut left = end - start;
        while left > 0 {
            let step = left.min(CHUNK) as usize;
            if !fallback {
                // SAFETY: Valid fds and valid mutable offset pointers for `copy_file_range`.
                let rc = unsafe {
                    libc::syscall(
                        libc::SYS_copy_file_range,
                        src_fd,
                        &mut in_off as *mut libc::loff_t,
                        dst_fd,
                        &mut out_off as *mut libc::loff_t,
                        step,
                        0 as libc::c_uint,
                    )
                };
                if rc < 0 {
                    let err = io::Error::last_os_error();
                    match err.raw_os_error() {
                        Some(libc::EINTR) => continue,
                        Some(libc::EXDEV | libc::ENOSYS | libc::EINVAL | libc::EOPNOTSUPP) => {
                            fallback = true;
                            if buf.is_empty() {
                                buf = vec![0u8; 1024 * 1024];
                            }
                            continue;
                        }
                        _ => return Err(err),
                    }
                }
                if rc == 0 {
                    return Err(io::Error::new(
                        io::ErrorKind::UnexpectedEof,
                        "short copy_file_range",
                    ));
                }
                left -= rc as u64;
            } else {
                let n = step.min(buf.len());
                pread_exact_raw(src_fd, &mut buf[..n], in_off as u64)?;
                if buf[..n].iter().any(|&b| b != 0) {
                    pwrite_exact_raw(dst_fd, &buf[..n], out_off as u64)?;
                }
                in_off += n as libc::loff_t;
                out_off += n as libc::loff_t;
                left -= n as u64;
            }
        }
        pos = end;
    }
    Ok(())
}

fn unlink_cstr(dir: &StableFd, c_name: &CString) -> io::Result<()> {
    dir.with_fd(|dirfd| {
        // SAFETY: `dirfd` is live and `c_name` is NUL-terminated.
        if unsafe { libc::unlinkat(dirfd, c_name.as_ptr(), 0) } != 0 {
            let err = io::Error::last_os_error();
            if err.raw_os_error() == Some(libc::ENOENT) {
                return Ok(());
            }
            return Err(err);
        }
        Ok(())
    })
}

/// Fast server-side clone (`FICLONE` -> `copy_file_range`) within `dir`.
/// Returns `ENOTSUP` when neither server-side copy primitive is supported.
pub fn clone_volume_in_dir(dir: &StableFd, src: &str, dst: &str) -> io::Result<()> {
    if is_materialize_tmp(src) || is_materialize_tmp(dst) || src == dst {
        return Err(io::Error::from_raw_os_error(libc::EINVAL));
    }
    let c_dst = CString::new(dst).map_err(|_| io::Error::from_raw_os_error(libc::EINVAL))?;
    let (src_fd, src_len) = dir.with_fd(|dirfd| {
        let sfd = open_at(
            dirfd,
            src,
            libc::O_RDONLY | libc::O_CLOEXEC | libc::O_NOCTTY | libc::O_NOFOLLOW,
            0,
        )?;
        let st = fstat_fd(sfd.as_raw_fd())?;
        check_fd_type(&st, false)?;
        Ok((sfd, st.st_size.max(0) as u64))
    })?;
    let dst_fd = dir.with_fd(|dirfd| {
        open_at(
            dirfd,
            dst,
            libc::O_RDWR | libc::O_CREAT | libc::O_EXCL | libc::O_CLOEXEC | libc::O_NOFOLLOW,
            0o644,
        )
    })?;
    let res = (|| -> io::Result<()> {
        if src_len > 0 && !fast_clone_fd(src_fd.as_raw_fd(), dst_fd.as_raw_fd(), src_len)? {
            return Err(io::Error::from_raw_os_error(libc::ENOTSUP));
        }
        fdatasync_raw(dst_fd.as_raw_fd())
    })();
    drop(dst_fd);
    drop(src_fd);
    if let Err(err) = res {
        let _ = unlink_cstr(dir, &c_dst);
        return Err(err);
    }
    if let Err(err) = sync_dir_fd(dir) {
        let _ = unlink_cstr(dir, &c_dst);
        return Err(err);
    }
    Ok(())
}

/// Create an O(1) metadata hard link `dst -> src` inside `dir` for deferred
/// shared cloning.
pub fn link_volume_in_dir(dir: &StableFd, src: &str, dst: &str) -> io::Result<()> {
    if is_materialize_tmp(src) || is_materialize_tmp(dst) || src == dst {
        return Err(io::Error::from_raw_os_error(libc::EINVAL));
    }
    let c_src = CString::new(src).map_err(|_| io::Error::from_raw_os_error(libc::EINVAL))?;
    let c_dst = CString::new(dst).map_err(|_| io::Error::from_raw_os_error(libc::EINVAL))?;
    dir.with_fd(|dirfd| {
        let mut st = unsafe { std::mem::zeroed::<libc::stat>() };
        // SAFETY: `dirfd` is live and `c_src` is NUL-terminated.
        if unsafe { libc::fstatat(dirfd, c_src.as_ptr(), &mut st, libc::AT_SYMLINK_NOFOLLOW) } != 0
        {
            return Err(io::Error::last_os_error());
        }
        let kind = st.st_mode & libc::S_IFMT;
        if kind == libc::S_IFLNK {
            return Err(io::Error::from_raw_os_error(libc::ELOOP));
        }
        if kind != libc::S_IFREG {
            return Err(io::Error::from_raw_os_error(libc::EINVAL));
        }
        // SAFETY: `dirfd` is live and `c_src`/`c_dst` are NUL-terminated.
        if unsafe { libc::linkat(dirfd, c_src.as_ptr(), dirfd, c_dst.as_ptr(), 0) } != 0 {
            Err(io::Error::last_os_error())
        } else {
            Ok(())
        }
    })?;
    sync_dir_fd(dir)
}

/// Materialize a hard-linked volume `name` inside `dir` into an independent
/// private regular file (`st_nlink == 1`). Idempotent when already private.
pub fn materialize_volume_in_dir(dir: &StableFd, name: &str) -> io::Result<()> {
    if is_materialize_tmp(name) {
        return Err(io::Error::from_raw_os_error(libc::EINVAL));
    }
    let c_name = CString::new(name).map_err(|_| io::Error::from_raw_os_error(libc::EINVAL))?;
    let (src_fd, st0) = dir.with_fd(|dirfd| {
        let sfd = open_at(
            dirfd,
            name,
            libc::O_RDONLY | libc::O_CLOEXEC | libc::O_NOCTTY | libc::O_NOFOLLOW,
            0,
        )?;
        let st = fstat_fd(sfd.as_raw_fd())?;
        check_fd_type(&st, false)?;
        Ok((sfd, st))
    })?;
    if st0.st_nlink <= 1 {
        return Ok(());
    }
    let src_len = st0.st_size.max(0) as u64;
    let pid = std::process::id();
    let src_mode = {
        let m = st0.st_mode & 0o777;
        if m == 0 {
            0o644
        } else {
            m
        }
    };
    let (tmp_name, tmp_fd) = {
        let mut created = None;
        for _ in 0..64 {
            let seq = MATERIALIZE_TMP_SEQ.fetch_add(1, Ordering::Relaxed);
            let candidate = materialize_tmp_name(name, pid, seq);
            match dir.with_fd(|dirfd| {
                open_at(
                    dirfd,
                    &candidate,
                    libc::O_RDWR
                        | libc::O_CREAT
                        | libc::O_EXCL
                        | libc::O_CLOEXEC
                        | libc::O_NOFOLLOW,
                    src_mode,
                )
            }) {
                Ok(fd) => {
                    // Preserve source permissions independent of process umask.
                    // SAFETY: `fd` is a valid open file descriptor.
                    let _ = unsafe { libc::fchmod(fd.as_raw_fd(), src_mode as libc::mode_t) };
                    created = Some((candidate, fd));
                    break;
                }
                Err(err) if err.raw_os_error() == Some(libc::EEXIST) => continue,
                Err(err) => return Err(err),
            }
        }
        created.ok_or_else(|| io::Error::from_raw_os_error(libc::EEXIST))?
    };
    let c_tmp =
        CString::new(tmp_name.as_str()).map_err(|_| io::Error::from_raw_os_error(libc::EINVAL))?;

    let copy_res = (|| -> io::Result<()> {
        if src_len > 0 {
            copy_file_contents(src_fd.as_raw_fd(), tmp_fd.as_raw_fd(), src_len)?;
        }
        fdatasync_raw(tmp_fd.as_raw_fd())
    })();
    drop(tmp_fd);
    if let Err(err) = copy_res {
        let _ = unlink_cstr(dir, &c_tmp);
        return Err(err);
    }

    let published = {
        // Serialize in-process materializers and deletes without taking a
        // remote `flock` on the shared baseline inode (shared by all hard-linked
        // siblings).
        let _guard = MATERIALIZE_PUBLISH_LOCK
            .lock()
            .unwrap_or_else(|err| err.into_inner());
        let res = dir.with_fd(|dirfd| {
            let mut st_now = unsafe { std::mem::zeroed::<libc::stat>() };
            // SAFETY: `dirfd` is live and `c_name` is NUL-terminated.
            if unsafe {
                libc::fstatat(
                    dirfd,
                    c_name.as_ptr(),
                    &mut st_now,
                    libc::AT_SYMLINK_NOFOLLOW,
                )
            } != 0
            {
                let err = io::Error::last_os_error();
                let _ = unsafe { libc::unlinkat(dirfd, c_tmp.as_ptr(), 0) };
                return Err(err);
            }
            if st_now.st_dev == st0.st_dev && st_now.st_ino == st0.st_ino && st_now.st_nlink > 1 {
                // SAFETY: `dirfd`, `c_tmp`, and `c_name` are valid.
                if unsafe { libc::renameat(dirfd, c_tmp.as_ptr(), dirfd, c_name.as_ptr()) } != 0 {
                    let err = io::Error::last_os_error();
                    let _ = unsafe { libc::unlinkat(dirfd, c_tmp.as_ptr(), 0) };
                    return Err(err);
                }
                Ok(true)
            } else {
                let _ = unsafe { libc::unlinkat(dirfd, c_tmp.as_ptr(), 0) };
                Ok(false)
            }
        });
        drop(_guard);
        drop(src_fd);
        res
    }?;

    if published {
        sync_dir_fd(dir)?;
    }
    maybe_cleanup_stale_materialize_temps(
        dir.path(),
        STALE_MATERIALIZE_TMP_MAX_AGE,
        STALE_MATERIALIZE_TMP_MAX_AGE,
    );
    Ok(())
}

/// Remove regular volume `name` inside `dir`, serialized against in-process
/// `materialize_volume_in_dir` publish critical sections so a concurrent
/// materializer can never resurrect a deleted volume.
pub fn remove_volume_in_dir(dir: &StableFd, name: &str) -> io::Result<bool> {
    let c_name = CString::new(name)
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "invalid volume name"))?;
    let _guard = MATERIALIZE_PUBLISH_LOCK
        .lock()
        .unwrap_or_else(|err| err.into_inner());
    dir.with_fd(|dirfd| {
        // SAFETY: `libc::stat` is a plain C struct initialized by `fstatat` below.
        let mut stat = unsafe { std::mem::zeroed::<libc::stat>() };
        // SAFETY: `c_name` is NUL-terminated. The kernel validates `dirfd`.
        if unsafe { libc::fstatat(dirfd, c_name.as_ptr(), &mut stat, libc::AT_SYMLINK_NOFOLLOW) }
            != 0
        {
            let error = io::Error::last_os_error();
            if error.raw_os_error() == Some(libc::ENOENT) {
                return Ok(false);
            }
            return Err(error);
        }
        if (stat.st_mode & libc::S_IFMT) != libc::S_IFREG {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                format!("shared {name} is not a regular file"),
            ));
        }
        // SAFETY: `c_name` is NUL-terminated. The kernel validates `dirfd`.
        if unsafe { libc::unlinkat(dirfd, c_name.as_ptr(), 0) } != 0 {
            let error = io::Error::last_os_error();
            if error.raw_os_error() == Some(libc::ENOENT) {
                return Ok(false);
            }
            return Err(error);
        }
        Ok(true)
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Arc;

    fn temp_dir(label: &str) -> PathBuf {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!(
            "cubestor-fdreopen-{label}-{}-{stamp}",
            std::process::id()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    fn pread_full(fd: RawFd, buf: &mut [u8], offset: u64) -> io::Result<()> {
        let mut rest = &mut *buf;
        let mut offset = offset;
        while !rest.is_empty() {
            // SAFETY: `rest` is a valid mutable slice. The kernel validates `fd`.
            let rc = unsafe {
                libc::pread(
                    fd,
                    rest.as_mut_ptr() as *mut libc::c_void,
                    rest.len(),
                    offset as libc::off_t,
                )
            };
            if rc < 0 {
                let error = io::Error::last_os_error();
                if error.kind() == io::ErrorKind::Interrupted {
                    continue;
                }
                return Err(error);
            }
            if rc == 0 {
                return Err(io::Error::from_raw_os_error(libc::EIO));
            }
            let n = rc as usize;
            rest = &mut rest[n..];
            offset += n as u64;
        }
        Ok(())
    }

    #[test]
    fn stale_read_reopens_and_keeps_bytes() {
        let dir = temp_dir("read");
        let path = dir.join("vol");
        std::fs::write(&path, b"hello-shared").unwrap();
        let io = StableFd::open(path, libc::O_RDWR | libc::O_CLOEXEC, 0, false).unwrap();
        io.poison().unwrap();
        let mut buf = [0u8; 12];
        io.with_fd(|fd| pread_full(fd, &mut buf, 0)).unwrap();
        assert_eq!(&buf, b"hello-shared");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn stale_read_refuses_a_replaced_inode() {
        let dir = temp_dir("identity");
        let path = dir.join("vol");
        std::fs::write(&path, b"original-bytes").unwrap();
        let io = StableFd::open(path.clone(), libc::O_RDWR | libc::O_CLOEXEC, 0, false).unwrap();
        std::fs::remove_file(&path).unwrap();
        std::fs::write(&path, b"replaced-bytes").unwrap();
        io.poison().unwrap();
        let mut buf = [0u8; 15];
        let err = io.with_fd(|fd| pread_full(fd, &mut buf, 0)).unwrap_err();
        assert!(
            err.to_string().contains("identity"),
            "unexpected error {err}"
        );
        assert_ne!(&buf[..], b"replaced-bytes".as_slice());
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn short_read_is_not_retried() {
        let dir = temp_dir("eio");
        let path = dir.join("empty");
        std::fs::write(&path, b"").unwrap();
        let io = StableFd::open(path, libc::O_RDWR | libc::O_CLOEXEC, 0, false).unwrap();
        let started = Instant::now();
        let err = io
            .with_fd(|fd| pread_full(fd, &mut [0u8; 4], 0))
            .unwrap_err();
        assert!(
            started.elapsed() < Duration::from_millis(500),
            "elapsed {:?}",
            started.elapsed()
        );
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn stale_directory_fd_reopens_for_sync() {
        let dir = temp_dir("dir");
        std::fs::write(dir.join("vol"), b"dir-ok").unwrap();
        let io = StableFd::open(
            dir.clone(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
            true,
        )
        .unwrap();
        io.poison().unwrap();
        io.with_fd(|fd| loop {
            // SAFETY: `fd` is the directory descriptor held by `io`.
            if unsafe { libc::fsync(fd) } == 0 {
                return Ok(());
            }
            let error = io::Error::last_os_error();
            if error.kind() != io::ErrorKind::Interrupted {
                return Err(error);
            }
        })
        .unwrap();
        let file = io
            .with_fd(|dirfd| open_at(dirfd, "vol", libc::O_RDONLY | libc::O_CLOEXEC, 0))
            .unwrap();
        let mut buf = [0u8; 6];
        // SAFETY: `file` is a freshly opened regular file.
        let rc = unsafe {
            libc::pread(
                file.as_raw_fd(),
                buf.as_mut_ptr() as *mut libc::c_void,
                buf.len(),
                0,
            )
        };
        assert_eq!(rc, 6);
        assert_eq!(&buf, b"dir-ok");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn reopen_keeps_an_exclusive_lock() {
        let dir = temp_dir("lock");
        let path = dir.join("vol");
        std::fs::write(&path, b"01234567").unwrap();
        let io = StableFd::open(path.clone(), libc::O_RDWR | libc::O_CLOEXEC, 0, false).unwrap();
        assert!(io.lock_exclusive(true).unwrap());
        io.poison().unwrap();
        io.with_fd(|fd| {
            let data = b"ABCDEFGH";
            // SAFETY: `data` is a valid byte slice and `fd` is held by `io`.
            let rc =
                unsafe { libc::pwrite(fd, data.as_ptr() as *const libc::c_void, data.len(), 0) };
            if rc < 0 {
                Err(io::Error::last_os_error())
            } else {
                Ok(())
            }
        })
        .unwrap();
        let other = StableFd::open_raw(&path, libc::O_RDWR | libc::O_CLOEXEC).unwrap();
        // SAFETY: `other` is a live descriptor for the same file.
        let rc = unsafe { libc::flock(other.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) };
        assert_eq!(rc, -1);
        assert_eq!(
            io::Error::last_os_error().raw_os_error(),
            Some(libc::EAGAIN)
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn concurrent_reads_survive_a_stale_descriptor() {
        let dir = temp_dir("concurrent");
        let path = dir.join("vol");
        std::fs::write(&path, b"ABCDEFGH").unwrap();
        let io = Arc::new(StableFd::open(path, libc::O_RDWR | libc::O_CLOEXEC, 0, false).unwrap());
        let mut threads = Vec::new();
        for _ in 0..4 {
            let io = Arc::clone(&io);
            threads.push(thread::spawn(move || {
                let mut buf = [0u8; 8];
                for _ in 0..80 {
                    io.with_fd(|fd| pread_full(fd, &mut buf, 0)).unwrap();
                    assert_eq!(&buf, b"ABCDEFGH");
                }
            }));
        }
        io.poison().unwrap();
        for thread in threads {
            thread.join().unwrap();
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn cleanup_stale_materialize_temps_sweeps_only_old_regular_temp_files() {
        use std::os::unix::ffi::OsStrExt;

        let dir = temp_dir("stale-materialize");
        let old_tmp = dir.join(".cubestor.materialize.old.1.1");
        let fresh_tmp = dir.join(".cubestor.materialize.fresh.1.2");
        let symlink_tmp = dir.join(".cubestor.materialize.link.1.3");
        let normal = dir.join("vol");
        std::fs::write(&old_tmp, b"old").unwrap();
        std::fs::write(&fresh_tmp, b"fresh").unwrap();
        std::fs::write(&normal, b"vol").unwrap();
        std::os::unix::fs::symlink(&normal, &symlink_tmp).unwrap();

        // Backdate `old_tmp` mtime by 2 hours using utimensat.
        let c_old = CString::new(old_tmp.as_os_str().as_bytes()).unwrap();
        let past = libc::timespec {
            tv_sec: (SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap()
                .as_secs()
                .saturating_sub(7200)) as libc::time_t,
            tv_nsec: 0,
        };
        let times = [past, past];
        // SAFETY: `c_old` is NUL-terminated and `times` is a valid 2-element array.
        assert_eq!(
            unsafe { libc::utimensat(libc::AT_FDCWD, c_old.as_ptr(), times.as_ptr(), 0) },
            0
        );

        let removed = cleanup_stale_materialize_temps(&dir, STALE_MATERIALIZE_TMP_MAX_AGE);
        assert_eq!(removed, 1);
        assert!(!old_tmp.exists());
        assert!(fresh_tmp.exists());
        assert!(std::fs::symlink_metadata(&symlink_tmp).is_ok());
        assert!(normal.exists());
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn materialize_volume_in_dir_preserves_sparse_holes() {
        use std::os::unix::fs::{FileExt, MetadataExt};

        let dir = temp_dir("sparse-materialize");
        let len: u64 = 64 * 1024 * 1024;
        let parent_path = dir.join("parent");
        {
            let f = std::fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .write(true)
                .read(true)
                .open(&parent_path)
                .unwrap();
            f.set_len(len).unwrap();
            f.write_all_at(&[0x3Cu8; 4096], 0).unwrap();
            f.write_all_at(&[0xC3u8; 4096], 32 * 1024 * 1024).unwrap();
            f.sync_data().unwrap();
        }
        let src_blocks = std::fs::metadata(&parent_path).unwrap().blocks();
        let dir_fd = StableFd::open(
            dir.clone(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
            true,
        )
        .unwrap();
        link_volume_in_dir(&dir_fd, "parent", "child").unwrap();
        materialize_volume_in_dir(&dir_fd, "child").unwrap();

        let child_meta = std::fs::metadata(dir.join("child")).unwrap();
        assert_eq!(child_meta.nlink(), 1);
        assert_eq!(child_meta.len(), len);
        assert!(
            child_meta.blocks() <= src_blocks.saturating_add(64),
            "materialized sparse volume densified: src_blocks={src_blocks}, child_blocks={}",
            child_meta.blocks()
        );

        let cf = std::fs::File::open(dir.join("child")).unwrap();
        let mut buf = [0u8; 4096];
        cf.read_exact_at(&mut buf, 0).unwrap();
        assert_eq!(buf, [0x3Cu8; 4096]);
        cf.read_exact_at(&mut buf, 16 * 1024 * 1024).unwrap();
        assert_eq!(buf, [0u8; 4096]);
        cf.read_exact_at(&mut buf, 32 * 1024 * 1024).unwrap();
        assert_eq!(buf, [0xC3u8; 4096]);
        let _ = std::fs::remove_dir_all(&dir);
    }
}
