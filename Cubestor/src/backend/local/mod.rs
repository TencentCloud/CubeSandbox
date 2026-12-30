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

//! Local single-directory cubestor images with no shared layer.
//!
//! Each export is one v1 image in `dir`: header, block map, allocation bitmap,
//! delta bitmap, and data blocks. Create marks the file `FULL`. Clone keeps that mark and
//! sets `FOLLOW` only when requested.

use std::ffi::CString;
use std::fs;
use std::io;
use std::os::fd::{AsRawFd, OwnedFd, RawFd};
use std::path::Path;
use std::sync::Arc;

use crate::backend::overlay::format::{unix_time, CUBESTOR_L_F_READONLY, CUBESTOR_L_F_RECLAIMABLE};
use crate::backend::overlay::{
    align4096, bitmap_bytes, chunk_crc_begin, chunk_delta_bitmap_begin, chunk_meta_begin,
    crc32c_zero_page, crc_bytes, local_header_update, patch_u32, store_crc32c, volume_image_len,
    CubestorInfo, CubestorState, LocalCacheOptions, LocalCachePolicy, VerifyPolicy,
    WriteBehindConfig, CUBESTOR_G_F_FULL, CUBESTOR_HEADER_SIZE, CUBESTOR_L_F_FOLLOW,
    CUBESTOR_OFF_PRIORITY, CUBESTOR_OFF_VIRTUAL_SIZE,
};
use crate::core::{Backend, Error, Result};
use crate::io_util::{
    copy_file_at, fdatasync_fd, fstat_fd, fsync_dir, fsync_fd, ftruncate_fd, lock_file_try,
    lock_file_try_shared, open_path, openat_fd, pread_full, punch_hole_or_zero, pwrite_full,
    read_header, renameat_noreplace, unlinkat_name,
};
use crate::observe;
use crate::ratelimit::{RwLimit, StorageRateLimit};

pub struct LocalBackend {
    state: Arc<CubestorState>,
}

impl LocalBackend {
    pub fn open(dir: &Path, follow_enabled: bool) -> Result<Self> {
        Self::open_with_limits(
            dir,
            follow_enabled,
            RwLimit::unlimited(),
            RwLimit::unlimited(),
        )
    }

    pub fn open_with_limits(
        dir: &Path,
        follow_enabled: bool,
        volume: RwLimit,
        local: RwLimit,
    ) -> Result<Self> {
        let abs = fs::canonicalize(dir).map_err(|e| Error::from_io("local dir", e))?;
        if !abs.is_dir() {
            return Err(Error::einval("local backend dir must be a directory"));
        }
        let dirfd = open_path(
            &abs,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .map_err(|e| Error::from_io("open local dir", e))?;
        let mut state =
            CubestorState::open_local(abs.to_string_lossy().into_owned(), dirfd, follow_enabled)?;
        state.install_limits(
            volume,
            StorageRateLimit {
                local,
                shared: RwLimit::unlimited(),
            },
        );
        observe::info(format_args!("local backend dir {}", abs.display()));
        Ok(Self {
            state: Arc::new(state),
        })
    }

    pub fn set_verify_policy(&self, policy: VerifyPolicy) {
        self.state.set_verify_policy(policy);
    }

    pub fn set_local_prealloc_window_bytes(&self, window_bytes: u64) {
        self.state.set_local_prealloc_window_bytes(window_bytes);
    }

    pub fn set_local_cache_policy(&self, policy: LocalCachePolicy) {
        self.state.set_local_cache_policy(policy);
    }

    pub(crate) fn configure_local_cache(
        &self,
        policy: LocalCachePolicy,
        config: WriteBehindConfig,
    ) -> Result<()> {
        self.state.configure_local_cache(policy, config)
    }
}

impl Backend for LocalBackend {
    fn name(&self) -> &'static str {
        "local"
    }

    fn list_exports(&self) -> Result<Vec<String>> {
        self.state.list_exports()
    }

    fn open(
        &self,
        export_name: &str,
        force_readonly: bool,
    ) -> Result<Arc<dyn crate::core::Session>> {
        let session = self.state.open_session(export_name, force_readonly)?;
        Ok(Arc::new(session))
    }

    fn set_local_flags(&self, export_name: &str, flags: u64) -> Result<()> {
        self.state.set_local_flags(export_name, flags)
    }

    fn shutdown(&self) {
        self.state.flush_all_and_drain();
    }
}

