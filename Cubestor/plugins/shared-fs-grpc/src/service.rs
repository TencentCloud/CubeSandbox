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
use std::fs;
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, RwLock};

use tonic::{Request, Response, Status};

use crate::proto::shared_fs_server::SharedFs;
use crate::proto::{
    CapabilitiesResponse, CreateVolumeRequest, Empty, Errno, GetSizeRequest, GetSizeResponse,
    ListVolumesResponse, LockVolumeRequest, OpenVolumeRequest, OpenVolumeResponse, ReadAtRequest,
    ReadAtResponse, RemoveVolumeRequest, RemoveVolumeResponse, SetSizeRequest, VolumeRequest,
    WriteAtRequest, WriteAtResponse, ZeroRangeRequest,
};

pub const CAP_FALLBACK: u32 = 1;
const NAME_MAX: usize = 256;
const MAX_READ_LEN: u32 = 4 * 1024 * 1024;

pub struct FsService {
    dir: PathBuf,
    dirfd: Arc<OwnedFd>,
    next: AtomicU64,
    volumes: RwLock<HashMap<u64, Arc<OwnedFd>>>,
}

impl FsService {
    pub fn open(dir: &Path) -> io::Result<Self> {
        let dir = fs::canonicalize(dir)?;
        if !dir.is_dir() {
            return Err(io::Error::new(
                io::ErrorKind::InvalidInput,
                "shared directory is not a directory",
            ));
        }
        let c_path = std::ffi::CString::new(dir.to_string_lossy().as_bytes()).map_err(|_| {
            io::Error::new(io::ErrorKind::InvalidInput, "directory path contains NUL")
        })?;
        // SAFETY: `c_path` is a valid NUL-terminated path string.
        let fd = unsafe {
            libc::open(
                c_path.as_ptr(),
                libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            )
        };
        if fd < 0 {
            return Err(io::Error::last_os_error());
        }
        Ok(Self {
            dir,
            // SAFETY: `fd >= 0` is a freshly opened directory descriptor owned exclusively here.
            dirfd: Arc::new(unsafe { OwnedFd::from_raw_fd(fd) }),
            next: AtomicU64::new(1),
            volumes: RwLock::new(HashMap::new()),
        })
    }

    fn get_fd(&self, volume: u64) -> Result<Arc<OwnedFd>, Errno> {
        let volumes = self.volumes.read().unwrap_or_else(|err| err.into_inner());
        volumes
            .get(&volume)
            .cloned()
            .ok_or_else(|| errno(libc::EBADF, "volume is not open"))
    }

    async fn with_fd<T, F>(&self, volume: u64, f: F) -> Result<T, Errno>
    where
        T: Send + 'static,
        F: FnOnce(RawFd) -> T + Send + 'static,
    {
        let file = self.get_fd(volume)?;
        tokio::task::spawn_blocking(move || f(file.as_raw_fd()))
            .await
            .map_err(|err| errno(libc::EIO, format!("blocking task failed: {err}")))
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
}

#[tonic::async_trait]
impl SharedFs for FsService {
    async fn capabilities(
        &self,
        _request: Request<Empty>,
    ) -> Result<Response<CapabilitiesResponse>, Status> {
        Ok(Response::new(CapabilitiesResponse {
            errno: 0,
            message: String::new(),
            caps: CAP_FALLBACK,
        }))
    }

