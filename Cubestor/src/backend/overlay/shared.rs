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
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, RwLock};
use std::thread;
use std::time::{Duration, Instant};

use super::format::{
    apply_local_header, header_load, local_header_written, valid_export_name, valid_storage_name,
    CubestorInfo, CUBESTOR_HEADER_SIZE,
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

impl StableFd {
    fn open(path: PathBuf, flags: i32, mode: u32, expect_dir: bool) -> io::Result<Self> {
        let fd = open_path(&path, flags, mode)?;
        Self::adopt(fd, path, flags, expect_dir)
    }

    fn adopt(fd: OwnedFd, path: PathBuf, flags: i32, expect_dir: bool) -> io::Result<Self> {
        let st = fstat_fd(fd.as_raw_fd())?;
        check_fd_type(&st, expect_dir)?;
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
            if !valid_export_name(name) {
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
}