pub fn check_name(name: &str) -> Result<()> {
    if name.is_empty() || name == "." || name == ".." || name.contains('/') || name.contains('\0') {
        return Err(Error::einval(format!("invalid file name '{name}'")));
    }
    if name.starts_with('.') {
        return Err(Error::einval(format!("invalid file name '{name}'")));
    }
    Ok(())
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum StageHookPoint {
    MidStage,
    BeforePublish,
    PublishRename,
}

#[cfg(not(test))]
#[inline(always)]
fn run_stage_hook(_point: StageHookPoint) -> io::Result<()> {
    Ok(())
}

#[cfg(test)]
fn run_stage_hook(point: StageHookPoint) -> io::Result<()> {
    tests::run_hook(point)
}

fn truncate_utf8(s: &str, max_bytes: usize) -> &str {
    if s.len() <= max_bytes {
        return s;
    }
    let mut end = max_bytes;
    while end > 0 && !s.is_char_boundary(end) {
        end -= 1;
    }
    &s[..end]
}

fn staged_temp_name(target_name: &str) -> Result<String> {
    let uuid = crate::backend::overlay::format::new_volume_uuid()
        .map_err(|e| Error::from_io(&format!("uuid {target_name}"), e))?;
    let pid = std::process::id();
    // Keep total filename <= 255 bytes (Linux NAME_MAX).
    // Leading '.' (1) + stem (<=180) + '.' (1) + pid (<=10) + '.' (1) + uuid (32) + ".tmp" (4) <= 229.
    let stem = truncate_utf8(target_name, 180);
    Ok(format!(
        ".{stem}.{pid}.{:032x}.tmp",
        u128::from_be_bytes(uuid)
    ))
}

fn ensure_target_absent(dfd: RawFd, name: &str) -> Result<()> {
    let cname =
        CString::new(name).map_err(|_| Error::einval(format!("invalid file name '{name}'")))?;
    let mut st: libc::stat = unsafe { std::mem::zeroed() };
    // SAFETY: `cname` is a valid NUL-terminated string and `st` is valid for writes.
    let rc = unsafe { libc::fstatat(dfd, cname.as_ptr(), &mut st, libc::AT_SYMLINK_NOFOLLOW) };
    if rc == 0 {
        return Err(Error::eexist(format!("{name} already exists"))
            .with_code(crate::ErrorCode::VolumeAlreadyExists));
    }
    let err = io::Error::last_os_error();
    if err.raw_os_error() == Some(libc::ENOENT) {
        Ok(())
    } else {
        Err(Error::from_io(&format!("stat {name}"), err))
    }
}

/// Hidden temporary file in the target directory with RAII cleanup on failure.
///
/// The temporary file starts with `.` so `check_name`, `local::list`, and
/// `CubestorState::list_exports` ignore it until atomically published via
/// `renameat_noreplace`.
struct StagedLocalFile<'a> {
    dfd: &'a OwnedFd,
    tmp_name: Option<String>,
    fd: Option<OwnedFd>,
}

impl<'a> StagedLocalFile<'a> {
    fn create(dfd: &'a OwnedFd, target_name: &str) -> Result<Self> {
        const MAX_ATTEMPTS: usize = 16;
        for _ in 0..MAX_ATTEMPTS {
            let tmp_name = staged_temp_name(target_name)?;
            match openat_fd(
                dfd.as_raw_fd(),
                &tmp_name,
                libc::O_RDWR | libc::O_CREAT | libc::O_EXCL | libc::O_CLOEXEC,
                0o644,
            ) {
                Ok(fd) => {
                    return Ok(Self {
                        dfd,
                        tmp_name: Some(tmp_name),
                        fd: Some(fd),
                    });
                }
                Err(e) if e.raw_os_error() == Some(libc::EEXIST) => continue,
                Err(e) => return Err(Error::from_io(&format!("create {target_name}"), e)),
            }
        }
        Err(Error::eexist(format!(
            "failed to allocate unique temporary file for {target_name}"
        )))
    }

    fn fd(&self) -> RawFd {
        self.fd.as_ref().expect("staged file is open").as_raw_fd()
    }

    fn publish(mut self, target_name: &str) -> Result<()> {
        run_stage_hook(StageHookPoint::BeforePublish)
            .map_err(|e| Error::from_io(&format!("publish {target_name}"), e))?;
        let tmp_name = self.tmp_name.as_deref().expect("staged file unpublished");
        let rename_res = run_stage_hook(StageHookPoint::PublishRename).and_then(|()| {
            renameat_noreplace(
                self.dfd.as_raw_fd(),
                Path::new(tmp_name),
                Path::new(target_name),
            )
        });
        rename_res.map_err(|e| match e.raw_os_error() {
            Some(libc::EEXIST) => Error::eexist(format!("{target_name} already exists"))
                .with_code(crate::ErrorCode::VolumeAlreadyExists),
            Some(libc::ENOTSUP) => Error::enotsup(format!(
                "publish {target_name}: filesystem does not support atomic no-replace rename"
            ))
            .with_code(crate::ErrorCode::Unsupported),
            _ => Error::from_io(&format!("publish {target_name}"), e),
        })?;
        // The atomic rename succeeded; disarm cleanup before fsync_fd so a
        // directory sync failure never removes the published or temporary name.
        self.tmp_name = None;
        drop(self.fd.take());
        fsync_fd(self.dfd.as_raw_fd()).map_err(|e| Error::from_io("fsync dir", e))?;
        Ok(())
    }
}

