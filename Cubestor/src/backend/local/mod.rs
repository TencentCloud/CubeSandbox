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

use std::fs;
use std::os::fd::{AsRawFd, RawFd};
use std::path::Path;
use std::sync::{Arc, Mutex};

use crate::backend::overlay::format::{unix_time, CUBESTOR_L_F_READONLY, CUBESTOR_L_F_RECLAIMABLE};
use crate::backend::overlay::{
    align4096, bitmap_bytes, chunk_crc_begin, chunk_delta_bitmap_begin, chunk_meta_begin,
    crc32c_zero_page, crc_bytes, local_header_update, patch_u32, store_crc32c, volume_image_len,
    CubestorInfo, CubestorState, LocalCacheOptions, LocalCachePolicy, VerifyPolicy,
    WriteBehindConfig, CUBESTOR_G_F_FULL, CUBESTOR_HEADER_SIZE, CUBESTOR_L_F_FOLLOW,
    CUBESTOR_OFF_PRIORITY, CUBESTOR_OFF_VIRTUAL_SIZE,
};
use crate::backend::overlay::{
    emergency::Monitor, reclaim::ReclaimSettings, CUBESTOR_L_F_WRITE_ERROR_SEEN,
};
use crate::core::{Backend, Error, Result, WriteCheck};
use crate::io_util::{
    copy_file_at, fdatasync_fd, fstat_fd, fsync_dir, ftruncate_fd, lock_file_ex, lock_file_try,
    open_path, openat_fd, pread_full, punch_hole_or_zero, pwrite_full, read_header, unlinkat_name,
};
use crate::observe;
use crate::ratelimit::{RwLimit, StorageRateLimit};

pub struct LocalBackend {
    state: Arc<CubestorState>,
    emergency: Mutex<Option<Monitor>>,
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
            emergency: Mutex::new(None),
        })
    }

    pub(crate) fn enable_emergency(
        mut self,
        threshold: Option<u64>,
        reclaim: Option<&ReclaimSettings>,
    ) -> Result<Self> {
        self.emergency = Mutex::new(Monitor::start(Arc::clone(&self.state), threshold, reclaim)?);
        Ok(self)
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

    fn check_write(&self, name: &str) -> Result<WriteCheck> {
        self.state.check_write(name)
    }

    fn append_space_stats(&self, out: &mut String) {
        self.state.append_space_stats(out);
    }

    fn begin_shutdown(&self) {
        self.state.begin_shutdown();
    }

    fn shutdown(&self) {
        if let Some(monitor) = crate::io_util::lock_unpoison(&self.emergency).take() {
            monitor.stop();
        }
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
    let fd = openat_fd(
        dfd.as_raw_fd(),
        name,
        libc::O_RDWR | libc::O_CREAT | libc::O_EXCL | libc::O_CLOEXEC,
        0o644,
    )
    .map_err(|e| {
        if e.raw_os_error() == Some(libc::EEXIST) {
            Error::new(libc::EEXIST, format!("{name} already exists"))
                .with_code(crate::ErrorCode::VolumeAlreadyExists)
        } else {
            Error::from_io(&format!("create {name}"), e)
        }
    })?;
    let end = volume_image_len(
        info.chunk_meta_offset,
        info.chunk_meta_bytes,
        info.chunk_blocks,
        info.block_size,
        info.chunk_count,
    );
    let init = || -> Result<()> {
        ftruncate_fd(fd.as_raw_fd(), end)
            .map_err(|e| Error::from_io(&format!("ftruncate {name}"), e))?;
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
                    fd.as_raw_fd(),
                    &crc_raw,
                    chunk_crc_begin(meta, info.chunk_blocks, info.block_size),
                )
                .map_err(|e| Error::from_io(&format!("write CRC table {name}"), e))?;
            }
        }
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        pwrite_full(fd.as_raw_fd(), &raw, 0)
            .map_err(|e| Error::from_io(&format!("write {name}"), e))?;
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store_local(&mut local);
        pwrite_full(fd.as_raw_fd(), &local, info.local_header_begin)
            .map_err(|e| Error::from_io(&format!("write local header {name}"), e))?;
        fdatasync_fd(fd.as_raw_fd())
            .map_err(|e| Error::from_io(&format!("fdatasync {name}"), e))?;
        Ok(())
    };
    if let Err(e) = init() {
        drop(fd);
        unlinkat_name(dfd.as_raw_fd(), name);
        let _ = fsync_dir(dir);
        return Err(e);
    }
    drop(fd);
    fsync_dir(dir).map_err(|e| {
        unlinkat_name(dfd.as_raw_fd(), name);
        let _ = fsync_dir(dir);
        Error::from_io("fsync dir", e)
    })?;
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

