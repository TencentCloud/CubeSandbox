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

//! Forwards shared-volume file operations onto one local directory.

use std::collections::HashMap;
use std::ffi::CString;
use std::fs;
use std::io;
use std::os::fd::{AsRawFd, RawFd};
use std::path::Path;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, RwLock};

use crate::fd_reopen::{
    cleanup_stale_materialize_temps, clone_volume_in_dir, is_materialize_tmp, link_volume_in_dir,
    materialize_volume_in_dir, open_at, remove_volume_in_dir, StableFd,
    STALE_MATERIALIZE_TMP_MAX_AGE,
};

use tonic::{Request, Response, Status};

use crate::proto::shared_fs_server::SharedFs;
use crate::proto::{
    CapabilitiesResponse, CloneVolumeRequest, CreateVolumeRequest, Empty, Errno, GetSizeRequest,
    GetSizeResponse, LinkVolumeRequest, ListVolumesResponse, LockVolumeRequest,
    MaterializeVolumeRequest, OpenVolumeRequest, OpenVolumeResponse, ReadAtRequest, ReadAtResponse,
    RemoveVolumeRequest, RemoveVolumeResponse, RenameVolumeNoReplaceRequest, SetSizeRequest,
    VolumeRequest, WriteAtRequest, WriteAtResponse, ZeroRangeRequest,
};

pub const CAP_FALLBACK: u32 = 1;
/// The server implements atomic rename; the filesystem may still return ENOTSUP.
pub const CAP_RENAME_NOREPLACE: u32 = 1 << 1;
pub const CAP_FAST_CLONE: u32 = 1 << 2;
pub(crate) const IMPORT_PREFIX: &str = ".import.";
const NAME_MAX: usize = 256;
const MAX_READ_LEN: u32 = 4 * 1024 * 1024;

pub struct FsService {
    dir: Arc<StableFd>,
    next: AtomicU64,
    volumes: RwLock<HashMap<u64, Arc<StableFd>>>,
    fast_clone: bool,
}

impl FsService {
    #[cfg(test)]
    pub fn open(dir: &Path) -> io::Result<Self> {
        Self::open_with_options(dir, true)
    }

    pub fn open_with_options(dir: &Path, fast_clone: bool) -> io::Result<Self> {
        let dir = fs::canonicalize(dir)?;
        if !dir.is_dir() {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "shared directory is not a directory",
            ));
        }
        let io = StableFd::open(
            dir,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
            true,
        )?;
        let _ = cleanup_stale_materialize_temps(io.path(), STALE_MATERIALIZE_TMP_MAX_AGE);
        Ok(Self {
            dir: Arc::new(io),
            next: AtomicU64::new(1),
            volumes: RwLock::new(HashMap::new()),
            fast_clone,
        })
    }

    fn get_file(&self, volume: u64) -> Result<Arc<StableFd>, Errno> {
        let volumes = self.volumes.read().unwrap_or_else(|err| err.into_inner());
        volumes
            .get(&volume)
            .cloned()
            .ok_or_else(|| errno(libc::EBADF, "volume is not open"))
    }

    /// Run `op` on the volume descriptor. A stale FUSE descriptor is reopened
    /// inside the blocking task before the error is returned to the client.
    async fn with_file<T, F>(&self, volume: u64, op: F) -> Result<T, Errno>
    where
        T: Send + 'static,
        F: FnMut(RawFd) -> io::Result<T> + Send + 'static,
    {
        let file = self.get_file(volume)?;
        tokio::task::spawn_blocking(move || file.with_fd(op))
            .await
            .map_err(|err| errno(libc::EIO, format!("blocking task failed: {err}")))?
            .map_err(io_errno)
    }
}

fn errno(code: i32, message: impl Into<String>) -> Errno {
    Errno {
        errno: code,
        message: message.into(),
    }
}

fn ok_errno() -> Errno {
    Errno {
        errno: 0,
        message: String::new(),
    }
}

fn io_errno(error: io::Error) -> Errno {
    errno(error.raw_os_error().unwrap_or(libc::EIO), error.to_string())
}

fn valid_name(name: &str) -> bool {
    !name.is_empty()
        && name != "."
        && name != ".."
        && name.len() < NAME_MAX
        && !name.contains('/')
        && !name.as_bytes().contains(&0)
        && !is_materialize_tmp(name)
}