impl Drop for StagedLocalFile<'_> {
    fn drop(&mut self) {
        drop(self.fd.take());
        if let Some(tmp_name) = self.tmp_name.take() {
            unlinkat_name(self.dfd.as_raw_fd(), &tmp_name);
            let _ = fsync_fd(self.dfd.as_raw_fd());
        }
    }
}

pub fn create(dir: &Path, name: &str, size: u64, priority: u32, block_size: u32) -> Result<()> {
    create_with_verify(dir, name, size, priority, block_size, false)
}

/// Create a local-backend image. When `verify` is set, reserves the per-page
/// CRC32C tables and marks `data-verify` on the global header.
pub fn create_with_verify(
    dir: &Path,
    name: &str,
    size: u64,
    priority: u32,
    block_size: u32,
    verify: bool,
) -> Result<()> {
    create_with_cache(
        dir,
        name,
        size,
        priority,
        block_size,
        verify,
        LocalCacheOptions::default(),
    )
}

/// Create a local image with per-image cache settings.
pub fn create_with_cache(
    dir: &Path,
    name: &str,
    size: u64,
    priority: u32,
    block_size: u32,
    verify: bool,
    cache: LocalCacheOptions,
) -> Result<()> {
    check_name(name)?;
    let mut info = CubestorInfo::with_journal_verify(size, name, "", block_size, 0, verify)?;
    cache.validate_block_size(info.block_size, 0)?;
    cache.resolve(&info).initialize_volume(&mut info);
    info.uuid = crate::backend::overlay::format::new_volume_uuid()
        .map_err(|e| Error::from_io(&format!("uuid {name}"), e))?;
    info.priority = priority;
    info.global_flags |= CUBESTOR_G_F_FULL;
    info.sync_state = crate::backend::overlay::format::CUBESTOR_SYNC_SYNCED;
    info.block_count = info.nentries;
    let dfd = open_path(dir, libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC, 0)
        .map_err(|e| Error::from_io("open dir", e))?;
    ensure_target_absent(dfd.as_raw_fd(), name)?;
    let staged = StagedLocalFile::create(&dfd, name)?;
    let end = volume_image_len(
        info.chunk_meta_offset,
        info.chunk_meta_bytes,
        info.chunk_blocks,
        info.block_size,
        info.chunk_count,
    );
    ftruncate_fd(staged.fd(), end).map_err(|e| Error::from_io(&format!("ftruncate {name}"), e))?;
    if info.data_verify() {
        let mut crc_raw = vec![0u8; crc_bytes(info.chunk_blocks) as usize];
        let zero_crc = crc32c_zero_page(info.block_size);
        for word in crc_raw.chunks_exact_mut(4) {
            store_crc32c(word, zero_crc);
        }
        for chunk in 0..info.chunk_count.max(1) {
            let meta = chunk_meta_begin(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                chunk,
            );
            pwrite_full(
                staged.fd(),
                &crc_raw,
                chunk_crc_begin(meta, info.chunk_blocks, info.block_size),
            )
            .map_err(|e| Error::from_io(&format!("write CRC table {name}"), e))?;
        }
    }
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    info.store(&mut raw);
    pwrite_full(staged.fd(), &raw, 0).map_err(|e| Error::from_io(&format!("write {name}"), e))?;
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    info.store_local(&mut local);
    pwrite_full(staged.fd(), &local, info.local_header_begin)
        .map_err(|e| Error::from_io(&format!("write local header {name}"), e))?;
    run_stage_hook(StageHookPoint::MidStage)
        .map_err(|e| Error::from_io(&format!("stage {name}"), e))?;
    fdatasync_fd(staged.fd()).map_err(|e| Error::from_io(&format!("fdatasync {name}"), e))?;
    staged.publish(name)?;
    Ok(())
}

pub fn delete(dir: &Path, name: &str) -> Result<()> {
    check_name(name)?;
    let path = dir.join(name);
    let fd = open_path(&path, libc::O_RDWR | libc::O_CLOEXEC, 0).map_err(|e| {
        let err = Error::from_io(&format!("open {name}"), e);
        if err.errno == libc::ENOENT && dir.is_dir() {
            err.with_code(crate::ErrorCode::VolumeNotFound)
        } else {
            err
        }
    })?;
    match lock_file_try(fd.as_raw_fd()) {
        Ok(true) => {}
        Ok(false) => {
            return Err(
                Error::ebusy(format!("{name} is in use")).with_code(crate::ErrorCode::VolumeBusy)
            );
        }
        Err(e) => return Err(Error::from_io(&format!("flock {name}"), e)),
    }
    fs::remove_file(&path).map_err(|e| Error::from_io(&format!("unlink {name}"), e))?;
    fsync_dir(dir).map_err(|e| Error::from_io("fsync dir", e))?;
    Ok(())
}

