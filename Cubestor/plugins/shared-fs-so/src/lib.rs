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

//! Reference plugin. It serves one directory with the same file layout as the
//! built-in shared store. It is a load test for the C ABI, not the production path.

#[cfg(not(target_os = "linux"))]
compile_error!("cubestor-shared-fs-so only supports Linux");

use std::ffi::{CStr, CString};
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::os::raw::{c_char, c_int, c_void};
use std::sync::Mutex;

const ABI: u32 = 1;
const CAP_FALLBACK: u32 = 1;

struct Directory {
    dirfd: OwnedFd,
}

struct Volume {
    fd: OwnedFd,
}

static STATE: Mutex<Option<Directory>> = Mutex::new(None);

#[repr(C)]
pub struct PluginV1 {
    abi_version: u32,
    init: Option<unsafe extern "C" fn(*const c_char, *mut c_char, usize) -> c_int>,
    shutdown: Option<unsafe extern "C" fn()>,
    capabilities: Option<unsafe extern "C" fn(*mut u32) -> c_int>,
    list_volumes: Option<unsafe extern "C" fn(ListCallback, *mut c_void) -> c_int>,
    open_volume: Option<
        unsafe extern "C" fn(*const c_char, c_int, *mut *mut c_void, *mut c_char, usize) -> c_int,
    >,
    read_at: Option<unsafe extern "C" fn(*mut c_void, u64, *mut u8, usize) -> c_int>,
    write_at: Option<unsafe extern "C" fn(*mut c_void, u64, *const u8, usize) -> c_int>,
    get_size: Option<unsafe extern "C" fn(*mut c_void, *mut u64) -> c_int>,
    sync_data: Option<unsafe extern "C" fn(*mut c_void) -> c_int>,
    close_volume: Option<unsafe extern "C" fn(*mut c_void)>,
}

type ListCallback = unsafe extern "C" fn(*const c_char, *mut c_void) -> c_int;

static VTABLE: PluginV1 = PluginV1 {
    abi_version: ABI,
    init: Some(plugin_init),
    shutdown: Some(plugin_shutdown),
    capabilities: Some(plugin_capabilities),
    list_volumes: Some(plugin_list_volumes),
    open_volume: Some(plugin_open_volume),
    read_at: Some(plugin_read_at),
    write_at: Some(plugin_write_at),
    get_size: Some(plugin_get_size),
    sync_data: Some(plugin_sync_data),
    close_volume: Some(plugin_close_volume),
};

/// Export the v1 data-plane plugin vtable.
///
/// # Safety
/// If `out` is non-null, it must be valid for writing a `*const PluginV1` pointer.
#[no_mangle]
pub unsafe extern "C" fn cubestor_shared_plugin_v1(out: *mut *const PluginV1) -> c_int {
    if out.is_null() {
        return libc::EINVAL;
    }
    *out = &VTABLE;
    0
}

fn write_err(err: *mut c_char, err_len: usize, message: &str) {
    if err.is_null() || err_len == 0 {
        return;
    }
    let bytes = message.as_bytes();
    let n = bytes.len().min(err_len - 1);
    // SAFETY: Caller passes a writable `err` buffer of at least `err_len` bytes;
    // `n <= err_len - 1`, so copying `n` bytes plus the NUL terminator stays in bounds.
    unsafe {
        std::ptr::copy_nonoverlapping(bytes.as_ptr(), err as *mut u8, n);
        *err.add(n) = 0;
    }
}

unsafe extern "C" fn plugin_init(config: *const c_char, err: *mut c_char, err_len: usize) -> c_int {
    if config.is_null() {
        write_err(err, err_len, "missing plugin config");
        return libc::EINVAL;
    }
    let text = match CStr::from_ptr(config).to_str() {
        Ok(text) => text,
        Err(_) => {
            write_err(err, err_len, "plugin config is not utf-8");
            return libc::EINVAL;
        }
    };
    if text.is_empty() {
        write_err(err, err_len, "plugin config is empty");
        return libc::EINVAL;
    }
    let mut state = STATE.lock().unwrap_or_else(|error| error.into_inner());
    if state.is_some() {
        write_err(err, err_len, "shared plugin is already initialized");
        return libc::EBUSY;
    }
    let c_path = match CString::new(text) {
        Ok(path) => path,
        Err(_) => {
            write_err(err, err_len, "plugin config contains NUL");
            return libc::EINVAL;
        }
    };
    let fd = libc::open(
        c_path.as_ptr(),
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
    );
    if fd < 0 {
        write_err(
            err,
            err_len,
            &format!("open {text}: {}", io::Error::last_os_error()),
        );
        return io::Error::last_os_error()
            .raw_os_error()
            .unwrap_or(libc::EIO);
    }
    *state = Some(Directory {
        dirfd: OwnedFd::from_raw_fd(fd),
    });
    0
}