#[tonic::async_trait]
impl SharedFs for FsService {
    async fn capabilities(
        &self,
        _request: Request<Empty>,
    ) -> Result<Response<CapabilitiesResponse>, Status> {
        let mut caps = CAP_FALLBACK | CAP_RENAME_NOREPLACE;
        if self.fast_clone {
            caps |= CAP_FAST_CLONE;
        }
        Ok(Response::new(CapabilitiesResponse {
            errno: 0,
            message: String::new(),
            caps,
        }))
    }

    async fn list_volumes(
        &self,
        _request: Request<Empty>,
    ) -> Result<Response<ListVolumesResponse>, Status> {
        let dir = self.dir.path().to_path_buf();
        let res = tokio::task::spawn_blocking(move || -> Result<Vec<String>, Errno> {
            let mut names = Vec::new();
            let entries = fs::read_dir(&dir).map_err(io_errno)?;
            for entry in entries {
                let entry = entry.map_err(io_errno)?;
                let name = entry.file_name();
                let Some(name) = name.to_str() else {
                    continue;
                };
                if valid_name(name) && !name.starts_with(IMPORT_PREFIX) && !is_materialize_tmp(name)
                {
                    names.push(name.to_string());
                }
            }
            names.sort();
            names.dedup();
            Ok(names)
        })
        .await
        .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        match res {
            Ok(names) => Ok(Response::new(ListVolumesResponse {
                errno: 0,
                message: String::new(),
                names,
            })),
            Err(err) => Ok(Response::new(ListVolumesResponse {
                errno: err.errno,
                message: err.message,
                names: Vec::new(),
            })),
        }
    }

    async fn open_volume(
        &self,
        request: Request<OpenVolumeRequest>,
    ) -> Result<Response<OpenVolumeResponse>, Status> {
        let request = request.into_inner();
        if !valid_name(&request.name) {
            let err = errno(libc::EINVAL, "invalid volume name");
            return Ok(Response::new(OpenVolumeResponse {
                errno: err.errno,
                message: err.message,
                volume: 0,
            }));
        }
        let dir = Arc::clone(&self.dir);
        let name = request.name;
        let writable = request.writable;
        let opened = tokio::task::spawn_blocking(move || -> Result<StableFd, Errno> {
            let flags = (if writable {
                libc::O_RDWR
            } else {
                libc::O_RDONLY
            }) | libc::O_CLOEXEC
                | libc::O_NOCTTY
                | libc::O_NOFOLLOW;
            let path = dir.path().join(&name);
            let fd = dir
                .with_fd(|dirfd| open_at(dirfd, &name, flags, 0))
                .map_err(|error| {
                    let err = io_errno(error);
                    errno(err.errno, format!("open {name}: {}", err.message))
                })?;
            StableFd::adopt(fd, path, flags, false).map_err(io_errno)
        })
        .await
        .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        match opened {
            Ok(fd) => {
                let id = self.next.fetch_add(1, Ordering::Relaxed);
                self.volumes
                    .write()
                    .unwrap_or_else(|err| err.into_inner())
                    .insert(id, Arc::new(fd));
                Ok(Response::new(OpenVolumeResponse {
                    errno: 0,
                    message: String::new(),
                    volume: id,
                }))
            }
            Err(err) => Ok(Response::new(OpenVolumeResponse {
                errno: err.errno,
                message: err.message,
                volume: 0,
            })),
        }
    }

    async fn read_at(
        &self,
        request: Request<ReadAtRequest>,
    ) -> Result<Response<ReadAtResponse>, Status> {
        let request = request.into_inner();
        if request.length > MAX_READ_LEN {
            return Ok(Response::new(ReadAtResponse {
                errno: libc::EINVAL,
                message: format!(
                    "read length {} exceeds limit {}",
                    request.length, MAX_READ_LEN
                ),
                data: Vec::new(),
            }));
        }
        let len = request.length as usize;
        let offset = request.offset;
        let result = self
            .with_file(request.volume, move |fd| {
                let mut buf = vec![0u8; len];
                // SAFETY: `with_file` keeps the descriptor alive for this call.
                unsafe { read_full(fd, &mut buf, offset) }.map(|()| buf)
            })
            .await;
        match result {
            Ok(buf) => Ok(Response::new(ReadAtResponse {
                errno: 0,
                message: String::new(),
                data: buf,
            })),
            Err(err) => Ok(Response::new(ReadAtResponse {
                errno: err.errno,
                message: err.message,
                data: Vec::new(),
            })),
        }
    }