pub fn resize(dir: &Path, name: &str, new_size: u64) -> Result<()> {
    check_name(name)?;
    let path = dir.join(name);
    let fd = open_path(&path, libc::O_RDWR | libc::O_CLOEXEC, 0).map_err(|e| {
        let err = Error::from_io(&format!("open {name}"), e);
        if err.errno == libc::ENOENT && dir.is_dir() {
            err.with_code(crate::ErrorCode::VolumeNotFound)
        } else {
            err
        }
    })?;
    if !lock_file_try(fd.as_raw_fd()).map_err(|e| Error::from_io(&format!("flock {name}"), e))? {
        return Err(
            Error::ebusy(format!("{name} is in use")).with_code(crate::ErrorCode::VolumeBusy)
        );
    }
    let info = read_header(fd.as_raw_fd())?;
    if (info.local_flags & CUBESTOR_L_F_READONLY) != 0 {
        return Err(Error::erofs(format!(
            "{name}: readonly volume cannot be resized"
        )));
    }
    let next = info.grown_to(new_size)?;
    let end = volume_image_len(
        next.chunk_meta_offset,
        next.chunk_meta_bytes,
        next.chunk_blocks,
        next.block_size,
        next.chunk_count,
    );
    ftruncate_fd(fd.as_raw_fd(), end).map_err(|e| Error::from_io(&format!("resize {name}"), e))?;
    if next.data_verify() && next.chunk_count > info.chunk_count {
        let mut crc_raw = vec![0u8; crc_bytes(next.chunk_blocks) as usize];
        let zero_crc = crc32c_zero_page(next.block_size);
        for word in crc_raw.chunks_exact_mut(4) {
            store_crc32c(word, zero_crc);
        }
        for chunk in info.chunk_count..next.chunk_count {
            let meta = chunk_meta_begin(
                next.chunk_meta_offset,
                next.chunk_meta_bytes,
                next.chunk_blocks,
                next.block_size,
                chunk,
            );
            pwrite_full(
                fd.as_raw_fd(),
                &crc_raw,
                chunk_crc_begin(meta, next.chunk_blocks, next.block_size),
            )
            .map_err(|e| Error::from_io(&format!("write CRC table {name}"), e))?;
        }
    }
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    pread_full(fd.as_raw_fd(), &mut raw, 0)
        .map_err(|e| Error::from_io(&format!("read header {name}"), e))?;
    crate::backend::overlay::patch_u64(&mut raw, CUBESTOR_OFF_VIRTUAL_SIZE, new_size);
    crate::backend::overlay::patch_u32(
        &mut raw,
        crate::backend::overlay::format::CUBESTOR_OFF_CHUNK_COUNT,
        next.chunk_count,
    );
    pwrite_full(fd.as_raw_fd(), &raw, 0)
        .map_err(|e| Error::from_io(&format!("write header {name}"), e))?;
    if info.local_header_present && (info.local_flags & CUBESTOR_L_F_RECLAIMABLE) != 0 {
        let mut updated = info;
        updated.local_flags &= !CUBESTOR_L_F_RECLAIMABLE;
        updated.last_meta_write_time = unix_time();
        let mut local_raw = [0u8; CUBESTOR_HEADER_SIZE];
        pread_full(fd.as_raw_fd(), &mut local_raw, updated.local_header_begin)
            .map_err(|e| Error::from_io(&format!("read local header {name}"), e))?;
        local_header_update(&mut local_raw, &updated);
        pwrite_full(fd.as_raw_fd(), &local_raw, updated.local_header_begin)
            .map_err(|e| Error::from_io(&format!("write local header {name}"), e))?;
    }
    fdatasync_fd(fd.as_raw_fd()).map_err(|e| Error::from_io(&format!("sync {name}"), e))?;
    Ok(())
}

pub fn clone(dir: &Path, src: &str, dst: &str, priority: u32, follow: bool) -> Result<()> {
    clone_with_cache(
        dir,
        src,
        dst,
        priority,
        follow,
        LocalCacheOptions::default(),
        false,
    )
}

