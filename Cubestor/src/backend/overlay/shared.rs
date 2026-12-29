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
use std::sync::{Arc, Condvar, Mutex, RwLock};
use std::thread;
use std::time::{Duration, Instant};

use super::format::{
    apply_local_header, header_load, local_header_written, overlay_pair_mismatch,
    valid_export_name, valid_storage_name, CubestorInfo, CUBESTOR_HEADER_SIZE,
};
use crate::core::{Error, Result};
use crate::io_util::{
    fdatasync_fd, fstat_fd, lock_unpoison, open_path, openat_fd, punch_hole_or_zero, pwrite_full,
    read_header, read_unpoison, renameat_noreplace, write_unpoison,
};
use crate::observe;

const FUSE_SUPER_MAGIC: i64 = 0x6573_5546;
const EXT4_SUPER_MAGIC: i64 = 0xef53;
const XFS_SUPER_MAGIC: i64 = 0x5846_5342;
const BTRFS_SUPER_MAGIC: i64 = 0x9123_683e;
const TMPFS_SUPER_MAGIC: i64 = 0x0102_1994;
const RAMFS_SUPER_MAGIC: i64 = 0x8584_58f6;
const OVERLAYFS_SUPER_MAGIC: i64 = 0x794c_7630;
const F2FS_SUPER_MAGIC: i64 = 0xf2f5_2010;
const ZFS_SUPER_MAGIC: i64 = 0x2fc1_2fc1;
const PROC_SUPER_MAGIC: i64 = 0x9fa0;
const SYSFS_SUPER_MAGIC: i64 = 0x6265_6572;
const REOPEN_BACKOFF: Duration = Duration::from_millis(20);
const REOPEN_BACKOFF_MAX: Duration = Duration::from_millis(200);
/// Default upper bound on control-plane (`open_volume` / `list_volumes` /
/// `finish_open`) retry waits when data-plane `shared-io-timeout` is `0`
/// (unlimited), preventing NVMe/NBD handshake pools and `ublk` control threads
/// from stalling indefinitely while holding local volume locks. Explicit
/// positive `shared-io-timeout` values are respected as configured.
pub const CONTROL_PLANE_RETRY_TIMEOUT: Duration = Duration::from_secs(10);
const HEALTHY_ENOENT_CONFIRMATIONS: u32 = 2;
/// Maximum retries on persistent `EIO` when the mount or external store
/// repeatedly confirms itself healthy on the same mount generation.
const HEALTHY_EIO_RETRIES: u32 = 2;
/// Hard ceiling on consecutive same-mount retries for any persistent error so
/// a healthy mount can never spin indefinitely under `shared-io-timeout = 0`.
const HEALTHY_SAME_MOUNT_RETRIES: u32 = 4;

thread_local! {
    static SHARED_TIMEOUT_CAP: std::cell::Cell<Option<Duration>> =
        const { std::cell::Cell::new(None) };
}

/// Scoped cap on shared-storage retry waits for control-plane paths (such as
/// `finish_open` reading the shared volume header and size) when
/// `shared-io-timeout = 0` (unlimited), while leaving explicit positive
/// `shared-io-timeout` values untouched.
pub struct SharedTimeoutCapGuard {
    prev: Option<Duration>,
}

impl SharedTimeoutCapGuard {
    /// Cap retries to `cap` only when the policy has unlimited (`None`) timeout;
    /// explicit positive `shared-io-timeout` values stay untouched.
    pub fn enter_if_unlimited(cap: Duration) -> Self {
        let prev = SHARED_TIMEOUT_CAP.with(|cell| {
            let old = cell.get();
            let next = match old {
                Some(existing) => Some(existing.min(cap)),
                None => Some(cap),
            };
            cell.set(next);
            old
        });
        Self { prev }
    }
}

impl Drop for SharedTimeoutCapGuard {
    fn drop(&mut self) {
        SHARED_TIMEOUT_CAP.with(|cell| cell.set(self.prev));
    }
}

/// What a shared store can do beyond ranged reads.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct SharedCapabilities {
    /// Legacy plugin capability bit. Never used to route device writes.
    pub shared_fallback: bool,
}

type ShutdownCallback = Box<dyn Fn() + Send + Sync>;

/// Broadcast shutdown signal used to wake blocking shared-storage retries
/// before frontend worker pools are joined.
#[derive(Default)]
pub struct ShutdownSignal {
    stopped: AtomicBool,
    lock: Mutex<Vec<ShutdownCallback>>,
    cond: Condvar,
}

impl ShutdownSignal {
    pub fn new() -> Self {
        Self::default()
    }

    /// Register a callback invoked once when [`ShutdownSignal::trigger`] runs
    /// (or immediately if shutdown was already triggered).
    pub fn register_callback(&self, cb: impl Fn() + Send + Sync + 'static) {
        let mut callbacks = lock_unpoison(&self.lock);
        if self.stopped.load(Ordering::Acquire) {
            drop(callbacks);
            cb();
            return;
        }
        callbacks.push(Box::new(cb));
    }

    pub fn trigger(&self) {
        let callbacks = {
            let mut callbacks = lock_unpoison(&self.lock);
            self.stopped.store(true, Ordering::Release);
            self.cond.notify_all();
            std::mem::take(&mut *callbacks)
        };
        for cb in callbacks {
            cb();
        }
    }

    #[inline]
    pub fn is_stopped(&self) -> bool {
        self.stopped.load(Ordering::Acquire)
    }

    /// Sleep up to `dur`, returning `true` immediately when shutdown is triggered.
    pub fn wait_timeout(&self, dur: Duration) -> bool {
        if self.is_stopped() {
            return true;
        }
        let guard = lock_unpoison(&self.lock);
        if self.is_stopped() {
            return true;
        }
        if !dur.is_zero() {
            let _ = self.cond.wait_timeout(guard, dur);
        }
        self.is_stopped()
    }
}

/// Retry policy for shared-directory operations.
///
/// - [`SharedRetryPolicy::fast_fail`] performs at most one immediate reopen on
///   a stale descriptor (`EBADF`/`ENOTCONN`/`ESTALE`) and never sleeps waiting
///   for a down mount. Used by `cubestorcli` and `reclaim`.
/// - [`SharedRetryPolicy::daemon`] waits for transient shared outages and
///   remounts. `timeout == None` waits indefinitely until recovery or daemon
///   shutdown; `timeout == Some(d)` returns `EIO` after `d`.
#[derive(Clone)]
pub struct SharedRetryPolicy {
    fast_fail: bool,
    timeout: Option<Duration>,
    shutdown: Option<Arc<ShutdownSignal>>,
}

impl SharedRetryPolicy {
    pub fn fast_fail() -> Self {
        Self {
            fast_fail: true,
            timeout: Some(Duration::ZERO),
            shutdown: None,
        }
    }

    pub fn daemon(timeout: Option<Duration>, shutdown: Arc<ShutdownSignal>) -> Self {
        Self {
            fast_fail: false,
            timeout,
            shutdown: Some(shutdown),
        }
    }

    #[inline]
    pub fn is_fast_fail(&self) -> bool {
        self.fast_fail
    }

    #[inline]
    fn is_stopped(&self) -> bool {
        self.shutdown.as_ref().is_some_and(|s| s.is_stopped())
    }

    fn effective_deadline(&self) -> Option<Instant> {
        let dur = match self.timeout {
            Some(t) => Some(t),
            None => SHARED_TIMEOUT_CAP.with(|cell| cell.get()),
        };
        dur.map(|d| Instant::now() + d)
    }

    fn control_plane_deadline(&self) -> Option<Instant> {
        let dur = match self.timeout {
            Some(t) => t,
            None => SHARED_TIMEOUT_CAP
                .with(|cell| cell.get())
                .map_or(CONTROL_PLANE_RETRY_TIMEOUT, |c| {
                    c.min(CONTROL_PLANE_RETRY_TIMEOUT)
                }),
        };
        Some(Instant::now() + dur)
    }

    /// Wait up to `backoff`, capped by `deadline`. Returns `Err(EIO)` if
    /// shutdown was triggered or the timeout budget expired.
    fn sleep_or_abort(&self, backoff: Duration, deadline: Option<Instant>) -> io::Result<()> {
        if self.is_stopped() {
            return Err(io::Error::from_raw_os_error(libc::EIO));
        }
        let sleep_dur = match deadline {
            Some(limit) => {
                let now = Instant::now();
                if now >= limit {
                    return Err(io::Error::from_raw_os_error(libc::EIO));
                }
                backoff.min(limit.saturating_duration_since(now))
            }
            None => backoff,
        };
        if let Some(shutdown) = &self.shutdown {
            if shutdown.wait_timeout(sleep_dur) {
                return Err(io::Error::from_raw_os_error(libc::EIO));
            }
        } else if !sleep_dur.is_zero() {
            thread::sleep(sleep_dur);
        }
        if let Some(limit) = deadline {
            if Instant::now() >= limit {
                return Err(io::Error::from_raw_os_error(libc::EIO));
            }
        }
        Ok(())
    }
}

/// Classification of a reopened `shared_dir` descriptor against its startup
/// [`MountFingerprint`].
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum MountHealth {
    /// Same mount instance as the previous descriptor.
    SameMount { mnt_id: Option<u64>, dev: u64 },
    /// A new valid mount of the expected filesystem (detected remount).
    Remounted { mnt_id: Option<u64>, dev: u64 },
    /// Not on the expected filesystem/mount (e.g. unmounted, exposing the
    /// underlying local directory).
    Unmounted,
}

/// One directory on one mount instance. A mount ID alone cannot distinguish
/// two directories on the same filesystem.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) struct DirectoryIdentity {
    pub(super) mnt_id: Option<u64>,
    pub(super) dev: u64,
    pub(super) ino: u64,
}

impl DirectoryIdentity {
    pub(super) fn from_dirfd(fd: RawFd) -> io::Result<Self> {
        let st = fstat_fd(fd)?;
        check_fd_type(&st, true)?;
        Ok(Self {
            mnt_id: mount_id_of_fd(fd),
            dev: st.st_dev as u64,
            ino: st.st_ino as u64,
        })
    }

    fn remounted_since(self, mnt_id: Option<u64>, dev: u64) -> bool {
        self.dev != dev || matches!((self.mnt_id, mnt_id), (Some(a), Some(b)) if a != b)
    }
}

/// Initial filesystem and mount identity recorded when `shared_dir` is first
/// opened at startup. Used by both `DirectoryShared` recovery and `reclaim`
/// health checks to distinguish a live JuiceFS mount from an unmounted
/// underlying directory.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct MountFingerprint {
    pub f_type: i64,
    pub fstype: Option<String>,
    pub expect_fuse: bool,
    pub expect_mountpoint: bool,
    pub initial_mnt_id: Option<u64>,
    pub initial_dev: u64,
    pub initial_ino: u64,
}

impl MountFingerprint {
    pub fn from_dirfd(fd: RawFd) -> io::Result<Self> {
        let identity = DirectoryIdentity::from_dirfd(fd)?;
        let f_type = fstatfs_fd(fd)?;
        let initial_mnt_id = identity.mnt_id;
        let fstype = initial_mnt_id.and_then(mount_fstype_for_id);
        let expect_fuse = f_type == FUSE_SUPER_MAGIC
            || fstype
                .as_deref()
                .is_some_and(|t| t == "fuse" || t.starts_with("fuse."));
        let expect_mountpoint = is_mountpoint_fd(fd).unwrap_or(false);
        Ok(Self {
            f_type,
            fstype,
            expect_fuse,
            expect_mountpoint,
            initial_mnt_id,
            initial_dev: identity.dev,
            initial_ino: identity.ino,
        })
    }

    pub fn classify_dirfd(
        &self,
        fd: RawFd,
        prev_mnt_id: Option<u64>,
        prev_dev: u64,
    ) -> io::Result<MountHealth> {
        let Some(identity) = self.checked_dir_identity(fd)? else {
            return Ok(MountHealth::Unmounted);
        };
        let DirectoryIdentity { mnt_id, dev, .. } = identity;
        if identity.remounted_since(prev_mnt_id, prev_dev) {
            Ok(MountHealth::Remounted { mnt_id, dev })
        } else {
            Ok(MountHealth::SameMount { mnt_id, dev })
        }
    }

    pub(super) fn checked_dir_identity(&self, fd: RawFd) -> io::Result<Option<DirectoryIdentity>> {
        let identity = DirectoryIdentity::from_dirfd(fd)?;
        let cur_f_type = fstatfs_fd(fd)?;

        if self.expect_fuse {
            if cur_f_type != FUSE_SUPER_MAGIC {
                return Ok(None);
            }
            if let Some(expected_fs) = &self.fstype {
                if let Some(cur_fs) = identity.mnt_id.and_then(mount_fstype_for_id) {
                    if cur_fs != *expected_fs {
                        return Ok(None);
                    }
                }
            }
        } else if cur_f_type != self.f_type {
            return Ok(None);
        }

        if self.expect_mountpoint && !is_mountpoint_fd(fd)? {
            return Ok(None);
        }

        // A replacement is an identity error, not a transient outage that
        // would make the daemon retry indefinitely.
        if !self.accepts_directory(identity) {
            return Err(io::Error::other("shared path identity changed"));
        }
        Ok(Some(identity))
    }

    fn accepts_directory(&self, identity: DirectoryIdentity) -> bool {
        (identity.dev == self.initial_dev && identity.ino == self.initial_ino)
            || (self.expect_fuse && identity.remounted_since(self.initial_mnt_id, self.initial_dev))
    }

    /// Returns `Ok(true)` when `fd` still sits on a healthy mount matching
    /// this startup fingerprint (whether the original mount or a valid remount),
    /// and `Ok(false)` when it resolves to an unmounted underlying directory.
    pub fn is_healthy_dirfd(&self, fd: RawFd) -> io::Result<bool> {
        Ok(self.checked_dir_identity(fd)?.is_some())
    }
}

#[allow(clippy::unnecessary_cast)]
fn fstatfs_fd(fd: RawFd) -> io::Result<i64> {
    // SAFETY: `libc::statfs` is a plain C struct initialized by `fstatfs` below.
    let mut st: libc::statfs = unsafe { std::mem::zeroed() };
    // SAFETY: `fd` is a valid open descriptor and `st` is valid for writes.
    if unsafe { libc::fstatfs(fd, &mut st) } != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(st.f_type as i64)
}

fn mount_id_of_fd(fd: RawFd) -> Option<u64> {
    // SAFETY: `libc::statx` is a plain C struct initialized by `SYS_statx` below.
    let mut stx: libc::statx = unsafe { std::mem::zeroed() };
    // Invoke `SYS_statx` directly instead of the glibc wrapper so builds keep
    // linking cleanly against older glibc (e.g. Ubuntu 20.04 / < 2.28).
    // SAFETY: `fd` is a valid open descriptor, `c""` is NUL-terminated, and
    // `stx` is valid for writes.
    let rc = unsafe {
        libc::syscall(
            libc::SYS_statx,
            fd,
            c"".as_ptr(),
            libc::AT_EMPTY_PATH,
            libc::STATX_MNT_ID,
            &mut stx as *mut libc::statx,
        )
    };
    if rc == 0 && (stx.stx_mask & libc::STATX_MNT_ID) != 0 {
        return Some(stx.stx_mnt_id);
    }
    mount_id_from_fdinfo(fd)
}