    async fn list_volumes(
        &self,
        _request: Request<Empty>,
    ) -> Result<Response<ListVolumesResponse>, Status> {
        let dir = self.dir.clone();
        let res = tokio::task::spawn_blocking(move || -> Result<Vec<String>, Errno> {
            let mut names = Vec::new();
            let entries = fs::read_dir(&dir).map_err(io_errno)?;
            for entry in entries {
                let entry = entry.map_err(io_errno)?;
                let name = entry.file_name();
                let Some(name) = name.to_str() else {
                    continue;
                };
                if valid_name(name) {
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
        let c_name = match std::ffi::CString::new(request.name.clone()) {
            Ok(name) => name,
            Err(_) => {
                let err = errno(libc::EINVAL, "invalid volume name");
                return Ok(Response::new(OpenVolumeResponse {
                    errno: err.errno,
                    message: err.message,
                    volume: 0,
                }));
            }
        };
        let dirfd = Arc::clone(&self.dirfd);
        let name = request.name;
        let writable = request.writable;
        let opened = tokio::task::spawn_blocking(move || -> Result<OwnedFd, Errno> {
            let flags = (if writable {
                libc::O_RDWR
            } else {
                libc::O_RDONLY
            }) | libc::O_CLOEXEC
                | libc::O_NOCTTY
                | libc::O_NOFOLLOW;
            // SAFETY: `dirfd` is kept open by the `Arc<OwnedFd>` and `c_name` is NUL-terminated.
            let fd = unsafe { libc::openat(dirfd.as_raw_fd(), c_name.as_ptr(), flags, 0) };
            if fd < 0 {
                let err = io_errno(io::Error::last_os_error());
                return Err(errno(err.errno, format!("open {name}: {}", err.message)));
            }
            // SAFETY: `libc::stat` is a plain C struct initialized by `fstat` below.
            let mut stat = unsafe { std::mem::zeroed::<libc::stat>() };
            // SAFETY: `fd >= 0` is open and owned exclusively by this closure.
            if unsafe { libc::fstat(fd, &mut stat) } != 0 {
                let err = io_errno(io::Error::last_os_error());
                // SAFETY: Closing the failed descriptor before returning.
                unsafe { libc::close(fd) };
                return Err(err);
            }
            if (stat.st_mode & libc::S_IFMT) != libc::S_IFREG {
                // SAFETY: Closing the non-regular descriptor before returning.
                unsafe { libc::close(fd) };
                return Err(errno(
                    libc::EINVAL,
                    format!("shared {name} is not a regular file"),
                ));
            }
            // SAFETY: `fd >= 0` is a validated open regular file descriptor exclusively owned here.
            Ok(unsafe { OwnedFd::from_raw_fd(fd) })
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
            .with_fd(request.volume, move |fd| {
                let mut buf = vec![0u8; len];
                // SAFETY: `with_fd` keeps the `Arc<OwnedFd>` alive for the duration of this closure.
                unsafe { read_full(fd, &mut buf, offset) }.map(|()| buf)
            })
            .await;
        match result {
            Ok(Ok(buf)) => Ok(Response::new(ReadAtResponse {
                errno: 0,
                message: String::new(),
                data: buf,
            })),
            Ok(Err(error)) => {
                let err = io_errno(error);
                Ok(Response::new(ReadAtResponse {
                    errno: err.errno,
                    message: err.message,
                    data: Vec::new(),
                }))
            }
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
            .with_fd(request.volume, move |fd| {
                // SAFETY: `with_fd` keeps the `Arc<OwnedFd>` alive for the duration of this closure.
                unsafe { write_full(fd, &data, offset) }
            })
            .await;
        match result {
            Ok(Ok(())) => Ok(Response::new(WriteAtResponse {
                errno: 0,
                message: String::new(),
            })),
            Ok(Err(error)) => {
                let err = io_errno(error);
                Ok(Response::new(WriteAtResponse {
                    errno: err.errno,
                    message: err.message,
                }))
            }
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
            .with_fd(request.volume, |fd| {
                // SAFETY: `libc::stat` is a plain C struct and `fd` is kept open by `with_fd`.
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
            Ok(Ok(size_bytes)) => Ok(Response::new(GetSizeResponse {
                errno: 0,
                message: String::new(),
                size_bytes,
            })),
            Ok(Err(error)) => {
                let err = io_errno(error);
                Ok(Response::new(GetSizeResponse {
                    errno: err.errno,
                    message: err.message,
                    size_bytes: 0,
                }))
            }
            Err(err) => Ok(Response::new(GetSizeResponse {
                errno: err.errno,
                message: err.message,
                size_bytes: 0,
            })),
        }
    }

    async fn sync_data(&self, request: Request<VolumeRequest>) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        let result = self.with_fd(request.volume, sync_fd).await;
        Ok(Response::new(match result {
            Ok(code) => {
                if code == 0 {
                    ok_errno()
                } else {
                    errno(code, "fdatasync failed")
                }
            }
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
        let c_name = match std::ffi::CString::new(request.name.clone()) {
            Ok(name) => name,
            Err(_) => return fail(errno(libc::EINVAL, "invalid volume name")),
        };
        let dirfd = Arc::clone(&self.dirfd);
        let name = request.name;
        let size_bytes = request.size_bytes;
        let created = tokio::task::spawn_blocking(move || -> Result<OwnedFd, Errno> {
            // SAFETY: `dirfd` is kept open by `Arc<OwnedFd>` and `c_name` is NUL-terminated.
            let fd = unsafe {
                libc::openat(
                    dirfd.as_raw_fd(),
                    c_name.as_ptr(),
                    libc::O_RDWR
                        | libc::O_CREAT
                        | libc::O_EXCL
                        | libc::O_CLOEXEC
                        | libc::O_NOFOLLOW,
                    0o644,
                )
            };
            if fd < 0 {
                let err = io_errno(io::Error::last_os_error());
                return Err(errno(err.errno, format!("create {name}: {}", err.message)));
            }
            // SAFETY: `fd >= 0` is a freshly created regular file owned exclusively here.
            if unsafe { libc::ftruncate(fd, size_bytes as libc::off_t) } != 0 {
                let err = io_errno(io::Error::last_os_error());
                // SAFETY: Cleaning up the newly created fd and directory entry on failure.
                unsafe { libc::close(fd) };
                unsafe { libc::unlinkat(dirfd.as_raw_fd(), c_name.as_ptr(), 0) };
                return Err(err);
            }
            // SAFETY: `fd >= 0` is a freshly created descriptor exclusively owned here.
            Ok(unsafe { OwnedFd::from_raw_fd(fd) })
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
        let c_name = match std::ffi::CString::new(request.name.clone()) {
            Ok(name) => name,
            Err(_) => return reply(errno(libc::EINVAL, "invalid volume name"), false),
        };
        let dirfd = Arc::clone(&self.dirfd);
        let name = request.name;
        let res = tokio::task::spawn_blocking(move || -> (Errno, bool) {
            // SAFETY: `libc::stat` is a plain C struct initialized by `fstatat` below.
            let mut stat = unsafe { std::mem::zeroed::<libc::stat>() };
            // SAFETY: `dirfd` is kept open by `Arc<OwnedFd>` and `c_name` is NUL-terminated.
            if unsafe {
                libc::fstatat(
                    dirfd.as_raw_fd(),
                    c_name.as_ptr(),
                    &mut stat,
                    libc::AT_SYMLINK_NOFOLLOW,
                )
            } != 0
            {
                let error = io::Error::last_os_error();
                if error.raw_os_error() == Some(libc::ENOENT) {
                    return (ok_errno(), false);
                }
                return (io_errno(error), false);
            }
            if (stat.st_mode & libc::S_IFMT) != libc::S_IFREG {
                return (
                    errno(libc::EINVAL, format!("shared {name} is not a regular file")),
                    false,
                );
            }
            // SAFETY: `dirfd` is kept open by `Arc<OwnedFd>` and `c_name` is NUL-terminated.
            if unsafe { libc::unlinkat(dirfd.as_raw_fd(), c_name.as_ptr(), 0) } != 0 {
                let error = io::Error::last_os_error();
                if error.raw_os_error() == Some(libc::ENOENT) {
                    return (ok_errno(), false);
                }
                return (io_errno(error), false);
            }
            (ok_errno(), true)
        })
        .await
        .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        reply(res.0, res.1)
    }

    async fn set_size(&self, request: Request<SetSizeRequest>) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        let size_bytes = request.size_bytes;
        let result = self
            .with_fd(request.volume, move |fd| {
                // SAFETY: `with_fd` keeps `fd` open for the duration of this closure.
                if unsafe { libc::ftruncate(fd, size_bytes as libc::off_t) } != 0 {
                    io_errno(io::Error::last_os_error())
                } else {
                    ok_errno()
                }
            })
            .await;
        Ok(Response::new(result.unwrap_or_else(|err| err)))
    }

    async fn lock_volume(
        &self,
        request: Request<LockVolumeRequest>,
    ) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        let flags = if request.nonblock {
            libc::LOCK_EX | libc::LOCK_NB
        } else {
            libc::LOCK_EX
        };
        let result = self
            .with_fd(request.volume, move |fd| {
                // SAFETY: `with_fd` keeps `fd` open for the duration of this closure.
                if unsafe { libc::flock(fd, flags) } != 0 {
                    io_errno(io::Error::last_os_error())
                } else {
                    ok_errno()
                }
            })
            .await;
        Ok(Response::new(result.unwrap_or_else(|err| err)))
    }

    async fn unlock_volume(
        &self,
        request: Request<VolumeRequest>,
    ) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        let result = self
            .with_fd(request.volume, |fd| {
                // SAFETY: `with_fd` keeps `fd` open for the duration of this closure.
                if unsafe { libc::flock(fd, libc::LOCK_UN) } != 0 {
                    io_errno(io::Error::last_os_error())
                } else {
                    ok_errno()
                }
            })
            .await;
        Ok(Response::new(result.unwrap_or_else(|err| err)))
    }

    async fn zero_range(
        &self,
        request: Request<ZeroRangeRequest>,
    ) -> Result<Response<Errno>, Status> {
        let request = request.into_inner();
        let offset = request.offset;
        let length = request.length;
        let result = self
            .with_fd(request.volume, move |fd| {
                // SAFETY: `with_fd` keeps `fd` open for the duration of this closure.
                unsafe { punch_or_zero(fd, offset, length) }
            })
            .await;
        Ok(Response::new(result.unwrap_or_else(|err| err)))
    }

    async fn sync_namespace(&self, _request: Request<Empty>) -> Result<Response<Errno>, Status> {
        let dirfd = Arc::clone(&self.dirfd);
        let res = tokio::task::spawn_blocking(move || loop {
            // SAFETY: `dirfd` is kept open by `Arc<OwnedFd>`.
            if unsafe { libc::fsync(dirfd.as_raw_fd()) } == 0 {
                return ok_errno();
            }
            let error = io::Error::last_os_error();
            if error.kind() != io::ErrorKind::Interrupted {
                return io_errno(error);
            }
        })
        .await
        .map_err(|err| Status::internal(format!("blocking task failed: {err}")))?;
        Ok(Response::new(res))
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

fn sync_fd(fd: RawFd) -> i32 {
    loop {
        // SAFETY: `with_fd` keeps `fd` open for the duration of this call.
        if unsafe { libc::fdatasync(fd) } == 0 {
            return 0;
        }
        let error = io::Error::last_os_error();
        if error.kind() != io::ErrorKind::Interrupted {
            return error.raw_os_error().unwrap_or(libc::EIO);
        }
    }
}

/// # Safety
/// `fd` must be a valid open writable file descriptor for the duration of this call.
unsafe fn punch_or_zero(fd: RawFd, mut offset: u64, mut len: u64) -> Errno {
    if len == 0 {
        return ok_errno();
    }
    let mode = libc::FALLOC_FL_PUNCH_HOLE | libc::FALLOC_FL_KEEP_SIZE;
    if libc::fallocate(fd, mode, offset as libc::off_t, len as libc::off_t) == 0 {
        return ok_errno();
    }
    let error = io::Error::last_os_error();
    if !matches!(
        error.raw_os_error(),
        Some(libc::EOPNOTSUPP | libc::ENOSYS | libc::EINVAL)
    ) {
        return io_errno(error);
    }
    let zeros = [0u8; 65536];
    while len > 0 {
        let n = len.min(zeros.len() as u64) as usize;
        if let Err(error) = write_full(fd, &zeros[..n], offset) {
            return io_errno(error);
        }
        offset += n as u64;
        len -= n as u64;
    }
    ok_errno()
}