    async fn write_at(
        &self,
        request: Request<WriteAtRequest>,
    ) -> Result<Response<WriteAtResponse>, Status> {
        let request = request.into_inner();
        let data = request.data;
        let offset = request.offset;
        let result = self
            .with_file(request.volume, move |fd| {
                // SAFETY: `with_file` keeps the descriptor alive for this call.
                unsafe { write_full(fd, &data, offset) }
            })
            .await;
        match result {
            Ok(()) => Ok(Response::new(WriteAtResponse {
                errno: 0,
                message: String::new(),
            })),
            Err(err) => Ok(Response::new(WriteAtResponse {
                errno: err.errno,
                message: err.message,
            })),
        }
    }

    async fn get_size(
        &self,
        request: Request<GetSizeRequest>,
    ) -> Result<Response<GetSizeResponse>, Status> {
        let request = request.into_inner();
        let result = self
            .with_file(request.volume, |fd| {
                // SAFETY: `libc::stat` is a plain C struct and `fd` is held for this call.
                unsafe {
                    let mut stat = std::mem::zeroed::<libc::stat>();
                    if libc::fstat(fd, &mut stat) != 0 {
                        Err(io::Error::last_os_error())
                    } else {
                        Ok(stat.st_size as u64)
                    }
                }
            })
            .await;
        match result {
            Ok(size_bytes) => Ok(Response::new(GetSizeResponse {
                errno: 0,
                message: String::new(),
                size_bytes,
            })),
            Err(err) => Ok(Response::new(GetSizeResponse {
                errno: err.errno,
                message: err.message,
                size_bytes: 0,
            })),
        }
    }