fn mount_id_from_fdinfo(fd: RawFd) -> Option<u64> {
    let text = std::fs::read_to_string(format!("/proc/self/fdinfo/{fd}")).ok()?;
    parse_fdinfo_mnt_id(&text)
}

fn parse_fdinfo_mnt_id(text: &str) -> Option<u64> {
    for line in text.lines() {
        if let Some(rest) = line.strip_prefix("mnt_id:") {
            if let Ok(id) = rest.trim().parse::<u64>() {
                return Some(id);
            }
        }
    }
    None
}

fn mount_fstype_for_id(mnt_id: u64) -> Option<String> {
    let text = std::fs::read_to_string("/proc/self/mountinfo").ok()?;
    parse_mountinfo_fstype(&text, mnt_id)
}

fn parse_mountinfo_fstype(text: &str, mnt_id: u64) -> Option<String> {
    for line in text.lines() {
        let Some(id_str) = line.split_ascii_whitespace().next() else {
            continue;
        };
        if id_str.parse::<u64>().ok() != Some(mnt_id) {
            continue;
        }
        let Some((_, tail)) = line.split_once(" - ") else {
            continue;
        };
        let Some(fstype) = tail.split_ascii_whitespace().next() else {
            continue;
        };
        return Some(fstype.to_string());
    }
    None
}

