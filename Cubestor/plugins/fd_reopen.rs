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

//! Mount-aware fast reopen for plugin shared directories and volume descriptors.
//!
//! Unlike the host-side `DirectoryShared` retry loop, plugins never sleep for
//! long recovery budgets internally. Instead they verify mount identity against
//! the startup [`MountFingerprint`], attempt at most one immediate reopen on a
//! stale descriptor within the same mount instance, return `ENOTCONN` whenever
//! the mount is unavailable or unmounted (never leaking an empty underlying
//! directory as `ENOENT`), and return `ESTALE` to existing open volume handles
//! after a FUSE remount so the host reopens, verifies the Cubestor volume
//! header, and invalidates cached shared metadata.

use std::ffi::{CStr, CString};
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, RwLock};

#[path = "mount_util.rs"]
mod mount_util;

use mount_util::{
    check_fd_type, fstat_fd, identity_changed_error, is_stale_io, is_transient_mount_err,
    MountFingerprint, MountHealth,
};
pub use mount_util::{io_error_to_errno, open_at};

fn lock_unpoison<T>(m: &Mutex<T>) -> std::sync::MutexGuard<'_, T> {
    m.lock().unwrap_or_else(|err| err.into_inner())
}

fn read_unpoison<T>(rw: &RwLock<T>) -> std::sync::RwLockReadGuard<'_, T> {
    rw.read().unwrap_or_else(|err| err.into_inner())
}

fn write_unpoison<T>(rw: &RwLock<T>) -> std::sync::RwLockWriteGuard<'_, T> {
    rw.write().unwrap_or_else(|err| err.into_inner())
}

