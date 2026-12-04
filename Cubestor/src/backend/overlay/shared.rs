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
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::path::Path;

use super::format::{
    apply_local_header, header_load, local_header_written, valid_export_name, CubestorInfo,
    CUBESTOR_HEADER_SIZE,
};
use crate::core::{Error, Result};
use crate::io_util::{
    fdatasync_fd, fstat_fd, open_path, pread_full, punch_hole_or_zero, pwrite_full,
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
    /// Persist a create or remove. Stores without a namespace succeed.
    fn sync_namespace(&self) -> Result<()> {
        Ok(())
    }
}

/// Read through the file descriptor when the volume has one.
pub fn volume_read(volume: &dyn SharedVolume, offset: u64, buf: &mut [u8]) -> io::Result<()> {
    if let Some(fd) = volume.raw_fd() {
        pread_full(fd, buf, offset)
    } else {
        volume.read_at(offset, buf)
    }
}

/// Write through the file descriptor when the volume has one.
pub fn volume_write(volume: &dyn SharedVolume, offset: u64, buf: &[u8]) -> io::Result<()> {
    if let Some(fd) = volume.raw_fd() {
        pwrite_full(fd, buf, offset)
    } else {
        volume.write_at(offset, buf)
    }
}

/// `fdatasync` the file descriptor when the volume has one.
pub fn volume_sync(volume: &dyn SharedVolume) -> io::Result<()> {
    if let Some(fd) = volume.raw_fd() {
        fdatasync_fd(fd)
    } else {
        volume.sync_data()
    }
}

/// Same header decode as [`crate::io_util::read_header`], using ranged reads.
pub fn read_volume_header(volume: &dyn SharedVolume) -> Result<CubestorInfo> {
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    volume_read(volume, 0, &mut raw).map_err(|e| Error::from_io("read header", e))?;
    let mut info = header_load(&raw)?;
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    if volume_read(volume, info.local_header_begin, &mut local).is_ok()
        && local_header_written(&local)
    {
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

/// In-process shared directory. This is the production path for a POSIX
/// directory, including one backed by JuiceFS.
pub struct DirectoryShared {
    dirfd: OwnedFd,
}

/// One file in a [`DirectoryShared`] directory.
pub struct DirectoryVolume {
    fd: OwnedFd,
}

impl DirectoryShared {
    pub fn open(dir: &Path) -> Result<Self> {
        let dirfd = open_path(dir, libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC, 0)
            .map_err(|e| Error::from_io(&format!("open {}", dir.display()), e))?;
        Ok(Self { dirfd })
    }

    /// Open `name` inside this directory. `flags` are passed to `openat`.
    pub fn open_file(&self, name: &str, flags: i32, mode: u32) -> io::Result<DirectoryVolume> {
        if !valid_export_name(name) {
            return Err(io::Error::from_raw_os_error(libc::EINVAL));
        }
        let c_name = CString::new(name)
            .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "volume name contains NUL"))?;
        // SAFETY: `self.dirfd` is a valid open directory fd and `c_name` is NUL-terminated.
        let fd = unsafe {
            libc::openat(
                self.dirfd.as_raw_fd(),
                c_name.as_ptr(),
                flags,
                mode as libc::mode_t,
            )
        };
        if fd < 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(DirectoryVolume {
            // SAFETY: `fd >= 0` is a freshly opened descriptor exclusively owned here.
            fd: unsafe { OwnedFd::from_raw_fd(fd) },
        })
    }
}

