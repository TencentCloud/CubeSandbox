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

use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, RwLock};
use std::thread;
use std::time::{Duration, Instant};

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
}