    async fn sync_data(&self, request: Request<VolumeRequest>) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        let result = self.with_file(request.volume, sync_fd).await;
        Ok(Response::new(match result {
            Ok(()) => ok_errno(),
            Err(err) => err,
        }))
    }

    async fn close_volume(
        &self,
        request: Request<VolumeRequest>,
    ) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        let removed = self
            .volumes
            .write()
            .unwrap_or_else(|err| err.into_inner())
            .remove(&request.volume);
        if removed.is_none() {
            return Ok(Response::new(errno(libc::EBADF, "volume is not open")));
        }
        Ok(Response::new(ok_errno()))
    }

    async fn create_volume(
        &self,
        request: Request<CreateVolumeRequest>,
    ) -> Result<Response<OpenVolumeResponse>, Status> {
        let request = request.into_inner();
        let fail = |err: Errno| {
            Ok(Response::new(OpenVolumeResponse {
                errno: err.errno,
                message: err.message,
                volume: 0,
            }))
        };
        if !valid_name(&request.name) {
            return fail(errno(libc::EINVAL, "invalid volume name"));
        }
        let dir = Arc::clone(&self.dir);
        let name = request.name;
        let size_bytes = request.size_bytes;
        let created = tokio::task::spawn_blocking(move || -> Result<StableFd, Errno> {
            let flags =
                libc::O_RDWR | libc::O_CREAT | libc::O_EXCL | libc::O_CLOEXEC | libc::O_NOFOLLOW;
            let path = dir.path().join(&name);
            let opened = dir
                .with_fd(|dirfd| open_at(dirfd, &name, flags, 0o644))
                .map_err(|error| {
                    let err = io_errno(error);
                    errno(err.errno, format!("create {name}: {}", err.message))
                })?;
            // SAFETY: `opened` is a freshly created regular file owned exclusively here.
            if unsafe { libc::ftruncate(opened.as_raw_fd(), size_bytes as libc::off_t) } != 0 {
                let err = io_errno(io::Error::last_os_error());
                drop(opened);
                let _ = dir.with_fd(|dirfd| unlink_name(dirfd, &name));
                return Err(err);
            }
            StableFd::adopt(opened, path, flags, false).map_err(io_errno)
        })
        .await
        .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        match created {
            Ok(fd) => {
                let id = self.next.fetch_add(1, Ordering::Relaxed);
                self.volumes
                    .write()
                    .unwrap_or_else(|err| err.into_inner())
                    .insert(id, Arc::new(fd));
                Ok(Response::new(OpenVolumeResponse {
                    errno: 0,
                    message: String::new(),
                    volume: id,
                }))
            }
            Err(err) => fail(err),
        }
    }

    async fn remove_volume(
        &self,
        request: Request<RemoveVolumeRequest>,
    ) -> Result<Response<RemoveVolumeResponse>, Status> {
        let request = request.into_inner();
        let reply = |err: Errno, removed: bool| {
            Ok(Response::new(RemoveVolumeResponse {
                errno: err.errno,
                message: err.message,
                removed,
            }))
        };
        if !valid_name(&request.name) {
            return reply(errno(libc::EINVAL, "invalid volume name"), false);
        }
        let dir = Arc::clone(&self.dir);
        let name = request.name;
        let res = tokio::task::spawn_blocking(move || -> (Errno, bool) {
            match remove_volume_in_dir(&dir, &name) {
                Ok(true) => (ok_errno(), true),
                Ok(false) => (ok_errno(), false),
                Err(error) => {
                    if error.kind() == io::ErrorKind::InvalidInput && error.raw_os_error().is_none()
                    {
                        (errno(libc::EINVAL, error.to_string()), false)
                    } else {
                        (io_errno(error), false)
                    }
                }
            }
        })
        .await
        .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        reply(res.0, res.1)
    }

    async fn rename_volume_no_replace(
        &self,
        request: Request<RenameVolumeNoReplaceRequest>,
    ) -> Result<Response<Errno>, Status> {
        let RenameVolumeNoReplaceRequest { src, dst } = request.into_inner();
        if !valid_name(&src) || !valid_name(&dst) {
            return Ok(Response::new(errno(libc::EINVAL, "invalid volume name")));
        }
        let dir = Arc::clone(&self.dir);
        let src = CString::new(src).expect("valid_name excludes NUL");
        let dst = CString::new(dst).expect("valid_name excludes NUL");
        let result = tokio::task::spawn_blocking(move || dir.rename_noreplace(&src, &dst))
            .await
            .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        Ok(Response::new(match result {
            Ok(()) => ok_errno(),
            Err(error) => io_errno(error),
        }))
    }

    async fn set_size(&self, request: Request<SetSizeRequest>) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        let size_bytes = request.size_bytes;
        let result = self
            .with_file(request.volume, move |fd| {
                // SAFETY: `fd` is held by `with_file` for this call.
                if unsafe { libc::ftruncate(fd, size_bytes as libc::off_t) } != 0 {
                    Err(io::Error::last_os_error())
                } else {
                    Ok(())
                }
            })
            .await;
        Ok(Response::new(match result {
            Ok(()) => ok_errno(),
            Err(err) => err,
        }))
    }

    async fn lock_volume(
        &self,
        request: Request<LockVolumeRequest>,
    ) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        let file = match self.get_file(request.volume) {
            Ok(file) => file,
            Err(err) => return Ok(Response::new(err)),
        };
        let nonblock = request.nonblock;
        let result = tokio::task::spawn_blocking(move || file.lock_exclusive(nonblock))
            .await
            .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        Ok(Response::new(match result {
            Ok(true) => ok_errno(),
            Ok(false) => errno(libc::EAGAIN, "lock is busy"),
            Err(error) => io_errno(error),
        }))
    }

    async fn unlock_volume(
        &self,
        request: Request<VolumeRequest>,
    ) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        let file = match self.get_file(request.volume) {
            Ok(file) => file,
            Err(err) => return Ok(Response::new(err)),
        };
        let result = tokio::task::spawn_blocking(move || file.unlock())
            .await
            .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        Ok(Response::new(match result {
            Ok(()) => ok_errno(),
            Err(error) => io_errno(error),
        }))
    }

    async fn zero_range(
        &self,
        request: Request<ZeroRangeRequest>,
    ) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        let offset = request.offset;
        let length = request.length;
        let result = self
            .with_file(request.volume, move |fd| punch_or_zero(fd, offset, length))
            .await;
        Ok(Response::new(match result {
            Ok(()) => ok_errno(),
            Err(err) => err,
        }))
    }

    async fn sync_namespace(&self, _request: Request<Empty>) -> Result<Response<Errno>, Status> {
        let dir = Arc::clone(&self.dir);
        let res = tokio::task::spawn_blocking(move || {
            dir.with_fd(|fd| loop {
                // SAFETY: `fd` is the directory descriptor held by `dir`.
                if unsafe { libc::fsync(fd) } == 0 {
                    return Ok(());
                }
                let error = io::Error::last_os_error();
                if error.kind() != io::ErrorKind::Interrupted {
                    return Err(error);
                }
            })
        })
        .await
        .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        Ok(Response::new(match res {
            Ok(()) => ok_errno(),
            Err(error) => io_errno(error),
        }))
    }

    async fn clone_volume(
        &self,
        request: Request<CloneVolumeRequest>,
    ) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        if !valid_name(&request.src) || !valid_name(&request.dst) || request.src == request.dst {
            return Ok(Response::new(errno(libc::EINVAL, "invalid clone names")));
        }
        let dir = Arc::clone(&self.dir);
        let src = request.src;
        let dst = request.dst;
        let res = tokio::task::spawn_blocking(move || clone_volume_in_dir(&dir, &src, &dst))
            .await
            .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        Ok(Response::new(match res {
            Ok(()) => ok_errno(),
            Err(error) => io_errno(error),
        }))
    }

    async fn link_volume(
        &self,
        request: Request<LinkVolumeRequest>,
    ) -> Result<Response<Errno>, Status> {
        if !self.fast_clone {
            return Ok(Response::new(errno(
                libc::ENOTSUP,
                "fast-clone is disabled on this server",
            )));
        }
        let request = request.into_inner();
        if !valid_name(&request.src) || !valid_name(&request.dst) || request.src == request.dst {
            return Ok(Response::new(errno(libc::EINVAL, "invalid link names")));
        }
        let dir = Arc::clone(&self.dir);
        let src = request.src;
        let dst = request.dst;
        let res = tokio::task::spawn_blocking(move || link_volume_in_dir(&dir, &src, &dst))
            .await
            .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        Ok(Response::new(match res {
            Ok(()) => ok_errno(),
            Err(error) => io_errno(error),
        }))
    }

    async fn materialize_volume(
        &self,
        request: Request<MaterializeVolumeRequest>,
    ) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        if !valid_name(&request.name) {
            return Ok(Response::new(errno(libc::EINVAL, "invalid volume name")));
        }
        let dir = Arc::clone(&self.dir);
        let name = request.name;
        let res = tokio::task::spawn_blocking(move || materialize_volume_in_dir(&dir, &name))
            .await
            .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        Ok(Response::new(match res {
            Ok(()) => ok_errno(),
            Err(error) => io_errno(error),
        }))
    }
}