fn is_mountpoint_fd(fd: RawFd) -> io::Result<bool> {
    let st = fstat_fd(fd)?;
    let parent = openat_fd(
        fd,
        "..",
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
        0,
    )?;
    let parent_st = fstat_fd(parent.as_raw_fd())?;
    if st.st_dev == parent_st.st_dev && st.st_ino == parent_st.st_ino {
        return Ok(true);
    }
    if let (Some(a), Some(b)) = (mount_id_of_fd(fd), mount_id_of_fd(parent.as_raw_fd())) {
        return Ok(a != b);
    }
    Ok(st.st_dev != parent_st.st_dev)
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
    /// `(st_dev, st_ino)` when this volume is a local file. Plugins return `None`.
    fn file_id(&self) -> io::Result<Option<(u64, u64)>> {
        Ok(None)
    }
    /// Pin the expected Cubestor volume header and minimum byte length so a
    /// reopen after a detected filesystem remount verifies volume identity.
    fn pin_header_identity(&self, _info: &CubestorInfo, _min_len: u64) {}
    /// Monotonically increasing mount generation for this volume. Bumps when
    /// the volume reopens across a detected remount so callers can invalidate
    /// cached shared metadata.
    fn mount_generation(&self) -> u64 {
        0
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

/// Write a shared volume from a management operation, e.g. CLI sync.
pub fn volume_write(volume: &dyn SharedVolume, offset: u64, buf: &[u8]) -> io::Result<()> {
    let _shared = crate::perf::enter_stage(crate::perf::Stage::Shared);
    volume.write_at(offset, buf)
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

enum PreadError {
    Eof,
    Io(io::Error),
}

fn pread_full_checked(
    fd: RawFd,
    mut buf: &mut [u8],
    mut offset: u64,
) -> std::result::Result<(), PreadError> {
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
            return Err(PreadError::Io(err));
        }
        if rc == 0 {
            return Err(PreadError::Eof);
        }
        let n = rc as usize;
        buf = &mut buf[n..];
        offset += n as u64;
    }
    Ok(())
}

fn is_stale_io(err: &io::Error) -> bool {
    matches!(
        err.raw_os_error(),
        Some(libc::EBADF)
            | Some(libc::ENOTCONN)
            | Some(libc::ECONNABORTED)
            | Some(libc::ESTALE)
            | Some(libc::ENODEV)
    )
}

pub(super) fn is_transient_errno(errno: i32) -> bool {
    matches!(
        errno,
        libc::EBADF
            | libc::ENOTCONN
            | libc::ECONNABORTED
            | libc::ESTALE
            | libc::ENODEV
            | libc::EIO
            | libc::EAGAIN
            | libc::EINTR
            | libc::ETIMEDOUT
            | libc::ECONNREFUSED
            | libc::ECONNRESET
            | libc::EHOSTUNREACH
            | libc::ENETUNREACH
            | libc::EPIPE
            | libc::ECANCELED
    )
}

fn is_transient_io(err: &io::Error) -> bool {
    if let Some(code) = err.raw_os_error() {
        is_transient_errno(code)
    } else {
        matches!(
            err.kind(),
            io::ErrorKind::ConnectionAborted
                | io::ErrorKind::ConnectionRefused
                | io::ErrorKind::ConnectionReset
                | io::ErrorKind::BrokenPipe
                | io::ErrorKind::NotConnected
                | io::ErrorKind::TimedOut
                | io::ErrorKind::Interrupted
                | io::ErrorKind::WouldBlock
        )
    }
}

fn is_dir_open_wait(err: &io::Error) -> bool {
    is_transient_io(err) || err.raw_os_error() == Some(libc::ENOENT)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum StaleStartupKind {
    None,
    Fuse,
    Other,
}

impl StaleStartupKind {
    fn record(&mut self, err: &io::Error) -> bool {
        let was_none = *self == Self::None;
        let is_fuse_err = matches!(
            err.raw_os_error(),
            Some(libc::ENOTCONN) | Some(libc::ECONNABORTED) | Some(libc::ENODEV)
        );
        if is_fuse_err {
            *self = Self::Fuse;
        } else if was_none {
            *self = Self::Other;
        }
        was_none
    }

    fn is_stale(self) -> bool {
        self != Self::None
    }

    fn accepts(self, fp: &MountFingerprint) -> bool {
        match self {
            Self::None => true,
            // After a FUSE stale error (`ENOTCONN`/`ECONNABORTED`/`ENODEV`),
            // require a live FUSE filesystem rather than `expect_mountpoint`:
            // - Rejects bare XFS/ext4/tmpfs even under bind-mounted (`rslave`)
            //   deployments where `expect_mountpoint` stays true after unmount.
            // - Accepts subdirectories inside a FUSE mount where
            //   `expect_mountpoint` is false even when FUSE is healthy.
            Self::Fuse => fp.expect_fuse,
            // After a non-FUSE stale error (e.g. `ESTALE` on NFS/SMB/CephFS/
            // Lustre/GPFS/BeeGFS), reject local underlying filesystems so we do
            // not latch onto an unmounted local directory, while accepting FUSE
            // and any remote/distributed filesystem.
            Self::Other => fp.expect_fuse || !is_local_underlying_fs_type(fp.f_type),
        }
    }
}

fn is_local_underlying_fs_type(f_type: i64) -> bool {
    matches!(
        f_type,
        EXT4_SUPER_MAGIC
            | XFS_SUPER_MAGIC
            | BTRFS_SUPER_MAGIC
            | TMPFS_SUPER_MAGIC
            | RAMFS_SUPER_MAGIC
            | OVERLAYFS_SUPER_MAGIC
            | F2FS_SUPER_MAGIC
            | ZFS_SUPER_MAGIC
            | PROC_SUPER_MAGIC
            | SYSFS_SUPER_MAGIC
    )
}

fn is_mount_outage_errno(errno: i32) -> bool {
    matches!(
        errno,
        libc::EBADF
            | libc::ENOTCONN
            | libc::ECONNABORTED
            | libc::ESTALE
            | libc::ENODEV
            | libc::ETIMEDOUT
            | libc::ECONNREFUSED
            | libc::ECONNRESET
            | libc::EPIPE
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

#[derive(Clone, Debug)]
struct DirSlot {
    fd: Arc<OwnedFd>,
    epoch: u64,
    mount_gen: u64,
    mnt_id: Option<u64>,
    dev: u64,
    ino: u64,
}

enum RefreshError {
    Unmounted,
    Transient(io::Error),
    Fatal(io::Error),
}

#[cfg(test)]
#[derive(Default)]
struct TestMountOverride {
    unmounted: bool,
    remount_id: Option<(u64, u64)>,
}

#[inline]
fn can_defer() -> bool {
    crate::ratelimit::can_defer_shared()
}

#[inline]
fn must_fail_fast() -> bool {
    crate::ratelimit::is_force_charging()
}

struct RecoveryInner {
    unhealthy_since: Option<Instant>,
    next_probe_at: Instant,
    backoff: Duration,
    probing: bool,
}

/// Shared single-flight probe and backoff state for a mount or external store.
///
/// The healthy fast path only performs a single `Acquire` load on `recovering`.
/// During an outage, at most one caller probes per backoff window (20ms -> 200ms)
/// while other callers in a frontend `DeferGuard` immediately return
/// `Error::throttle_io(wait)` so worker threads remain free for healthy volumes.
struct RecoveryState {
    recovering: AtomicBool,
    inner: Mutex<RecoveryInner>,
}

enum ProbeDecision<'a> {
    /// Caller owns the single-flight probe slot and must run one probe now.
    RunProbe(ProbeGuard<'a>),
    /// Another caller is probing or the backoff window has not elapsed yet.
    Wait(Duration),
    /// `shared-io-timeout` has elapsed and the next probe window is not due yet.
    TimedOut,
}

struct ProbeGuard<'a> {
    state: &'a RecoveryState,
    finished: bool,
}

impl<'a> ProbeGuard<'a> {
    fn mark_healthy(mut self) {
        self.finished = true;
        self.state.finish_probe_healthy();
    }

    fn mark_failed(mut self, policy: &SharedRetryPolicy) -> std::result::Result<Duration, ()> {
        self.finished = true;
        self.state.finish_probe_failed(policy)
    }
}

impl Drop for ProbeGuard<'_> {
    fn drop(&mut self) {
        if !self.finished {
            self.state.release_probe();
        }
    }
}

impl RecoveryState {
    fn new() -> Self {
        Self {
            recovering: AtomicBool::new(false),
            inner: Mutex::new(RecoveryInner {
                unhealthy_since: None,
                next_probe_at: Instant::now(),
                backoff: REOPEN_BACKOFF,
                probing: false,
            }),
        }
    }

    #[inline]
    fn is_recovering(&self) -> bool {
        self.recovering.load(Ordering::Acquire)
    }

    fn mark_healthy(&self) {
        if !self.is_recovering() {
            return;
        }
        self.finish_probe_healthy();
    }

    fn finish_probe_healthy(&self) {
        let mut inner = lock_unpoison(&self.inner);
        inner.probing = false;
        inner.unhealthy_since = None;
        inner.backoff = REOPEN_BACKOFF;
        inner.next_probe_at = Instant::now();
        self.recovering.store(false, Ordering::Release);
    }

    fn release_probe(&self) {
        let mut inner = lock_unpoison(&self.inner);
        inner.probing = false;
    }

    fn try_begin_probe(&self, policy: &SharedRetryPolicy) -> ProbeDecision<'_> {
        let mut inner = lock_unpoison(&self.inner);
        let now = Instant::now();
        let since = *inner.unhealthy_since.get_or_insert(now);
        self.recovering.store(true, Ordering::Release);

        // Even after timeout, allow one periodic probe when the backoff window
        // expires so the store can recover automatically once the outage ends.
        if !inner.probing && now >= inner.next_probe_at {
            inner.probing = true;
            return ProbeDecision::RunProbe(ProbeGuard {
                state: self,
                finished: false,
            });
        }

        if let Some(limit) = policy.timeout {
            let elapsed = now.saturating_duration_since(since);
            if elapsed >= limit {
                return ProbeDecision::TimedOut;
            }
            let remaining = limit - elapsed;
            let wait = if inner.probing {
                inner.backoff
            } else {
                inner.next_probe_at.saturating_duration_since(now)
            };
            return ProbeDecision::Wait(wait.min(remaining).max(Duration::from_millis(1)));
        }

        let wait = if inner.probing {
            inner.backoff
        } else {
            inner.next_probe_at.saturating_duration_since(now)
        };
        ProbeDecision::Wait(wait.max(Duration::from_millis(1)))
    }

    fn finish_probe_failed(&self, policy: &SharedRetryPolicy) -> std::result::Result<Duration, ()> {
        let mut inner = lock_unpoison(&self.inner);
        let now = Instant::now();
        inner.probing = false;
        let since = *inner.unhealthy_since.get_or_insert(now);
        self.recovering.store(true, Ordering::Release);

        let wait = inner.backoff;
        inner.backoff = (inner.backoff * 2).min(REOPEN_BACKOFF_MAX);
        inner.next_probe_at = now + wait;

        if let Some(limit) = policy.timeout {
            let elapsed = now.saturating_duration_since(since);
            if elapsed >= limit {
                return Err(());
            }
            let remaining = limit - elapsed;
            return Ok(wait.min(remaining).max(Duration::from_millis(1)));
        }
        Ok(wait)
    }

    /// Record an outage observed outside a single-flight probe (e.g. proactive
    /// per-volume reopen) and return the next wait duration or timeout.
    fn record_unhealthy(&self, policy: &SharedRetryPolicy) -> std::result::Result<Duration, ()> {
        let mut inner = lock_unpoison(&self.inner);
        let now = Instant::now();
        let since = *inner.unhealthy_since.get_or_insert(now);
        self.recovering.store(true, Ordering::Release);

        let wait = if now < inner.next_probe_at {
            inner.next_probe_at.saturating_duration_since(now)
        } else {
            let w = inner.backoff;
            inner.backoff = (inner.backoff * 2).min(REOPEN_BACKOFF_MAX);
            inner.next_probe_at = now + w;
            w
        };
        if let Some(limit) = policy.timeout {
            let elapsed = now.saturating_duration_since(since);
            if elapsed >= limit {
                return Err(());
            }
            return Ok(wait.min(limit - elapsed).max(Duration::from_millis(1)));
        }
        Ok(wait.max(Duration::from_millis(1)))
    }
}

struct SharedMountState {
    path: PathBuf,
    fingerprint: MountFingerprint,
    policy: SharedRetryPolicy,
    mount_gen: AtomicU64,
    dir_slot: RwLock<DirSlot>,
    reopen_lock: Mutex<()>,
    recovery: RecoveryState,
    #[cfg(test)]
    test_override: Mutex<TestMountOverride>,
}

impl SharedMountState {
    fn open(path: PathBuf, policy: SharedRetryPolicy) -> io::Result<Self> {
        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC;
        let deadline = policy.effective_deadline();
        let mut backoff = REOPEN_BACKOFF;
        let mut stale_kind = StaleStartupKind::None;
        let (canonical_path, fd, st, fingerprint) = loop {
            let opened = match open_path(&path, flags, 0) {
                Ok(fd) => fd,
                Err(err)
                    if !policy.is_fast_fail()
                        && (is_stale_io(&err)
                            || (stale_kind.is_stale() && is_dir_open_wait(&err))) =>
                {
                    if stale_kind.record(&err) {
                        observe::warn(format_args!(
                            "shared directory {} is stale at startup ({}), waiting for remount",
                            path.display(),
                            err
                        ));
                    }
                    policy.sleep_or_abort(backoff, deadline)?;
                    backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                    continue;
                }
                Err(err) => return Err(err),
            };
            let st = match fstat_fd(opened.as_raw_fd()) {
                Ok(st) => st,
                Err(err)
                    if !policy.is_fast_fail()
                        && (is_stale_io(&err)
                            || (stale_kind.is_stale() && is_transient_io(&err))) =>
                {
                    if stale_kind.record(&err) {
                        observe::warn(format_args!(
                            "shared directory {} is stale at startup ({}), waiting for remount",
                            path.display(),
                            err
                        ));
                    }
                    policy.sleep_or_abort(backoff, deadline)?;
                    backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                    continue;
                }
                Err(err) => return Err(err),
            };
            check_fd_type(&st, true)?;
            let fingerprint = match MountFingerprint::from_dirfd(opened.as_raw_fd()) {
                Ok(fp) => fp,
                Err(err)
                    if !policy.is_fast_fail()
                        && (is_stale_io(&err)
                            || (stale_kind.is_stale() && is_transient_io(&err))) =>
                {
                    if stale_kind.record(&err) {
                        observe::warn(format_args!(
                            "shared directory {} is stale at startup ({}), waiting for remount",
                            path.display(),
                            err
                        ));
                    }
                    policy.sleep_or_abort(backoff, deadline)?;
                    backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                    continue;
                }
                Err(err) => return Err(err),
            };
            if !stale_kind.accepts(&fingerprint) {
                // The stale mount was detached (e.g. `fusermount -uz`) and the
                // replacement remote/FUSE mount is not up yet. Do not latch onto
                // the bare or bind-mounted underlying local directory.
                policy.sleep_or_abort(backoff, deadline)?;
                backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                continue;
            }
            let canonical_path = match std::fs::canonicalize(&path) {
                Ok(p) => p,
                Err(err)
                    if !policy.is_fast_fail()
                        && (is_stale_io(&err)
                            || (stale_kind.is_stale() && is_dir_open_wait(&err))) =>
                {
                    if stale_kind.record(&err) {
                        observe::warn(format_args!(
                            "shared directory {} is stale at startup ({}), waiting for remount",
                            path.display(),
                            err
                        ));
                    }
                    policy.sleep_or_abort(backoff, deadline)?;
                    backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                    continue;
                }
                Err(err) => return Err(err),
            };
            if stale_kind.is_stale() {
                observe::warn(format_args!(
                    "shared directory {} remounted at startup (dev {}, mnt_id {:?})",
                    canonical_path.display(),
                    st.st_dev,
                    fingerprint.initial_mnt_id
                ));
            }
            break (canonical_path, opened, st, fingerprint);
        };
        let mnt_id = fingerprint.initial_mnt_id;
        Ok(Self {
            path: canonical_path,
            fingerprint,
            policy,
            mount_gen: AtomicU64::new(1),
            dir_slot: RwLock::new(DirSlot {
                fd: Arc::new(fd),
                epoch: 1,
                mount_gen: 1,
                mnt_id,
                dev: st.st_dev as u64,
                ino: st.st_ino as u64,
            }),
            reopen_lock: Mutex::new(()),
            recovery: RecoveryState::new(),
            #[cfg(test)]
            test_override: Mutex::new(TestMountOverride::default()),
        })
    }

    #[inline]
    fn current_mount_gen(&self) -> u64 {
        self.mount_gen.load(Ordering::Acquire)
    }

    fn current_dir(&self) -> DirSlot {
        read_unpoison(&self.dir_slot).clone()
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

    /// Re-open `self.path` by path (never via the cached `dirfd`, which stays
    /// pinned to a detached mount after `umount -l`), verify mount health, and
    /// update `dir_slot` on recovery or remount.
    fn refresh_dir(
        &self,
        seen_epoch: u64,
        force_probe: bool,
    ) -> std::result::Result<DirSlot, RefreshError> {
        let _reopen_guard = lock_unpoison(&self.reopen_lock);
        let cur = read_unpoison(&self.dir_slot).clone();
        if !force_probe && cur.epoch != seen_epoch {
            return Ok(cur);
        }

        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC;
        let opened = match open_path(&self.path, flags, 0) {
            Ok(fd) => fd,
            Err(err) if is_dir_open_wait(&err) => return Err(RefreshError::Transient(err)),
            Err(err) => return Err(RefreshError::Fatal(err)),
        };
        let st = match fstat_fd(opened.as_raw_fd()) {
            Ok(st) => st,
            Err(err) if is_transient_io(&err) => return Err(RefreshError::Transient(err)),
            Err(err) => return Err(RefreshError::Fatal(err)),
        };
        let health = match self.classify_opened_dir(opened.as_raw_fd(), cur.mnt_id, cur.dev) {
            Ok(h) => h,
            Err(err) if is_transient_io(&err) => return Err(RefreshError::Transient(err)),
            Err(err) => return Err(RefreshError::Fatal(err)),
        };

        let (new_mnt_id, new_dev, new_mount_gen) = match health {
            MountHealth::Unmounted => return Err(RefreshError::Unmounted),
            MountHealth::SameMount { mnt_id, dev } => {
                if st.st_ino as u64 != cur.ino {
                    return Err(RefreshError::Fatal(io::Error::other(
                        "shared path identity changed",
                    )));
                }
                (mnt_id, dev, cur.mount_gen)
            }
            MountHealth::Remounted { mnt_id, dev } => {
                let next_gen = cur.mount_gen.wrapping_add(1).max(1);
                observe::warn(format_args!(
                    "shared directory {} remount detected (mount_gen {} -> {}, dev {} -> {}, mnt_id {:?} -> {:?})",
                    self.path.display(),
                    cur.mount_gen,
                    next_gen,
                    cur.dev,
                    dev,
                    cur.mnt_id,
                    mnt_id
                ));
                (mnt_id, dev, next_gen)
            }
        };

        let mut slot = write_unpoison(&self.dir_slot);
        slot.fd = Arc::new(opened);
        slot.epoch = slot.epoch.wrapping_add(1);
        slot.mount_gen = new_mount_gen;
        slot.mnt_id = new_mnt_id;
        slot.dev = new_dev;
        slot.ino = st.st_ino as u64;
        self.mount_gen.store(new_mount_gen, Ordering::Release);
        Ok(slot.clone())
    }

    /// Check whether `self.path` currently resolves to a healthy mount.
    fn is_mount_currently_healthy(&self) -> bool {
        let cur = self.current_dir();
        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC;
        let Ok(opened) = open_path(&self.path, flags, 0) else {
            return false;
        };
        matches!(
            self.classify_opened_dir(opened.as_raw_fd(), cur.mnt_id, cur.dev),
            Ok(MountHealth::SameMount { .. } | MountHealth::Remounted { .. })
        )
    }

    fn with_dir_fd<T>(
        &self,
        retry_enoent_if_unhealthy: bool,
        mut op: impl FnMut(RawFd) -> io::Result<T>,
    ) -> io::Result<(T, DirSlot)> {
        let deadline = self.policy.control_plane_deadline();
        let mut backoff = REOPEN_BACKOFF;
        let mut fast_reopened = false;
        let mut spins = 0u32;
        let mut healthy_eio = 0u32;
        let mut same_mount_retries = 0u32;

        loop {
            let dir = self.current_dir();
            match op(dir.fd.as_raw_fd()) {
                Ok(val) => {
                    self.recovery.mark_healthy();
                    return Ok((val, dir));
                }
                Err(err) => {
                    if self.policy.is_fast_fail() {
                        if !fast_reopened && is_stale_io(&err) {
                            fast_reopened = true;
                            if self.refresh_dir(dir.epoch, false).is_ok() {
                                continue;
                            }
                        }
                        return Err(err);
                    }

                    let is_enoent = err.raw_os_error() == Some(libc::ENOENT);
                    if is_enoent {
                        if !retry_enoent_if_unhealthy {
                            return Err(err);
                        }
                        if must_fail_fast() {
                            return Err(err);
                        }
                        // Confirm whether the directory is actually unmounted or remounted.
                        match self.refresh_dir(dir.epoch, true) {
                            Ok(refreshed) if refreshed.mount_gen != dir.mount_gen => {
                                // Remounted right before our openat; retry immediately on new mount.
                                self.recovery.mark_healthy();
                                healthy_eio = 0;
                                same_mount_retries = 0;
                                continue;
                            }
                            Ok(_) => {
                                // Mount is confirmed healthy and unchanged; ENOENT is real.
                                self.recovery.mark_healthy();
                                return Err(err);
                            }
                            Err(RefreshError::Unmounted | RefreshError::Transient(_)) => {
                                let _ = self.recovery.record_unhealthy(&self.policy);
                                self.policy.sleep_or_abort(backoff, deadline)?;
                                backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                                continue;
                            }
                            Err(RefreshError::Fatal(fatal)) => return Err(fatal),
                        }
                    }

                    if !is_transient_io(&err) {
                        return Err(err);
                    }
                    if must_fail_fast() {
                        return Err(err);
                    }

                    if self.policy.is_stopped() {
                        return Err(io::Error::from_raw_os_error(libc::EIO));
                    }
                    if let Some(limit) = deadline {
                        if Instant::now() >= limit {
                            return Err(io::Error::from_raw_os_error(libc::EIO));
                        }
                    }

                    let is_eio = err.raw_os_error() == Some(libc::EIO);
                    if (is_eio && healthy_eio >= HEALTHY_EIO_RETRIES)
                        || same_mount_retries >= HEALTHY_SAME_MOUNT_RETRIES
                    {
                        return Err(err);
                    }

                    match self.refresh_dir(dir.epoch, spins > 0 || is_eio) {
                        Ok(refreshed) => {
                            self.recovery.mark_healthy();
                            if refreshed.mount_gen != dir.mount_gen {
                                healthy_eio = 0;
                                same_mount_retries = 0;
                                spins = 0;
                                backoff = REOPEN_BACKOFF;
                            } else {
                                same_mount_retries += 1;
                                if is_eio {
                                    healthy_eio += 1;
                                }
                                spins += 1;
                                if spins > 1 {
                                    self.policy.sleep_or_abort(backoff, deadline)?;
                                    backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                                }
                            }
                        }
                        Err(RefreshError::Unmounted | RefreshError::Transient(_)) => {
                            healthy_eio = 0;
                            same_mount_retries = 0;
                            let _ = self.recovery.record_unhealthy(&self.policy);
                            self.policy.sleep_or_abort(backoff, deadline)?;
                            backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                        }
                        Err(RefreshError::Fatal(fatal)) => return Err(fatal),
                    }
                }
            }
        }
    }

    #[cfg(test)]
    fn poison_dir(&self) -> io::Result<()> {
        let fd = open_path(&self.path, libc::O_PATH | libc::O_CLOEXEC, 0)?;
        let mut slot = write_unpoison(&self.dir_slot);
        slot.fd = Arc::new(fd);
        slot.epoch = slot.epoch.wrapping_add(1);
        Ok(())
    }

    #[cfg(test)]
    fn set_test_unmounted(&self, unmounted: bool) {
        lock_unpoison(&self.test_override).unmounted = unmounted;
    }

    #[cfg(test)]
    fn set_test_remount(&self, fake_mnt_id: u64, fake_dev: u64) {
        let mut ov = lock_unpoison(&self.test_override);
        ov.unmounted = false;
        ov.remount_id = Some((fake_mnt_id, fake_dev));
    }
}

#[derive(Clone)]
struct VolumeHeaderIdentity {
    info: CubestorInfo,
    min_len: u64,
}

struct VolSlot {
    fd: Arc<OwnedFd>,
    epoch: u64,
    mount_gen: u64,
    dev: u64,
    ino: u64,
}

/// In-process shared directory. This is the production path for a POSIX
/// directory, including one backed by JuiceFS.
pub struct DirectoryShared {
    mount: Arc<SharedMountState>,
}

/// One file in a [`DirectoryShared`] directory.
pub struct DirectoryVolume {
    mount: Arc<SharedMountState>,
    name: String,
    reopen_flags: i32,
    slot: RwLock<VolSlot>,
    mount_gen: AtomicU64,
    exclusive: AtomicBool,
    identity: RwLock<Option<VolumeHeaderIdentity>>,
}

impl DirectoryShared {
    /// Open `dir` with the fast-fail retry policy (used by `cubestorcli` and
    /// `reclaim`).
    pub fn open(dir: &Path) -> Result<Self> {
        Self::open_with_policy(dir, SharedRetryPolicy::fast_fail())
    }

    /// Open `dir` with an explicit retry policy (e.g. daemon infinite wait or
    /// bounded timeout with shutdown cancellation).
    pub fn open_with_policy(dir: &Path, policy: SharedRetryPolicy) -> Result<Self> {
        let mount = SharedMountState::open(dir.to_path_buf(), policy)
            .map_err(|e| Error::from_io(&format!("open {}", dir.display()), e))?;
        Ok(Self {
            mount: Arc::new(mount),
        })
    }

    pub fn mount_fingerprint(&self) -> &MountFingerprint {
        &self.mount.fingerprint
    }

    pub fn canonical_path(&self) -> &Path {
        &self.mount.path
    }

    /// Open `name` inside this directory. `flags` are passed to `openat`.
    pub fn open_file(&self, name: &str, flags: i32, mode: u32) -> io::Result<DirectoryVolume> {
        if !valid_storage_name(name) {
            return Err(io::Error::from_raw_os_error(libc::EINVAL));
        }
        let is_create = (flags & libc::O_CREAT) != 0;
        let ((fd, st), dir_snap) = self.mount.with_dir_fd(!is_create, |dirfd| {
            let fd = openat_fd(dirfd, name, flags, mode)?;
            let st = fstat_fd(fd.as_raw_fd())?;
            Ok((fd, st))
        })?;
        check_fd_type(&st, false)?;
        let reopen_flags = flags & !(libc::O_CREAT | libc::O_EXCL | libc::O_TRUNC);
        Ok(DirectoryVolume {
            mount: Arc::clone(&self.mount),
            name: name.to_string(),
            reopen_flags,
            slot: RwLock::new(VolSlot {
                fd: Arc::new(fd),
                epoch: 1,
                mount_gen: dir_snap.mount_gen,
                dev: st.st_dev as u64,
                ino: st.st_ino as u64,
            }),
            mount_gen: AtomicU64::new(dir_snap.mount_gen),
            exclusive: AtomicBool::new(false),
            identity: RwLock::new(None),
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
        let dir = self.mount.current_dir();
        renameat_noreplace(dir.fd.as_raw_fd(), Path::new(src), Path::new(dst))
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
        Ok(Box::new(volume))
    }

    fn list_volumes(&self) -> Result<Vec<String>> {
        let mut names = Vec::new();
        // Opening "." via `openat` creates an independent directory fd with its
        // own cursor so repeated or concurrent listings do not interfere.
        let (owned, _) = self
            .mount
            .with_dir_fd(false, |dirfd| {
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
        let stat_result = self.mount.with_dir_fd(false, |dirfd| {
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
        let unlink_result = self.mount.with_dir_fd(false, |dirfd| {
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
        self.mount
            .with_dir_fd(false, |dirfd| loop {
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
            .map(|_| ())
            .map_err(|e| Error::from_io("fsync shared directory", e))
    }
}

enum VolumeReopenResult {
    ReopenedSameMount,
    ReopenedRemount,
    WaitUnhealthy,
    WaitTransient(io::Error),
    /// Per-volume transient error (e.g. `EIO`) observed while the shared mount
    /// or external store itself remains healthy; counted against healthy retry
    /// caps without poisoning global `RecoveryState`.
    HealthyTransient(io::Error),
    HealthyMissing,
    Fatal(io::Error),
}

impl DirectoryVolume {
    fn current(&self) -> (Arc<OwnedFd>, u64, u64) {
        let slot = read_unpoison(&self.slot);
        (Arc::clone(&slot.fd), slot.epoch, slot.mount_gen)
    }

    pub fn as_raw_fd(&self) -> RawFd {
        self.current().0.as_raw_fd()
    }

    pub fn into_fd(self) -> OwnedFd {
        let path = self.mount.path.join(&self.name);
        let flags = self.reopen_flags;
        let slot = self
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

    fn classify_volume_transient(&self, err: io::Error) -> VolumeReopenResult {
        if is_stale_io(&err) || !self.mount.is_mount_currently_healthy() {
            VolumeReopenResult::WaitUnhealthy
        } else if err.raw_os_error() == Some(libc::EIO) {
            VolumeReopenResult::HealthyTransient(err)
        } else {
            VolumeReopenResult::WaitTransient(err)
        }
    }

    fn verify_remount_header(
        &self,
        fd: RawFd,
        st: &libc::stat,
    ) -> std::result::Result<(), VolumeReopenResult> {
        let expected = read_unpoison(&self.identity).clone();
        let Some(expected) = expected else {
            return Ok(());
        };
        if (st.st_size as u64) < expected.min_len {
            return Err(VolumeReopenResult::Fatal(io::Error::other(
                "shared path identity changed",
            )));
        }
        let reopened = match read_header(fd) {
            Ok(info) => info,
            Err(err) => {
                let io_err = io::Error::from_raw_os_error(err.errno);
                if matches!(err.code, Some(crate::ErrorCode::VolumeCorrupt)) {
                    return Err(VolumeReopenResult::Fatal(io::Error::other(
                        "shared path identity changed",
                    )));
                }
                if is_transient_io(&io_err) {
                    return Err(self.classify_volume_transient(io_err));
                }
                return Err(VolumeReopenResult::Fatal(io::Error::other(
                    "shared path identity changed",
                )));
            }
        };
        if overlay_pair_mismatch(&expected.info, &reopened).is_some()
            || reopened.name != expected.info.name
            || reopened.uuid != expected.info.uuid
        {
            return Err(VolumeReopenResult::Fatal(io::Error::other(
                "shared path identity changed",
            )));
        }
        Ok(())
    }

    fn try_reopen(
        &self,
        seen_epoch: u64,
        force_dir_probe: bool,
        replace_same_mount_fd: bool,
    ) -> VolumeReopenResult {
        let cur_dir = self.mount.current_dir();
        let dir_snap = match self.mount.refresh_dir(cur_dir.epoch, force_dir_probe) {
            Ok(snap) => snap,
            Err(RefreshError::Unmounted) => return VolumeReopenResult::WaitUnhealthy,
            Err(RefreshError::Transient(err)) => return VolumeReopenResult::WaitTransient(err),
            Err(RefreshError::Fatal(err)) => return VolumeReopenResult::Fatal(err),
        };

        let opened = match openat_fd(dir_snap.fd.as_raw_fd(), &self.name, self.reopen_flags, 0) {
            Ok(fd) => fd,
            Err(err) if err.raw_os_error() == Some(libc::ENOENT) => {
                // Re-verify mount health immediately after ENOENT to avoid
                // mistaking a mid-unmount empty directory for volume deletion.
                if !self.mount.is_mount_currently_healthy() {
                    return VolumeReopenResult::WaitUnhealthy;
                }
                return VolumeReopenResult::HealthyMissing;
            }
            Err(err) if is_transient_io(&err) => return self.classify_volume_transient(err),
            Err(err) => return VolumeReopenResult::Fatal(err),
        };

        let st = match fstat_fd(opened.as_raw_fd()) {
            Ok(st) => st,
            Err(err) if is_transient_io(&err) => return self.classify_volume_transient(err),
            Err(err) => return VolumeReopenResult::Fatal(err),
        };
        if let Err(err) = check_fd_type(&st, false) {
            return VolumeReopenResult::Fatal(err);
        }

        let (expected_dev, expected_ino, prev_mount_gen) = {
            let slot = read_unpoison(&self.slot);
            (slot.dev, slot.ino, slot.mount_gen)
        };
        let remounted = dir_snap.mount_gen != prev_mount_gen;
        if remounted {
            // FUSE filesystems (and remounted object-backed FUSE mounts) may
            // reassign synthetic inode numbers across remounts. When the volume
            // header identity is pinned, validate the volume via its Cubestor
            // header (name, UUID, layout, min_len) rather than rejecting a
            // changed `st_ino`; fall back to `st_ino` only for unpinned handles.
            if read_unpoison(&self.identity).is_none() && st.st_ino as u64 != expected_ino {
                return VolumeReopenResult::Fatal(io::Error::other("shared path identity changed"));
            }
            if let Err(res) = self.verify_remount_header(opened.as_raw_fd(), &st) {
                return res;
            }
        } else {
            if st.st_dev as u64 != expected_dev || st.st_ino as u64 != expected_ino {
                return VolumeReopenResult::Fatal(io::Error::other("shared path identity changed"));
            }
            if !replace_same_mount_fd {
                // Mount and file identity are unchanged and the caller's error
                // was not a stale descriptor; avoid taking the slot write lock.
                return VolumeReopenResult::ReopenedSameMount;
            }
        }

        let mut slot = write_unpoison(&self.slot);
        if slot.epoch != seen_epoch {
            return if remounted {
                VolumeReopenResult::ReopenedRemount
            } else {
                VolumeReopenResult::ReopenedSameMount
            };
        }
        if self.exclusive.load(Ordering::Acquire) {
            let old = slot.fd.as_raw_fd();
            // flock is per open file description and does not follow the new fd.
            let _ = unsafe { libc::flock(old, libc::LOCK_UN) };
            if unsafe { libc::flock(opened.as_raw_fd(), libc::LOCK_EX) } != 0 {
                let err = io::Error::last_os_error();
                let _ = unsafe { libc::flock(old, libc::LOCK_EX) };
                if is_transient_io(&err) {
                    return self.classify_volume_transient(err);
                }
                return VolumeReopenResult::Fatal(err);
            }
        }
        slot.fd = Arc::new(opened);
        slot.epoch = slot.epoch.wrapping_add(1);
        slot.mount_gen = dir_snap.mount_gen;
        slot.dev = st.st_dev as u64;
        slot.ino = st.st_ino as u64;
        self.mount_gen.store(dir_snap.mount_gen, Ordering::Release);
        if remounted {
            VolumeReopenResult::ReopenedRemount
        } else {
            VolumeReopenResult::ReopenedSameMount
        }
    }

    fn wait_or_defer(&self, wait: Duration, deadline: Option<Instant>) -> io::Result<()> {
        if can_defer() {
            return Err(Error::throttle_io(wait));
        }
        self.mount.policy.sleep_or_abort(wait, deadline)
    }

    fn with_vol_fd<T>(&self, mut op: impl FnMut(RawFd) -> io::Result<T>) -> io::Result<T> {
        let policy = &self.mount.policy;
        let deadline = policy.effective_deadline();
        let mut backoff = REOPEN_BACKOFF;
        let mut fast_reopened = false;
        let mut spins = 0u32;
        let mut healthy_enoent = 0u32;
        let mut healthy_eio = 0u32;
        let mut same_mount_retries = 0u32;

        loop {
            if !policy.is_fast_fail() && self.mount.recovery.is_recovering() {
                if policy.is_stopped() || must_fail_fast() {
                    return Err(io::Error::from_raw_os_error(libc::EIO));
                }
                if let Some(limit) = deadline {
                    if !can_defer() && Instant::now() >= limit {
                        return Err(io::Error::from_raw_os_error(libc::EIO));
                    }
                }
                match self.mount.recovery.try_begin_probe(policy) {
                    ProbeDecision::TimedOut => {
                        return Err(io::Error::from_raw_os_error(libc::EIO));
                    }
                    ProbeDecision::Wait(wait) => {
                        self.wait_or_defer(wait, deadline)?;
                        continue;
                    }
                    ProbeDecision::RunProbe(probe) => {
                        let (_, epoch, _) = self.current();
                        match self.try_reopen(epoch, true, true) {
                            VolumeReopenResult::ReopenedRemount => {
                                probe.mark_healthy();
                                healthy_enoent = 0;
                                healthy_eio = 0;
                                same_mount_retries = 0;
                                spins = 0;
                                backoff = REOPEN_BACKOFF;
                                continue;
                            }
                            VolumeReopenResult::ReopenedSameMount => {
                                probe.mark_healthy();
                                healthy_enoent = 0;
                                continue;
                            }
                            VolumeReopenResult::WaitUnhealthy
                            | VolumeReopenResult::WaitTransient(_) => {
                                healthy_enoent = 0;
                                healthy_eio = 0;
                                same_mount_retries = 0;
                                let Ok(wait) = probe.mark_failed(policy) else {
                                    return Err(io::Error::from_raw_os_error(libc::EIO));
                                };
                                self.wait_or_defer(wait, deadline)?;
                                continue;
                            }
                            VolumeReopenResult::HealthyTransient(reopen_err) => {
                                probe.mark_healthy();
                                healthy_enoent = 0;
                                same_mount_retries += 1;
                                let reopen_is_eio = reopen_err.raw_os_error() == Some(libc::EIO);
                                if reopen_is_eio {
                                    healthy_eio += 1;
                                }
                                if (reopen_is_eio && healthy_eio >= HEALTHY_EIO_RETRIES)
                                    || same_mount_retries >= HEALTHY_SAME_MOUNT_RETRIES
                                {
                                    return Err(reopen_err);
                                }
                                policy.sleep_or_abort(backoff, deadline)?;
                                backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                                continue;
                            }
                            VolumeReopenResult::HealthyMissing => {
                                probe.mark_healthy();
                                healthy_enoent += 1;
                                if healthy_enoent >= HEALTHY_ENOENT_CONFIRMATIONS {
                                    return Err(io::Error::from_raw_os_error(libc::EIO));
                                }
                                policy.sleep_or_abort(backoff, deadline)?;
                                backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                                continue;
                            }
                            VolumeReopenResult::Fatal(err) => {
                                probe.mark_healthy();
                                return Err(err);
                            }
                        }
                    }
                }
            }

            let (fd, epoch, vol_mount_gen) = self.current();
            // If another volume or directory operation already detected a
            // remount, switch this descriptor proactively before issuing I/O.
            if vol_mount_gen != self.mount.current_mount_gen() && !policy.is_fast_fail() {
                if must_fail_fast() {
                    return Err(io::Error::from_raw_os_error(libc::EIO));
                }
                match self.try_reopen(epoch, false, true) {
                    VolumeReopenResult::ReopenedRemount | VolumeReopenResult::ReopenedSameMount => {
                        continue;
                    }
                    VolumeReopenResult::WaitUnhealthy | VolumeReopenResult::WaitTransient(_) => {
                        let Ok(wait) = self.mount.recovery.record_unhealthy(policy) else {
                            return Err(io::Error::from_raw_os_error(libc::EIO));
                        };
                        self.wait_or_defer(wait, deadline)?;
                        continue;
                    }
                    VolumeReopenResult::HealthyTransient(reopen_err) => {
                        self.mount.recovery.mark_healthy();
                        healthy_enoent = 0;
                        same_mount_retries += 1;
                        let reopen_is_eio = reopen_err.raw_os_error() == Some(libc::EIO);
                        if reopen_is_eio {
                            healthy_eio += 1;
                        }
                        if (reopen_is_eio && healthy_eio >= HEALTHY_EIO_RETRIES)
                            || same_mount_retries >= HEALTHY_SAME_MOUNT_RETRIES
                        {
                            return Err(reopen_err);
                        }
                        policy.sleep_or_abort(backoff, deadline)?;
                        backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                        continue;
                    }
                    VolumeReopenResult::HealthyMissing => {
                        healthy_enoent += 1;
                        if healthy_enoent >= HEALTHY_ENOENT_CONFIRMATIONS {
                            return Err(io::Error::from_raw_os_error(libc::EIO));
                        }
                        policy.sleep_or_abort(backoff, deadline)?;
                        backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                        continue;
                    }
                    VolumeReopenResult::Fatal(err) => return Err(err),
                }
            }

            match op(fd.as_raw_fd()) {
                Ok(value) => {
                    self.mount.recovery.mark_healthy();
                    return Ok(value);
                }
                Err(err) => {
                    if policy.is_fast_fail() {
                        if !fast_reopened && is_stale_io(&err) {
                            fast_reopened = true;
                            match self.try_reopen(epoch, true, true) {
                                VolumeReopenResult::ReopenedRemount
                                | VolumeReopenResult::ReopenedSameMount => continue,
                                VolumeReopenResult::Fatal(fatal) => return Err(fatal),
                                VolumeReopenResult::HealthyMissing => {
                                    return Err(io::Error::from_raw_os_error(libc::ENOENT));
                                }
                                VolumeReopenResult::WaitTransient(reopen_err)
                                | VolumeReopenResult::HealthyTransient(reopen_err) => {
                                    return Err(reopen_err);
                                }
                                VolumeReopenResult::WaitUnhealthy => return Err(err),
                            }
                        }
                        return Err(err);
                    }

                    if !is_transient_io(&err) {
                        return Err(err);
                    }
                    if must_fail_fast() {
                        return Err(err);
                    }
                    if policy.is_stopped() {
                        return Err(io::Error::from_raw_os_error(libc::EIO));
                    }
                    if let Some(limit) = deadline {
                        if !can_defer() && Instant::now() >= limit {
                            return Err(io::Error::from_raw_os_error(libc::EIO));
                        }
                    }

                    // If another thread already flagged the mount as recovering,
                    // join the shared single-flight probe instead of piling onto
                    // `reopen_lock`.
                    if self.mount.recovery.is_recovering() {
                        continue;
                    }

                    let is_eio = err.raw_os_error() == Some(libc::EIO);
                    if (is_eio && healthy_eio >= HEALTHY_EIO_RETRIES)
                        || same_mount_retries >= HEALTHY_SAME_MOUNT_RETRIES
                    {
                        return Err(err);
                    }

                    match self.try_reopen(epoch, true, is_stale_io(&err)) {
                        VolumeReopenResult::ReopenedRemount => {
                            self.mount.recovery.mark_healthy();
                            healthy_enoent = 0;
                            healthy_eio = 0;
                            same_mount_retries = 0;
                            spins = 0;
                            backoff = REOPEN_BACKOFF;
                        }
                        VolumeReopenResult::ReopenedSameMount => {
                            self.mount.recovery.mark_healthy();
                            healthy_enoent = 0;
                            same_mount_retries += 1;
                            if is_eio {
                                healthy_eio += 1;
                            }
                            spins += 1;
                            if spins > 1 {
                                policy.sleep_or_abort(backoff, deadline)?;
                                backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                            }
                        }
                        VolumeReopenResult::WaitUnhealthy
                        | VolumeReopenResult::WaitTransient(_) => {
                            healthy_enoent = 0;
                            healthy_eio = 0;
                            same_mount_retries = 0;
                            let Ok(wait) = self.mount.recovery.record_unhealthy(policy) else {
                                return Err(io::Error::from_raw_os_error(libc::EIO));
                            };
                            self.wait_or_defer(wait, deadline)?;
                        }
                        VolumeReopenResult::HealthyTransient(reopen_err) => {
                            self.mount.recovery.mark_healthy();
                            healthy_enoent = 0;
                            same_mount_retries += 1;
                            let reopen_is_eio =
                                is_eio || reopen_err.raw_os_error() == Some(libc::EIO);
                            if reopen_is_eio {
                                healthy_eio += 1;
                            }
                            if (reopen_is_eio && healthy_eio >= HEALTHY_EIO_RETRIES)
                                || same_mount_retries >= HEALTHY_SAME_MOUNT_RETRIES
                            {
                                return Err(reopen_err);
                            }
                            policy.sleep_or_abort(backoff, deadline)?;
                            backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                        }
                        VolumeReopenResult::HealthyMissing => {
                            self.mount.recovery.mark_healthy();
                            healthy_enoent += 1;
                            if healthy_enoent >= HEALTHY_ENOENT_CONFIRMATIONS {
                                return Err(io::Error::from_raw_os_error(libc::EIO));
                            }
                            policy.sleep_or_abort(backoff, deadline)?;
                            backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                        }
                        VolumeReopenResult::Fatal(fatal) => return Err(fatal),
                    }
                }
            }
        }
    }

    fn lock_exclusive_inner(&self, nonblock: bool) -> io::Result<bool> {
        let flags = if nonblock {
            libc::LOCK_EX | libc::LOCK_NB
        } else {
            libc::LOCK_EX
        };
        let acquired = self.with_vol_fd(|fd| {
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

    fn unlock_inner(&self) -> io::Result<()> {
        self.exclusive.store(false, Ordering::Release);
        self.with_vol_fd(|fd| {
            if unsafe { libc::flock(fd, libc::LOCK_UN) } != 0 {
                return Err(io::Error::last_os_error());
            }
            Ok(())
        })
    }

    #[cfg(test)]
    fn poison(&self) -> io::Result<()> {
        // `O_PATH` is a live descriptor whose `pread` returns `EBADF`.
        let path = self.mount.path.join(&self.name);
        let fd = open_path(&path, libc::O_PATH | libc::O_CLOEXEC, 0)?;
        let mut slot = write_unpoison(&self.slot);
        slot.fd = Arc::new(fd);
        slot.epoch = slot.epoch.wrapping_add(1);
        Ok(())
    }
}

impl SharedVolume for DirectoryVolume {
    fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
        let mut hit_eof = false;
        let res = self.with_vol_fd(|fd| match pread_full_checked(fd, buf, offset) {
            Ok(()) => Ok(()),
            Err(PreadError::Eof) => {
                hit_eof = true;
                // Stop retrying immediately via a sentinel non-retryable error,
                // then translate back to `EIO` below to match `pread_full`.
                Err(io::Error::new(
                    io::ErrorKind::UnexpectedEof,
                    "unexpected EOF reading shared volume",
                ))
            }
            Err(PreadError::Io(err)) => Err(err),
        });
        if hit_eof {
            return Err(io::Error::from_raw_os_error(libc::EIO));
        }
        res
    }

    fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
        self.with_vol_fd(|fd| pwrite_full(fd, buf, offset))
    }

    fn get_size(&self) -> io::Result<u64> {
        self.with_vol_fd(|fd| Ok(fstat_fd(fd)?.st_size as u64))
    }

    fn sync_data(&self) -> io::Result<()> {
        self.with_vol_fd(fdatasync_fd)
    }

    fn file_id(&self) -> io::Result<Option<(u64, u64)>> {
        self.with_vol_fd(|fd| {
            let stat = fstat_fd(fd)?;
            Ok(Some((stat.st_dev as u64, stat.st_ino as u64)))
        })
    }

    fn pin_header_identity(&self, info: &CubestorInfo, min_len: u64) {
        *write_unpoison(&self.identity) = Some(VolumeHeaderIdentity {
            info: info.clone(),
            min_len,
        });
    }

    fn mount_generation(&self) -> u64 {
        self.mount_gen.load(Ordering::Acquire)
    }

    fn set_size(&self, size_bytes: u64) -> io::Result<()> {
        self.with_vol_fd(|fd| {
            // SAFETY: `fd` is a live open regular file descriptor for this call.
            if unsafe { libc::ftruncate(fd, size_bytes as libc::off_t) } != 0 {
                return Err(io::Error::last_os_error());
            }
            Ok(())
        })
    }

    fn lock_exclusive(&self, nonblock: bool) -> io::Result<bool> {
        self.lock_exclusive_inner(nonblock)
    }

    fn unlock(&self) -> io::Result<()> {
        self.unlock_inner()
    }

    fn zero_range(&self, offset: u64, len: u64) -> io::Result<()> {
        self.with_vol_fd(|fd| punch_hole_or_zero(fd, offset, len))
    }
}

/// Host-side recovery wrapper for external [`SharedStore`] implementations
/// (`.so` plugins and `gRPC` forwarders).
///
/// Applies [`SharedRetryPolicy`] (`shared-io-timeout` and [`ShutdownSignal`])
/// to read-only data-plane operations (`list_volumes`, `open_volume(_, false)`,
/// `read_at`, `get_size`), reopens failed read-only volume handles with header
/// identity verification, and bumps `mount_generation` so `CubestorState`
/// evicts stale shared metadata caches. Mutating namespace or write operations
/// are forwarded directly without replay.
pub struct RecoveringSharedStore {
    inner: Arc<dyn SharedStore>,
    policy: SharedRetryPolicy,
    recovery: Arc<RecoveryState>,
}

impl RecoveringSharedStore {
    pub fn new(inner: Arc<dyn SharedStore>, policy: SharedRetryPolicy) -> Self {
        Self {
            inner,
            policy,
            recovery: Arc::new(RecoveryState::new()),
        }
    }

    fn retry_readonly_op<T>(&self, mut op: impl FnMut() -> Result<T>) -> Result<T> {
        let deadline = self.policy.control_plane_deadline();
        let mut backoff = REOPEN_BACKOFF;
        let mut healthy_eio = 0u32;
        loop {
            match op() {
                Ok(val) => {
                    self.recovery.mark_healthy();
                    return Ok(val);
                }
                Err(err) => {
                    if self.policy.is_fast_fail() || must_fail_fast() {
                        return Err(err);
                    }
                    if self.policy.is_stopped() {
                        return Err(Error::eio(err.message));
                    }
                    if !is_transient_errno(err.errno) {
                        return Err(err);
                    }
                    if is_mount_outage_errno(err.errno) {
                        healthy_eio = 0;
                        let _ = self.recovery.record_unhealthy(&self.policy);
                    } else if err.errno == libc::EIO {
                        healthy_eio += 1;
                        if healthy_eio > HEALTHY_EIO_RETRIES {
                            return Err(err);
                        }
                    }
                    if self.policy.sleep_or_abort(backoff, deadline).is_err() {
                        return Err(Error::eio(err.message));
                    }
                    backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                }
            }
        }
    }
}

impl SharedStore for RecoveringSharedStore {
    fn capabilities(&self) -> SharedCapabilities {
        self.inner.capabilities()
    }

    fn open_volume(&self, name: &str, writable: bool) -> Result<Box<dyn SharedVolume>> {
        if writable {
            return self.inner.open_volume(name, true);
        }
        let vol = self.retry_readonly_op(|| self.inner.open_volume(name, false))?;
        Ok(Box::new(RecoveringSharedVolume {
            store: Arc::clone(&self.inner),
            policy: self.policy.clone(),
            recovery: Arc::clone(&self.recovery),
            name: name.to_string(),
            slot: RwLock::new(RecoveringVolSlot {
                vol: Arc::new(vol),
                epoch: 1,
            }),
            reopen_lock: Mutex::new(()),
            mount_gen: AtomicU64::new(1),
            identity: RwLock::new(None),
        }))
    }

    fn list_volumes(&self) -> Result<Vec<String>> {
        self.retry_readonly_op(|| self.inner.list_volumes())
    }

    fn create_volume(&self, name: &str, len: u64) -> Result<Box<dyn SharedVolume>> {
        self.inner.create_volume(name, len)
    }

    fn remove_volume(&self, name: &str) -> Result<bool> {
        self.inner.remove_volume(name)
    }

    fn clone_volume(&self, src: &str, dst: &str) -> Result<()> {
        self.inner.clone_volume(src, dst)
    }

    fn supports_rename_noreplace(&self) -> bool {
        self.inner.supports_rename_noreplace()
    }

    fn rename_volume_noreplace(&self, src: &str, dst: &str) -> Result<()> {
        self.inner.rename_volume_noreplace(src, dst)
    }

    fn sync_namespace(&self) -> Result<()> {
        self.inner.sync_namespace()
    }
}

struct RecoveringVolSlot {
    vol: Arc<Box<dyn SharedVolume>>,
    epoch: u64,
}

struct RecoveringSharedVolume {
    store: Arc<dyn SharedStore>,
    policy: SharedRetryPolicy,
    recovery: Arc<RecoveryState>,
    name: String,
    slot: RwLock<RecoveringVolSlot>,
    reopen_lock: Mutex<()>,
    mount_gen: AtomicU64,
    identity: RwLock<Option<VolumeHeaderIdentity>>,
}

impl RecoveringSharedVolume {
    fn current(&self) -> (Arc<Box<dyn SharedVolume>>, u64) {
        let slot = read_unpoison(&self.slot);
        (Arc::clone(&slot.vol), slot.epoch)
    }

    fn classify_external_transient(err: io::Error) -> VolumeReopenResult {
        if err.raw_os_error() == Some(libc::EIO) {
            VolumeReopenResult::HealthyTransient(err)
        } else {
            VolumeReopenResult::WaitTransient(err)
        }
    }

    fn verify_reopen_header(
        &self,
        vol: &dyn SharedVolume,
    ) -> std::result::Result<(), VolumeReopenResult> {
        let expected = read_unpoison(&self.identity).clone();
        let Some(expected) = expected else {
            return Ok(());
        };
        let len = match vol.get_size() {
            Ok(len) => len,
            Err(err) if is_transient_io(&err) => {
                return Err(Self::classify_external_transient(err));
            }
            Err(err) => return Err(VolumeReopenResult::Fatal(err)),
        };
        if len < expected.min_len {
            return Err(VolumeReopenResult::Fatal(io::Error::other(
                "shared path identity changed",
            )));
        }
        let reopened = match read_volume_header(vol) {
            Ok(info) => info,
            Err(err) => {
                if matches!(err.code, Some(crate::ErrorCode::VolumeCorrupt)) {
                    return Err(VolumeReopenResult::Fatal(io::Error::other(
                        "shared path identity changed",
                    )));
                }
                if is_transient_errno(err.errno) {
                    return Err(Self::classify_external_transient(
                        io::Error::from_raw_os_error(err.errno),
                    ));
                }
                return Err(VolumeReopenResult::Fatal(io::Error::other(
                    "shared path identity changed",
                )));
            }
        };
        if overlay_pair_mismatch(&expected.info, &reopened).is_some()
            || reopened.name != expected.info.name
            || reopened.uuid != expected.info.uuid
        {
            return Err(VolumeReopenResult::Fatal(io::Error::other(
                "shared path identity changed",
            )));
        }
        vol.pin_header_identity(&expected.info, expected.min_len);
        Ok(())
    }

    fn try_reopen(&self, seen_epoch: u64) -> VolumeReopenResult {
        let _reopen_guard = lock_unpoison(&self.reopen_lock);
        if read_unpoison(&self.slot).epoch != seen_epoch {
            return VolumeReopenResult::ReopenedSameMount;
        }
        let new_vol = match self.store.open_volume(&self.name, false) {
            Ok(vol) => vol,
            Err(err) if err.errno == libc::ENOENT => return VolumeReopenResult::HealthyMissing,
            Err(err) if is_transient_errno(err.errno) => {
                return Self::classify_external_transient(io::Error::from_raw_os_error(err.errno));
            }
            Err(err) => {
                return VolumeReopenResult::Fatal(io::Error::from_raw_os_error(err.errno));
            }
        };
        if let Err(res) = self.verify_reopen_header(new_vol.as_ref()) {
            return res;
        }
        let (_old_vol, next_gen) = {
            let mut slot = write_unpoison(&self.slot);
            if slot.epoch != seen_epoch {
                return VolumeReopenResult::ReopenedSameMount;
            }
            let old = std::mem::replace(&mut slot.vol, Arc::new(new_vol));
            slot.epoch = slot.epoch.wrapping_add(1);
            let next_gen = self
                .mount_gen
                .load(Ordering::Acquire)
                .wrapping_add(1)
                .max(1);
            self.mount_gen.store(next_gen, Ordering::Release);
            (old, next_gen)
        };
        observe::warn(format_args!(
            "shared external volume {} reopened after outage (mount_gen -> {})",
            self.name, next_gen
        ));
        VolumeReopenResult::ReopenedRemount
    }

    fn wait_or_defer(&self, wait: Duration, deadline: Option<Instant>) -> io::Result<()> {
        if can_defer() {
            return Err(Error::throttle_io(wait));
        }
        self.policy.sleep_or_abort(wait, deadline)
    }

    fn with_vol<T>(&self, mut op: impl FnMut(&dyn SharedVolume) -> io::Result<T>) -> io::Result<T> {
        let policy = &self.policy;
        let deadline = policy.effective_deadline();
        let mut backoff = REOPEN_BACKOFF;
        let mut fast_reopened = false;
        let mut spins = 0u32;
        let mut healthy_enoent = 0u32;
        let mut healthy_eio = 0u32;
        let mut healthy_reopens = 0u32;

        loop {
            if !policy.is_fast_fail() && self.recovery.is_recovering() {
                if policy.is_stopped() || must_fail_fast() {
                    return Err(io::Error::from_raw_os_error(libc::EIO));
                }
                if let Some(limit) = deadline {
                    if !can_defer() && Instant::now() >= limit {
                        return Err(io::Error::from_raw_os_error(libc::EIO));
                    }
                }
                match self.recovery.try_begin_probe(policy) {
                    ProbeDecision::TimedOut => {
                        return Err(io::Error::from_raw_os_error(libc::EIO));
                    }
                    ProbeDecision::Wait(wait) => {
                        self.wait_or_defer(wait, deadline)?;
                        continue;
                    }
                    ProbeDecision::RunProbe(probe) => {
                        let (_, epoch) = self.current();
                        match self.try_reopen(epoch) {
                            VolumeReopenResult::ReopenedRemount
                            | VolumeReopenResult::ReopenedSameMount => {
                                probe.mark_healthy();
                                healthy_enoent = 0;
                                healthy_eio = 0;
                                healthy_reopens = 0;
                                spins = 0;
                                backoff = REOPEN_BACKOFF;
                                continue;
                            }
                            VolumeReopenResult::WaitUnhealthy
                            | VolumeReopenResult::WaitTransient(_) => {
                                healthy_enoent = 0;
                                healthy_eio = 0;
                                healthy_reopens = 0;
                                let Ok(wait) = probe.mark_failed(policy) else {
                                    return Err(io::Error::from_raw_os_error(libc::EIO));
                                };
                                self.wait_or_defer(wait, deadline)?;
                                continue;
                            }
                            VolumeReopenResult::HealthyTransient(reopen_err) => {
                                probe.mark_healthy();
                                healthy_enoent = 0;
                                healthy_reopens += 1;
                                let reopen_is_eio = reopen_err.raw_os_error() == Some(libc::EIO);
                                if reopen_is_eio {
                                    healthy_eio += 1;
                                }
                                if (reopen_is_eio && healthy_eio >= HEALTHY_EIO_RETRIES)
                                    || healthy_reopens >= HEALTHY_SAME_MOUNT_RETRIES
                                {
                                    return Err(reopen_err);
                                }
                                policy.sleep_or_abort(backoff, deadline)?;
                                backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                                continue;
                            }
                            VolumeReopenResult::HealthyMissing => {
                                probe.mark_healthy();
                                healthy_enoent += 1;
                                if healthy_enoent >= HEALTHY_ENOENT_CONFIRMATIONS {
                                    return Err(io::Error::from_raw_os_error(libc::EIO));
                                }
                                policy.sleep_or_abort(backoff, deadline)?;
                                backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                                continue;
                            }
                            VolumeReopenResult::Fatal(err) => {
                                probe.mark_healthy();
                                return Err(err);
                            }
                        }
                    }
                }
            }

            let (vol, epoch) = self.current();
            match op(vol.as_ref().as_ref()) {
                Ok(value) => {
                    self.recovery.mark_healthy();
                    return Ok(value);
                }
                Err(err) => {
                    if policy.is_fast_fail() {
                        if !fast_reopened && is_stale_io(&err) {
                            fast_reopened = true;
                            match self.try_reopen(epoch) {
                                VolumeReopenResult::ReopenedRemount
                                | VolumeReopenResult::ReopenedSameMount => continue,
                                VolumeReopenResult::Fatal(fatal) => return Err(fatal),
                                VolumeReopenResult::HealthyMissing => {
                                    return Err(io::Error::from_raw_os_error(libc::ENOENT));
                                }
                                VolumeReopenResult::WaitTransient(reopen_err)
                                | VolumeReopenResult::HealthyTransient(reopen_err) => {
                                    return Err(reopen_err);
                                }
                                VolumeReopenResult::WaitUnhealthy => return Err(err),
                            }
                        }
                        return Err(err);
                    }

                    if policy.is_stopped() {
                        return Err(io::Error::from_raw_os_error(libc::EIO));
                    }
                    if !is_transient_io(&err) {
                        return Err(err);
                    }
                    if must_fail_fast() {
                        return Err(err);
                    }
                    if let Some(limit) = deadline {
                        if !can_defer() && Instant::now() >= limit {
                            return Err(io::Error::from_raw_os_error(libc::EIO));
                        }
                    }

                    if self.recovery.is_recovering() {
                        continue;
                    }

                    let is_eio = err.raw_os_error() == Some(libc::EIO);
                    if (is_eio && healthy_eio >= HEALTHY_EIO_RETRIES)
                        || healthy_reopens >= HEALTHY_SAME_MOUNT_RETRIES
                    {
                        return Err(err);
                    }

                    match self.try_reopen(epoch) {
                        VolumeReopenResult::ReopenedRemount
                        | VolumeReopenResult::ReopenedSameMount => {
                            self.recovery.mark_healthy();
                            healthy_enoent = 0;
                            healthy_reopens += 1;
                            if is_eio {
                                healthy_eio += 1;
                            }
                            spins += 1;
                            if spins > 1 {
                                policy.sleep_or_abort(backoff, deadline)?;
                                backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                            }
                        }
                        VolumeReopenResult::WaitUnhealthy
                        | VolumeReopenResult::WaitTransient(_) => {
                            healthy_enoent = 0;
                            healthy_eio = 0;
                            healthy_reopens = 0;
                            let Ok(wait) = self.recovery.record_unhealthy(policy) else {
                                return Err(io::Error::from_raw_os_error(libc::EIO));
                            };
                            self.wait_or_defer(wait, deadline)?;
                        }
                        VolumeReopenResult::HealthyTransient(reopen_err) => {
                            self.recovery.mark_healthy();
                            healthy_enoent = 0;
                            healthy_reopens += 1;
                            let reopen_is_eio =
                                is_eio || reopen_err.raw_os_error() == Some(libc::EIO);
                            if reopen_is_eio {
                                healthy_eio += 1;
                            }
                            if (reopen_is_eio && healthy_eio >= HEALTHY_EIO_RETRIES)
                                || healthy_reopens >= HEALTHY_SAME_MOUNT_RETRIES
                            {
                                return Err(reopen_err);
                            }
                            policy.sleep_or_abort(backoff, deadline)?;
                            backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                        }
                        VolumeReopenResult::HealthyMissing => {
                            self.recovery.mark_healthy();
                            healthy_enoent += 1;
                            if healthy_enoent >= HEALTHY_ENOENT_CONFIRMATIONS {
                                return Err(io::Error::from_raw_os_error(libc::EIO));
                            }
                            policy.sleep_or_abort(backoff, deadline)?;
                            backoff = (backoff * 2).min(REOPEN_BACKOFF_MAX);
                        }
                        VolumeReopenResult::Fatal(fatal) => return Err(fatal),
                    }
                }
            }
        }
    }
}

impl SharedVolume for RecoveringSharedVolume {
    fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
        let mut hit_eof = false;
        let res = self.with_vol(|vol| match vol.read_at(offset, buf) {
            Ok(()) => Ok(()),
            Err(err) if err.kind() == io::ErrorKind::UnexpectedEof => {
                hit_eof = true;
                Err(err)
            }
            Err(err) if err.raw_os_error() == Some(libc::EIO) && !self.policy.is_fast_fail() => {
                // External plugins report EOF as `EIO` over the v1 C ABI / gRPC.
                // Distinguish a genuine short read from a transient backend `EIO`.
                if let Ok(size) = vol.get_size() {
                    if offset.saturating_add(buf.len() as u64) > size {
                        hit_eof = true;
                        return Err(io::Error::new(
                            io::ErrorKind::UnexpectedEof,
                            "unexpected EOF reading shared volume",
                        ));
                    }
                }
                Err(err)
            }
            Err(err) => Err(err),
        });
        if hit_eof {
            return Err(io::Error::from_raw_os_error(libc::EIO));
        }
        res
    }

    fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
        self.current().0.write_at(offset, buf)
    }

    fn get_size(&self) -> io::Result<u64> {
        self.with_vol(|vol| vol.get_size())
    }

    fn sync_data(&self) -> io::Result<()> {
        self.current().0.sync_data()
    }

    fn raw_fd(&self) -> Option<RawFd> {
        self.current().0.raw_fd()
    }

    fn file_id(&self) -> io::Result<Option<(u64, u64)>> {
        self.current().0.file_id()
    }

    fn pin_header_identity(&self, info: &CubestorInfo, min_len: u64) {
        *write_unpoison(&self.identity) = Some(VolumeHeaderIdentity {
            info: info.clone(),
            min_len,
        });
        self.current().0.pin_header_identity(info, min_len);
    }

    fn mount_generation(&self) -> u64 {
        self.mount_gen.load(Ordering::Acquire)
    }

    fn set_size(&self, size_bytes: u64) -> io::Result<()> {
        self.current().0.set_size(size_bytes)
    }

    fn lock_exclusive(&self, nonblock: bool) -> io::Result<bool> {
        self.current().0.lock_exclusive(nonblock)
    }

    fn unlock(&self) -> io::Result<()> {
        self.current().0.unlock()
    }

    fn zero_range(&self, offset: u64, len: u64) -> io::Result<()> {
        self.current().0.zero_range(offset, len)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::backend::overlay::format::{volume_image_len, CUBESTOR_G_F_FULL};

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
        let dir = temp_dir("shared-list");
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

    fn write_cubestor_shared_file(
        path: &Path,
        name: &str,
        virtual_size: u64,
    ) -> (CubestorInfo, u64) {
        let mut info = CubestorInfo::new_empty(virtual_size, name, "").unwrap();
        info.global_flags |= CUBESTOR_G_F_FULL;
        let required = volume_image_len(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            info.chunk_count,
        );
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        let file = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(path)
            .unwrap();
        file.set_len(required).unwrap();
        pwrite_full(file.as_raw_fd(), &raw, 0).unwrap();
        let on_disk = read_header(file.as_raw_fd()).unwrap();
        (on_disk, required)
    }

    #[test]
    fn only_fuse_remounts_may_change_directory_identity() {
        let fp = MountFingerprint {
            f_type: FUSE_SUPER_MAGIC,
            fstype: Some("fuse.juicefs".into()),
            expect_fuse: true,
            expect_mountpoint: true,
            initial_mnt_id: Some(42),
            initial_dev: 8,
            initial_ino: 1,
        };
        let mut dir = DirectoryIdentity {
            mnt_id: Some(42),
            dev: 8,
            ino: 2,
        };
        assert!(!fp.accepts_directory(dir));
        dir.mnt_id = Some(43);
        assert!(fp.accepts_directory(dir));
        dir.mnt_id = None;
        assert!(!fp.accepts_directory(dir));
        dir.dev = 9;
        assert!(fp.accepts_directory(dir));
        let non_fuse = MountFingerprint {
            expect_fuse: false,
            ..fp
        };
        assert!(!non_fuse.accepts_directory(dir));
    }

    #[test]
    fn parse_mountinfo_and_fdinfo_helpers() {
        let fdinfo = "pos:\t0\nflags:\t02100000\nmnt_id:\t2353\nino:\t1\n";
        assert_eq!(parse_fdinfo_mnt_id(fdinfo), Some(2353));

        let mountinfo = "\
880 30 259:1 / /data rw,relatime shared:399 - xfs /dev/nvme0n1 rw\n\
2353 880 0:306 / /data/cubelet/storage/cubestor/share rw,nosuid,nodev shared:632 - fuse.juicefs JuiceFS:cubestor rw\n";
        assert_eq!(
            parse_mountinfo_fstype(mountinfo, 2353).as_deref(),
            Some("fuse.juicefs")
        );
        assert_eq!(
            parse_mountinfo_fstype(mountinfo, 880).as_deref(),
            Some("xfs")
        );
        assert_eq!(parse_mountinfo_fstype(mountinfo, 9999), None);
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
        volume.poison().unwrap();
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
        volume.poison().unwrap();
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
        store.mount.poison_dir().unwrap();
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
        volume.poison().unwrap();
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
        volume.poison().unwrap();
        for thread in threads {
            thread.join().unwrap();
        }
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn daemon_waits_for_remount_and_verifies_header_identity() {
        let dir = temp_dir("daemon-remount");
        let path = dir.join("vol");
        let (info, required) = write_cubestor_shared_file(&path, "vol", 4096);
        let shutdown = Arc::new(ShutdownSignal::new());
        let store =
            DirectoryShared::open_with_policy(&dir, SharedRetryPolicy::daemon(None, shutdown))
                .unwrap();
        let volume = Arc::new(
            store
                .open_file("vol", libc::O_RDONLY | libc::O_CLOEXEC, 0)
                .unwrap(),
        );
        volume.pin_header_identity(&info, required);
        assert_eq!(volume.mount_generation(), 1);

        // Simulate unmount transition window + poisoned old fd.
        store.mount.set_test_unmounted(true);
        volume.poison().unwrap();

        let mount_ref = Arc::clone(&store.mount);
        let remounter = thread::spawn(move || {
            thread::sleep(Duration::from_millis(80));
            mount_ref.set_test_remount(999_001, 777_001);
        });

        let mut hdr = [0u8; 8];
        volume
            .read_at(
                crate::backend::overlay::format::CUBESTOR_OFF_MAGIC as u64,
                &mut hdr,
            )
            .unwrap();
        remounter.join().unwrap();
        assert_eq!(&hdr, crate::backend::overlay::format::CUBESTOR_MAGIC);
        assert_eq!(volume.mount_generation(), 2);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn daemon_remount_rejects_mismatched_header() {
        let dir = temp_dir("daemon-remount-mismatch");
        let path = dir.join("vol");
        let (info, required) = write_cubestor_shared_file(&path, "vol", 4096);
        let shutdown = Arc::new(ShutdownSignal::new());
        let store = DirectoryShared::open_with_policy(
            &dir,
            SharedRetryPolicy::daemon(Some(Duration::from_secs(2)), shutdown),
        )
        .unwrap();
        let volume = store
            .open_file("vol", libc::O_RDONLY | libc::O_CLOEXEC, 0)
            .unwrap();
        volume.pin_header_identity(&info, required);

        // Corrupt the global header geometry in-place (keeping same inode) and simulate remount.
        let mut wrong = CubestorInfo::new_empty(8192, "vol", "").unwrap();
        wrong.global_flags |= CUBESTOR_G_F_FULL;
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        wrong.store(&mut raw);
        let f = std::fs::OpenOptions::new().write(true).open(&path).unwrap();
        pwrite_full(f.as_raw_fd(), &raw, 0).unwrap();

        store.mount.set_test_remount(999_002, 777_002);
        volume.poison().unwrap();

        let started = Instant::now();
        let err = volume.read_at(0, &mut [0u8; 8]).unwrap_err();
        assert!(started.elapsed() < Duration::from_millis(500));
        assert!(
            err.to_string().contains("identity"),
            "unexpected error: {err}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn daemon_timeout_returns_eio_when_unmounted() {
        let dir = temp_dir("daemon-timeout");
        std::fs::write(dir.join("vol"), b"payload").unwrap();
        let shutdown = Arc::new(ShutdownSignal::new());
        let store = DirectoryShared::open_with_policy(
            &dir,
            SharedRetryPolicy::daemon(Some(Duration::from_millis(120)), shutdown),
        )
        .unwrap();
        let volume = store
            .open_file("vol", libc::O_RDONLY | libc::O_CLOEXEC, 0)
            .unwrap();
        store.mount.set_test_unmounted(true);
        volume.poison().unwrap();

        let started = Instant::now();
        let err = volume.read_at(0, &mut [0u8; 7]).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        assert!(started.elapsed() >= Duration::from_millis(100));
        assert!(started.elapsed() < Duration::from_secs(2));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn daemon_infinite_retry_wakes_immediately_on_shutdown() {
        let dir = temp_dir("daemon-shutdown");
        std::fs::write(dir.join("vol"), b"payload").unwrap();
        let shutdown = Arc::new(ShutdownSignal::new());
        let store = DirectoryShared::open_with_policy(
            &dir,
            SharedRetryPolicy::daemon(None, Arc::clone(&shutdown)),
        )
        .unwrap();
        let volume = Arc::new(
            store
                .open_file("vol", libc::O_RDONLY | libc::O_CLOEXEC, 0)
                .unwrap(),
        );
        store.mount.set_test_unmounted(true);
        volume.poison().unwrap();

        let vol_clone = Arc::clone(&volume);
        let reader = thread::spawn(move || vol_clone.read_at(0, &mut [0u8; 7]));
        thread::sleep(Duration::from_millis(60));
        let stop_started = Instant::now();
        shutdown.trigger();
        let err = reader.join().unwrap().unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        assert!(
            stop_started.elapsed() < Duration::from_millis(200),
            "shutdown wakeup took {:?}",
            stop_started.elapsed()
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn daemon_does_not_hang_forever_when_volume_deleted_on_healthy_mount() {
        let dir = temp_dir("daemon-enoent");
        let path = dir.join("vol");
        std::fs::write(&path, b"payload").unwrap();
        let shutdown = Arc::new(ShutdownSignal::new());
        let store =
            DirectoryShared::open_with_policy(&dir, SharedRetryPolicy::daemon(None, shutdown))
                .unwrap();
        let volume = store
            .open_file("vol", libc::O_RDONLY | libc::O_CLOEXEC, 0)
            .unwrap();
        volume.poison().unwrap();
        std::fs::remove_file(&path).unwrap();

        let started = Instant::now();
        let err = volume.read_at(0, &mut [0u8; 7]).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        assert!(
            started.elapsed() < Duration::from_secs(1),
            "elapsed {:?}",
            started.elapsed()
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn fast_fail_policy_does_not_wait_when_unmounted() {
        let dir = temp_dir("fast-fail");
        std::fs::write(dir.join("vol"), b"payload").unwrap();
        let store = DirectoryShared::open(&dir).unwrap();
        let volume = store
            .open_file("vol", libc::O_RDONLY | libc::O_CLOEXEC, 0)
            .unwrap();
        store.mount.set_test_unmounted(true);
        volume.poison().unwrap();

        let started = Instant::now();
        let err = volume.read_at(0, &mut [0u8; 7]).unwrap_err();
        assert!(started.elapsed() < Duration::from_millis(200));
        assert_eq!(err.raw_os_error(), Some(libc::EBADF));
        let _ = std::fs::remove_dir_all(&dir);
    }

    struct FaultyStore {
        inner: Arc<DirectoryShared>,
        open_errno: Mutex<Option<i32>>,
        open_count: AtomicU64,
        fail_reads_with: Mutex<Option<i32>>,
    }

    impl FaultyStore {
        fn new(dir: &Path) -> Arc<Self> {
            Arc::new(Self {
                inner: Arc::new(DirectoryShared::open(dir).unwrap()),
                open_errno: Mutex::new(None),
                open_count: AtomicU64::new(0),
                fail_reads_with: Mutex::new(None),
            })
        }
    }

    struct FaultyVol {
        inner: Box<dyn SharedVolume>,
        fail_reads_with: Arc<Mutex<Option<i32>>>,
    }

    impl SharedVolume for FaultyVol {
        fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
            if let Some(code) = *lock_unpoison(&self.fail_reads_with) {
                return Err(io::Error::from_raw_os_error(code));
            }
            self.inner.read_at(offset, buf)
        }
        fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
            self.inner.write_at(offset, buf)
        }
        fn get_size(&self) -> io::Result<u64> {
            self.inner.get_size()
        }
        fn sync_data(&self) -> io::Result<()> {
            self.inner.sync_data()
        }
    }

    impl SharedStore for FaultyStore {
        fn capabilities(&self) -> SharedCapabilities {
            self.inner.capabilities()
        }
        fn open_volume(&self, name: &str, writable: bool) -> Result<Box<dyn SharedVolume>> {
            self.open_count.fetch_add(1, Ordering::AcqRel);
            if let Some(code) = *lock_unpoison(&self.open_errno) {
                return Err(Error::new(code, "injected open failure"));
            }
            let inner = self.inner.open_volume(name, writable)?;
            let flag = *lock_unpoison(&self.fail_reads_with);
            Ok(Box::new(FaultyVol {
                inner,
                fail_reads_with: Arc::new(Mutex::new(flag)),
            }))
        }
        fn list_volumes(&self) -> Result<Vec<String>> {
            if let Some(code) = *lock_unpoison(&self.open_errno) {
                return Err(Error::new(code, "injected list failure"));
            }
            self.inner.list_volumes()
        }
    }

    #[test]
    fn recovering_store_reopens_verifies_header_and_bumps_mount_gen() {
        let dir = temp_dir("recovering-reopen");
        let path = dir.join("vol");
        let (info, required) = write_cubestor_shared_file(&path, "vol", 4096);
        let raw = FaultyStore::new(&dir);
        let shutdown = Arc::new(ShutdownSignal::new());
        let recovering = RecoveringSharedStore::new(
            Arc::clone(&raw) as Arc<dyn SharedStore>,
            SharedRetryPolicy::daemon(Some(Duration::from_secs(2)), shutdown),
        );

        // Open initial volume while healthy, then inject read failure + transient open outage.
        *lock_unpoison(&raw.fail_reads_with) = Some(libc::ESTALE);
        let vol = recovering.open_volume("vol", false).unwrap();
        vol.pin_header_identity(&info, required);
        assert_eq!(vol.mount_generation(), 1);
        *lock_unpoison(&raw.fail_reads_with) = None;
        *lock_unpoison(&raw.open_errno) = Some(libc::ENOTCONN);

        let raw_bg = Arc::clone(&raw);
        let healer = thread::spawn(move || {
            thread::sleep(Duration::from_millis(80));
            *lock_unpoison(&raw_bg.open_errno) = None;
        });

        let mut hdr = [0u8; 8];
        vol.read_at(
            crate::backend::overlay::format::CUBESTOR_OFF_MAGIC as u64,
            &mut hdr,
        )
        .unwrap();
        healer.join().unwrap();
        assert_eq!(&hdr, crate::backend::overlay::format::CUBESTOR_MAGIC);
        assert_eq!(vol.mount_generation(), 2);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn recovering_store_rejects_mismatched_header_on_reopen() {
        let dir = temp_dir("recovering-mismatch");
        let path = dir.join("vol");
        let (info, required) = write_cubestor_shared_file(&path, "vol", 4096);
        let raw = FaultyStore::new(&dir);
        let shutdown = Arc::new(ShutdownSignal::new());
        let recovering = RecoveringSharedStore::new(
            Arc::clone(&raw) as Arc<dyn SharedStore>,
            SharedRetryPolicy::daemon(Some(Duration::from_secs(2)), shutdown),
        );

        *lock_unpoison(&raw.fail_reads_with) = Some(libc::EBADF);
        let vol = recovering.open_volume("vol", false).unwrap();
        vol.pin_header_identity(&info, required);
        *lock_unpoison(&raw.fail_reads_with) = None;

        // Replace file with a different volume UUID/size.
        let _ = write_cubestor_shared_file(&path, "vol", 8192);

        let started = Instant::now();
        let err = vol.read_at(0, &mut [0u8; 8]).unwrap_err();
        assert!(started.elapsed() < Duration::from_millis(500));
        assert!(
            err.to_string().contains("identity"),
            "unexpected error: {err}"
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn recovering_store_does_not_retry_short_read_eof_or_exdev() {
        let dir = temp_dir("recovering-eof-exdev");
        std::fs::write(dir.join("small"), b"abc").unwrap();
        let raw = FaultyStore::new(&dir);
        let shutdown = Arc::new(ShutdownSignal::new());
        let recovering = RecoveringSharedStore::new(
            Arc::clone(&raw) as Arc<dyn SharedStore>,
            SharedRetryPolicy::daemon(None, shutdown),
        );

        let vol = recovering.open_volume("small", false).unwrap();
        let opens_before = raw.open_count.load(Ordering::Acquire);
        let started = Instant::now();
        let err = vol.read_at(0, &mut [0u8; 8]).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        assert!(started.elapsed() < Duration::from_millis(200));
        assert_eq!(raw.open_count.load(Ordering::Acquire), opens_before);

        // Fatal EXDEV (plugin identity change) must not be retried either.
        *lock_unpoison(&raw.fail_reads_with) = Some(libc::EXDEV);
        let vol2 = recovering.open_volume("small", false).unwrap();
        let opens_before = raw.open_count.load(Ordering::Acquire);
        let started = Instant::now();
        let err = vol2.read_at(0, &mut [0u8; 3]).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EXDEV));
        assert!(started.elapsed() < Duration::from_millis(200));
        assert_eq!(raw.open_count.load(Ordering::Acquire), opens_before);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn recovering_store_wakes_immediately_on_shutdown_and_fails_on_enoent() {
        let dir = temp_dir("recovering-shutdown");
        let path = dir.join("vol");
        std::fs::write(&path, b"payload").unwrap();
        let raw = FaultyStore::new(&dir);
        let shutdown = Arc::new(ShutdownSignal::new());
        let recovering = RecoveringSharedStore::new(
            Arc::clone(&raw) as Arc<dyn SharedStore>,
            SharedRetryPolicy::daemon(None, Arc::clone(&shutdown)),
        );

        // 1. Deleted volume (ENOENT on reopen) stops after confirmation instead of hanging.
        *lock_unpoison(&raw.fail_reads_with) = Some(libc::EBADF);
        let vol = recovering.open_volume("vol", false).unwrap();
        *lock_unpoison(&raw.fail_reads_with) = None;
        std::fs::remove_file(&path).unwrap();
        let started = Instant::now();
        let err = vol.read_at(0, &mut [0u8; 7]).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        assert!(started.elapsed() < Duration::from_secs(1));

        // 2. Infinite retry during outage wakes immediately on ShutdownSignal.
        std::fs::write(&path, b"payload").unwrap();
        *lock_unpoison(&raw.fail_reads_with) = Some(libc::ENOTCONN);
        let vol2 = Arc::new(recovering.open_volume("vol", false).unwrap());
        *lock_unpoison(&raw.open_errno) = Some(libc::ENOTCONN);

        let cb_fired = Arc::new(AtomicBool::new(false));
        let cb_flag = Arc::clone(&cb_fired);
        shutdown.register_callback(move || cb_flag.store(true, Ordering::Release));

        let reader = thread::spawn(move || vol2.read_at(0, &mut [0u8; 7]));
        thread::sleep(Duration::from_millis(60));
        let stop_started = Instant::now();
        shutdown.trigger();
        let err = reader.join().unwrap().unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        assert!(cb_fired.load(Ordering::Acquire));
        assert!(
            stop_started.elapsed() < Duration::from_millis(200),
            "shutdown wakeup took {:?}",
            stop_started.elapsed()
        );

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn directory_volume_caps_persistent_eio_on_healthy_same_mount() {
        let dir = temp_dir("healthy-eio-vol");
        std::fs::write(dir.join("vol"), b"payload-data").unwrap();
        let shutdown = Arc::new(ShutdownSignal::new());
        let store =
            DirectoryShared::open_with_policy(&dir, SharedRetryPolicy::daemon(None, shutdown))
                .unwrap();
        let vol = store
            .open_file("vol", libc::O_RDONLY | libc::O_CLOEXEC, 0)
            .unwrap();
        let calls = AtomicU64::new(0);
        let started = Instant::now();
        let err = vol
            .with_vol_fd(|_| {
                calls.fetch_add(1, Ordering::AcqRel);
                Err::<(), _>(io::Error::from_raw_os_error(libc::EIO))
            })
            .unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        assert_eq!(
            calls.load(Ordering::Acquire),
            u64::from(HEALTHY_EIO_RETRIES) + 1
        );
        assert_eq!(vol.mount_generation(), 1);
        assert!(!store.mount.recovery.is_recovering());
        assert!(
            started.elapsed() < Duration::from_millis(500),
            "elapsed {:?}",
            started.elapsed()
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn directory_mount_caps_persistent_eio_on_healthy_same_mount() {
        let dir = temp_dir("healthy-eio-dir");
        let shutdown = Arc::new(ShutdownSignal::new());
        let store =
            DirectoryShared::open_with_policy(&dir, SharedRetryPolicy::daemon(None, shutdown))
                .unwrap();
        let calls = AtomicU64::new(0);
        let started = Instant::now();
        let err = store
            .mount
            .with_dir_fd(false, |_| {
                calls.fetch_add(1, Ordering::AcqRel);
                Err::<(), _>(io::Error::from_raw_os_error(libc::EIO))
            })
            .unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        assert_eq!(
            calls.load(Ordering::Acquire),
            u64::from(HEALTHY_EIO_RETRIES) + 1
        );
        assert!(!store.mount.recovery.is_recovering());
        assert!(
            started.elapsed() < Duration::from_millis(500),
            "elapsed {:?}",
            started.elapsed()
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn recovering_store_caps_persistent_eio_on_healthy_backend() {
        let dir = temp_dir("recovering-healthy-eio");
        std::fs::write(dir.join("vol"), b"payload-data").unwrap();
        let raw = FaultyStore::new(&dir);
        let shutdown = Arc::new(ShutdownSignal::new());
        let recovering = RecoveringSharedStore::new(
            Arc::clone(&raw) as Arc<dyn SharedStore>,
            SharedRetryPolicy::daemon(None, shutdown),
        );

        *lock_unpoison(&raw.fail_reads_with) = Some(libc::EIO);
        let vol = recovering.open_volume("vol", false).unwrap();
        let opens_before = raw.open_count.load(Ordering::Acquire);
        let started = Instant::now();
        let err = vol.read_at(0, &mut [0u8; 8]).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        assert_eq!(
            raw.open_count.load(Ordering::Acquire) - opens_before,
            u64::from(HEALTHY_EIO_RETRIES)
        );
        assert_eq!(vol.mount_generation(), 1 + u64::from(HEALTHY_EIO_RETRIES));
        assert!(!recovering.recovery.is_recovering());
        assert!(
            started.elapsed() < Duration::from_millis(500),
            "elapsed {:?}",
            started.elapsed()
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn defer_guard_parks_outage_with_single_flight_probe_and_recovers() {
        let dir = temp_dir("defer-single-flight");
        std::fs::write(dir.join("vol"), b"recovered-ok").unwrap();
        let raw = FaultyStore::new(&dir);
        let shutdown = Arc::new(ShutdownSignal::new());
        let recovering = RecoveringSharedStore::new(
            Arc::clone(&raw) as Arc<dyn SharedStore>,
            SharedRetryPolicy::daemon(None, shutdown),
        );

        *lock_unpoison(&raw.fail_reads_with) = Some(libc::ENOTCONN);
        let vol = recovering.open_volume("vol", false).unwrap();
        *lock_unpoison(&raw.fail_reads_with) = None;
        *lock_unpoison(&raw.open_errno) = Some(libc::ENOTCONN);

        let opens_before = raw.open_count.load(Ordering::Acquire);
        {
            let _defer = crate::ratelimit::DeferGuard::enter();
            let started = Instant::now();
            // First call detects the outage and schedules the first backoff window.
            let err1 = vol.read_at(0, &mut [0u8; 12]).unwrap_err();
            assert!(Error::throttle_wait_from_io(&err1).is_some());
            assert!(Error::from_io("read", err1).is_throttle());
            // Subsequent calls within the same backoff window return throttle immediately
            // without running duplicate open_volume probes.
            for _ in 0..8 {
                let err = vol.read_at(0, &mut [0u8; 12]).unwrap_err();
                assert!(Error::throttle_wait_from_io(&err).is_some());
            }
            assert!(started.elapsed() < Duration::from_millis(50));
            assert_eq!(raw.open_count.load(Ordering::Acquire) - opens_before, 1);

            // Heal the store and wait out the initial 20ms backoff window.
            *lock_unpoison(&raw.open_errno) = None;
            thread::sleep(REOPEN_BACKOFF + Duration::from_millis(10));

            let mut buf = [0u8; 12];
            vol.read_at(0, &mut buf).unwrap();
            assert_eq!(&buf, b"recovered-ok");
            assert_eq!(vol.mount_generation(), 2);
            assert!(!recovering.recovery.is_recovering());
        }

        // Verify DirectoryVolume under DeferGuard as well.
        let dir2 = temp_dir("defer-dir-vol");
        std::fs::write(dir2.join("vol"), b"dir-recover!").unwrap();
        let dstore = DirectoryShared::open_with_policy(
            &dir2,
            SharedRetryPolicy::daemon(None, Arc::new(ShutdownSignal::new())),
        )
        .unwrap();
        let dvol = dstore
            .open_file("vol", libc::O_RDONLY | libc::O_CLOEXEC, 0)
            .unwrap();
        dstore.mount.set_test_unmounted(true);
        dvol.poison().unwrap();

        {
            let _defer = crate::ratelimit::DeferGuard::enter();
            let started = Instant::now();
            let err = dvol.read_at(0, &mut [0u8; 12]).unwrap_err();
            assert!(Error::throttle_wait_from_io(&err).is_some());
            let err2 = dvol.read_at(0, &mut [0u8; 12]).unwrap_err();
            assert!(Error::throttle_wait_from_io(&err2).is_some());
            assert!(started.elapsed() < Duration::from_millis(50));

            dstore.mount.set_test_remount(9999, 8888);
            thread::sleep(REOPEN_BACKOFF + Duration::from_millis(10));
            let mut buf = [0u8; 12];
            dvol.read_at(0, &mut buf).unwrap();
            assert_eq!(&buf, b"dir-recover!");
            assert_eq!(dvol.mount_generation(), 2);
            assert!(!dstore.mount.recovery.is_recovering());
        }

        let _ = std::fs::remove_dir_all(&dir);
        let _ = std::fs::remove_dir_all(&dir2);
    }

    #[test]
    fn defer_guard_respects_shared_io_timeout_and_recovers_after_timeout() {
        let dir = temp_dir("defer-timeout");
        std::fs::write(dir.join("vol"), b"after-to").unwrap();
        let raw = FaultyStore::new(&dir);
        let shutdown = Arc::new(ShutdownSignal::new());
        let recovering = RecoveringSharedStore::new(
            Arc::clone(&raw) as Arc<dyn SharedStore>,
            SharedRetryPolicy::daemon(Some(Duration::from_millis(60)), shutdown),
        );

        *lock_unpoison(&raw.fail_reads_with) = Some(libc::ENOTCONN);
        let vol = recovering.open_volume("vol", false).unwrap();
        *lock_unpoison(&raw.fail_reads_with) = None;
        *lock_unpoison(&raw.open_errno) = Some(libc::ENOTCONN);

        {
            let _defer = crate::ratelimit::DeferGuard::enter();
            let err1 = vol.read_at(0, &mut [0u8; 8]).unwrap_err();
            assert!(Error::throttle_wait_from_io(&err1).is_some());

            // Once shared-io-timeout elapses, deferred calls fail with EIO.
            thread::sleep(Duration::from_millis(75));
            let err_to = vol.read_at(0, &mut [0u8; 8]).unwrap_err();
            assert!(Error::throttle_wait_from_io(&err_to).is_none());
            assert_eq!(err_to.raw_os_error(), Some(libc::EIO));

            // Even after timing out, once the store heals and the next probe
            // window opens, reads must automatically recover.
            *lock_unpoison(&raw.open_errno) = None;
            thread::sleep(REOPEN_BACKOFF_MAX + Duration::from_millis(20));
            let mut buf = [0u8; 8];
            vol.read_at(0, &mut buf).unwrap();
            assert_eq!(&buf, b"after-to");
            assert!(!recovering.recovery.is_recovering());
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn force_charge_guard_fails_fast_during_outage_and_no_defer_blocks_throttle() {
        let dir = temp_dir("force-charge-fast-fail");
        std::fs::write(dir.join("vol"), b"fastfail").unwrap();
        let raw = FaultyStore::new(&dir);
        let shutdown = Arc::new(ShutdownSignal::new());
        let recovering = RecoveringSharedStore::new(
            Arc::clone(&raw) as Arc<dyn SharedStore>,
            SharedRetryPolicy::daemon(None, shutdown),
        );

        *lock_unpoison(&raw.fail_reads_with) = Some(libc::ENOTCONN);
        let vol = recovering.open_volume("vol", false).unwrap();
        *lock_unpoison(&raw.fail_reads_with) = None;
        *lock_unpoison(&raw.open_errno) = Some(libc::ENOTCONN);

        // ForceChargeGuard (used when draining a stopping ublk device) must fail
        // immediately without blocking or returning throttle.
        {
            let _force = crate::ratelimit::ForceChargeGuard::enter();
            let started = Instant::now();
            let err = vol.read_at(0, &mut [0u8; 8]).unwrap_err();
            assert!(Error::throttle_wait_from_io(&err).is_none());
            assert_eq!(err.raw_os_error(), Some(libc::ENOTCONN));
            assert!(started.elapsed() < Duration::from_millis(50));
        }

        // NoDeferGuard nested inside DeferGuard disables shared deferral and
        // cleanly restores it on drop.
        {
            let _defer = crate::ratelimit::DeferGuard::enter();
            assert!(can_defer());
            {
                let _no1 = crate::ratelimit::NoDeferGuard::enter();
                assert!(!can_defer());
                {
                    let _no2 = crate::ratelimit::NoDeferGuard::enter();
                    assert!(!can_defer());
                }
                assert!(!can_defer());
            }
            assert!(can_defer());
        }

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn econnaborted_is_classified_as_stale_and_recovers_transparently() {
        let abort_err = io::Error::from_raw_os_error(libc::ECONNABORTED);
        assert!(is_stale_io(&abort_err));
        assert!(is_transient_errno(libc::ECONNABORTED));
        assert!(is_transient_io(&abort_err));
        assert!(is_transient_io(&io::Error::new(
            io::ErrorKind::ConnectionAborted,
            "fuse aborted",
        )));

        let dir = temp_dir("econnaborted-recover");
        std::fs::write(dir.join("vol"), b"fuse-aborted").unwrap();
        let raw = FaultyStore::new(&dir);
        let shutdown = Arc::new(ShutdownSignal::new());
        let recovering = RecoveringSharedStore::new(
            Arc::clone(&raw) as Arc<dyn SharedStore>,
            SharedRetryPolicy::daemon(Some(Duration::from_secs(2)), shutdown),
        );

        *lock_unpoison(&raw.fail_reads_with) = Some(libc::ECONNABORTED);
        let vol = recovering.open_volume("vol", false).unwrap();
        // Clear fault so reopen succeeds with a fresh handle.
        *lock_unpoison(&raw.fail_reads_with) = None;

        let mut buf = [0u8; 12];
        vol.read_at(0, &mut buf).unwrap();
        assert_eq!(&buf, b"fuse-aborted");
        assert_eq!(vol.mount_generation(), 2);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn stale_startup_kind_rejects_bind_mounted_local_fs_and_accepts_fuse_subdir() {
        let local_bind_mount = MountFingerprint {
            f_type: 0x5846_5342, // XFS_SUPER_MAGIC
            fstype: Some("xfs".into()),
            expect_fuse: false,
            expect_mountpoint: true,
            initial_mnt_id: Some(10),
            initial_dev: 1,
            initial_ino: 2,
        };
        let fuse_subdir = MountFingerprint {
            f_type: FUSE_SUPER_MAGIC,
            fstype: Some("fuse.juicefs".into()),
            expect_fuse: true,
            expect_mountpoint: false,
            initial_mnt_id: Some(20),
            initial_dev: 3,
            initial_ino: 4,
        };
        let nfs_subdir = MountFingerprint {
            f_type: 0x6969, // NFS_SUPER_MAGIC
            fstype: Some("nfs4".into()),
            expect_fuse: false,
            expect_mountpoint: false,
            initial_mnt_id: Some(30),
            initial_dev: 5,
            initial_ino: 6,
        };
        let gpfs_subdir = MountFingerprint {
            f_type: 0x4750_4653, // GPFS_SUPER_MAGIC
            fstype: Some("gpfs".into()),
            expect_fuse: false,
            expect_mountpoint: false,
            initial_mnt_id: Some(40),
            initial_dev: 7,
            initial_ino: 8,
        };

        let mut fuse_stale = StaleStartupKind::None;
        assert!(fuse_stale.record(&io::Error::from_raw_os_error(libc::ENOTCONN)));
        assert_eq!(fuse_stale, StaleStartupKind::Fuse);
        assert!(!fuse_stale.accepts(&local_bind_mount));
        assert!(fuse_stale.accepts(&fuse_subdir));

        let mut estale = StaleStartupKind::None;
        assert!(estale.record(&io::Error::from_raw_os_error(libc::ESTALE)));
        assert_eq!(estale, StaleStartupKind::Other);
        assert!(!estale.accepts(&local_bind_mount));
        assert!(estale.accepts(&fuse_subdir));
        assert!(estale.accepts(&nfs_subdir));
        assert!(estale.accepts(&gpfs_subdir));
    }

    #[test]
    fn daemon_remount_accepts_changed_inode_with_matching_header() {
        let dir = temp_dir("daemon-remount-changed-ino");
        let path = dir.join("vol");
        let (info, required) = write_cubestor_shared_file(&path, "vol", 4096);
        let shutdown = Arc::new(ShutdownSignal::new());
        let store = DirectoryShared::open_with_policy(
            &dir,
            SharedRetryPolicy::daemon(Some(Duration::from_secs(2)), shutdown),
        )
        .unwrap();
        let volume = store
            .open_file("vol", libc::O_RDONLY | libc::O_CLOEXEC, 0)
            .unwrap();
        volume.pin_header_identity(&info, required);
        let old_ino = read_unpoison(&volume.slot).ino;

        // Replace file with a brand-new inode carrying the exact same Cubestor
        // header (simulating a FUSE remount that reassigns synthetic inodes).
        let replacement = dir.join(".vol.new");
        std::fs::copy(&path, &replacement).unwrap();
        std::fs::rename(&replacement, &path).unwrap();
        let new_ino = fstat_fd(std::fs::File::open(&path).unwrap().as_raw_fd())
            .unwrap()
            .st_ino as u64;
        assert_ne!(old_ino, new_ino);

        store.mount.set_test_remount(999_003, 777_003);
        volume.poison().unwrap();

        let mut hdr = [0u8; 8];
        volume
            .read_at(
                crate::backend::overlay::format::CUBESTOR_OFF_MAGIC as u64,
                &mut hdr,
            )
            .unwrap();
        assert_eq!(&hdr, crate::backend::overlay::format::CUBESTOR_MAGIC);
        assert_eq!(volume.mount_generation(), 2);
        assert_eq!(read_unpoison(&volume.slot).ino, new_ino);

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn recovering_store_caps_eio_and_does_not_poison_global_recovery() {
        let dir = temp_dir("recovering-eio-cap");
        std::fs::write(dir.join("vol"), b"eio-test").unwrap();
        let raw = FaultyStore::new(&dir);
        let shutdown = Arc::new(ShutdownSignal::new());
        let recovering = RecoveringSharedStore::new(
            Arc::clone(&raw) as Arc<dyn SharedStore>,
            SharedRetryPolicy::daemon(None, shutdown),
        );

        // Persistent EIO during control-plane open_volume must be capped even
        // when `shared-io-timeout = 0` (unlimited) and must not trip global recovery.
        *lock_unpoison(&raw.open_errno) = Some(libc::EIO);
        let started = Instant::now();
        let err = recovering.open_volume("vol", false).err().unwrap();
        assert_eq!(err.errno, libc::EIO);
        assert!(started.elapsed() < Duration::from_secs(1));
        assert!(!recovering.recovery.is_recovering());

        // Persistent EIO during volume reopen must also be capped without
        // marking global RecoveryState unhealthy.
        *lock_unpoison(&raw.open_errno) = None;
        *lock_unpoison(&raw.fail_reads_with) = Some(libc::EIO);
        let vol = recovering.open_volume("vol", false).unwrap();
        *lock_unpoison(&raw.open_errno) = Some(libc::EIO);

        let started = Instant::now();
        let err = vol.read_at(0, &mut [0u8; 8]).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        assert!(started.elapsed() < Duration::from_secs(1));
        assert!(!recovering.recovery.is_recovering());

        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn control_plane_timeout_cap_bounds_unlimited_daemon_policy() {
        let dir = temp_dir("control-plane-cap");
        std::fs::write(dir.join("vol"), b"bounded").unwrap();
        let shutdown = Arc::new(ShutdownSignal::new());
        let store =
            DirectoryShared::open_with_policy(&dir, SharedRetryPolicy::daemon(None, shutdown))
                .unwrap();
        let vol = store
            .open_file("vol", libc::O_RDONLY | libc::O_CLOEXEC, 0)
            .unwrap();
        store.mount.set_test_unmounted(true);
        vol.poison().unwrap();

        let _cap = SharedTimeoutCapGuard::enter_if_unlimited(Duration::from_millis(80));
        let started = Instant::now();
        let err = vol.read_at(0, &mut [0u8; 7]).unwrap_err();
        assert_eq!(err.raw_os_error(), Some(libc::EIO));
        assert!(started.elapsed() < Duration::from_millis(500));

        // Explicit positive timeouts are respected without being truncated.
        let explicit = SharedRetryPolicy::daemon(
            Some(Duration::from_secs(30)),
            Arc::new(ShutdownSignal::new()),
        );
        let d = explicit.control_plane_deadline().unwrap();
        assert!(d.saturating_duration_since(Instant::now()) > Duration::from_secs(20));

        let _ = std::fs::remove_dir_all(&dir);
    }
}