impl SharedStore for DirectoryShared {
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
        // SAFETY: Opening "." via `openat` creates an independent directory fd
        // with its own cursor so repeated or concurrent listings do not interfere.
        let fd = unsafe {
            libc::openat(
                self.dirfd.as_raw_fd(),
                c".".as_ptr(),
                libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            )
        };
        if fd < 0 {
            return Err(Error::from_io(
                "list shared volumes",
                io::Error::last_os_error(),
            ));
        }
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
        if !valid_export_name(name) {
            return Err(Error::einval("invalid shared volume name"));
        }
        let c_name = CString::new(name).map_err(|_| Error::einval("volume name contains NUL"))?;
        // SAFETY: `libc::stat` is a plain C struct initialized by `fstatat` below.
        let mut stat = unsafe { std::mem::zeroed::<libc::stat>() };
        // SAFETY: `self.dirfd` is a valid directory fd and `c_name` is NUL-terminated.
        let rc = unsafe {
            libc::fstatat(
                self.dirfd.as_raw_fd(),
                c_name.as_ptr(),
                &mut stat,
                libc::AT_SYMLINK_NOFOLLOW,
            )
        };
        if rc != 0 {
            let error = io::Error::last_os_error();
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
        // SAFETY: `self.dirfd` is a valid directory fd and `c_name` is NUL-terminated.
        if unsafe { libc::unlinkat(self.dirfd.as_raw_fd(), c_name.as_ptr(), 0) } != 0 {
            let error = io::Error::last_os_error();
            if error.raw_os_error() == Some(libc::ENOENT) {
                return Ok(false);
            }
            return Err(Error::from_io(&format!("unlink shared {name}"), error));
        }
        Ok(true)
    }

    fn sync_namespace(&self) -> Result<()> {
        loop {
            // SAFETY: `self.dirfd` is a valid open directory descriptor.
            if unsafe { libc::fsync(self.dirfd.as_raw_fd()) } == 0 {
                return Ok(());
            }
            let error = io::Error::last_os_error();
            if error.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(Error::from_io("fsync shared directory", error));
        }
    }
}

impl DirectoryVolume {
    pub fn as_raw_fd(&self) -> RawFd {
        self.fd.as_raw_fd()
    }

    pub fn into_fd(self) -> OwnedFd {
        self.fd
    }
}

impl SharedVolume for DirectoryVolume {
    fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
        pread_full(self.fd.as_raw_fd(), buf, offset)
    }

    fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
        pwrite_full(self.fd.as_raw_fd(), buf, offset)
    }

    fn get_size(&self) -> io::Result<u64> {
        Ok(fstat_fd(self.fd.as_raw_fd())?.st_size as u64)
    }

    fn sync_data(&self) -> io::Result<()> {
        fdatasync_fd(self.fd.as_raw_fd())
    }

    fn raw_fd(&self) -> Option<RawFd> {
        Some(self.fd.as_raw_fd())
    }

    fn file_id(&self) -> io::Result<Option<(u64, u64)>> {
        let stat = fstat_fd(self.fd.as_raw_fd())?;
        Ok(Some((stat.st_dev as u64, stat.st_ino as u64)))
    }

    fn set_size(&self, size_bytes: u64) -> io::Result<()> {
        // SAFETY: `self.fd` is a valid open regular file descriptor.
        if unsafe { libc::ftruncate(self.fd.as_raw_fd(), size_bytes as libc::off_t) } != 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(())
    }

    fn lock_exclusive(&self, nonblock: bool) -> io::Result<bool> {
        let flags = if nonblock {
            libc::LOCK_EX | libc::LOCK_NB
        } else {
            libc::LOCK_EX
        };
        // SAFETY: `self.fd` is a valid open descriptor owned by `self`.
        if unsafe { libc::flock(self.fd.as_raw_fd(), flags) } == 0 {
            return Ok(true);
        }
        let error = io::Error::last_os_error();
        if nonblock && error.raw_os_error() == Some(libc::EAGAIN) {
            return Ok(false);
        }
        Err(error)
    }

    fn unlock(&self) -> io::Result<()> {
        // SAFETY: `self.fd` is a valid open descriptor owned by `self`.
        if unsafe { libc::flock(self.fd.as_raw_fd(), libc::LOCK_UN) } != 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(())
    }

    fn zero_range(&self, offset: u64, len: u64) -> io::Result<()> {
        punch_hole_or_zero(self.fd.as_raw_fd(), offset, len)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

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
}