/// # Safety
/// `fd` must be a valid open file descriptor for the duration of this call.
unsafe fn read_full(fd: RawFd, buf: &mut [u8], offset: u64) -> io::Result<()> {
    let mut rest = buf;
    let mut offset = offset;
    while !rest.is_empty() {
        let rc = libc::pread(
            fd,
            rest.as_mut_ptr() as *mut libc::c_void,
            rest.len(),
            offset as libc::off_t,
        );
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

/// # Safety
/// `fd` must be a valid open writable file descriptor for the duration of this call.
unsafe fn write_full(fd: RawFd, buf: &[u8], offset: u64) -> io::Result<()> {
    let mut rest = buf;
    let mut offset = offset;
    while !rest.is_empty() {
        let rc = libc::pwrite(
            fd,
            rest.as_ptr() as *const libc::c_void,
            rest.len(),
            offset as libc::off_t,
        );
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
        rest = &rest[n..];
        offset += n as u64;
    }
    Ok(())
}

fn sync_fd(fd: RawFd) -> io::Result<()> {
    loop {
        // SAFETY: `fd` is held by `with_file` for this call.
        if unsafe { libc::fdatasync(fd) } == 0 {
            return Ok(());
        }
        let error = io::Error::last_os_error();
        if error.kind() != io::ErrorKind::Interrupted {
            return Err(error);
        }
    }
}

fn unlink_name(dirfd: RawFd, name: &str) -> io::Result<()> {
    let c_name = std::ffi::CString::new(name)
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "invalid volume name"))?;
    // SAFETY: `c_name` is NUL-terminated. The kernel validates `dirfd`.
    if unsafe { libc::unlinkat(dirfd, c_name.as_ptr(), 0) } != 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(())
    }
}