unsafe extern "C" fn plugin_shutdown() {
    *STATE.lock().unwrap_or_else(|error| error.into_inner()) = None;
}

unsafe extern "C" fn plugin_capabilities(caps: *mut u32) -> c_int {
    if caps.is_null() {
        return libc::EINVAL;
    }
    *caps = CAP_FALLBACK;
    0
}

unsafe extern "C" fn plugin_list_volumes(callback: ListCallback, user_data: *mut c_void) -> c_int {
    if user_data.is_null() {
        return libc::EINVAL;
    }
    let state = STATE.lock().unwrap_or_else(|error| error.into_inner());
    let Some(dir) = state.as_ref() else {
        return libc::EINVAL;
    };
    let fd = libc::openat(
        dir.dirfd.as_raw_fd(),
        c".".as_ptr(),
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
    );
    if fd < 0 {
        return io::Error::last_os_error()
            .raw_os_error()
            .unwrap_or(libc::EIO);
    }
    let directory = libc::fdopendir(fd);
    if directory.is_null() {
        libc::close(fd);
        return io::Error::last_os_error()
            .raw_os_error()
            .unwrap_or(libc::EIO);
    }
    loop {
        *libc::__errno_location() = 0;
        let entry = libc::readdir(directory);
        if entry.is_null() {
            let error = *libc::__errno_location();
            libc::closedir(directory);
            return if error == 0 { 0 } else { error };
        }
        let name = CStr::from_ptr((*entry).d_name.as_ptr());
        let Ok(name) = name.to_str() else {
            continue;
        };
        if !valid_volume_name(name) {
            continue;
        }
        let rc = callback((*entry).d_name.as_ptr(), user_data);
        if rc != 0 {
            libc::closedir(directory);
            return rc;
        }
    }
}

unsafe extern "C" fn plugin_open_volume(
    name: *const c_char,
    writable: c_int,
    volume: *mut *mut c_void,
    err: *mut c_char,
    err_len: usize,
) -> c_int {
    if name.is_null() || volume.is_null() {
        write_err(err, err_len, "missing volume name");
        return libc::EINVAL;
    }
    let text = match CStr::from_ptr(name).to_str() {
        Ok(text) => text,
        Err(_) => {
            write_err(err, err_len, "volume name is not utf-8");
            return libc::EINVAL;
        }
    };
    if text.is_empty() || text.len() >= 256 || text.contains('/') || text == "." || text == ".." {
        write_err(err, err_len, "invalid volume name");
        return libc::EINVAL;
    }
    let state = STATE.lock().unwrap_or_else(|error| error.into_inner());
    let Some(dir) = state.as_ref() else {
        write_err(err, err_len, "shared plugin is not initialized");
        return libc::EINVAL;
    };
    let c_name = match CString::new(text) {
        Ok(name) => name,
        Err(_) => {
            write_err(err, err_len, "invalid volume name");
            return libc::EINVAL;
        }
    };
    let flags = (if writable != 0 {
        libc::O_RDWR
    } else {
        libc::O_RDONLY
    }) | libc::O_CLOEXEC
        | libc::O_NOCTTY
        | libc::O_NOFOLLOW;
    let fd = libc::openat(dir.dirfd.as_raw_fd(), c_name.as_ptr(), flags, 0);
    if fd < 0 {
        let error = io::Error::last_os_error();
        write_err(err, err_len, &format!("open {text}: {error}"));
        return error.raw_os_error().unwrap_or(libc::EIO);
    }
    let mut stat = std::mem::zeroed::<libc::stat>();
    if libc::fstat(fd, &mut stat) != 0 {
        let error = io::Error::last_os_error();
        libc::close(fd);
        write_err(err, err_len, &format!("fstat {text}: {error}"));
        return error.raw_os_error().unwrap_or(libc::EIO);
    }
    if (stat.st_mode & libc::S_IFMT) != libc::S_IFREG {
        libc::close(fd);
        write_err(
            err,
            err_len,
            &format!("shared {text} is not a regular file"),
        );
        return libc::EINVAL;
    }
    let opened = Box::new(Volume {
        fd: OwnedFd::from_raw_fd(fd),
    });
    *volume = Box::into_raw(opened) as *mut c_void;
    0
}