fn open_path_raw(path: &Path, flags: i32, mode: u32) -> io::Result<OwnedFd> {
    let cpath = CString::new(path.to_string_lossy().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "path contains NUL"))?;
    loop {
        // SAFETY: `cpath` is a valid NUL-terminated path string.
        let fd = unsafe { libc::open(cpath.as_ptr(), flags, mode) };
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

fn flock_raw(fd: RawFd, operation: i32) -> io::Result<()> {
    loop {
        // SAFETY: `fd` is a valid open descriptor owned by the caller.
        if unsafe { libc::flock(fd, operation) } == 0 {
            return Ok(());
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

#[derive(Clone)]
struct DirSlot {
    fd: Arc<OwnedFd>,
    epoch: u64,
    mount_gen: u64,
    mnt_id: Option<u64>,
    dev: u64,
    ino: u64,
}

#[cfg(test)]
#[derive(Default)]
struct TestMountOverride {
    unmounted: bool,
    remount_id: Option<(u64, u64)>,
}

/// Mount-aware shared directory descriptor used by `.so` and `gRPC` reference
/// plugins. Verifies startup [`MountFingerprint`] on reopen/probing and never
/// sleeps waiting for a down mount.
pub struct StableDir {
    path: PathBuf,
    fingerprint: MountFingerprint,
    slot: RwLock<DirSlot>,
    reopen_lock: Mutex<()>,
    mount_gen: AtomicU64,
    #[cfg(test)]
    test_override: Mutex<TestMountOverride>,
}

impl StableDir {
    pub fn open(path: PathBuf) -> io::Result<Self> {
        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC;
        let fd = open_path_raw(&path, flags, 0)?;
        let st = fstat_fd(fd.as_raw_fd())?;
        check_fd_type(&st, true)?;
        let fingerprint = MountFingerprint::from_dirfd(fd.as_raw_fd())?;
        let mnt_id = fingerprint.initial_mnt_id;
        Ok(Self {
            path,
            fingerprint,
            slot: RwLock::new(DirSlot {
                fd: Arc::new(fd),
                epoch: 1,
                mount_gen: 1,
                mnt_id,
                dev: st.st_dev as u64,
                ino: st.st_ino as u64,
            }),
            reopen_lock: Mutex::new(()),
            mount_gen: AtomicU64::new(1),
            #[cfg(test)]
            test_override: Mutex::new(TestMountOverride::default()),
        })
    }

    pub fn path(&self) -> &Path {
        &self.path
    }

    #[inline]
    pub fn current_mount_gen(&self) -> u64 {
        self.mount_gen.load(Ordering::Acquire)
    }

    fn current_dir(&self) -> DirSlot {
        read_unpoison(&self.slot).clone()
    }

    fn classify_opened_dir(
        &self,
        fd: RawFd,
        prev_mnt_id: Option<u64>,
        prev_dev: u64,
    ) -> io::Result<MountHealth> {
        #[cfg(test)]
        {
            let ov = lock_unpoison(&self.test_override);
            if ov.unmounted {
                return Ok(MountHealth::Unmounted);
            }
            if let Some((fake_mnt_id, fake_dev)) = ov.remount_id {
                let remounted = prev_mnt_id != Some(fake_mnt_id) || prev_dev != fake_dev;
                return Ok(if remounted {
                    MountHealth::Remounted {
                        mnt_id: Some(fake_mnt_id),
                        dev: fake_dev,
                    }
                } else {
                    MountHealth::SameMount {
                        mnt_id: Some(fake_mnt_id),
                        dev: fake_dev,
                    }
                });
            }
        }
        self.fingerprint.classify_dirfd(fd, prev_mnt_id, prev_dev)
    }

    /// Re-open `self.path` by path, verify [`MountFingerprint`], and update
    /// `slot` on recovery or FUSE remount. Never sleeps.
    fn refresh(&self, seen_epoch: u64, force_probe: bool) -> io::Result<DirSlot> {
        let _reopen_guard = lock_unpoison(&self.reopen_lock);
        let cur = read_unpoison(&self.slot).clone();
        if !force_probe && cur.epoch != seen_epoch {
            return Ok(cur);
        }

        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC;
        let opened = match open_path_raw(&self.path, flags, 0) {
            Ok(fd) => fd,
            Err(err) if is_transient_mount_err(&err) => {
                return Err(io::Error::from_raw_os_error(libc::ENOTCONN));
            }
            Err(err) => return Err(err),
        };
        let st = fstat_fd(opened.as_raw_fd())?;
        let health = self.classify_opened_dir(opened.as_raw_fd(), cur.mnt_id, cur.dev)?;
        let (new_mnt_id, new_dev, new_mount_gen) = match health {
            MountHealth::Unmounted => {
                return Err(io::Error::from_raw_os_error(libc::ENOTCONN));
            }
            MountHealth::SameMount { mnt_id, dev } => {
                if st.st_ino as u64 != cur.ino {
                    return Err(identity_changed_error());
                }
                (mnt_id, dev, cur.mount_gen)
            }
            MountHealth::Remounted { mnt_id, dev } => {
                let next_gen = cur.mount_gen.wrapping_add(1).max(1);
                (mnt_id, dev, next_gen)
            }
        };

        let mut slot = write_unpoison(&self.slot);
        slot.fd = Arc::new(opened);
        slot.epoch = slot.epoch.wrapping_add(1);
        slot.mount_gen = new_mount_gen;
        slot.mnt_id = new_mnt_id;
        slot.dev = new_dev;
        slot.ino = st.st_ino as u64;
        self.mount_gen.store(new_mount_gen, Ordering::Release);
        Ok(slot.clone())
    }

    /// Probe whether `self.path` currently resolves to a healthy mount.
    pub fn is_mount_currently_healthy(&self) -> bool {
        let cur = self.current_dir();
        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC;
        let Ok(opened) = open_path_raw(&self.path, flags, 0) else {
            return false;
        };
        matches!(
            self.classify_opened_dir(opened.as_raw_fd(), cur.mnt_id, cur.dev),
            Ok(MountHealth::SameMount { .. } | MountHealth::Remounted { .. })
        )
    }

    /// Run `op` on the directory fd with at most one immediate refresh on a
    /// stale descriptor error. Never sleeps.
    pub fn with_fd<T>(&self, op: impl FnMut(RawFd) -> io::Result<T>) -> io::Result<T> {
        self.with_dir_slot(false, op).map(|(v, _)| v)
    }

    /// Like [`StableDir::with_fd`], and also verifies mount health whenever
    /// `op` returns `ENOENT` so an unmounted underlying directory is reported
    /// as `ENOTCONN` rather than `ENOENT`. Returns `(result, mount_gen)`.
    pub fn with_fd_verify_enoent<T>(
        &self,
        op: impl FnMut(RawFd) -> io::Result<T>,
    ) -> io::Result<(T, u64)> {
        self.with_dir_slot(true, op)
            .map(|(val, snap)| (val, snap.mount_gen))
    }

    fn with_dir_slot<T>(
        &self,
        verify_enoent: bool,
        mut op: impl FnMut(RawFd) -> io::Result<T>,
    ) -> io::Result<(T, DirSlot)> {
        let cur = self.current_dir();
        match op(cur.fd.as_raw_fd()) {
            Ok(val) => Ok((val, cur)),
            Err(err) if verify_enoent && err.raw_os_error() == Some(libc::ENOENT) => {
                let refreshed = self.refresh(cur.epoch, true)?;
                if refreshed.mount_gen != cur.mount_gen {
                    match op(refreshed.fd.as_raw_fd()) {
                        Ok(val) => Ok((val, refreshed)),
                        Err(retry_err) if retry_err.raw_os_error() == Some(libc::ENOENT) => {
                            if !self.is_mount_currently_healthy() {
                                Err(io::Error::from_raw_os_error(libc::ENOTCONN))
                            } else {
                                Err(retry_err)
                            }
                        }
                        Err(retry_err) => Err(retry_err),
                    }
                } else {
                    Err(err)
                }
            }
            Err(err) if is_stale_io(&err) => {
                let refreshed = self.refresh(cur.epoch, true)?;
                match op(refreshed.fd.as_raw_fd()) {
                    Ok(val) => Ok((val, refreshed)),
                    Err(retry_err)
                        if verify_enoent && retry_err.raw_os_error() == Some(libc::ENOENT) =>
                    {
                        if !self.is_mount_currently_healthy() {
                            Err(io::Error::from_raw_os_error(libc::ENOTCONN))
                        } else {
                            Err(retry_err)
                        }
                    }
                    Err(retry_err) => Err(retry_err),
                }
            }
            Err(err) => Err(err),
        }
    }

    /// Open a fresh directory cursor for `list_volumes` after verifying that
    /// `self.path` is still a healthy mount matching the startup fingerprint.
    pub fn open_dir_for_list(&self) -> io::Result<OwnedFd> {
        let cur = self.current_dir();
        let refreshed = self.refresh(cur.epoch, true)?;
        open_at(
            refreshed.fd.as_raw_fd(),
            ".",
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
    }

    /// Pin one directory for both validated names. Unlike a read, a rename
    /// may already have committed when FUSE reports an error; never replay it.
    #[allow(dead_code)]
    pub fn rename_noreplace(&self, src: &CStr, dst: &CStr) -> io::Result<()> {
        let dir = self.current_dir();
        // SAFETY: Both strings are NUL-terminated and `dir.fd` stays open for the call.
        let rc = unsafe {
            libc::syscall(
                libc::SYS_renameat2,
                dir.fd.as_raw_fd(),
                src.as_ptr(),
                dir.fd.as_raw_fd(),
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

    /// Replace the live directory descriptor with `O_PATH` for tests.
    #[cfg(test)]
    pub fn poison(&self) -> io::Result<()> {
        let fd = open_path_raw(&self.path, libc::O_PATH | libc::O_CLOEXEC, 0)?;
        let mut slot = write_unpoison(&self.slot);
        slot.fd = Arc::new(fd);
        slot.epoch = slot.epoch.wrapping_add(1);
        Ok(())
    }

    #[cfg(test)]
    #[allow(dead_code)]
    pub fn set_test_unmounted(&self, unmounted: bool) {
        lock_unpoison(&self.test_override).unmounted = unmounted;
    }

    #[cfg(test)]
    #[allow(dead_code)]
    pub fn set_test_remount(&self, fake_mnt_id: u64, fake_dev: u64) {
        let mut ov = lock_unpoison(&self.test_override);
        ov.unmounted = false;
        ov.remount_id = Some((fake_mnt_id, fake_dev));
    }
}

struct FdSlot {
    fd: Arc<OwnedFd>,
    epoch: u64,
    mount_gen: u64,
}

/// An open file descriptor that can perform one immediate same-mount reopen
/// when its FUSE daemon restarts, or return `ESTALE` / `ENOTCONN` when its
/// parent [`StableDir`] remounts or becomes unavailable.
pub struct StableFd {
    slot: RwLock<FdSlot>,
    reopen_lock: Mutex<()>,
    dir: Option<Arc<StableDir>>,
    name: Option<String>,
    path: PathBuf,
    reopen_flags: i32,
    expect_dir: bool,
    dev: u64,
    ino: u64,
    exclusive: AtomicBool,
    lock_lost: AtomicBool,
    #[cfg(test)]
    reopen_attempts: AtomicU64,
}

impl StableFd {
    /// Open `path` directly (standalone helper, primarily for tests).
    #[allow(dead_code)]
    pub fn open(path: PathBuf, flags: i32, mode: u32, expect_dir: bool) -> io::Result<Self> {
        let owned = open_path_raw(&path, flags, mode)?;
        Self::adopt(owned, path, flags, expect_dir)
    }

    /// Take ownership of a standalone already-opened descriptor.
    #[allow(dead_code)]
    pub fn adopt(fd: OwnedFd, path: PathBuf, flags: i32, expect_dir: bool) -> io::Result<Self> {
        let st = fstat_fd(fd.as_raw_fd())?;
        check_fd_type(&st, expect_dir)?;
        Ok(Self {
            slot: RwLock::new(FdSlot {
                fd: Arc::new(fd),
                epoch: 1,
                mount_gen: 1,
            }),
            reopen_lock: Mutex::new(()),
            dir: None,
            name: None,
            path,
            reopen_flags: flags & !(libc::O_CREAT | libc::O_EXCL | libc::O_TRUNC),
            expect_dir,
            dev: st.st_dev as u64,
            ino: st.st_ino as u64,
            exclusive: AtomicBool::new(false),
            lock_lost: AtomicBool::new(false),
            #[cfg(test)]
            reopen_attempts: AtomicU64::new(0),
        })
    }

    /// Take ownership of a regular file opened inside `dir` at `mount_gen`.
    pub fn adopt_in_dir(
        fd: OwnedFd,
        dir: Arc<StableDir>,
        name: String,
        flags: i32,
        mount_gen: u64,
    ) -> io::Result<Self> {
        let st = fstat_fd(fd.as_raw_fd())?;
        check_fd_type(&st, false)?;
        let path = dir.path().join(&name);
        Ok(Self {
            slot: RwLock::new(FdSlot {
                fd: Arc::new(fd),
                epoch: 1,
                mount_gen,
            }),
            reopen_lock: Mutex::new(()),
            dir: Some(dir),
            name: Some(name),
            path,
            reopen_flags: flags & !(libc::O_CREAT | libc::O_EXCL | libc::O_TRUNC),
            expect_dir: false,
            dev: st.st_dev as u64,
            ino: st.st_ino as u64,
            exclusive: AtomicBool::new(false),
            lock_lost: AtomicBool::new(false),
            #[cfg(test)]
            reopen_attempts: AtomicU64::new(0),
        })
    }

    fn current(&self) -> (Arc<OwnedFd>, u64, u64) {
        let slot = read_unpoison(&self.slot);
        (Arc::clone(&slot.fd), slot.epoch, slot.mount_gen)
    }

    /// Run `op` on the current descriptor. On a stale descriptor error, tries
    /// at most one immediate same-mount reopen and retries once. Never sleeps.
    ///
    /// If the parent [`StableDir`] has remounted, returns `ESTALE` so the host
    /// reopens the volume, verifies its Cubestor header identity, and bumps
    /// `mount_generation`.
    pub fn with_fd<T>(&self, op: impl FnMut(RawFd) -> io::Result<T>) -> io::Result<T> {
        if self.lock_lost.load(Ordering::Acquire) {
            return Err(io::Error::from_raw_os_error(libc::EBUSY));
        }
        self.with_fd_unchecked(false, op)
    }

    fn with_fd_unchecked<T>(
        &self,
        allow_lock_lost: bool,
        mut op: impl FnMut(RawFd) -> io::Result<T>,
    ) -> io::Result<T> {
        let (fd, epoch, vol_mount_gen) = self.current();
        if let Some(dir) = &self.dir {
            if dir.current_mount_gen() != vol_mount_gen {
                return Err(io::Error::from_raw_os_error(libc::ESTALE));
            }
        }
        match op(fd.as_raw_fd()) {
            Ok(value) => Ok(value),
            Err(err) if is_stale_io(&err) => {
                self.reopen(epoch, vol_mount_gen, allow_lock_lost)?;
                let (fresh_fd, _, _) = self.current();
                op(fresh_fd.as_raw_fd())
            }
            Err(err) => Err(err),
        }
    }

    fn reopen(&self, seen: u64, vol_mount_gen: u64, allow_lock_lost: bool) -> io::Result<()> {
        let _reopen_guard = lock_unpoison(&self.reopen_lock);
        if !allow_lock_lost && self.lock_lost.load(Ordering::Acquire) {
            return Err(io::Error::from_raw_os_error(libc::EBUSY));
        }
        if let Some(dir) = &self.dir {
            if dir.current_mount_gen() != vol_mount_gen {
                return Err(io::Error::from_raw_os_error(libc::ESTALE));
            }
        }
        let old_fd = {
            let slot = read_unpoison(&self.slot);
            if slot.epoch != seen {
                return Ok(());
            }
            Arc::clone(&slot.fd)
        };

        #[cfg(test)]
        self.reopen_attempts.fetch_add(1, Ordering::Relaxed);

        let opened = if let (Some(dir), Some(name)) = (&self.dir, &self.name) {
            let cur_dir = dir.current_dir();
            let dir_snap = dir.refresh(cur_dir.epoch, true)?;
            if dir_snap.mount_gen != vol_mount_gen {
                // Remount occurred: let the host reopen and verify volume header identity.
                return Err(io::Error::from_raw_os_error(libc::ESTALE));
            }
            match open_at(dir_snap.fd.as_raw_fd(), name, self.reopen_flags, 0) {
                Ok(fd) => fd,
                Err(err) if err.raw_os_error() == Some(libc::ENOENT) => {
                    if !dir.is_mount_currently_healthy() {
                        return Err(io::Error::from_raw_os_error(libc::ENOTCONN));
                    }
                    return Err(err);
                }
                Err(err) => return Err(err),
            }
        } else {
            open_path_raw(&self.path, self.reopen_flags, 0)?
        };

        let st = fstat_fd(opened.as_raw_fd())?;
        check_fd_type(&st, self.expect_dir)?;
        if st.st_dev as u64 != self.dev || st.st_ino as u64 != self.ino {
            return Err(identity_changed_error());
        }

        if self.exclusive.load(Ordering::Acquire) {
            // flock is per open file description and does not follow the new fd.
            // Attempt non-blocking lock on `opened` outside the slot write lock
            // first so reopening never blocks `with_fd` readers, and fall back
            // to unlocking `old_fd` and retrying once on `WouldBlock`.
            if let Err(err) = flock_raw(opened.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB) {
                if err.kind() == io::ErrorKind::WouldBlock {
                    // `old_fd` may still hold a live exclusive flock (or an external
                    // process holds it). Release `old_fd` and immediately retry
                    // non-blocking lock on `opened`.
                    let _ = flock_raw(old_fd.as_raw_fd(), libc::LOCK_UN);
                    if let Err(retry_err) =
                        flock_raw(opened.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB)
                    {
                        // Best-effort non-blocking rollback on `old_fd`; if that
                        // fails too, mark the handle as lock-lost so subsequent
                        // ops fail closed instead of running unlocked.
                        if flock_raw(old_fd.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB).is_err() {
                            self.exclusive.store(false, Ordering::Release);
                            self.lock_lost.store(true, Ordering::Release);
                        }
                        return Err(retry_err);
                    }
                } else {
                    return Err(err);
                }
            }
        }

        let new_fd = Arc::new(opened);
        let prev_fd = {
            let mut slot = write_unpoison(&self.slot);
            debug_assert_eq!(slot.epoch, seen);
            slot.epoch = slot.epoch.wrapping_add(1);
            std::mem::replace(&mut slot.fd, new_fd)
        };
        drop(prev_fd);
        drop(old_fd);
        Ok(())
    }

    pub fn lock_exclusive(&self, nonblock: bool) -> io::Result<bool> {
        let flags = if nonblock {
            libc::LOCK_EX | libc::LOCK_NB
        } else {
            libc::LOCK_EX
        };
        let acquired = self.with_fd_unchecked(true, |fd| match flock_raw(fd, flags) {
            Ok(()) => Ok(true),
            Err(err) if nonblock && err.kind() == io::ErrorKind::WouldBlock => Ok(false),
            Err(err) => Err(err),
        })?;
        if acquired {
            self.exclusive.store(true, Ordering::Release);
            self.lock_lost.store(false, Ordering::Release);
        }
        Ok(acquired)
    }

    pub fn unlock(&self) -> io::Result<()> {
        self.exclusive.store(false, Ordering::Release);
        self.lock_lost.store(false, Ordering::Release);
        self.with_fd_unchecked(true, |fd| flock_raw(fd, libc::LOCK_UN))
    }

    #[cfg(test)]
    fn reopen_attempts(&self) -> u64 {
        self.reopen_attempts.load(Ordering::Relaxed)
    }

    /// Replace the live descriptor with `O_PATH`. `pread` and `fsync` then
    /// return `EBADF`, which is how tests simulate a restarted FUSE daemon.
    #[cfg(test)]
    pub fn poison(&self) -> io::Result<()> {
        let fd = open_path_raw(&self.path, libc::O_PATH | libc::O_CLOEXEC, 0)?;
        let _reopen_guard = lock_unpoison(&self.reopen_lock);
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
    use std::thread;
    use std::time::{Duration, Instant};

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
        assert_eq!(io_error_to_errno(&err), libc::EXDEV);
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
        let io = StableDir::open(dir.clone()).unwrap();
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
        let other = open_path_raw(&path, libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap();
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
    fn unmounted_dir_returns_enotconn_instead_of_enoent_without_sleeping() {
        let dir = temp_dir("unmounted");
        let stable = Arc::new(StableDir::open(dir.clone()).unwrap());
        stable.set_test_unmounted(true);

        let started = Instant::now();
        let err = stable
            .with_fd_verify_enoent(|dirfd| {
                open_at(dirfd, "missing", libc::O_RDONLY | libc::O_CLOEXEC, 0)
            })
            .unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::ENOTCONN));
        assert!(started.elapsed() < Duration::from_millis(200));

        let list_err = stable.open_dir_for_list().unwrap_err();
        assert_eq!(list_err.raw_os_error(), Some(libc::ENOTCONN));

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn remounted_dir_refreshes_and_signals_estale_to_existing_file() {
        let dir = temp_dir("remount");
        std::fs::write(dir.join("vol"), b"payload").unwrap();
        let stable = Arc::new(StableDir::open(dir.clone()).unwrap());
        let flags = libc::O_RDONLY | libc::O_CLOEXEC;
        let (fd, gen) = stable
            .with_fd_verify_enoent(|dirfd| open_at(dirfd, "vol", flags, 0))
            .unwrap();
        let file =
            StableFd::adopt_in_dir(fd, Arc::clone(&stable), "vol".into(), flags, gen).unwrap();

        stable.set_test_remount(999_001, 777_001);
        file.poison().unwrap();
        let mut buf = [0u8; 7];
        let err = file.with_fd(|fd| pread_full(fd, &mut buf, 0)).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::ESTALE));
        assert_eq!(stable.current_mount_gen(), 2);

        // Opening again on the refreshed directory succeeds at the new mount_gen.
        let (fd2, gen2) = stable
            .with_fd_verify_enoent(|dirfd| open_at(dirfd, "vol", flags, 0))
            .unwrap();
        assert_eq!(gen2, 2);
        let file2 =
            StableFd::adopt_in_dir(fd2, Arc::clone(&stable), "vol".into(), flags, gen2).unwrap();
        file2.with_fd(|fd| pread_full(fd, &mut buf, 0)).unwrap();
        assert_eq!(&buf, b"payload");

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn econnaborted_is_classified_as_stale_and_transient() {
        let err = io::Error::from_raw_os_error(libc::ECONNABORTED);
        assert!(is_stale_io(&err));
        assert!(is_transient_mount_err(&err));
        assert_eq!(
            io_error_to_errno(&io::Error::new(io::ErrorKind::ConnectionAborted, "aborted")),
            libc::ENOTCONN
        );
    }

    #[test]
    fn adopt_in_dir_reopen_flock_handoff_and_external_contention() {
        use std::sync::{mpsc, Barrier};

        const TIMEOUT: Duration = Duration::from_secs(5);

        let dir = temp_dir("adopt-dir-flock");
        let path = dir.join("vol");
        std::fs::write(&path, b"flock-ok!").unwrap();
        let stable_dir = Arc::new(StableDir::open(dir.clone()).unwrap());
        let flags = libc::O_RDWR | libc::O_CLOEXEC | libc::O_NOCTTY | libc::O_NOFOLLOW;
        let (fd, gen) = stable_dir
            .with_fd_verify_enoent(|dirfd| open_at(dirfd, "vol", flags, 0))
            .unwrap();
        let file = Arc::new(
            StableFd::adopt_in_dir(fd, Arc::clone(&stable_dir), "vol".into(), flags, gen).unwrap(),
        );
        assert!(file.lock_exclusive(true).unwrap());

        // Phase 1: live self-lock handoff. Keep the old descriptor live and locked, and
        // inject a single stale error so `reopen` hits `WouldBlock` on `opened`, unlocks
        // `old_fd`, and immediately re-acquires `LOCK_EX | LOCK_NB` on `opened`.
        let mut injected = false;
        let mut buf = [0u8; 9];
        file.with_fd(|fd| {
            if !injected {
                injected = true;
                return Err(io::Error::from_raw_os_error(libc::ESTALE));
            }
            pread_full(fd, &mut buf, 0)
        })
        .unwrap();
        assert_eq!(&buf, b"flock-ok!");
        assert_eq!(file.reopen_attempts(), 1);

        let external = open_path_raw(&path, libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap();
        let probe_err = flock_raw(external.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB).unwrap_err();
        assert_eq!(probe_err.kind(), io::ErrorKind::WouldBlock);

        // Phase 2: external `flock` contention. Simulate FUSE restart where the old open
        // file description lost its lock and an external holder now owns `LOCK_EX`.
        // Neither the contending reopen nor concurrent `with_fd` readers may block.
        file.poison().unwrap();
        flock_raw(external.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB).unwrap();

        let barrier = Arc::new(Barrier::new(2));
        let (reopen_tx, reopen_rx) = mpsc::channel();
        let (reader_tx, reader_rx) = mpsc::channel();

        let file_reopen = Arc::clone(&file);
        let b1 = Arc::clone(&barrier);
        let reopen_thread = thread::spawn(move || {
            b1.wait();
            let mut buf = [0u8; 9];
            let err = file_reopen
                .with_fd(|fd| pread_full(fd, &mut buf, 0))
                .unwrap_err();
            reopen_tx.send(err).unwrap();
        });

        let file_reader = Arc::clone(&file);
        let b2 = Arc::clone(&barrier);
        let reader_thread = thread::spawn(move || {
            b2.wait();
            // `fstat_fd` succeeds on `O_PATH` descriptors, exercising `with_fd`
            // read-lock acquisition on `self.slot` without triggering a reopen.
            // If `reopen_thread` already marked `lock_lost`, `EBUSY` is also
            // non-blocking and valid.
            let res = file_reader.with_fd(fstat_fd).map(|st| st.st_size);
            reader_tx.send(res).unwrap();
        });

        let reopen_err = reopen_rx
            .recv_timeout(TIMEOUT)
            .expect("reopen blocked while external process held flock");
        assert_eq!(reopen_err.kind(), io::ErrorKind::WouldBlock);

        match reader_rx
            .recv_timeout(TIMEOUT)
            .expect("with_fd reader blocked during contended reopen")
        {
            Ok(size) => assert_eq!(size, 9),
            Err(err) => assert_eq!(err.raw_os_error(), Some(libc::EBUSY)),
        }

        reopen_thread.join().unwrap();
        reader_thread.join().unwrap();

        // After a failed rollback, `with_fd` must fail closed with `EBUSY`
        // until the caller explicitly re-acquires the exclusive lock.
        flock_raw(external.as_raw_fd(), libc::LOCK_UN).unwrap();
        let err = file.with_fd(|fd| pread_full(fd, &mut buf, 0)).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EBUSY));

        assert!(file.lock_exclusive(true).unwrap());
        file.with_fd(|fd| pread_full(fd, &mut buf, 0)).unwrap();
        assert_eq!(&buf, b"flock-ok!");

        let probe_err = flock_raw(external.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB).unwrap_err();
        assert_eq!(probe_err.kind(), io::ErrorKind::WouldBlock);

        // Unlocking releases the lock cleanly for external callers.
        file.unlock().unwrap();
        flock_raw(external.as_raw_fd(), libc::LOCK_EX | libc::LOCK_NB).unwrap();

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn adopt_in_dir_concurrent_invalidation_wave_reopens_once() {
        use std::sync::{mpsc, Barrier};

        const WORKERS: usize = 8;
        const TIMEOUT: Duration = Duration::from_secs(5);

        let dir = temp_dir("adopt-dir-wave");
        std::fs::write(dir.join("vol"), b"dir-wave!").unwrap();
        let stable_dir = Arc::new(StableDir::open(dir.clone()).unwrap());
        let flags = libc::O_RDWR | libc::O_CLOEXEC | libc::O_NOCTTY | libc::O_NOFOLLOW;
        let (fd, gen) = stable_dir
            .with_fd_verify_enoent(|dirfd| open_at(dirfd, "vol", flags, 0))
            .unwrap();
        let file = Arc::new(
            StableFd::adopt_in_dir(fd, Arc::clone(&stable_dir), "vol".into(), flags, gen).unwrap(),
        );

        // Poison both the parent `StableDir` and the adopted `StableFd` to exercise
        // `StableDir::refresh` + `open_at` under a concurrent invalidation wave.
        stable_dir.poison().unwrap();
        file.poison().unwrap();

        let barrier = Arc::new(Barrier::new(WORKERS));
        let (tx, rx) = mpsc::channel();
        let mut threads = Vec::with_capacity(WORKERS);
        for _ in 0..WORKERS {
            let file = Arc::clone(&file);
            let barrier = Arc::clone(&barrier);
            let tx = tx.clone();
            threads.push(thread::spawn(move || {
                let mut synced = false;
                let mut buf = [0u8; 9];
                let res = file.with_fd(|fd| {
                    if !synced {
                        synced = true;
                        barrier.wait();
                    }
                    pread_full(fd, &mut buf, 0)
                });
                tx.send(res.map(|()| buf)).unwrap();
            }));
        }
        drop(tx);

        for _ in 0..WORKERS {
            let buf = rx
                .recv_timeout(TIMEOUT)
                .expect("worker timed out in adopt_in_dir invalidation wave")
                .expect("worker read failed after adopt_in_dir reopen");
            assert_eq!(&buf, b"dir-wave!");
        }
        for t in threads {
            t.join().unwrap();
        }
        assert_eq!(
            file.reopen_attempts(),
            1,
            "adopt_in_dir invalidation wave must deduplicate to one reopen"
        );
        assert_eq!(stable_dir.current_mount_gen(), 1);

        // Second wave triggers exactly one additional reopen.
        file.poison().unwrap();
        let mut buf = [0u8; 9];
        file.with_fd(|fd| pread_full(fd, &mut buf, 0)).unwrap();
        assert_eq!(&buf, b"dir-wave!");
        assert_eq!(file.reopen_attempts(), 2);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn adopt_in_dir_remount_estale_and_unmounted_enotconn_under_contention() {
        use std::sync::{mpsc, Barrier};

        const WORKERS: usize = 8;
        const TIMEOUT: Duration = Duration::from_secs(5);

        let dir = temp_dir("adopt-dir-remount");
        std::fs::write(dir.join("vol"), b"remount").unwrap();
        let stable_dir = Arc::new(StableDir::open(dir.clone()).unwrap());
        let flags = libc::O_RDONLY | libc::O_CLOEXEC | libc::O_NOCTTY | libc::O_NOFOLLOW;
        let (fd, gen) = stable_dir
            .with_fd_verify_enoent(|dirfd| open_at(dirfd, "vol", flags, 0))
            .unwrap();
        let file = Arc::new(
            StableFd::adopt_in_dir(fd, Arc::clone(&stable_dir), "vol".into(), flags, gen).unwrap(),
        );

        // Phase 1: unmounted directory under concurrent stale reads returns ENOTCONN
        // without sleeping or advancing mount_gen.
        stable_dir.set_test_unmounted(true);
        file.poison().unwrap();
        let barrier = Arc::new(Barrier::new(WORKERS));
        let (tx, rx) = mpsc::channel();
        let mut threads = Vec::with_capacity(WORKERS);
        for _ in 0..WORKERS {
            let file = Arc::clone(&file);
            let barrier = Arc::clone(&barrier);
            let tx = tx.clone();
            threads.push(thread::spawn(move || {
                let mut synced = false;
                let mut buf = [0u8; 7];
                let res = file.with_fd(|fd| {
                    if !synced {
                        synced = true;
                        barrier.wait();
                    }
                    pread_full(fd, &mut buf, 0)
                });
                tx.send(res).unwrap();
            }));
        }
        drop(tx);

        for _ in 0..WORKERS {
            let err = rx
                .recv_timeout(TIMEOUT)
                .expect("worker timed out on unmounted adopt_in_dir")
                .unwrap_err();
            assert_eq!(err.raw_os_error(), Some(libc::ENOTCONN));
        }
        for t in threads {
            t.join().unwrap();
        }
        assert_eq!(stable_dir.current_mount_gen(), 1);

        // Phase 2: remounted directory under concurrent stale reads returns ESTALE to
        // all workers and advances mount_gen exactly once (1 -> 2), deduplicating
        // redundant dir refreshes across the wave.
        let attempts_before_remount = file.reopen_attempts();
        stable_dir.set_test_remount(999_101, 777_101);
        let barrier = Arc::new(Barrier::new(WORKERS));
        let (tx, rx) = mpsc::channel();
        let mut threads = Vec::with_capacity(WORKERS);
        for _ in 0..WORKERS {
            let file = Arc::clone(&file);
            let barrier = Arc::clone(&barrier);
            let tx = tx.clone();
            threads.push(thread::spawn(move || {
                let mut synced = false;
                let mut buf = [0u8; 7];
                let res = file.with_fd(|fd| {
                    if !synced {
                        synced = true;
                        barrier.wait();
                    }
                    pread_full(fd, &mut buf, 0)
                });
                tx.send(res).unwrap();
            }));
        }
        drop(tx);

        for _ in 0..WORKERS {
            let err = rx
                .recv_timeout(TIMEOUT)
                .expect("worker timed out on remounted adopt_in_dir")
                .unwrap_err();
            assert_eq!(err.raw_os_error(), Some(libc::ESTALE));
        }
        for t in threads {
            t.join().unwrap();
        }
        assert_eq!(stable_dir.current_mount_gen(), 2);
        assert_eq!(
            file.reopen_attempts(),
            attempts_before_remount + 1,
            "remount contention wave must detect mount_gen bump once and fail fast for queued callers"
        );

        // Subsequent calls on the stale handle fail fast with ESTALE before touching reopen.
        let mut buf = [0u8; 7];
        let err = file.with_fd(|fd| pread_full(fd, &mut buf, 0)).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::ESTALE));
        assert_eq!(file.reopen_attempts(), attempts_before_remount + 1);

        // Freshly opening on the refreshed StableDir succeeds at mount_gen == 2.
        let (fd2, gen2) = stable_dir
            .with_fd_verify_enoent(|dirfd| open_at(dirfd, "vol", flags, 0))
            .unwrap();
        assert_eq!(gen2, 2);
        let file2 = StableFd::adopt_in_dir(fd2, Arc::clone(&stable_dir), "vol".into(), flags, gen2)
            .unwrap();
        file2.with_fd(|fd| pread_full(fd, &mut buf, 0)).unwrap();
        assert_eq!(&buf, b"remount");

        let _ = std::fs::remove_dir_all(&dir);
    }
}
