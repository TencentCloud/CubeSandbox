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

//! Shared Linux mount fingerprinting and FUSE/network-filesystem error
//! classification used by both the in-process `DirectoryShared` / `reclaim`
//! paths and the `.so` / `gRPC` reference plugins.

#![allow(dead_code)]

use std::ffi::CString;
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};

pub const FUSE_SUPER_MAGIC: i64 = 0x6573_5546;
pub const IDENTITY_CHANGED_MSG: &str = "shared path identity changed";

pub fn identity_changed_error() -> io::Error {
    io::Error::other(IDENTITY_CHANGED_MSG)
}

/// Returns `true` when `err` indicates that a shared path was replaced by an
/// unexpected directory or inode rather than experiencing a transient outage.
pub fn is_identity_error(err: &io::Error) -> bool {
    err.raw_os_error().is_none() && err.to_string().contains(IDENTITY_CHANGED_MSG)
}

pub fn is_mount_loss_errno(errno: Option<i32>) -> bool {
    matches!(
        errno,
        Some(libc::ENOTCONN) | Some(libc::ECONNABORTED) | Some(libc::ENODEV)
    )
}

pub fn is_stale_io(err: &io::Error) -> bool {
    matches!(
        err.raw_os_error(),
        Some(libc::EBADF)
            | Some(libc::ENOTCONN)
            | Some(libc::ECONNABORTED)
            | Some(libc::ESTALE)
            | Some(libc::ENODEV)
    )
}

pub fn is_transient_errno(errno: i32) -> bool {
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

pub fn is_transient_io(err: &io::Error) -> bool {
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

pub fn is_transient_mount_err(err: &io::Error) -> bool {
    is_transient_io(err) || err.raw_os_error() == Some(libc::ENOENT)
}

pub fn is_mount_outage_errno(errno: i32) -> bool {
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

/// Convert an `io::Error` into a wire/ABI errno while keeping identity errors
/// distinct (`EXDEV`, non-transient) from transient `EIO`.
pub fn io_error_to_errno(err: &io::Error) -> i32 {
    if is_identity_error(err) {
        return libc::EXDEV;
    }
    err.raw_os_error().unwrap_or(match err.kind() {
        io::ErrorKind::InvalidInput => libc::EINVAL,
        io::ErrorKind::NotConnected
        | io::ErrorKind::ConnectionAborted
        | io::ErrorKind::ConnectionRefused
        | io::ErrorKind::ConnectionReset
        | io::ErrorKind::BrokenPipe => libc::ENOTCONN,
        io::ErrorKind::TimedOut => libc::ETIMEDOUT,
        _ => libc::EIO,
    })
}

pub fn check_fd_type(st: &libc::stat, expect_dir: bool) -> io::Result<()> {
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

pub fn fstat_fd(fd: RawFd) -> io::Result<libc::stat> {
    // SAFETY: `libc::stat` is a plain C struct initialized by `fstat` below.
    let mut st: libc::stat = unsafe { std::mem::zeroed() };
    // SAFETY: `fd` is a valid open descriptor and `st` is valid for writes.
    if unsafe { libc::fstat(fd, &mut st) } != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(st)
}

/// Open `name` relative to `dirfd`, retrying `EINTR`.
pub fn open_at(dirfd: RawFd, name: &str, flags: i32, mode: u32) -> io::Result<OwnedFd> {
    let cname = CString::new(name)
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

#[allow(clippy::unnecessary_cast)]
pub fn fstatfs_fd(fd: RawFd) -> io::Result<i64> {
    // SAFETY: `libc::statfs` is a plain C struct initialized by `fstatfs` below.
    let mut st: libc::statfs = unsafe { std::mem::zeroed() };
    // SAFETY: `fd` is a valid open descriptor and `st` is valid for writes.
    if unsafe { libc::fstatfs(fd, &mut st) } != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(st.f_type as i64)
}

pub fn mount_id_of_fd(fd: RawFd) -> Option<u64> {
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

pub fn parse_fdinfo_mnt_id(text: &str) -> Option<u64> {
    for line in text.lines() {
        if let Some(rest) = line.strip_prefix("mnt_id:") {
            if let Ok(id) = rest.trim().parse::<u64>() {
                return Some(id);
            }
        }
    }
    None
}

pub fn mount_fstype_for_id(mnt_id: u64) -> Option<String> {
    let text = std::fs::read_to_string("/proc/self/mountinfo").ok()?;
    parse_mountinfo_fstype(&text, mnt_id)
}

pub fn parse_mountinfo_fstype(text: &str, mnt_id: u64) -> Option<String> {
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

pub fn is_mountpoint_fd(fd: RawFd) -> io::Result<bool> {
    let st = fstat_fd(fd)?;
    let parent = open_at(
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
pub struct DirectoryIdentity {
    pub mnt_id: Option<u64>,
    pub dev: u64,
    pub ino: u64,
}

impl DirectoryIdentity {
    #[allow(clippy::unnecessary_cast)]
    pub fn from_dirfd(fd: RawFd) -> io::Result<Self> {
        let st = fstat_fd(fd)?;
        check_fd_type(&st, true)?;
        Ok(Self {
            mnt_id: mount_id_of_fd(fd),
            dev: st.st_dev as u64,
            ino: st.st_ino as u64,
        })
    }

    pub fn remounted_since(self, mnt_id: Option<u64>, dev: u64) -> bool {
        self.dev != dev || matches!((self.mnt_id, mnt_id), (Some(a), Some(b)) if a != b)
    }
}

/// Initial filesystem and mount identity recorded when `shared_dir` is first
/// opened at startup. Used by `DirectoryShared`, `reclaim`, and reference
/// plugins to distinguish a live mount from an unmounted underlying directory.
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

    pub fn checked_dir_identity(&self, fd: RawFd) -> io::Result<Option<DirectoryIdentity>> {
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
            return Err(identity_changed_error());
        }
        Ok(Some(identity))
    }

    pub fn accepts_directory(&self, identity: DirectoryIdentity) -> bool {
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