unsafe extern "C" fn plugin_read_at(
    volume: *mut c_void,
    offset: u64,
    buf: *mut u8,
    len: usize,
) -> c_int {
    io_rc(volume_io(volume, offset, buf, len, false))
}

unsafe extern "C" fn plugin_write_at(
    volume: *mut c_void,
    offset: u64,
    buf: *const u8,
    len: usize,
) -> c_int {
    io_rc(volume_io(volume, offset, buf as *mut u8, len, true))
}

unsafe fn volume_io(
    volume: *mut c_void,
    mut offset: u64,
    mut buf: *mut u8,
    mut len: usize,
    write: bool,
) -> io::Result<()> {
    let Some(volume) = volume_ref(volume) else {
        return Err(io::Error::from_raw_os_error(libc::EINVAL));
    };
    let fd = volume.fd.as_raw_fd();
    while len > 0 {
        let rc = if write {
            libc::pwrite(fd, buf as *const c_void, len, offset as libc::off_t)
        } else {
            libc::pread(fd, buf as *mut c_void, len, offset as libc::off_t)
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
        buf = buf.add(n);
        len -= n;
        offset += n as u64;
    }
    Ok(())
}

unsafe extern "C" fn plugin_get_size(volume: *mut c_void, out: *mut u64) -> c_int {
    if out.is_null() {
        return libc::EINVAL;
    }
    let Some(volume) = volume_ref(volume) else {
        return libc::EINVAL;
    };
    let mut stat = std::mem::zeroed::<libc::stat>();
    if libc::fstat(volume.fd.as_raw_fd(), &mut stat) != 0 {
        return io::Error::last_os_error()
            .raw_os_error()
            .unwrap_or(libc::EIO);
    }
    *out = stat.st_size as u64;
    0
}

unsafe extern "C" fn plugin_sync_data(volume: *mut c_void) -> c_int {
    let Some(volume) = volume_ref(volume) else {
        return libc::EINVAL;
    };
    sync_fd(volume.fd.as_raw_fd())
}

unsafe extern "C" fn plugin_close_volume(volume: *mut c_void) {
    if !volume.is_null() {
        drop(Box::from_raw(volume as *mut Volume));
    }
}

unsafe fn volume_ref<'a>(volume: *mut c_void) -> Option<&'a Volume> {
    if volume.is_null() {
        None
    } else {
        Some(&*(volume as *const Volume))
    }
}

fn io_rc(result: io::Result<()>) -> c_int {
    match result {
        Ok(()) => 0,
        Err(error) => error.raw_os_error().unwrap_or(libc::EIO),
    }
}

unsafe fn pwrite_fd(fd: RawFd, buf: &[u8], offset: u64) -> io::Result<()> {
    let mut rest = buf;
    let mut offset = offset;
    while !rest.is_empty() {
        let rc = libc::pwrite(
            fd,
            rest.as_ptr() as *const c_void,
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

fn sync_fd(fd: RawFd) -> c_int {
    loop {
        // SAFETY: `fd` is an open volume file descriptor borrowed from `Volume`.
        if unsafe { libc::fdatasync(fd) } == 0 {
            return 0;
        }
        let error = io::Error::last_os_error();
        if error.kind() != io::ErrorKind::Interrupted {
            return error.raw_os_error().unwrap_or(libc::EIO);
        }
    }
}

const CONTROL_ABI: u32 = 1;

#[repr(C)]
pub struct ControlV1 {
    abi_version: u32,
    create_volume: Option<
        unsafe extern "C" fn(*const c_char, u64, *mut *mut c_void, *mut c_char, usize) -> c_int,
    >,
    remove_volume:
        Option<unsafe extern "C" fn(*const c_char, *mut c_int, *mut c_char, usize) -> c_int>,
    set_size: Option<unsafe extern "C" fn(*mut c_void, u64) -> c_int>,
    lock_exclusive: Option<unsafe extern "C" fn(*mut c_void, c_int) -> c_int>,
    unlock: Option<unsafe extern "C" fn(*mut c_void) -> c_int>,
    zero_range: Option<unsafe extern "C" fn(*mut c_void, u64, u64) -> c_int>,
    sync_namespace: Option<unsafe extern "C" fn() -> c_int>,
}

static CONTROL: ControlV1 = ControlV1 {
    abi_version: CONTROL_ABI,
    create_volume: Some(control_create_volume),
    remove_volume: Some(control_remove_volume),
    set_size: Some(control_set_size),
    lock_exclusive: Some(control_lock_exclusive),
    unlock: Some(control_unlock),
    zero_range: Some(control_zero_range),
    sync_namespace: Some(control_sync_namespace),
};

/// Export the v1 control-plane plugin vtable.
///
/// # Safety
/// If `out` is non-null, it must be valid for writing a `*const ControlV1` pointer.
#[no_mangle]
pub unsafe extern "C" fn cubestor_shared_plugin_control_v1(out: *mut *const ControlV1) -> c_int {
    if out.is_null() {
        return libc::EINVAL;
    }
    *out = &CONTROL;
    0
}

fn valid_volume_name(text: &str) -> bool {
    !text.is_empty() && text.len() < 256 && !text.contains('/') && text != "." && text != ".."
}

unsafe extern "C" fn control_create_volume(
    name: *const c_char,
    length: u64,
    volume: *mut *mut c_void,
    err: *mut c_char,
    err_len: usize,
) -> c_int {
    if name.is_null() || volume.is_null() {
        write_err(err, err_len, "missing volume name");
        return libc::EINVAL;
    }
    let text = match CStr::from_ptr(name).to_str() {
        Ok(text) if valid_volume_name(text) => text,
        _ => {
            write_err(err, err_len, "invalid volume name");
            return libc::EINVAL;
        }
    };
    let state = STATE.lock().unwrap_or_else(|error| error.into_inner());
    let Some(dir) = state.as_ref() else {
        write_err(err, err_len, "shared plugin is not initialized");
        return libc::EINVAL;
    };
    let c_name = match CString::new(text) {
        Ok(name) => name,
        Err(_) => {
            write_err(err, err_len, "invalid volume name");
            return libc::EINVAL;
        }
    };
    let fd = libc::openat(
        dir.dirfd.as_raw_fd(),
        c_name.as_ptr(),
        libc::O_RDWR | libc::O_CREAT | libc::O_EXCL | libc::O_CLOEXEC,
        0o644,
    );
    if fd < 0 {
        let error = io::Error::last_os_error();
        write_err(err, err_len, &format!("create {text}: {error}"));
        return error.raw_os_error().unwrap_or(libc::EIO);
    }
    if libc::ftruncate(fd, length as libc::off_t) != 0 {
        let error = io::Error::last_os_error();
        libc::close(fd);
        libc::unlinkat(dir.dirfd.as_raw_fd(), c_name.as_ptr(), 0);
        write_err(err, err_len, &format!("truncate {text}: {error}"));
        return error.raw_os_error().unwrap_or(libc::EIO);
    }
    let opened = Box::new(Volume {
        fd: OwnedFd::from_raw_fd(fd),
    });
    *volume = Box::into_raw(opened) as *mut c_void;
    0
}

unsafe extern "C" fn control_remove_volume(
    name: *const c_char,
    removed: *mut c_int,
    err: *mut c_char,
    err_len: usize,
) -> c_int {
    if name.is_null() || removed.is_null() {
        write_err(err, err_len, "missing volume name");
        return libc::EINVAL;
    }
    let text = match CStr::from_ptr(name).to_str() {
        Ok(text) if valid_volume_name(text) => text,
        _ => {
            write_err(err, err_len, "invalid volume name");
            return libc::EINVAL;
        }
    };
    let state = STATE.lock().unwrap_or_else(|error| error.into_inner());
    let Some(dir) = state.as_ref() else {
        write_err(err, err_len, "shared plugin is not initialized");
        return libc::EINVAL;
    };
    let c_name = match CString::new(text) {
        Ok(name) => name,
        Err(_) => {
            write_err(err, err_len, "invalid volume name");
            return libc::EINVAL;
        }
    };
    let mut stat = std::mem::zeroed::<libc::stat>();
    if libc::fstatat(
        dir.dirfd.as_raw_fd(),
        c_name.as_ptr(),
        &mut stat,
        libc::AT_SYMLINK_NOFOLLOW,
    ) != 0
    {
        let error = io::Error::last_os_error();
        if error.raw_os_error() == Some(libc::ENOENT) {
            *removed = 0;
            return 0;
        }
        write_err(err, err_len, &format!("stat {text}: {error}"));
        return error.raw_os_error().unwrap_or(libc::EIO);
    }
    if (stat.st_mode & libc::S_IFMT) != libc::S_IFREG {
        write_err(
            err,
            err_len,
            &format!("shared {text} is not a regular file"),
        );
        return libc::EINVAL;
    }
    if libc::unlinkat(dir.dirfd.as_raw_fd(), c_name.as_ptr(), 0) != 0 {
        let error = io::Error::last_os_error();
        if error.raw_os_error() == Some(libc::ENOENT) {
            *removed = 0;
            return 0;
        }
        write_err(err, err_len, &format!("unlink {text}: {error}"));
        return error.raw_os_error().unwrap_or(libc::EIO);
    }
    *removed = 1;
    0
}

unsafe extern "C" fn control_set_size(volume: *mut c_void, size_bytes: u64) -> c_int {
    let Some(volume) = volume_ref(volume) else {
        return libc::EINVAL;
    };
    if libc::ftruncate(volume.fd.as_raw_fd(), size_bytes as libc::off_t) != 0 {
        return io::Error::last_os_error()
            .raw_os_error()
            .unwrap_or(libc::EIO);
    }
    0
}

unsafe extern "C" fn control_lock_exclusive(volume: *mut c_void, nonblock: c_int) -> c_int {
    let Some(volume) = volume_ref(volume) else {
        return libc::EINVAL;
    };
    let flags = if nonblock != 0 {
        libc::LOCK_EX | libc::LOCK_NB
    } else {
        libc::LOCK_EX
    };
    if libc::flock(volume.fd.as_raw_fd(), flags) != 0 {
        return io::Error::last_os_error()
            .raw_os_error()
            .unwrap_or(libc::EIO);
    }
    0
}

unsafe extern "C" fn control_unlock(volume: *mut c_void) -> c_int {
    let Some(volume) = volume_ref(volume) else {
        return libc::EINVAL;
    };
    if libc::flock(volume.fd.as_raw_fd(), libc::LOCK_UN) != 0 {
        return io::Error::last_os_error()
            .raw_os_error()
            .unwrap_or(libc::EIO);
    }
    0
}

unsafe extern "C" fn control_zero_range(volume: *mut c_void, offset: u64, length: u64) -> c_int {
    let Some(volume) = volume_ref(volume) else {
        return libc::EINVAL;
    };
    punch_or_zero(volume.fd.as_raw_fd(), offset, length)
}

unsafe extern "C" fn control_sync_namespace() -> c_int {
    let state = STATE.lock().unwrap_or_else(|error| error.into_inner());
    let Some(dir) = state.as_ref() else {
        return libc::EINVAL;
    };
    loop {
        if libc::fsync(dir.dirfd.as_raw_fd()) == 0 {
            return 0;
        }
        let error = io::Error::last_os_error();
        if error.kind() != io::ErrorKind::Interrupted {
            return error.raw_os_error().unwrap_or(libc::EIO);
        }
    }
}

unsafe fn punch_or_zero(fd: RawFd, mut offset: u64, mut len: u64) -> c_int {
    if len == 0 {
        return 0;
    }
    let mode = libc::FALLOC_FL_PUNCH_HOLE | libc::FALLOC_FL_KEEP_SIZE;
    let rc = libc::fallocate(fd, mode, offset as libc::off_t, len as libc::off_t);
    if rc == 0 {
        return 0;
    }
    let error = io::Error::last_os_error();
    if !matches!(
        error.raw_os_error(),
        Some(libc::EOPNOTSUPP | libc::ENOSYS | libc::EINVAL)
    ) {
        return error.raw_os_error().unwrap_or(libc::EIO);
    }
    let zeros = [0u8; 65536];
    while len > 0 {
        let n = len.min(zeros.len() as u64) as usize;
        if let Err(error) = pwrite_fd(fd, &zeros[..n], offset) {
            return error.raw_os_error().unwrap_or(libc::EIO);
        }
        offset += n as u64;
        len -= n as u64;
    }
    0
}