/// Clone a local image with optional overrides for its cache settings and read-only policy flag.
pub fn clone_with_cache(
    dir: &Path,
    src: &str,
    dst: &str,
    priority: u32,
    follow: bool,
    cache: LocalCacheOptions,
    readonly: bool,
) -> Result<()> {
    check_name(src)?;
    check_name(dst)?;
    if src == dst {
        return Err(Error::einval("clone source and destination must differ"));
    }
    let dfd = open_path(dir, libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC, 0)
        .map_err(|e| Error::from_io("open dir", e))?;
    let src_fd =
        openat_fd(dfd.as_raw_fd(), src, libc::O_RDONLY | libc::O_CLOEXEC, 0).map_err(|e| {
            let err = Error::from_io(&format!("open {src}"), e);
            if err.errno == libc::ENOENT {
                err.with_code(crate::ErrorCode::SourceNotFound)
            } else {
                err
            }
        })?;
    if !lock_file_try_shared(src_fd.as_raw_fd())
        .map_err(|e| Error::from_io(&format!("flock {src}"), e))?
    {
        return Err(
            Error::ebusy(format!("{src} is in use")).with_code(crate::ErrorCode::VolumeBusy)
        );
    }
    let st =
        fstat_fd(src_fd.as_raw_fd()).map_err(|e| Error::from_io(&format!("fstat {src}"), e))?;
    if st.st_nlink == 0 {
        return Err(Error::from_io(
            &format!("open {src}"),
            io::Error::from_raw_os_error(libc::ENOENT),
        )
        .with_code(crate::ErrorCode::SourceNotFound));
    }
    let src_info = read_header(src_fd.as_raw_fd())?;
    cache.validate_block_size(src_info.block_size, src_info.global_cache_policy)?;
    let base_name = src_info.name_str().to_string();

    ensure_target_absent(dfd.as_raw_fd(), dst)?;
    let staged = StagedLocalFile::create(&dfd, dst)?;
    let dst_size = (st.st_size as u64).max(CUBESTOR_HEADER_SIZE as u64);
    ftruncate_fd(staged.fd(), dst_size)
        .map_err(|e| Error::from_io(&format!("ftruncate {dst}"), e))?;
    if st.st_size > 0 {
        copy_file_at(src_fd.as_raw_fd(), staged.fd(), 0, st.st_size as u64)
            .map_err(|e| Error::from_io(&format!("copy {src} to {dst}"), e))?;
    }

    let mut info = src_info;
    let template = cache.resolve(&info);
    template.initialize_volume(&mut info);
    let base_hash = info.uuid;
    crate::backend::overlay::set_name(&mut info.name, dst);
    crate::backend::overlay::set_name(&mut info.base_name, &base_name);
    info.uuid = crate::backend::overlay::format::new_volume_uuid()
        .map_err(|e| Error::from_io(&format!("uuid {dst}"), e))?;
    info.base_uuid = base_hash;
    info.priority = priority;
    let mut local_flags = if follow { CUBESTOR_L_F_FOLLOW } else { 0 };
    if readonly {
        local_flags |= CUBESTOR_L_F_READONLY;
    }
    info.local_flags = local_flags;
    info.sync_state = crate::backend::overlay::format::CUBESTOR_SYNC_SYNCED;
    for chunk in 0..info.chunk_count {
        let delta_begin = chunk_delta_bitmap_begin(
            chunk_meta_begin(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                chunk,
            ),
            info.chunk_blocks,
            info.block_size,
        );
        punch_hole_or_zero(
            staged.fd(),
            delta_begin,
            align4096(bitmap_bytes(info.nentries)),
        )
        .map_err(|e| Error::from_io(&format!("clear bitmap {dst}"), e))?;
    }
    let mut global = [0u8; CUBESTOR_HEADER_SIZE];
    pread_full(staged.fd(), &mut global, 0)
        .map_err(|e| Error::from_io(&format!("read {dst}"), e))?;
    patch_u32(&mut global, CUBESTOR_OFF_PRIORITY, priority);
    template.patch_global(&mut global);
    pwrite_full(staged.fd(), &global, 0).map_err(|e| Error::from_io(&format!("write {dst}"), e))?;
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    pread_full(staged.fd(), &mut local, info.local_header_begin)
        .map_err(|e| Error::from_io(&format!("read {dst}"), e))?;
    local_header_update(&mut local, &info);
    pwrite_full(staged.fd(), &local, info.local_header_begin)
        .map_err(|e| Error::from_io(&format!("write {dst}"), e))?;
    run_stage_hook(StageHookPoint::MidStage)
        .map_err(|e| Error::from_io(&format!("stage {dst}"), e))?;
    fdatasync_fd(staged.fd()).map_err(|e| Error::from_io(&format!("fdatasync {dst}"), e))?;
    staged.publish(dst)?;
    drop(src_fd);
    Ok(())
}

