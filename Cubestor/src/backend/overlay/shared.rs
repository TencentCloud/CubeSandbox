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

//! Volume-level shared storage. The directory implementation is in-process.
//! External stores use the same operations through a C ABI plugin.

use std::ffi::CString;
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, IntoRawFd, OwnedFd, RawFd};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, RwLock};
use std::thread;
use std::time::{Duration, Instant, SystemTime};

use super::format::{
    apply_local_header, header_load, is_shared_materialize_tmp, local_header_written,
    shared_materialize_tmp_name, valid_export_name, valid_storage_name, CubestorInfo,
    CUBESTOR_HEADER_SIZE,
};
use crate::core::{Error, Result};
use crate::io_util::{
    fdatasync_fd, fstat_fd, open_path, openat_fd, pread_full, punch_hole_or_zero, pwrite_full,
    read_unpoison, renameat_noreplace, write_unpoison,
};

/// What a shared store can do beyond ranged reads.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct SharedCapabilities {
    /// Device writes may land in the shared store when the local disk is full.
    pub shared_fallback: bool,
    /// Store supports O(1) hard-link clones (`link_volume`) and deferred
    /// copy-on-write materialization (`materialize_volume`) with `EMLINK`
    /// write protection.
    pub fast_clone: bool,
}

/// One shared volume. The directory implementation also exposes its file
/// descriptor so the existing `pread` path stays in place. Plugins do not.
pub trait SharedVolume: Send + Sync {
    fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()>;
    fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()>;
    /// Return the byte length of the backend object, not the virtual volume size.
    fn get_size(&self) -> io::Result<u64>;
    fn sync_data(&self) -> io::Result<()>;
    fn raw_fd(&self) -> Option<RawFd> {
        None
    }
    /// Directory files release shared blocks with a hole punch. Plugin
    /// volumes keep the zero-fill discard path.
    fn can_punch_hole(&self) -> bool {
        false
    }
    /// `(st_dev, st_ino)` when this volume is a local file. Plugins return `None`.
    fn file_id(&self) -> io::Result<Option<(u64, u64)>> {
        Ok(None)
    }
    /// Grow or shrink the volume. Bytes added at the end read as zeros.
    fn set_size(&self, size_bytes: u64) -> io::Result<()> {
        let _ = size_bytes;
        Err(io::Error::from_raw_os_error(libc::ENOTSUP))
    }
    /// Exclusive advisory lock. With `nonblock`, a busy volume returns `Ok(false)`.
    fn lock_exclusive(&self, nonblock: bool) -> io::Result<bool> {
        let _ = nonblock;
        Err(io::Error::from_raw_os_error(libc::ENOTSUP))
    }
    fn unlock(&self) -> io::Result<()> {
        Ok(())
    }
    /// Discard `len` bytes at `offset` and keep the file size.
    /// Make a range read as zero. Releasing physical storage is optional.
    fn zero_range(&self, offset: u64, len: u64) -> io::Result<()> {
        let _ = (offset, len);
        Err(io::Error::from_raw_os_error(libc::ENOTSUP))
    }
}

/// Opens shared volumes by export name.
pub trait SharedStore: Send + Sync {
    fn capabilities(&self) -> SharedCapabilities;
    fn open_volume(&self, name: &str, writable: bool) -> Result<Box<dyn SharedVolume>>;
    fn list_volumes(&self) -> Result<Vec<String>>;
    /// Create a new regular volume of `len` bytes. Fails when the name exists.
    fn create_volume(&self, name: &str, len: u64) -> Result<Box<dyn SharedVolume>> {
        let _ = (name, len);
        Err(Error::enotsup("shared store cannot create volumes"))
    }
    /// Remove one volume. `Ok(false)` means the name was already absent.
    fn remove_volume(&self, name: &str) -> Result<bool> {
        let _ = name;
        Err(Error::enotsup("shared store cannot remove volumes"))
    }
    /// Clone an existing volume to a new name (e.g., via reflink or copy_file_range).
    /// Returns `ENOTSUP` when the store does not support fast server-side cloning.
    fn clone_volume(&self, src: &str, dst: &str) -> Result<()> {
        let _ = (src, dst);
        Err(Error::enotsup("shared store cannot clone volumes"))
    }
    /// Whether this store implements the no-replace operation. The underlying
    /// filesystem may still reject it at runtime.
    fn supports_rename_noreplace(&self) -> bool {
        false
    }
    /// Atomically move src to dst. Never replace an existing destination
    /// (EEXIST), or emulate this with a separate lookup and rename.
    fn rename_volume_noreplace(&self, _src: &str, _dst: &str) -> Result<()> {
        Err(Error::enotsup(
            "shared store cannot atomically rename volumes",
        ))
    }
    /// Create an O(1) metadata-level hard link `dst -> src` for deferred shared
    /// cloning. Returns `ENOTSUP` or `EXDEV` when hard links are unsupported.
    fn link_volume(&self, src: &str, dst: &str) -> Result<()> {
        let _ = (src, dst);
        Err(Error::enotsup("shared store cannot hard-link volumes"))
    }
    /// Ensure `name` is backed by a private (unshared) backend object before
    /// any write. Must be idempotent: when `name` is already private (e.g.,
    /// `st_nlink == 1`), return `Ok(())` without copying.
    fn materialize_volume(&self, name: &str) -> Result<()> {
        let _ = name;
        Err(Error::enotsup("shared store cannot materialize volumes"))
    }
    /// Persist a create, rename or remove. Stores without a namespace succeed.
    fn sync_namespace(&self) -> Result<()> {
        Ok(())
    }
}