fn punch_or_zero(fd: RawFd, mut offset: u64, mut len: u64) -> io::Result<()> {
    if len == 0 {
        return Ok(());
    }
    let mode = libc::FALLOC_FL_PUNCH_HOLE | libc::FALLOC_FL_KEEP_SIZE;
    // SAFETY: `fd` is held by `with_file` for this call.
    if unsafe { libc::fallocate(fd, mode, offset as libc::off_t, len as libc::off_t) } == 0 {
        return Ok(());
    }
    let error = io::Error::last_os_error();
    if !matches!(
        error.raw_os_error(),
        Some(libc::EOPNOTSUPP | libc::ENOSYS | libc::EINVAL)
    ) {
        return Err(error);
    }
    let zeros = [0u8; 65536];
    while len > 0 {
        let n = len.min(zeros.len() as u64) as usize;
        // SAFETY: `fd` is held by `with_file` and `zeros` covers `n` bytes.
        unsafe { write_full(fd, &zeros[..n], offset) }?;
        offset += n as u64;
        len -= n as u64;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::proto::shared_fs_server::SharedFs;
    use tonic::Request;

    fn temp_dir(label: &str) -> std::path::PathBuf {
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!(
            "cubestor-grpc-reopen-{label}-{}-{stamp}",
            std::process::id()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[tokio::test]
    async fn rename_validates_both_names_before_the_syscall() {
        let dir = temp_dir("rename");
        let svc = FsService::open(&dir).unwrap();
        let long = "x".repeat(NAME_MAX);
        for invalid in ["", ".", "..", "../escape", "a/b", "nul\0byte", &long] {
            for (src, dst) in [(invalid, "vol"), ("vol", invalid)] {
                let request = RenameVolumeNoReplaceRequest {
                    src: src.into(),
                    dst: dst.into(),
                };
                let response = svc
                    .rename_volume_no_replace(Request::new(request))
                    .await
                    .unwrap()
                    .into_inner();
                assert_eq!(response.errno, libc::EINVAL, "{src:?} -> {dst:?}");
            }
        }
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[tokio::test]
    async fn server_listing_hides_only_the_import_prefix() {
        let dir = temp_dir("list");
        for name in [".import.", ".import.pending", ".import", "vol.import.1"] {
            std::fs::write(dir.join(name), b"").unwrap();
        }
        let svc = FsService::open(&dir).unwrap();
        let response = svc
            .list_volumes(Request::new(Empty {}))
            .await
            .unwrap()
            .into_inner();
        assert_eq!(response.errno, 0);
        assert_eq!(response.names, [".import", "vol.import.1"]);
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[tokio::test]
    async fn stale_volume_and_directory_reopen() {
        let dir = temp_dir("svc");
        std::fs::write(dir.join("vol"), b"hello-shared").unwrap();
        let svc = FsService::open(&dir).unwrap();
        let opened = SharedFs::open_volume(
            &svc,
            Request::new(OpenVolumeRequest {
                name: "vol".to_string(),
                writable: true,
            }),
        )
        .await
        .unwrap()
        .into_inner();
        assert_eq!(opened.errno, 0, "{}", opened.message);
        svc.volumes
            .read()
            .unwrap_or_else(|err| err.into_inner())
            .get(&opened.volume)
            .unwrap()
            .poison()
            .unwrap();
        let read = SharedFs::read_at(
            &svc,
            Request::new(ReadAtRequest {
                volume: opened.volume,
                offset: 0,
                length: 12,
            }),
        )
        .await
        .unwrap()
        .into_inner();
        assert_eq!(read.errno, 0, "{}", read.message);
        assert_eq!(read.data, b"hello-shared");

        svc.dir.poison().unwrap();
        let synced = SharedFs::sync_namespace(&svc, Request::new(Empty {}))
            .await
            .unwrap()
            .into_inner();
        assert_eq!(synced.errno, 0, "{}", synced.message);
        let again = SharedFs::open_volume(
            &svc,
            Request::new(OpenVolumeRequest {
                name: "vol".to_string(),
                writable: false,
            }),
        )
        .await
        .unwrap()
        .into_inner();
        assert_eq!(again.errno, 0, "{}", again.message);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn open_sweeps_stale_materialize_temps_only() {
        use std::ffi::CString;
        use std::os::unix::ffi::OsStrExt;
        use std::time::{SystemTime, UNIX_EPOCH};

        let stamp = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        let dir = std::env::temp_dir().join(format!("cubestor-grpc-stale-tmp-{stamp}"));
        fs::create_dir_all(&dir).unwrap();
        let old_tmp = dir.join(".cubestor.materialize.old.1.1");
        let fresh_tmp = dir.join(".cubestor.materialize.fresh.1.2");
        let vol = dir.join("vol");
        fs::write(&old_tmp, b"old").unwrap();
        fs::write(&fresh_tmp, b"fresh").unwrap();
        fs::write(&vol, b"vol").unwrap();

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

        let _svc = FsService::open(&dir).unwrap();
        assert!(!old_tmp.exists());
        assert!(fresh_tmp.exists());
        assert!(vol.exists());
        let _ = fs::remove_dir_all(&dir);
    }
}