pub fn list(dir: &Path) -> Result<Vec<(String, u64)>> {
    let mut names = Vec::new();
    let rd = fs::read_dir(dir).map_err(|e| Error::from_io("read dir", e))?;
    for ent in rd {
        let ent = ent.map_err(|e| Error::from_io("read dir", e))?;
        let name = ent.file_name();
        let Some(name) = name.to_str() else { continue };
        if check_name(name).is_err() {
            continue;
        }
        let path = dir.join(name);
        let Ok(fd) = open_path(&path, libc::O_RDONLY | libc::O_CLOEXEC, 0) else {
            continue;
        };
        let Ok(info) = read_header(fd.as_raw_fd()) else {
            continue;
        };
        names.push((name.to_string(), info.virtual_size));
    }
    names.sort();
    Ok(names)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::core::IoFlags;
    use std::cell::RefCell;
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicU64, Ordering};
    use std::sync::{mpsc, Barrier};
    use std::thread;

    type StageHookFn = Box<dyn FnMut(StageHookPoint) -> io::Result<()>>;

    thread_local! {
        static STAGE_HOOK: RefCell<Option<StageHookFn>> = RefCell::new(None);
    }

    pub(super) fn run_hook(point: StageHookPoint) -> io::Result<()> {
        STAGE_HOOK.with(|slot| {
            let mut hook = slot.borrow_mut();
            if let Some(f) = hook.as_mut() {
                f(point)
            } else {
                Ok(())
            }
        })
    }

    struct HookGuard;

    impl HookGuard {
        fn install(f: impl FnMut(StageHookPoint) -> io::Result<()> + 'static) -> Self {
            STAGE_HOOK.with(|slot| {
                *slot.borrow_mut() = Some(Box::new(f));
            });
            Self
        }
    }

    impl Drop for HookGuard {
        fn drop(&mut self) {
            STAGE_HOOK.with(|slot| {
                *slot.borrow_mut() = None;
            });
        }
    }

    struct TempDir {
        path: PathBuf,
    }

    impl TempDir {
        fn new(label: &str) -> Self {
            static SEQ: AtomicU64 = AtomicU64::new(0);
            let id = SEQ.fetch_add(1, Ordering::Relaxed);
            let path = std::env::temp_dir().join(format!(
                "cubestor-local-test-{label}-{}-{id}",
                std::process::id()
            ));
            let _ = fs::remove_dir_all(&path);
            fs::create_dir_all(&path).unwrap();
            Self { path }
        }

        fn path(&self) -> &Path {
            &self.path
        }
    }

    impl Drop for TempDir {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.path);
        }
    }

    fn dir_entries(dir: &Path) -> Vec<String> {
        let mut names: Vec<String> = fs::read_dir(dir)
            .unwrap()
            .map(|e| e.unwrap().file_name().to_string_lossy().into_owned())
            .collect();
        names.sort();
        names
    }

    #[test]
    fn staged_temp_name_respects_name_max_and_dot_prefix() {
        let long_ascii = "a".repeat(255);
        let tmp = staged_temp_name(&long_ascii).unwrap();
        assert!(tmp.starts_with('.'));
        assert!(tmp.len() <= 255, "temp name too long: {}", tmp.len());
        assert!(check_name(&tmp).is_err());

        let long_utf8 = "卷".repeat(100);
        let tmp_utf8 = staged_temp_name(&long_utf8).unwrap();
        assert!(tmp_utf8.starts_with('.'));
        assert!(tmp_utf8.len() <= 255);
        assert!(check_name(&tmp_utf8).is_err());
    }

    #[test]
    fn create_fault_injection_cleans_up_temp_files_and_allows_retry() {
        let dir = TempDir::new("create-faults");
        {
            let _guard = HookGuard::install(|p| {
                if p == StageHookPoint::MidStage {
                    Err(io::Error::from_raw_os_error(libc::ENOSPC))
                } else {
                    Ok(())
                }
            });
            let err =
                create_with_verify(dir.path(), "vol", 1024 * 1024, 0, 4096, true).unwrap_err();
            assert_eq!(err.errno, libc::ENOSPC);
            assert!(
                dir_entries(dir.path()).is_empty(),
                "orphan files left after MidStage fault: {:?}",
                dir_entries(dir.path())
            );
        }

        // Retrying with the same name after faults succeeds with intact header & CRC32C.
        create_with_verify(dir.path(), "vol", 1024 * 1024, 0, 4096, true).unwrap();
        assert_eq!(dir_entries(dir.path()), vec!["vol".to_string()]);
        let backend = LocalBackend::open(dir.path(), false).unwrap();
        backend.set_verify_policy(VerifyPolicy::Error);
        let session = backend.open("vol", false).unwrap();
        let mut buf = vec![0xAAu8; 4096];
        session.pread(&mut buf, 0, IoFlags::default()).unwrap();
        assert!(buf.iter().all(|&b| b == 0));
    }

    #[test]
    fn clone_fault_injection_cleans_up_temp_files_and_allows_retry() {
        let dir = TempDir::new("clone-faults");
        create_with_verify(dir.path(), "src", 1024 * 1024, 0, 4096, true).unwrap();
        {
            let backend = LocalBackend::open(dir.path(), false).unwrap();
            backend.set_verify_policy(VerifyPolicy::Error);
            let session = backend.open("src", false).unwrap();
            session
                .pwrite(&[0x5Au8; 4096], 0, IoFlags::default())
                .unwrap();
            session.flush().unwrap();
        }

        {
            let _guard = HookGuard::install(|p| {
                if p == StageHookPoint::MidStage {
                    Err(io::Error::from_raw_os_error(libc::EIO))
                } else {
                    Ok(())
                }
            });
            let err = clone(dir.path(), "src", "dst", 0, false).unwrap_err();
            assert_eq!(err.errno, libc::EIO);
            assert_eq!(
                dir_entries(dir.path()),
                vec!["src".to_string()],
                "orphan files left after MidStage fault"
            );
        }

        clone(dir.path(), "src", "dst", 0, false).unwrap();
        assert_eq!(
            dir_entries(dir.path()),
            vec!["dst".to_string(), "src".to_string()]
        );
        let backend = LocalBackend::open(dir.path(), false).unwrap();
        backend.set_verify_policy(VerifyPolicy::Error);
        let session = backend.open("dst", false).unwrap();
        let mut buf = vec![0u8; 4096];
        session.pread(&mut buf, 0, IoFlags::default()).unwrap();
        assert_eq!(buf, vec![0x5Au8; 4096]);
    }

    #[test]
    fn publish_enotsup_fails_explicitly_without_overwriting_and_cleans_up() {
        let dir = TempDir::new("publish-enotsup");
        {
            let _guard = HookGuard::install(|p| {
                if p == StageHookPoint::PublishRename {
                    Err(io::Error::from_raw_os_error(libc::ENOTSUP))
                } else {
                    Ok(())
                }
            });
            let err = create(dir.path(), "vol", 1024 * 1024, 0, 4096).unwrap_err();
            assert_eq!(err.errno, libc::ENOTSUP);
            assert_eq!(err.code, Some(crate::ErrorCode::Unsupported));
            assert!(dir_entries(dir.path()).is_empty());
        }

        // Create source, then verify clone also maps ENOTSUP cleanly and leaves no temp file.
        create(dir.path(), "src", 1024 * 1024, 0, 4096).unwrap();
        {
            let _guard = HookGuard::install(|p| {
                if p == StageHookPoint::PublishRename {
                    Err(io::Error::from_raw_os_error(libc::ENOTSUP))
                } else {
                    Ok(())
                }
            });
            let err = clone(dir.path(), "src", "dst", 0, false).unwrap_err();
            assert_eq!(err.errno, libc::ENOTSUP);
            assert_eq!(err.code, Some(crate::ErrorCode::Unsupported));
            assert_eq!(dir_entries(dir.path()), vec!["src".to_string()]);
        }
    }

    #[test]
    fn unpublished_staged_file_is_invisible_to_list_open_and_clone() {
        let dir = TempDir::new("invisible-stage");
        let dir_path = dir.path().to_path_buf();
        let (entered_tx, entered_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel();

        let handle = thread::spawn(move || {
            let _guard = HookGuard::install(move |p| {
                if p == StageHookPoint::BeforePublish {
                    entered_tx.send(()).unwrap();
                    release_rx.recv().unwrap();
                }
                Ok(())
            });
            create_with_verify(&dir_path, "vol", 1024 * 1024, 0, 4096, true)
        });

        entered_rx.recv().unwrap();
        let raw_entries = dir_entries(dir.path());
        assert_eq!(raw_entries.len(), 1);
        assert!(
            raw_entries[0].starts_with('.'),
            "expected hidden temp file, got {raw_entries:?}"
        );
        assert!(list(dir.path()).unwrap().is_empty());

        let backend = LocalBackend::open(dir.path(), false).unwrap();
        assert!(backend.list_exports().unwrap().is_empty());
        let open_err = backend.open("vol", false).err().unwrap();
        assert_eq!(open_err.errno, libc::ENOENT);
        let clone_err = clone(dir.path(), "vol", "copy", 0, false).unwrap_err();
        assert_eq!(clone_err.code, Some(crate::ErrorCode::SourceNotFound));

        release_tx.send(()).unwrap();
        handle.join().unwrap().unwrap();

        assert_eq!(dir_entries(dir.path()), vec!["vol".to_string()]);
        assert_eq!(
            list(dir.path()).unwrap(),
            vec![("vol".to_string(), 1024 * 1024)]
        );
        assert_eq!(backend.list_exports().unwrap(), vec!["vol".to_string()]);
    }

    #[test]
    fn concurrent_create_same_name_arbitrates_atomically() {
        let dir = TempDir::new("concurrent-create");
        let barrier = Arc::new(Barrier::new(2));
        let mut handles = Vec::new();
        for priority in [1u32, 2u32] {
            let dir_path = dir.path().to_path_buf();
            let barrier = Arc::clone(&barrier);
            handles.push(thread::spawn(move || {
                let _guard = HookGuard::install(move |p| {
                    if p == StageHookPoint::BeforePublish {
                        barrier.wait();
                    }
                    Ok(())
                });
                create_with_verify(&dir_path, "race-vol", 1024 * 1024, priority, 4096, true)
            }));
        }

        let results: Vec<Result<()>> = handles.into_iter().map(|h| h.join().unwrap()).collect();
        let ok_count = results.iter().filter(|r| r.is_ok()).count();
        let errs: Vec<&Error> = results.iter().filter_map(|r| r.as_ref().err()).collect();
        assert_eq!(ok_count, 1, "results: {results:?}");
        assert_eq!(errs.len(), 1);
        assert_eq!(errs[0].errno, libc::EEXIST);
        assert_eq!(errs[0].code, Some(crate::ErrorCode::VolumeAlreadyExists));
        assert_eq!(dir_entries(dir.path()), vec!["race-vol".to_string()]);

        let backend = LocalBackend::open(dir.path(), false).unwrap();
        backend.set_verify_policy(VerifyPolicy::Error);
        let session = backend.open("race-vol", false).unwrap();
        let mut buf = vec![0xFFu8; 4096];
        session.pread(&mut buf, 0, IoFlags::default()).unwrap();
        assert!(buf.iter().all(|&b| b == 0));
    }

    #[test]
    fn concurrent_clone_same_target_arbitrates_atomically() {
        let dir = TempDir::new("concurrent-clone-same-dst");
        create_with_verify(dir.path(), "src", 1024 * 1024, 0, 4096, true).unwrap();
        {
            let backend = LocalBackend::open(dir.path(), false).unwrap();
            let session = backend.open("src", false).unwrap();
            session
                .pwrite(&[0x3Cu8; 4096], 4096, IoFlags::default())
                .unwrap();
            session.flush().unwrap();
        }

        let barrier = Arc::new(Barrier::new(2));
        let mut handles = Vec::new();
        for priority in [1u32, 2u32] {
            let dir_path = dir.path().to_path_buf();
            let barrier = Arc::clone(&barrier);
            handles.push(thread::spawn(move || {
                let _guard = HookGuard::install(move |p| {
                    if p == StageHookPoint::BeforePublish {
                        barrier.wait();
                    }
                    Ok(())
                });
                clone(&dir_path, "src", "race-dst", priority, false)
            }));
        }

        let results: Vec<Result<()>> = handles.into_iter().map(|h| h.join().unwrap()).collect();
        let ok_count = results.iter().filter(|r| r.is_ok()).count();
        let errs: Vec<&Error> = results.iter().filter_map(|r| r.as_ref().err()).collect();
        assert_eq!(ok_count, 1, "results: {results:?}");
        assert_eq!(errs.len(), 1);
        assert_eq!(errs[0].errno, libc::EEXIST);
        assert_eq!(errs[0].code, Some(crate::ErrorCode::VolumeAlreadyExists));
        assert_eq!(
            dir_entries(dir.path()),
            vec!["race-dst".to_string(), "src".to_string()]
        );

        let backend = LocalBackend::open(dir.path(), false).unwrap();
        backend.set_verify_policy(VerifyPolicy::Error);
        let session = backend.open("race-dst", false).unwrap();
        let mut buf = vec![0u8; 4096];
        session.pread(&mut buf, 4096, IoFlags::default()).unwrap();
        assert_eq!(buf, vec![0x3Cu8; 4096]);
    }

    #[test]
    fn clone_rejects_active_open_source_with_volume_busy() {
        let dir = TempDir::new("clone-busy");
        create_with_verify(dir.path(), "active", 1024 * 1024, 0, 4096, true).unwrap();

        let backend = LocalBackend::open(dir.path(), false).unwrap();
        let session = backend.open("active", false).unwrap();

        let err = clone(dir.path(), "active", "copy", 0, false).unwrap_err();
        assert_eq!(err.errno, libc::EBUSY);
        assert_eq!(err.code, Some(crate::ErrorCode::VolumeBusy));
        assert_eq!(dir_entries(dir.path()), vec!["active".to_string()]);

        drop(session);
        drop(backend);
        clone(dir.path(), "active", "copy", 0, false).unwrap();
        assert_eq!(
            dir_entries(dir.path()),
            vec!["active".to_string(), "copy".to_string()]
        );
    }

    #[test]
    fn concurrent_clone_idle_source_succeeds_with_shared_lock() {
        let dir = TempDir::new("concurrent-clone-idle");
        create_with_verify(dir.path(), "src", 1024 * 1024, 0, 4096, true).unwrap();
        let pattern_a = vec![0xA5u8; 4096];
        let pattern_b = vec![0x5Au8; 4096];
        {
            let backend = LocalBackend::open(dir.path(), false).unwrap();
            backend.set_verify_policy(VerifyPolicy::Error);
            let session = backend.open("src", false).unwrap();
            session.pwrite(&pattern_a, 0, IoFlags::default()).unwrap();
            session
                .pwrite(&pattern_b, 8192, IoFlags::default())
                .unwrap();
            session.flush().unwrap();
        }

        // Both threads hold the shared lock simultaneously at BeforePublish.
        let barrier = Arc::new(Barrier::new(2));
        let mut handles = Vec::new();
        for dst in ["dst-1", "dst-2"] {
            let dir_path = dir.path().to_path_buf();
            let barrier = Arc::clone(&barrier);
            handles.push(thread::spawn(move || {
                let _guard = HookGuard::install(move |p| {
                    if p == StageHookPoint::BeforePublish {
                        barrier.wait();
                    }
                    Ok(())
                });
                clone(&dir_path, "src", dst, 0, false)
            }));
        }

        for h in handles {
            h.join().unwrap().unwrap();
        }
        assert_eq!(
            dir_entries(dir.path()),
            vec!["dst-1".to_string(), "dst-2".to_string(), "src".to_string()]
        );

        let backend = LocalBackend::open(dir.path(), false).unwrap();
        backend.set_verify_policy(VerifyPolicy::Error);
        for dst in ["dst-1", "dst-2"] {
            let session = backend.open(dst, false).unwrap();
            let mut buf = vec![0u8; 4096];
            session.pread(&mut buf, 0, IoFlags::default()).unwrap();
            assert_eq!(buf, pattern_a);
            session.pread(&mut buf, 8192, IoFlags::default()).unwrap();
            assert_eq!(buf, pattern_b);
        }
    }
}