/// Read a shared volume. NBD and NVMe both enter through here.
pub fn volume_read(volume: &dyn SharedVolume, offset: u64, buf: &mut [u8]) -> io::Result<()> {
    let _shared = crate::perf::enter_stage(crate::perf::Stage::Shared);
    volume.read_at(offset, buf)
}

/// Write a shared volume. NBD and NVMe both enter through here.
pub fn volume_write(volume: &dyn SharedVolume, offset: u64, buf: &[u8]) -> io::Result<()> {
    let _shared = crate::perf::enter_stage(crate::perf::Stage::Shared);
    volume.write_at(offset, buf)
}

/// Flush a shared volume.
pub fn volume_sync(volume: &dyn SharedVolume) -> io::Result<()> {
    let _shared = crate::perf::enter_stage(crate::perf::Stage::Shared);
    volume.sync_data()
}

/// Same header decode as [`crate::io_util::read_header`], using ranged reads.
pub fn read_volume_header(volume: &dyn SharedVolume) -> Result<CubestorInfo> {
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    volume_read(volume, 0, &mut raw).map_err(|e| Error::from_io("read header", e))?;
    let mut info = header_load(&raw)?;
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    volume_read(volume, info.local_header_begin, &mut local)
        .map_err(|e| Error::from_io("read local header", e))?;
    if local_header_written(&local) {
        apply_local_header(&mut info, &local)?;
    }
    Ok(info)
}

/// How many data blocks fit in a file of `len` bytes.
pub fn blocks_in_file(len: u64, data_begin: u64, block_size: u32) -> Result<u32> {
    if block_size == 0 {
        return Err(Error::einval("block size is zero"));
    }
    if len < data_begin {
        return Ok(0);
    }
    let blocks = (len - data_begin) / u64::from(block_size);
    u32::try_from(blocks).map_err(|_| Error::eio("shared file is too large"))
}

/// How long a stale descriptor may wait for the FUSE mount to accept a new
/// open. NBD's default kernel timeout and the NVMe default I/O timeout are
/// also 30s, so an outage that lasts this long can still be aborted by the
/// guest. Raise `attach --timeout` above this budget when that matters.
const REOPEN_BUDGET: Duration = Duration::from_secs(30);
const REOPEN_BACKOFF: Duration = Duration::from_millis(20);
const REOPEN_BACKOFF_MAX: Duration = Duration::from_millis(200);

struct FdSlot {
    fd: Arc<OwnedFd>,
    epoch: u64,
}

/// An open shared file that can be replaced when a FUSE daemon restarts.
///
/// JuiceFS keeps the mount and starts a new process on the same `/dev/fuse`
/// connection. Descriptors opened by the old process then fail `pread` with
/// `EBADF` or `ENOTCONN`, while the path and `(st_dev, st_ino)` stay valid.
/// The next I/O opens that path and retries. The fast path only clones an
/// `Arc` under a read lock; it does not `dup` or hold the lock across `pread`.
struct StableFd {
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

impl StableFd {
    fn open(path: PathBuf, flags: i32, mode: u32, expect_dir: bool) -> io::Result<Self> {
        let fd = open_path(&path, flags, mode)?;
        Self::adopt(fd, path, flags, expect_dir)
    }