#[cfg(test)]
thread_local! {
    pub(crate) static AFTER_CLONE_COPY: std::cell::Cell<Option<Box<dyn FnOnce()>>> =
        const { std::cell::Cell::new(None) };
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
    let check_source = || {
        let info = read_header(src_fd.as_raw_fd())?;
        if info.local_flags & CUBESTOR_L_F_WRITE_ERROR_SEEN != 0 {
            return Err(Error::volume_write_error_seen(src));
        }
        Ok(info)
    };
    let src_info = check_source()?;
    cache.validate_block_size(src_info.block_size, src_info.global_cache_policy)?;
    let st =
        fstat_fd(src_fd.as_raw_fd()).map_err(|e| Error::from_io(&format!("fstat {src}"), e))?;
    let base_name = src_info.name_str().to_string();

    let dst_fd = openat_fd(
        dfd.as_raw_fd(),
        dst,
        libc::O_RDWR | libc::O_CREAT | libc::O_EXCL | libc::O_CLOEXEC,
        0o644,
    )
    .map_err(|e| {
        if e.raw_os_error() == Some(libc::EEXIST) {
            Error::new(libc::EEXIST, format!("{dst} already exists"))
                .with_code(crate::ErrorCode::VolumeAlreadyExists)
        } else {
            Error::from_io(&format!("create {dst}"), e)
        }
    })?;
    let cleanup = |fd: RawFd| {
        unlinkat_name(fd, dst);
        let _ = fsync_dir(dir);
    };
    if let Err(e) = lock_file_ex(dst_fd.as_raw_fd()) {
        unlinkat_name(dfd.as_raw_fd(), dst);
        let _ = fsync_dir(dir);
        return Err(Error::from_io(&format!("flock {dst}"), e));
    }
    let dst_size = (st.st_size as u64).max(CUBESTOR_HEADER_SIZE as u64);
    if let Err(e) = ftruncate_fd(dst_fd.as_raw_fd(), dst_size) {
        cleanup(dfd.as_raw_fd());
        return Err(Error::from_io(&format!("ftruncate {dst}"), e));
    }
    if st.st_size > 0 {
        if let Err(e) = copy_file_at(src_fd.as_raw_fd(), dst_fd.as_raw_fd(), 0, st.st_size as u64) {
            cleanup(dfd.as_raw_fd());
            return Err(Error::from_io(&format!("copy {src} to {dst}"), e));
        }
    }

    #[cfg(test)]
    if let Some(after_copy) = AFTER_CLONE_COPY.take() {
        after_copy();
    }

    let mut info = src_info;
    let template = cache.resolve(&info);
    template.initialize_volume(&mut info);
    let base_hash = info.uuid;
    crate::backend::overlay::set_name(&mut info.name, dst);
    crate::backend::overlay::set_name(&mut info.base_name, &base_name);
    info.uuid = match crate::backend::overlay::format::new_volume_uuid() {
        Ok(hash) => hash,
        Err(e) => {
            cleanup(dfd.as_raw_fd());
            return Err(Error::from_io(&format!("uuid {dst}"), e));
        }
    };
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
        if let Err(e) = punch_hole_or_zero(
            dst_fd.as_raw_fd(),
            delta_begin,
            align4096(bitmap_bytes(info.nentries)),
        ) {
            cleanup(dfd.as_raw_fd());
            return Err(Error::from_io(&format!("clear bitmap {dst}"), e));
        }
    }
    let mut global = [0u8; CUBESTOR_HEADER_SIZE];
    if let Err(e) = pread_full(dst_fd.as_raw_fd(), &mut global, 0) {
        cleanup(dfd.as_raw_fd());
        return Err(Error::from_io(&format!("read {dst}"), e));
    }
    patch_u32(&mut global, CUBESTOR_OFF_PRIORITY, priority);
    template.patch_global(&mut global);
    if let Err(e) = pwrite_full(dst_fd.as_raw_fd(), &global, 0) {
        cleanup(dfd.as_raw_fd());
        return Err(Error::from_io(&format!("write {dst}"), e));
    }
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    if let Err(e) = pread_full(dst_fd.as_raw_fd(), &mut local, info.local_header_begin) {
        cleanup(dfd.as_raw_fd());
        return Err(Error::from_io(&format!("read {dst}"), e));
    }
    local_header_update(&mut local, &info);
    if let Err(e) = pwrite_full(dst_fd.as_raw_fd(), &local, info.local_header_begin) {
        cleanup(dfd.as_raw_fd());
        return Err(Error::from_io(&format!("write {dst}"), e));
    }
    if let Err(e) = fdatasync_fd(dst_fd.as_raw_fd()) {
        cleanup(dfd.as_raw_fd());
        return Err(Error::from_io(&format!("fdatasync {dst}"), e));
    }
    // A delayed writeback error can arrive after the parent's header was
    // copied. Recheck the same inode before releasing the destination lock.
    if let Err(e) = check_source() {
        cleanup(dfd.as_raw_fd());
        return Err(e);
    }
    drop(dst_fd);
    fsync_dir(dir).map_err(|e| {
        cleanup(dfd.as_raw_fd());
        Error::from_io("fsync dir", e)
    })?;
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