    fn adopt(fd: OwnedFd, path: PathBuf, flags: i32, expect_dir: bool) -> io::Result<Self> {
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

    fn path(&self) -> &Path {
        &self.path
    }

    fn current(&self) -> (Arc<OwnedFd>, u64) {
        let slot = read_unpoison(&self.slot);
        (Arc::clone(&slot.fd), slot.epoch)
    }

    fn with_fd<T>(&self, mut op: impl FnMut(RawFd) -> io::Result<T>) -> io::Result<T> {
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
    /// thread that already replaced the descriptor is not opened a second time.
    fn reopen(&self, seen: u64) -> io::Result<()> {
        let opened = open_path(&self.path, self.reopen_flags, 0)?;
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
            let _ = unsafe { libc::flock(old, libc::LOCK_UN) };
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

    fn lock_exclusive(&self, nonblock: bool) -> io::Result<bool> {
        let flags = if nonblock {
            libc::LOCK_EX | libc::LOCK_NB
        } else {
            libc::LOCK_EX
        };
        let acquired = self.with_fd(|fd| {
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

    fn unlock(&self) -> io::Result<()> {
        self.exclusive.store(false, Ordering::Release);
        self.with_fd(|fd| {
            if unsafe { libc::flock(fd, libc::LOCK_UN) } != 0 {
                return Err(io::Error::last_os_error());
            }
            Ok(())
        })
    }

    #[cfg(test)]
    fn poison(&self) -> io::Result<()> {
        // `O_PATH` is a live descriptor whose `pread` returns `EBADF`.
        let fd = open_path(&self.path, libc::O_PATH | libc::O_CLOEXEC, 0)?;
        let mut slot = write_unpoison(&self.slot);
        slot.fd = Arc::new(fd);
        slot.epoch = slot.epoch.wrapping_add(1);
        Ok(())
    }
}

static MATERIALIZE_PUBLISH_LOCK: Mutex<()> = Mutex::new(());
static MATERIALIZE_TMP_SEQ: AtomicU64 = AtomicU64::new(1);
const FICLONE: libc::c_ulong = 0x4004_9409;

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
            // SAFETY: valid open fds and valid mutable offset pointers.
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
                // SAFETY: valid open fds and valid mutable offset pointers.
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
                pread_full(src_fd, &mut buf[..n], in_off as u64)?;
                if buf[..n].iter().any(|&b| b != 0) {
                    pwrite_full(dst_fd, &buf[..n], out_off as u64)?;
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

/// Remove crashed staging files (`.cubestor.materialize.*`) in `dir` whose
/// modification time is older than `max_age`. Active recent staging files are
/// left untouched.
pub fn cleanup_stale_materialize_temps(dir: &Path, max_age: Duration) -> usize {
    let entries = match std::fs::read_dir(dir) {
        Ok(entries) => entries,
        Err(_) => return 0,
    };
    let now = SystemTime::now();
    let mut removed = 0usize;
    for entry in entries.flatten() {
        let name = entry.file_name();
        let Some(name_str) = name.to_str() else {
            continue;
        };
        if !is_shared_materialize_tmp(name_str) {
            continue;
        }
        let meta = match std::fs::symlink_metadata(entry.path()) {
            Ok(meta) => meta,
            Err(_) => continue,
        };
        if !meta.file_type().is_file() {
            continue;
        }
        let stale = match meta.modified() {
            Ok(mtime) => now
                .duration_since(mtime)
                .map(|age| age >= max_age)
                .unwrap_or(false),
            Err(_) => false,
        };
        if stale && std::fs::remove_file(entry.path()).is_ok() {
            removed += 1;
        }
    }
    removed
}

static LAST_STALE_TMP_SWEEP_SEC: AtomicU64 = AtomicU64::new(0);

/// Rate-limited periodic sweep for long-running processes even when `reclaim = 0`.
fn maybe_cleanup_stale_materialize_temps(dir: &Path, max_age: Duration, min_interval: Duration) {
    let now = SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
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

/// In-process shared directory. This is the production path for a POSIX
/// directory, including one backed by JuiceFS.
pub struct DirectoryShared {
    dir: StableFd,
}

/// One file in a [`DirectoryShared`] directory.
pub struct DirectoryVolume {
    io: StableFd,
}

impl DirectoryShared {
    pub fn open(dir: &Path) -> Result<Self> {
        let dir = StableFd::open(
            dir.to_path_buf(),
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
            true,
        )
        .map_err(|e| Error::from_io(&format!("open {}", dir.display()), e))?;
        Ok(Self { dir })
    }

    fn create_unique_materialize_tmp(
        &self,
        volume: &str,
        mode: u32,
    ) -> io::Result<(String, OwnedFd)> {
        let mode = if mode == 0 { 0o644 } else { mode & 0o777 };
        let pid = std::process::id();
        for _ in 0..64 {
            let seq = MATERIALIZE_TMP_SEQ.fetch_add(1, Ordering::Relaxed);
            let tmp_name = shared_materialize_tmp_name(volume, pid, seq);
            match self.dir.with_fd(|dirfd| {
                openat_fd(
                    dirfd,
                    &tmp_name,
                    libc::O_RDWR
                        | libc::O_CREAT
                        | libc::O_EXCL
                        | libc::O_CLOEXEC
                        | libc::O_NOFOLLOW,
                    mode,
                )
            }) {
                Ok(fd) => {
                    // Preserve source permissions independent of process umask.
                    // SAFETY: `fd` is a valid open file descriptor.
                    let _ = unsafe { libc::fchmod(fd.as_raw_fd(), mode as libc::mode_t) };
                    return Ok((tmp_name, fd));
                }
                Err(err) if err.raw_os_error() == Some(libc::EEXIST) => continue,
                Err(err) => return Err(err),
            }
        }
        Err(io::Error::from_raw_os_error(libc::EEXIST))
    }

    fn unlink_raw(&self, c_name: &CString) -> io::Result<()> {
        self.dir.with_fd(|dirfd| {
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

    /// Open `name` inside this directory. `flags` are passed to `openat`.
    pub fn open_file(&self, name: &str, flags: i32, mode: u32) -> io::Result<DirectoryVolume> {
        if !valid_storage_name(name) {
            return Err(io::Error::from_raw_os_error(libc::EINVAL));
        }
        let path = self.dir.path().join(name);
        let fd = self
            .dir
            .with_fd(|dirfd| openat_fd(dirfd, name, flags, mode))?;
        Ok(DirectoryVolume {
            io: StableFd::adopt(fd, path, flags, false)?,
        })
    }
}

impl SharedStore for DirectoryShared {
    fn supports_rename_noreplace(&self) -> bool {
        true
    }

    fn rename_volume_noreplace(&self, src: &str, dst: &str) -> Result<()> {
        if !valid_storage_name(src) || !valid_storage_name(dst) {
            return Err(Error::einval("invalid shared volume name"));
        }
        // Pin the directory for both names. A failed RPC to a mounted
        // filesystem may have committed; do not replay a namespace change.
        let (fd, _) = self.dir.current();
        renameat_noreplace(fd.as_raw_fd(), Path::new(src), Path::new(dst))
            .map_err(|e| Error::from_io(&format!("rename shared {src} to {dst}"), e))
    }

    fn capabilities(&self) -> SharedCapabilities {
        SharedCapabilities {
            shared_fallback: true,
            fast_clone: true,
        }
    }

    fn open_volume(&self, name: &str, writable: bool) -> Result<Box<dyn SharedVolume>> {
        let flags = (if writable {
            libc::O_RDWR
        } else {
            libc::O_RDONLY
        }) | libc::O_CLOEXEC
            | libc::O_NOCTTY
            | libc::O_NOFOLLOW;
        let volume = self
            .open_file(name, flags, 0)
            .map_err(|e| Error::from_io(&format!("open shared {name}"), e))?;
        let stat = fstat_fd(volume.as_raw_fd())
            .map_err(|e| Error::from_io(&format!("fstat shared {name}"), e))?;
        if (stat.st_mode & libc::S_IFMT) != libc::S_IFREG {
            return Err(Error::einval(format!(
                "shared {name} is not a regular file"
            )));
        }
        Ok(Box::new(volume))
    }

    fn list_volumes(&self) -> Result<Vec<String>> {
        let mut names = Vec::new();
        // Opening "." via `openat` creates an independent directory fd with its
        // own cursor so repeated or concurrent listings do not interfere.
        let owned = self
            .dir
            .with_fd(|dirfd| {
                openat_fd(
                    dirfd,
                    ".",
                    libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
                    0,
                )
            })
            .map_err(|e| Error::from_io("list shared volumes", e))?;
        // `fdopendir` takes ownership of the descriptor.
        let fd = owned.into_raw_fd();
        // SAFETY: `fd` is a valid open directory descriptor transferred to `fdopendir`.
        let dir = unsafe { libc::fdopendir(fd) };
        if dir.is_null() {
            // SAFETY: `fdopendir` failed so ownership of `fd` remains with us.
            unsafe { libc::close(fd) };
            return Err(Error::from_io(
                "list shared volumes",
                io::Error::last_os_error(),
            ));
        }
        loop {
            // SAFETY: Resetting thread-local errno before `readdir` distinguishes EOF from error.
            unsafe { *libc::__errno_location() = 0 };
            // SAFETY: `dir` is exclusively owned by this call until `closedir`.
            let ent = unsafe { libc::readdir(dir) };
            if ent.is_null() {
                // SAFETY: Reading thread-local errno and closing `dir` once.
                let err = unsafe { *libc::__errno_location() };
                unsafe { libc::closedir(dir) };
                if err != 0 {
                    return Err(Error::new(err, "readdir shared directory failed"));
                }
                break;
            }
            // SAFETY: `ent` is non-null and `d_name` is NUL-terminated per POSIX.
            let c_name = unsafe { std::ffi::CStr::from_ptr((*ent).d_name.as_ptr()) };
            let Ok(name) = c_name.to_str() else {
                continue;
            };
            if !valid_export_name(name) || is_shared_materialize_tmp(name) {
                continue;
            }
            names.push(name.to_string());
        }
        names.sort();
        names.dedup();
        Ok(names)
    }

    fn create_volume(&self, name: &str, len: u64) -> Result<Box<dyn SharedVolume>> {
        let volume = self
            .open_file(
                name,
                libc::O_RDWR | libc::O_CREAT | libc::O_EXCL | libc::O_CLOEXEC,
                0o644,
            )
            .map_err(|error| Error::from_io(&format!("create shared {name}"), error))?;
        if let Err(error) = volume.set_size(len) {
            drop(volume);
            let _ = self.remove_volume(name);
            return Err(Error::from_io(&format!("truncate shared {name}"), error));
        }
        Ok(Box::new(volume))
    }

    fn remove_volume(&self, name: &str) -> Result<bool> {
        if !valid_storage_name(name) {
            return Err(Error::einval("invalid shared volume name"));
        }
        let c_name = CString::new(name).map_err(|_| Error::einval("volume name contains NUL"))?;
        // Serialize against in-process `materialize_volume` publish critical
        // sections (`fstatat` + `renameat`) so an unlink can never interleave
        // and get resurrected by a concurrent materializer.
        let _guard = MATERIALIZE_PUBLISH_LOCK
            .lock()
            .unwrap_or_else(|err| err.into_inner());
        // SAFETY: `libc::stat` is a plain C struct initialized by `fstatat` below.
        let mut stat = unsafe { std::mem::zeroed::<libc::stat>() };
        let stat_result = self.dir.with_fd(|dirfd| {
            // SAFETY: `dirfd` is a live directory fd and `c_name` is NUL-terminated.
            let rc = unsafe {
                libc::fstatat(dirfd, c_name.as_ptr(), &mut stat, libc::AT_SYMLINK_NOFOLLOW)
            };
            if rc != 0 {
                Err(io::Error::last_os_error())
            } else {
                Ok(())
            }
        });
        if let Err(error) = stat_result {
            if error.raw_os_error() == Some(libc::ENOENT) {
                return Ok(false);
            }
            return Err(Error::from_io(&format!("stat shared {name}"), error));
        }
        if (stat.st_mode & libc::S_IFMT) != libc::S_IFREG {
            return Err(Error::einval(format!(
                "shared {name} is not a regular file"
            )));
        }
        let unlink_result = self.dir.with_fd(|dirfd| {
            // SAFETY: `dirfd` is a live directory fd and `c_name` is NUL-terminated.
            if unsafe { libc::unlinkat(dirfd, c_name.as_ptr(), 0) } != 0 {
                Err(io::Error::last_os_error())
            } else {
                Ok(())
            }
        });
        if let Err(error) = unlink_result {
            if error.raw_os_error() == Some(libc::ENOENT) {
                return Ok(false);
            }
            return Err(Error::from_io(&format!("unlink shared {name}"), error));
        }
        Ok(true)
    }

    fn clone_volume(&self, src: &str, dst: &str) -> Result<()> {
        if !valid_export_name(src) || is_shared_materialize_tmp(src) {
            return Err(Error::einval(format!("invalid shared volume name '{src}'")));
        }
        if !valid_export_name(dst) || is_shared_materialize_tmp(dst) {
            return Err(Error::einval(format!("invalid shared volume name '{dst}'")));
        }
        if src == dst {
            return Err(Error::einval("clone source and destination must differ"));
        }
        let (src_fd, src_len) = self
            .dir
            .with_fd(|dirfd| {
                let sfd = openat_fd(
                    dirfd,
                    src,
                    libc::O_RDONLY | libc::O_CLOEXEC | libc::O_NOCTTY | libc::O_NOFOLLOW,
                    0,
                )?;
                let st = fstat_fd(sfd.as_raw_fd())?;
                check_fd_type(&st, false)?;
                Ok((sfd, st.st_size.max(0) as u64))
            })
            .map_err(|e| Error::from_io(&format!("open shared {src}"), e))?;
        let dst_fd = self
            .dir
            .with_fd(|dirfd| {
                openat_fd(
                    dirfd,
                    dst,
                    libc::O_RDWR
                        | libc::O_CREAT
                        | libc::O_EXCL
                        | libc::O_CLOEXEC
                        | libc::O_NOFOLLOW,
                    0o644,
                )
            })
            .map_err(|e| Error::from_io(&format!("create shared {dst}"), e))?;
        let res = (|| -> io::Result<()> {
            if src_len > 0 && !fast_clone_fd(src_fd.as_raw_fd(), dst_fd.as_raw_fd(), src_len)? {
                return Err(io::Error::from_raw_os_error(libc::ENOTSUP));
            }
            fdatasync_fd(dst_fd.as_raw_fd())
        })();
        drop(dst_fd);
        drop(src_fd);
        if let Err(err) = res {
            let _ = self.remove_volume(dst);
            return Err(Error::from_io(&format!("clone shared {src} -> {dst}"), err));
        }
        if let Err(err) = self.sync_namespace() {
            let _ = self.remove_volume(dst);
            return Err(err);
        }
        Ok(())
    }

    fn link_volume(&self, src: &str, dst: &str) -> Result<()> {
        if !valid_export_name(src) || is_shared_materialize_tmp(src) {
            return Err(Error::einval(format!("invalid shared volume name '{src}'")));
        }
        if !valid_export_name(dst) || is_shared_materialize_tmp(dst) {
            return Err(Error::einval(format!("invalid shared volume name '{dst}'")));
        }
        if src == dst {
            return Err(Error::einval("link source and destination must differ"));
        }
        let c_src = CString::new(src).map_err(|_| Error::einval("source name contains NUL"))?;
        let c_dst =
            CString::new(dst).map_err(|_| Error::einval("destination name contains NUL"))?;
        self.dir
            .with_fd(|dirfd| {
                // Reject symlinks (`ELOOP`) and non-regular files (`EINVAL`) before linking.
                let mut st = unsafe { std::mem::zeroed::<libc::stat>() };
                // SAFETY: `dirfd` is live and `c_src` is NUL-terminated.
                if unsafe {
                    libc::fstatat(dirfd, c_src.as_ptr(), &mut st, libc::AT_SYMLINK_NOFOLLOW)
                } != 0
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
            })
            .map_err(|e| Error::from_io(&format!("link shared {src} -> {dst}"), e))?;
        self.sync_namespace()
    }

    fn materialize_volume(&self, name: &str) -> Result<()> {
        if !valid_export_name(name) || is_shared_materialize_tmp(name) {
            return Err(Error::einval(format!(
                "invalid shared volume name '{name}'"
            )));
        }
        let c_name = CString::new(name).map_err(|_| Error::einval("volume name contains NUL"))?;
        let (src_fd, st0) = self
            .dir
            .with_fd(|dirfd| {
                let sfd = openat_fd(
                    dirfd,
                    name,
                    libc::O_RDONLY | libc::O_CLOEXEC | libc::O_NOCTTY | libc::O_NOFOLLOW,
                    0,
                )?;
                let st = fstat_fd(sfd.as_raw_fd())?;
                check_fd_type(&st, false)?;
                Ok((sfd, st))
            })
            .map_err(|e| Error::from_io(&format!("open shared materialize {name}"), e))?;
        // Fast idempotent path: already private (e.g. crash retry after renameat
        // or parent already unlinked).
        if st0.st_nlink <= 1 {
            return Ok(());
        }
        let src_len = st0.st_size.max(0) as u64;
        let src_mode = st0.st_mode & 0o777;
        let (tmp_name, tmp_fd) = self
            .create_unique_materialize_tmp(name, src_mode)
            .map_err(|e| Error::from_io(&format!("create shared materialize tmp {name}"), e))?;
        let c_tmp =
            CString::new(tmp_name.as_str()).map_err(|_| Error::einval("tmp name contains NUL"))?;

        let copy_res = (|| -> io::Result<()> {
            if src_len > 0 {
                copy_file_contents(src_fd.as_raw_fd(), tmp_fd.as_raw_fd(), src_len)?;
            }
            fdatasync_fd(tmp_fd.as_raw_fd())
        })();
        drop(tmp_fd);
        if let Err(err) = copy_res {
            let _ = self.unlink_raw(&c_tmp);
            return Err(Error::from_io(&format!("materialize shared {name}"), err));
        }

        // Atomic publish critical section: serialize in-process materializers
        // and deletes without taking a remote `flock` on the shared baseline
        // inode (which is shared across all hard-linked siblings). Cross-process
        // / cross-host ownership is enforced by Cubestor's single-writer model
        // and local volume locks.
        let publish_res = {
            let _guard = MATERIALIZE_PUBLISH_LOCK
                .lock()
                .unwrap_or_else(|err| err.into_inner());
            let res = self.dir.with_fd(|dirfd| {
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
                if st_now.st_dev == st0.st_dev && st_now.st_ino == st0.st_ino && st_now.st_nlink > 1
                {
                    // SAFETY: `dirfd`, `c_tmp`, and `c_name` are valid.
                    if unsafe { libc::renameat(dirfd, c_tmp.as_ptr(), dirfd, c_name.as_ptr()) } != 0
                    {
                        let err = io::Error::last_os_error();
                        let _ = unsafe { libc::unlinkat(dirfd, c_tmp.as_ptr(), 0) };
                        return Err(err);
                    }
                    Ok(true)
                } else {
                    // Already materialized concurrently or parent unlinked;
                    // discard our staging copy without touching `name`.
                    let _ = unsafe { libc::unlinkat(dirfd, c_tmp.as_ptr(), 0) };
                    Ok(false)
                }
            });
            drop(_guard);
            drop(src_fd);
            res
        }
        .map_err(|e| Error::from_io(&format!("publish materialized shared {name}"), e))?;

        if publish_res {
            self.sync_namespace()?;
        }
        maybe_cleanup_stale_materialize_temps(
            self.dir.path(),
            Duration::from_secs(3600),
            Duration::from_secs(3600),
        );
        Ok(())
    }

    fn sync_namespace(&self) -> Result<()> {
        self.dir
            .with_fd(|dirfd| loop {
                // SAFETY: `dirfd` is a live open directory descriptor.
                if unsafe { libc::fsync(dirfd) } == 0 {
                    return Ok(());
                }
                let error = io::Error::last_os_error();
                if error.kind() == io::ErrorKind::Interrupted {
                    continue;
                }
                return Err(error);
            })
            .map_err(|e| Error::from_io("fsync shared directory", e))
    }
}

impl DirectoryVolume {
    pub fn as_raw_fd(&self) -> RawFd {
        self.io.current().0.as_raw_fd()
    }

    pub fn into_fd(self) -> OwnedFd {
        let path = self.io.path.clone();
        let flags = self.io.reopen_flags;
        let slot = self
            .io
            .slot
            .into_inner()
            .unwrap_or_else(|err| err.into_inner());
        match Arc::try_unwrap(slot.fd) {
            Ok(owned) => owned,
            Err(shared) => {
                let dup = unsafe { libc::dup(shared.as_raw_fd()) };
                if dup < 0 {
                    open_path(&path, flags, 0).unwrap_or_else(|_| {
                        panic!("dup shared volume fd");
                    })
                } else {
                    // SAFETY: `dup >= 0` is a new descriptor exclusively owned here.
                    unsafe { OwnedFd::from_raw_fd(dup) }
                }
            }
        }
    }
}

impl SharedVolume for DirectoryVolume {
    fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
        self.io.with_fd(|fd| pread_full(fd, buf, offset))
    }

    fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
        self.io.with_fd(|fd| pwrite_full(fd, buf, offset))
    }

    fn get_size(&self) -> io::Result<u64> {
        self.io.with_fd(|fd| Ok(fstat_fd(fd)?.st_size as u64))
    }

    fn sync_data(&self) -> io::Result<()> {
        self.io.with_fd(fdatasync_fd)
    }

    fn can_punch_hole(&self) -> bool {
        true
    }

    fn file_id(&self) -> io::Result<Option<(u64, u64)>> {
        self.io.with_fd(|fd| {
            let stat = fstat_fd(fd)?;
            Ok(Some((stat.st_dev as u64, stat.st_ino as u64)))
        })
    }

    fn set_size(&self, size_bytes: u64) -> io::Result<()> {
        self.io.with_fd(|fd| {
            // SAFETY: `fd` is a live open regular file descriptor for this call.
            if unsafe { libc::ftruncate(fd, size_bytes as libc::off_t) } != 0 {
                return Err(io::Error::last_os_error());
            }
            Ok(())
        })
    }

    fn lock_exclusive(&self, nonblock: bool) -> io::Result<bool> {
        self.io.lock_exclusive(nonblock)
    }

    fn unlock(&self) -> io::Result<()> {
        self.io.unlock()
    }

    fn zero_range(&self, offset: u64, len: u64) -> io::Result<()> {
        self.io.with_fd(|fd| punch_hole_or_zero(fd, offset, len))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn plugin_local_header_error_preserves_errno() {
        struct FailingVolume(CubestorInfo);
        impl SharedVolume for FailingVolume {
            fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
                if offset == 0 {
                    self.0.store(buf.try_into().unwrap());
                    return Ok(());
                }
                assert_eq!(offset, self.0.local_header_begin);
                Err(io::Error::from_raw_os_error(libc::EACCES))
            }
            fn write_at(&self, _: u64, _: &[u8]) -> io::Result<()> {
                unreachable!()
            }
            fn get_size(&self) -> io::Result<u64> {
                Ok(self.0.data_begin)
            }
            fn sync_data(&self) -> io::Result<()> {
                unreachable!()
            }
        }

        let volume = FailingVolume(CubestorInfo::new_empty(4096, "vol", "").unwrap());
        let err = read_volume_header(&volume).unwrap_err();
        assert_eq!(err.errno, libc::EACCES);
        assert!(err.message.contains("read local header"));
    }

    #[test]
    fn directory_shared_list_volumes_is_repeatable() {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!(
            "cubestor-shared-list-{}-{stamp}",
            std::process::id()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(dir.join("vol-a"), b"a").unwrap();
        std::fs::write(dir.join("vol-b"), b"b").unwrap();

        let store = DirectoryShared::open(&dir).unwrap();
        let expected = vec!["vol-a".to_string(), "vol-b".to_string()];
        assert_eq!(store.list_volumes().unwrap(), expected);
        assert_eq!(store.list_volumes().unwrap(), expected);

        let _ = std::fs::remove_dir_all(&dir);
    }

    fn temp_dir(label: &str) -> PathBuf {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir =
            std::env::temp_dir().join(format!("cubestor-{label}-{}-{stamp}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn stale_shared_read_reopens_and_keeps_bytes() {
        let dir = temp_dir("reopen");
        let path = dir.join("vol");
        std::fs::write(&path, b"hello-shared").unwrap();
        let store = DirectoryShared::open(&dir).unwrap();
        let volume = store
            .open_file("vol", libc::O_RDWR | libc::O_CLOEXEC, 0)
            .unwrap();
        volume.io.poison().unwrap();
        let mut buf = [0u8; 12];
        volume_read(&volume, 0, &mut buf).unwrap();
        assert_eq!(&buf, b"hello-shared");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn stale_read_refuses_a_replaced_inode() {
        let dir = temp_dir("identity");
        let path = dir.join("vol");
        std::fs::write(&path, b"original-bytes").unwrap();
        let store = DirectoryShared::open(&dir).unwrap();
        let volume = store
            .open_file("vol", libc::O_RDWR | libc::O_CLOEXEC, 0)
            .unwrap();
        std::fs::remove_file(&path).unwrap();
        std::fs::write(&path, b"replaced-bytes").unwrap();
        volume.io.poison().unwrap();
        let mut buf = [0u8; 15];
        let err = volume.read_at(0, &mut buf).unwrap_err();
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
        std::fs::write(dir.join("empty"), b"").unwrap();
        let store = DirectoryShared::open(&dir).unwrap();
        let volume = store
            .open_file("empty", libc::O_RDWR | libc::O_CLOEXEC, 0)
            .unwrap();
        let started = Instant::now();
        let err = volume.read_at(0, &mut [0u8; 4]).unwrap_err();
        assert!(
            started.elapsed() < Duration::from_millis(500),
            "elapsed {:?}",
            started.elapsed()
        );
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn stale_directory_fd_reopens_for_sync_and_open() {
        let dir = temp_dir("dirstale");
        std::fs::write(dir.join("vol"), b"dir-ok").unwrap();
        let store = DirectoryShared::open(&dir).unwrap();
        store.dir.poison().unwrap();
        store.sync_namespace().unwrap();
        let volume = store
            .open_file("vol", libc::O_RDONLY | libc::O_CLOEXEC, 0)
            .unwrap();
        let mut buf = [0u8; 6];
        volume.read_at(0, &mut buf).unwrap();
        assert_eq!(&buf, b"dir-ok");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn reopen_keeps_an_exclusive_lock() {
        let dir = temp_dir("lock");
        let path = dir.join("vol");
        std::fs::write(&path, b"01234567").unwrap();
        let store = DirectoryShared::open(&dir).unwrap();
        let volume = store
            .open_file("vol", libc::O_RDWR | libc::O_CLOEXEC, 0)
            .unwrap();
        assert!(volume.lock_exclusive(true).unwrap());
        volume.io.poison().unwrap();
        volume.write_at(0, b"ABCDEFGH").unwrap();
        let other = open_path(&path, libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap();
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
        std::fs::write(dir.join("vol"), b"ABCDEFGH").unwrap();
        let store = DirectoryShared::open(&dir).unwrap();
        let volume = Arc::new(
            store
                .open_file("vol", libc::O_RDWR | libc::O_CLOEXEC, 0)
                .unwrap(),
        );
        let mut threads = Vec::new();
        for _ in 0..4 {
            let volume = Arc::clone(&volume);
            threads.push(thread::spawn(move || {
                let mut buf = [0u8; 8];
                for _ in 0..80 {
                    volume_read(volume.as_ref(), 0, &mut buf).unwrap();
                    assert_eq!(&buf, b"ABCDEFGH");
                }
            }));
        }
        volume.io.poison().unwrap();
        for thread in threads {
            thread.join().unwrap();
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn cleanup_stale_materialize_temps_sweeps_only_old_temp_files() {
        use std::os::unix::ffi::OsStrExt;
        use std::time::UNIX_EPOCH;

        let dir = temp_dir("stale-materialize");
        let old_tmp = dir.join(".cubestor.materialize.old.1.1");
        let fresh_tmp = dir.join(".cubestor.materialize.fresh.1.2");
        let normal = dir.join("vol");
        std::fs::write(&old_tmp, b"old").unwrap();
        std::fs::write(&fresh_tmp, b"fresh").unwrap();
        std::fs::write(&normal, b"vol").unwrap();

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

        let removed = cleanup_stale_materialize_temps(&dir, std::time::Duration::from_secs(3600));
        assert_eq!(removed, 1);
        assert!(!old_tmp.exists());
        assert!(fresh_tmp.exists());
        assert!(normal.exists());
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn reopen_refuses_writable_fd_if_hard_linked_after_open() {
        let dir = temp_dir("reopen-emlink");
        std::fs::write(dir.join("vol"), b"01234567").unwrap();
        let store = DirectoryShared::open(&dir).unwrap();
        let volume = store
            .open_file("vol", libc::O_RDWR | libc::O_CLOEXEC, 0)
            .unwrap();
        store.link_volume("vol", "linked").unwrap();
        volume.io.poison().unwrap();
        let err = volume.write_at(0, b"ABCDEFGH").unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EMLINK));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn remove_volume_with_or_without_flock_never_deadlocks_or_resurrects_during_materialize() {
        use std::sync::Barrier;

        let dir = temp_dir("remove-vs-materialize");
        std::fs::write(dir.join("parent"), vec![0xABu8; 64 * 1024]).unwrap();
        let store = Arc::new(DirectoryShared::open(&dir).unwrap());

        for round in 0..16u32 {
            let name = format!("vol_{round}");
            store.link_volume("parent", &name).unwrap();
            let hold_flock = round % 2 == 0;
            let barrier = Arc::new(Barrier::new(2));
            let (mres, dres) = thread::scope(|s| {
                let st1 = Arc::clone(&store);
                let b1 = Arc::clone(&barrier);
                let n1 = name.clone();
                let h1 = s.spawn(move || {
                    b1.wait();
                    st1.materialize_volume(&n1)
                });
                let st2 = Arc::clone(&store);
                let b2 = Arc::clone(&barrier);
                let n2 = name.clone();
                let h2 = s.spawn(move || {
                    b2.wait();
                    let _guard = if hold_flock {
                        let vol = st2.open_volume(&n2, false).unwrap();
                        assert!(vol.lock_exclusive(false).unwrap());
                        Some(vol)
                    } else {
                        None
                    };
                    st2.remove_volume(&n2)
                });
                (h1.join().unwrap(), h2.join().unwrap())
            });
            assert!(dres.unwrap(), "round {round}: remove_volume returned false");
            match mres {
                Ok(()) => {}
                Err(err) => assert_eq!(err.errno, libc::ENOENT, "round {round}: {err}"),
            }
            assert!(
                !dir.join(&name).exists(),
                "round {round} (hold_flock={hold_flock}): deleted volume resurrected"
            );
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn materialize_volume_preserves_sparse_holes_and_rejects_reserved_prefix() {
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
            f.write_all_at(&[0x5Au8; 4096], 0).unwrap();
            f.write_all_at(&[0xA5u8; 4096], 32 * 1024 * 1024).unwrap();
            f.sync_data().unwrap();
        }
        let src_blocks = std::fs::metadata(&parent_path).unwrap().blocks();
        let store = DirectoryShared::open(&dir).unwrap();

        // Reserved staging prefix must be rejected at creation/open time.
        let err = store
            .create_volume(".cubestor.materialize.evil", 4096)
            .err()
            .expect("reserved materialize prefix must fail create_volume");
        assert_eq!(err.errno, libc::EINVAL);

        store.link_volume("parent", "child").unwrap();
        store.materialize_volume("child").unwrap();

        let child_meta = std::fs::metadata(dir.join("child")).unwrap();
        assert_eq!(child_meta.nlink(), 1);
        assert_eq!(child_meta.len(), len);
        // Must stay sparse rather than densifying the full 64 MiB virtual size.
        assert!(
            child_meta.blocks() <= src_blocks.saturating_add(64),
            "materialized sparse volume densified: src_blocks={src_blocks}, child_blocks={}",
            child_meta.blocks()
        );

        let cf = std::fs::File::open(dir.join("child")).unwrap();
        let mut buf = [0u8; 4096];
        cf.read_exact_at(&mut buf, 0).unwrap();
        assert_eq!(buf, [0x5Au8; 4096]);
        cf.read_exact_at(&mut buf, 16 * 1024 * 1024).unwrap();
        assert_eq!(buf, [0u8; 4096]);
        cf.read_exact_at(&mut buf, 32 * 1024 * 1024).unwrap();
        assert_eq!(buf, [0xA5u8; 4096]);
        cf.read_exact_at(&mut buf, len - 4096).unwrap();
        assert_eq!(buf, [0u8; 4096]);

        let _ = std::fs::remove_dir_all(&dir);
    }
}
