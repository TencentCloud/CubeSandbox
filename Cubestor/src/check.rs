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

//! Offline check and repair for cubestor images.
//!
//! The goal is that `cubestord` can open the volume again and later allocation
//! or `sync` cannot alias two logical pages onto one physical block. Bytes in
//! a damaged page may become zeros or fall back to the shared image.

use std::fs;
use std::os::fd::{AsRawFd, OwnedFd, RawFd};
use std::os::unix::fs::MetadataExt;
use std::path::{Path, PathBuf};

use crate::backend::overlay::format::{
    alloc_clear, alloc_page_count, alloc_page_for_block, alloc_set, alloc_test, bitmap_bytes,
    chunk_alloc_bitmap_begin, chunk_data_begin, chunk_delta_bitmap_begin, chunk_meta_begin,
    cubestor_block, cubestor_is_block, cubestor_is_cached, header_load, header_span_supported,
    load_cache_preferences, load_u32, load_u64, local_header_update, local_header_written,
    new_volume_uuid, overlay_pair_mismatch, patch_u32, set_global_flag, set_name, unix_time,
    validate_local_header_layout, volume_image_len, CubestorInfo, CUBESTOR_ABSENT,
    CUBESTOR_G_F_FULL, CUBESTOR_HEADER_SIZE, CUBESTOR_KNOWN_LOCAL_INCOMPAT_FEATURES,
    CUBESTOR_LOCAL_OFF_FLAGS, CUBESTOR_LOCAL_OFF_HEADER_SIZE, CUBESTOR_LOCAL_OFF_INCOMPAT,
    CUBESTOR_LOCAL_OFF_VERSION, CUBESTOR_L_F_DELTA, CUBESTOR_L_F_READONLY,
    CUBESTOR_L_F_RECLAIMABLE, CUBESTOR_L_F_WRITE_ERROR_SEEN, CUBESTOR_MIN_VERSION,
    CUBESTOR_OFF_CHUNK_BLOCKS, CUBESTOR_SYNC_SYNCED, CUBESTOR_SYNC_UNSYNCED, CUBESTOR_ZERO,
};
use crate::core::{Error, Result};
use crate::io_util::{
    fdatasync_fd, fsync_dir, ftruncate_fd, load_alloc_bitmap, load_delta, load_map_at,
    lock_file_try, open_path, pread_full, pwrite_full, store_delta, store_map_at,
};

const SHOW_ISSUES: usize = 64;

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Role {
    /// Self-contained image explicitly identified as the local backend.
    File,
    /// Single file with a local header, possibly an overlay without its peer.
    Standalone,
    /// Overlay local file. Shared allocation and cache flags are checked too.
    Local,
    /// Shared baseline. Its local-header page stays empty.
    Shared,
}

#[derive(Clone, Copy)]
pub enum Target<'a> {
    Image { path: &'a Path, role: Role },
    Overlay { local: &'a Path, shared: &'a Path },
}

#[derive(Clone, Debug)]
pub struct Issue {
    pub path: String,
    pub detail: String,
    pub fatal: bool,
    pub repair: bool,
    pub fixed: bool,
}

#[derive(Clone, Debug, Default)]
pub struct CheckResult {
    pub issues: Vec<Issue>,
}

impl CheckResult {
    pub fn status_code(&self) -> i32 {
        if self.issues.iter().any(|issue| issue.fatal) {
            return 2;
        }
        if self.issues.iter().any(|issue| issue.repair && !issue.fixed) {
            return 1;
        }
        0
    }

    pub fn render(&self) -> String {
        let mut out = String::new();
        let shown = self.issues.len().min(SHOW_ISSUES);
        for issue in self.issues.iter().take(shown) {
            let kind = if issue.fatal {
                "unrecoverable"
            } else if issue.fixed {
                "fixed"
            } else {
                "issue"
            };
            out.push_str(kind);
            out.push(' ');
            out.push_str(&issue.path);
            out.push(' ');
            out.push_str(&issue.detail);
            out.push('\n');
        }
        if self.issues.len() > shown {
            out.push_str(&format!("truncated {}\n", self.issues.len() - shown));
        }
        let fixed = self.issues.iter().filter(|issue| issue.fixed).count();
        let fatal = self.issues.iter().filter(|issue| issue.fatal).count();
        let status = if fatal > 0 {
            "unrecoverable"
        } else if self.issues.is_empty() {
            "clean"
        } else if fixed == self.issues.len() {
            "fixed"
        } else {
            "dirty"
        };
        out.push_str(&format!(
            "summary status {status} issues {} fixed {fixed} unrecoverable {fatal}\n",
            self.issues.len()
        ));
        out
    }
}

struct SharedView {
    info: CubestorInfo,
    full: bool,
    map: Vec<u32>,
    alloc: Vec<u8>,
}

fn chunk_count(info: &CubestorInfo) -> usize {
    usize::try_from(info.chunk_count.max(1)).unwrap_or(usize::MAX)
}

fn flat_map_range(info: &CubestorInfo, chunk: usize) -> std::ops::Range<usize> {
    let start = chunk.saturating_mul(info.nentries as usize);
    start..start.saturating_add(info.nentries as usize)
}

fn flat_bitmap_range(info: &CubestorInfo, chunk: usize) -> std::ops::Range<usize> {
    let bytes = bitmap_bytes(info.nentries) as usize;
    let start = chunk.saturating_mul(bytes);
    start..start.saturating_add(bytes)
}

struct ImageFix {
    path: PathBuf,
    label: String,
    fd: OwnedFd,
    info: CubestorInfo,
    role: Role,
    map: Vec<u32>,
    alloc: Vec<u8>,
    delta: Vec<u8>,
    map_dirty: bool,
    alloc_dirty: bool,
    delta_dirty: bool,
    header_dirty: bool,
    local_dirty: bool,
    zero_local_header: bool,
    length_dirty: bool,
    copied: bool,
    rebuilt: bool,
}

pub fn check(target: Target<'_>, fix: bool) -> Result<CheckResult> {
    let mut result = check_once(target, fix)?;
    let repaired = result.issues.iter().any(|issue| issue.repair);
    if fix && repaired && result.issues.iter().all(|issue| !issue.fatal) {
        let again = check_once(target, false)?;
        if again.issues.iter().any(|issue| !issue.fatal) {
            result.issues.push(Issue {
                path: target_label(target),
                detail: "recheck still found a repairable problem".to_string(),
                fatal: true,
                repair: false,
                fixed: false,
            });
        }
    }
    Ok(result)
}

fn target_label(target: Target<'_>) -> String {
    match target {
        Target::Image { path, .. } => path.display().to_string(),
        Target::Overlay { local, .. } => local.display().to_string(),
    }
}

fn check_once(target: Target<'_>, fix: bool) -> Result<CheckResult> {
    match target {
        Target::Image { path, role } => check_image(path, role, fix, None),
        Target::Overlay { local, shared } => check_overlay(local, shared, fix),
    }
}

fn check_overlay(local: &Path, shared: &Path, fix: bool) -> Result<CheckResult> {
    let mut result = CheckResult::default();
    let local_meta = fs::metadata(local).map_err(|err| {
        let e = Error::from_io("stat local", err);
        if e.errno == libc::ENOENT && local.parent().is_some_and(Path::is_dir) {
            e.with_code(crate::ErrorCode::VolumeNotFound)
        } else {
            e
        }
    })?;
    let shared_meta = fs::metadata(shared).map_err(|err| {
        let e = Error::from_io("stat shared", err);
        if e.errno == libc::ENOENT && shared.parent().is_some_and(Path::is_dir) {
            e.with_code(crate::ErrorCode::VolumeNotFound)
        } else {
            e
        }
    })?;
    if local_meta.dev() == shared_meta.dev() && local_meta.ino() == shared_meta.ino() {
        result.issues.push(Issue {
            path: local.display().to_string(),
            detail: "local and shared are the same file".to_string(),
            fatal: true,
            repair: false,
            fixed: false,
        });
        return Ok(result);
    }

    let shared_result = check_image(shared, Role::Shared, fix, None)?;
    result.issues.extend(shared_result.issues);
    if result.issues.iter().any(|issue| issue.fatal) {
        return Ok(result);
    }
    let view = match load_shared_view(shared) {
        Ok(view) => view,
        Err(detail) => {
            if !result
                .issues
                .iter()
                .any(|issue| issue.fatal || issue.repair)
            {
                result
                    .issues
                    .push(issue(&shared.display().to_string(), detail, true, false));
            }
            return Ok(result);
        }
    };
    if let Some(local_info) = load_global_path(local) {
        if let Some(field) = overlay_pair_mismatch(&local_info, &view.info) {
            result.issues.push(issue(
                &local.display().to_string(),
                format!("local and shared metadata field {field} differs"),
                true,
                false,
            ));
            return Ok(result);
        }
    }
    let local_result = check_image(local, Role::Local, fix, Some(&view))?;
    result.issues.extend(local_result.issues);
    Ok(result)
}

fn load_global(fd: RawFd) -> std::result::Result<CubestorInfo, String> {
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    pread_full(fd, &mut raw, 0).map_err(|err| format!("read header: {err}"))?;
    header_load(&raw).map_err(|err| err.message)
}

fn load_global_path(path: &Path) -> Option<CubestorInfo> {
    let fd = open_path(path, libc::O_RDONLY | libc::O_CLOEXEC, 0).ok()?;
    load_global(fd.as_raw_fd()).ok()
}

fn load_shared_view(path: &Path) -> std::result::Result<SharedView, String> {
    let fd = open_path(path, libc::O_RDONLY | libc::O_CLOEXEC, 0)
        .map_err(|err| format!("open shared: {err}"))?;
    let info = load_global(fd.as_raw_fd())?;
    let mut map = Vec::new();
    let mut alloc = Vec::new();
    for chunk in 0..chunk_count(&info) {
        let chunk = u32::try_from(chunk).map_err(|_| "too many chunks".to_string())?;
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        );
        map.extend(
            load_map_at(fd.as_raw_fd(), info.nentries, info.block_size, meta)
                .map_err(|err| format!("read shared map: {err}"))?,
        );
        alloc.extend(
            load_alloc_bitmap(
                fd.as_raw_fd(),
                chunk_alloc_bitmap_begin(meta, info.nentries, info.block_size),
                info.nentries,
            )
            .map_err(|err| format!("read shared allocation bitmap: {err}"))?,
        );
    }
    Ok(SharedView {
        full: (info.global_flags & CUBESTOR_G_F_FULL) != 0,
        info,
        map,
        alloc,
    })
}

fn check_image(
    path: &Path,
    role: Role,
    fix: bool,
    shared: Option<&SharedView>,
) -> Result<CheckResult> {
    let mut result = CheckResult::default();
    let label = path.display().to_string();
    let flags = if fix {
        libc::O_RDWR | libc::O_CLOEXEC
    } else {
        libc::O_RDONLY | libc::O_CLOEXEC
    };
    let fd = open_path(path, flags, 0).map_err(|err| {
        let e = Error::from_io("open image", err);
        if e.errno == libc::ENOENT && path.parent().is_some_and(Path::is_dir) {
            e.with_code(crate::ErrorCode::VolumeNotFound)
        } else {
            e
        }
    })?;
    if fix {
        match lock_file_try(fd.as_raw_fd()) {
            Ok(true) => {}
            Ok(false) => {
                return Err(Error::ebusy(format!("{label} is in use"))
                    .with_code(crate::ErrorCode::VolumeBusy));
            }
            Err(err) => return Err(Error::from_io("flock image", err)),
        }
    }
    let info = match load_global(fd.as_raw_fd()) {
        Ok(info) => info,
        Err(detail) => {
            result
                .issues
                .push(issue(&label, format!("header: {detail}"), true, false));
            return Ok(result);
        }
    };
    let mut image = ImageFix {
        path: path.to_path_buf(),
        label,
        fd,
        info,
        role,
        map: Vec::new(),
        alloc: Vec::new(),
        delta: Vec::new(),
        map_dirty: false,
        alloc_dirty: false,
        delta_dirty: false,
        header_dirty: false,
        local_dirty: false,
        zero_local_header: false,
        length_dirty: false,
        copied: false,
        rebuilt: false,
    };
    if let Err(detail) = note_length(&mut image, &mut result) {
        result.issues.push(issue(&image.label, detail, true, false));
        return Ok(result);
    }
    repair_local_header(&mut image, &mut result)?;
    if result.issues.iter().any(|issue| issue.fatal) {
        return Ok(result);
    }
    if image.length_dirty && fix {
        let end = image_end(&image.info);
        ftruncate_fd(image.fd.as_raw_fd(), end)
            .map_err(|err| Error::from_io("ftruncate image", err))?;
    }
    if !load_tables(&mut image, &mut result, fix)? {
        return Ok(result);
    }
    repair_map(&mut image, &mut result, shared, fix)?;
    apply_rebuilt_delta(&mut image, shared);
    if image.dirty()
        && image.info.local_header_present
        && image.info.sync_state != CUBESTOR_SYNC_UNSYNCED
        && image.info.sync_state != CUBESTOR_SYNC_SYNCED
    {
        result.issues.push(issue(
            &image.label,
            format!("sync state {}: refusing to rewrite", image.info.sync_state),
            true,
            false,
        ));
        return Ok(result);
    }
    if image.dirty() {
        image.note_metadata_changed();
    }
    if fix && image.dirty() {
        image.commit()?;
        let label = image.label.clone();
        for issue in &mut result.issues {
            if issue.path == label && issue.repair && !issue.fatal {
                issue.fixed = true;
            }
        }
    }
    Ok(result)
}

impl ImageFix {
    fn dirty(&self) -> bool {
        self.map_dirty
            || self.alloc_dirty
            || self.delta_dirty
            || self.header_dirty
            || self.local_dirty
            || self.zero_local_header
            || self.length_dirty
            || self.copied
    }

    fn note_metadata_changed(&mut self) {
        if self.role == Role::Shared || !self.info.local_header_present {
            return;
        }
        if self.info.sync_state == CUBESTOR_SYNC_SYNCED {
            self.info.sync_state = CUBESTOR_SYNC_UNSYNCED;
            self.local_dirty = true;
        }
        self.info.last_meta_write_time = unix_time();
        self.local_dirty = true;
    }

    fn commit(&mut self) -> Result<()> {
        let fd = self.fd.as_raw_fd();
        let end = image_end(&self.info);
        if self.length_dirty {
            ftruncate_fd(fd, end).map_err(|err| Error::from_io("ftruncate image", err))?;
            fdatasync_fd(fd).map_err(|err| Error::from_io("fdatasync image", err))?;
        }
        if self.copied {
            fdatasync_fd(fd).map_err(|err| Error::from_io("fdatasync image", err))?;
        }
        if self.alloc_dirty {
            for chunk in 0..chunk_count(&self.info) {
                let chunk_u32 = u32::try_from(chunk)
                    .map_err(|_| Error::einval("too many chunks while writing image"))?;
                let range = flat_bitmap_range(&self.info, chunk);
                let meta = chunk_meta_begin(
                    self.info.chunk_meta_offset,
                    self.info.chunk_meta_bytes,
                    self.info.chunk_blocks,
                    self.info.block_size,
                    chunk_u32,
                );
                pwrite_full(
                    fd,
                    &self.alloc[range],
                    chunk_alloc_bitmap_begin(meta, self.info.nentries, self.info.block_size),
                )
                .map_err(|err| Error::from_io("write allocation bitmap", err))?;
            }
        }
        if self.delta_dirty {
            for chunk in 0..chunk_count(&self.info) {
                let chunk_u32 = u32::try_from(chunk)
                    .map_err(|_| Error::einval("too many chunks while writing image"))?;
                let range = flat_bitmap_range(&self.info, chunk);
                let meta = chunk_meta_begin(
                    self.info.chunk_meta_offset,
                    self.info.chunk_meta_bytes,
                    self.info.chunk_blocks,
                    self.info.block_size,
                    chunk_u32,
                );
                store_delta(
                    fd,
                    chunk_delta_bitmap_begin(meta, self.info.nentries, self.info.block_size),
                    &self.delta[range],
                )
                .map_err(|err| Error::from_io("write delta bitmap", err))?;
            }
        }
        if self.alloc_dirty || self.delta_dirty {
            fdatasync_fd(fd).map_err(|err| Error::from_io("fdatasync image", err))?;
        }
        if self.map_dirty {
            for chunk in 0..chunk_count(&self.info) {
                let chunk_u32 = u32::try_from(chunk)
                    .map_err(|_| Error::einval("too many chunks while writing image"))?;
                let range = flat_map_range(&self.info, chunk);
                let meta = chunk_meta_begin(
                    self.info.chunk_meta_offset,
                    self.info.chunk_meta_bytes,
                    self.info.chunk_blocks,
                    self.info.block_size,
                    chunk_u32,
                );
                store_map_at(fd, &self.map[range], self.info.block_size, meta)
                    .map_err(|err| Error::from_io("write map", err))?;
            }
            fdatasync_fd(fd).map_err(|err| Error::from_io("fdatasync image", err))?;
        }
        if self.zero_local_header {
            let mut page = [0u8; CUBESTOR_HEADER_SIZE];
            pread_full(fd, &mut page, self.info.local_header_begin)
                .map_err(|err| Error::from_io("read local header", err))?;
            let declared = load_u32(&page[CUBESTOR_LOCAL_OFF_HEADER_SIZE..]);
            let mut span = CUBESTOR_HEADER_SIZE as u64;
            if header_span_supported(declared) {
                span = u64::from(declared);
            }
            let room = self
                .info
                .chunk_meta_offset
                .saturating_sub(self.info.local_header_begin);
            if room > 0 {
                span = span.min(room);
            }
            let zeros = vec![0u8; span as usize];
            pwrite_full(fd, &zeros, self.info.local_header_begin)
                .map_err(|err| Error::from_io("clear local header", err))?;
        }
        if self.header_dirty {
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            pread_full(fd, &mut raw, 0).map_err(|err| Error::from_io("read header", err))?;
            patch_u32(&mut raw, CUBESTOR_OFF_CHUNK_BLOCKS, self.info.chunk_blocks);
            set_global_flag(
                &mut raw,
                CUBESTOR_G_F_FULL,
                self.info.global_flags & CUBESTOR_G_F_FULL != 0,
            );
            pwrite_full(fd, &raw, 0).map_err(|err| Error::from_io("write header", err))?;
        }
        if self.local_dirty && self.info.local_header_present {
            let mut local = [0u8; CUBESTOR_HEADER_SIZE];
            if self.rebuilt {
                self.info.store_local(&mut local);
            } else {
                pread_full(fd, &mut local, self.info.local_header_begin)
                    .map_err(|err| Error::from_io("read local header", err))?;
                local_header_update(&mut local, &self.info);
            }
            pwrite_full(fd, &local, self.info.local_header_begin)
                .map_err(|err| Error::from_io("write local header", err))?;
        }
        if self.header_dirty || (self.local_dirty && self.info.local_header_present) {
            fdatasync_fd(fd).map_err(|err| Error::from_io("fdatasync image", err))?;
        }
        if let Some(dir) = self.path.parent() {
            fsync_dir(dir).map_err(|err| Error::from_io("fsync directory", err))?;
        }
        Ok(())
    }
}

fn image_end(info: &CubestorInfo) -> u64 {
    volume_image_len(
        info.chunk_meta_offset,
        info.chunk_meta_bytes,
        info.chunk_blocks,
        info.block_size,
        info.chunk_count,
    )
}

fn note_length(image: &mut ImageFix, result: &mut CheckResult) -> std::result::Result<(), String> {
    if image.info.block_count > image.info.nentries {
        result.issues.push(issue(
            &image.label,
            format!(
                "block_count {} -> {}",
                image.info.block_count, image.info.nentries
            ),
            false,
            true,
        ));
        image.info.block_count = image.info.nentries;
        image.header_dirty = true;
    }
    let end = image_end(&image.info);
    let len = fs::metadata(&image.path)
        .map_err(|err| format!("stat {}: {err}", image.label))?
        .len();
    if len != end {
        result.issues.push(issue(
            &image.label,
            format!("file length {len} -> {end}"),
            false,
            true,
        ));
        image.length_dirty = true;
    }
    Ok(())
}

/// Returns false when the tables cannot be scanned yet. A short file stays
/// repairable in report mode; fix mode has already extended it.
fn load_tables(image: &mut ImageFix, result: &mut CheckResult, fix: bool) -> Result<bool> {
    image.map.clear();
    image.alloc.clear();
    image.delta.clear();
    for chunk in 0..chunk_count(&image.info) {
        let chunk = u32::try_from(chunk)
            .map_err(|_| Error::einval("too many chunks while checking image"))?;
        let meta = chunk_meta_begin(
            image.info.chunk_meta_offset,
            image.info.chunk_meta_bytes,
            image.info.chunk_blocks,
            image.info.block_size,
            chunk,
        );
        match load_map_at(
            image.fd.as_raw_fd(),
            image.info.nentries,
            image.info.block_size,
            meta,
        ) {
            Ok(map) => image.map.extend(map),
            Err(err) => {
                return unread_table(image, result, fix, format!("read map: {err}"));
            }
        }
        match load_alloc_bitmap(
            image.fd.as_raw_fd(),
            chunk_alloc_bitmap_begin(meta, image.info.nentries, image.info.block_size),
            image.info.nentries,
        ) {
            Ok(alloc) => image.alloc.extend(alloc),
            Err(err) => {
                return unread_table(image, result, fix, format!("read allocation bitmap: {err}"));
            }
        }
    }
    if image.role != Role::Shared && image.info.local_header_present {
        for chunk in 0..chunk_count(&image.info) {
            let chunk = u32::try_from(chunk)
                .map_err(|_| Error::einval("too many chunks while checking image"))?;
            let meta = chunk_meta_begin(
                image.info.chunk_meta_offset,
                image.info.chunk_meta_bytes,
                image.info.chunk_blocks,
                image.info.block_size,
                chunk,
            );
            match load_delta(
                image.fd.as_raw_fd(),
                chunk_delta_bitmap_begin(meta, image.info.nentries, image.info.block_size),
                image.info.nentries,
            ) {
                Ok(delta) => image.delta.extend(delta),
                Err(err) => {
                    return unread_table(image, result, fix, format!("read delta bitmap: {err}"));
                }
            }
        }
    }
    Ok(true)
}

fn unread_table(
    image: &ImageFix,
    result: &mut CheckResult,
    fix: bool,
    detail: String,
) -> Result<bool> {
    if image.length_dirty && !fix {
        result.issues.push(issue(
            &image.label,
            format!("{detail}; file length repair covers it"),
            false,
            true,
        ));
        return Ok(false);
    }
    result.issues.push(issue(&image.label, detail, true, false));
    Ok(false)
}

fn issue(path: &str, detail: String, fatal: bool, repair: bool) -> Issue {
    Issue {
        path: path.to_string(),
        detail,
        fatal,
        repair,
        fixed: false,
    }
}

/// Returns `true` when any chunk's map holds a mapped block (or cannot be read),
/// meaning an overlay local image cannot safely have a missing or framing-corrupt
/// local header blindly rebuilt without risking silently dropping
/// `CUBESTOR_L_INCOMPAT_BLOCK_REMAP`.
fn local_map_has_mapped_blocks(image: &ImageFix) -> bool {
    for chunk in 0..chunk_count(&image.info) {
        let Ok(chunk_u32) = u32::try_from(chunk) else {
            return true;
        };
        let meta = chunk_meta_begin(
            image.info.chunk_meta_offset,
            image.info.chunk_meta_bytes,
            image.info.chunk_blocks,
            image.info.block_size,
            chunk_u32,
        );
        let Ok(map) = load_map_at(
            image.fd.as_raw_fd(),
            image.info.nentries,
            image.info.block_size,
            meta,
        ) else {
            return true;
        };
        if map.iter().any(|&ent| cubestor_is_block(ent)) {
            return true;
        }
    }
    false
}

fn repair_local_header(image: &mut ImageFix, result: &mut CheckResult) -> Result<()> {
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    if let Err(err) = pread_full(
        image.fd.as_raw_fd(),
        &mut raw,
        image.info.local_header_begin,
    ) {
        result.issues.push(issue(
            &image.label,
            format!("read local header: {err}; refusing to rebuild"),
            true,
            false,
        ));
        return Ok(());
    }
    let written = local_header_written(&raw);
    if image.role == Role::Shared {
        if written {
            result.issues.push(issue(
                &image.label,
                "shared image has a local header -> clear".to_string(),
                false,
                true,
            ));
            image.zero_local_header = true;
        }
        return Ok(());
    }
    // Only a missing or unusable local header needs the template. A valid
    // local layout below restores both stored fields, including explicit zeros.
    image
        .info
        .cache_template()
        .initialize_local(&mut image.info);
    if written {
        if let Err(err) = crate::backend::overlay::format::apply_local_header(&mut image.info, &raw)
        {
            let header_size = load_u32(&raw[CUBESTOR_LOCAL_OFF_HEADER_SIZE..]);
            let version = load_u32(&raw[CUBESTOR_LOCAL_OFF_VERSION..]);
            let local_incompat = load_u64(&raw[CUBESTOR_LOCAL_OFF_INCOMPAT..]);
            let incompat_trustworthy =
                header_span_supported(header_size) && version >= CUBESTOR_MIN_VERSION;
            if incompat_trustworthy
                && (local_incompat & !CUBESTOR_KNOWN_LOCAL_INCOMPAT_FEATURES) != 0
            {
                result.issues.push(issue(
                    &image.label,
                    format!("local header: {}", err.message),
                    true,
                    false,
                ));
                return Ok(());
            }
            if !incompat_trustworthy
                && image.role == Role::Local
                && local_map_has_mapped_blocks(image)
            {
                result.issues.push(issue(
                    &image.label,
                    format!(
                        "local header: {}; refusing to rebuild overlay header with mapped blocks",
                        err.message
                    ),
                    true,
                    false,
                ));
                return Ok(());
            }
            if incompat_trustworthy {
                image.info.local_incompat_features =
                    local_incompat & CUBESTOR_KNOWN_LOCAL_INCOMPAT_FEATURES;
            }
            // A bad allocation count does not invalidate the cache fields.
            // Never salvage them from a header whose declared span is invalid.
            if validate_local_header_layout(&image.info, &raw).is_ok() {
                load_cache_preferences(&mut image.info, &raw);
            }
            result.issues.push(issue(
                &image.label,
                format!("local header: {} -> rebuild", err.message),
                false,
                true,
            ));
            if let Err(detail) = synthesize_local_header(image, &raw) {
                result.issues.push(issue(&image.label, detail, true, false));
                return Ok(());
            }
        }
    } else {
        if image.role == Role::Local && local_map_has_mapped_blocks(image) {
            result.issues.push(issue(
                &image.label,
                "local header missing; refusing to rebuild overlay header with mapped blocks"
                    .to_string(),
                true,
                false,
            ));
            return Ok(());
        }
        result.issues.push(issue(
            &image.label,
            "local header missing -> rebuild".to_string(),
            false,
            true,
        ));
        if let Err(detail) = synthesize_local_header(image, &raw) {
            result.issues.push(issue(&image.label, detail, true, false));
            return Ok(());
        }
    }
    repair_header_fields(image, result)?;
    Ok(())
}

fn synthesize_local_header(
    image: &mut ImageFix,
    raw: &[u8; CUBESTOR_HEADER_SIZE],
) -> std::result::Result<(), String> {
    // A rebuild writes a new page, bypassing local_header_update. Even if the
    // framing is damaged, preserve the record of a previous write failure.
    image.info.local_flags =
        load_u64(&raw[CUBESTOR_LOCAL_OFF_FLAGS..]) & CUBESTOR_L_F_WRITE_ERROR_SEEN;
    if matches!(image.role, Role::File | Role::Standalone) {
        image.info.global_flags |= CUBESTOR_G_F_FULL;
        image.info.sync_state = CUBESTOR_SYNC_SYNCED;
    } else {
        image.info.sync_state = CUBESTOR_SYNC_UNSYNCED;
    }
    image.info.local_header_present = true;
    image.info.alloc_loaded_pages = 0;
    image.local_dirty = true;
    image.header_dirty = true;
    image.rebuilt = true;
    Ok(())
}

fn apply_rebuilt_delta(image: &mut ImageFix, shared: Option<&SharedView>) {
    if !image.rebuilt || image.role != Role::Local {
        return;
    }
    let private = image
        .map
        .iter()
        .any(|ent| *ent == CUBESTOR_ZERO || (cubestor_is_block(*ent) && !cubestor_is_cached(*ent)));
    if shared.is_some_and(|view| view.full) && !private {
        image.info.local_flags |= CUBESTOR_L_F_DELTA;
        image.local_dirty = true;
    }
}

fn repair_header_fields(image: &mut ImageFix, result: &mut CheckResult) -> Result<()> {
    if !image.info.local_header_present {
        return Ok(());
    }
    let name = image
        .path
        .file_name()
        .and_then(|name| name.to_str())
        .unwrap_or("");
    if !name.is_empty() && image.info.name_str() != name {
        result.issues.push(issue(
            &image.label,
            format!("header name '{}' -> '{name}'", image.info.name_str()),
            false,
            true,
        ));
        set_name(&mut image.info.name, name);
        image.local_dirty = true;
    }
    if image.info.uuid == [0u8; 16] {
        result.issues.push(issue(
            &image.label,
            "header uuid is zero -> new uuid".to_string(),
            false,
            true,
        ));
        image.info.uuid = new_volume_uuid().map_err(|err| Error::from_io("uuid", err))?;
        image.local_dirty = true;
    }
    let pages = (alloc_page_count(image.info.nentries, image.info.block_size) as u32)
        .saturating_mul(image.info.chunk_count.max(1));
    if image.info.alloc_loaded_pages > pages {
        result.issues.push(issue(
            &image.label,
            format!(
                "alloc_loaded_pages {} -> {pages}",
                image.info.alloc_loaded_pages
            ),
            false,
            true,
        ));
        image.info.alloc_loaded_pages = pages;
        image.local_dirty = true;
    }
    // A standalone local header cannot prove which backend owns the image.
    // Only the missing READONLY bit is an error independent of the backend.
    if (image.info.local_flags & CUBESTOR_L_F_RECLAIMABLE) != 0
        && (image.role == Role::File || (image.info.local_flags & CUBESTOR_L_F_READONLY) == 0)
    {
        let reason = if image.role == Role::File {
            "local_flags: RECLAIMABLE is invalid on local-backend image -> clear"
        } else {
            "local_flags: RECLAIMABLE without READONLY -> clear"
        };
        result
            .issues
            .push(issue(&image.label, reason.to_string(), false, true));
        image.info.local_flags &= !CUBESTOR_L_F_RECLAIMABLE;
        image.local_dirty = true;
    }
    Ok(())
}

fn repair_map(
    image: &mut ImageFix,
    result: &mut CheckResult,
    shared: Option<&SharedView>,
    fix: bool,
) -> Result<()> {
    let chunks = chunk_count(&image.info);
    let mut used_per_chunk: Vec<Vec<bool>> = Vec::with_capacity(chunks);
    for chunk in 0..chunks {
        let range = flat_map_range(&image.info, chunk);
        let shared_range = range.clone();
        let mut used = vec![false; image.info.block_count as usize + 1];
        for local_page in 0..image.info.nentries as usize {
            let index = range.start + local_page;
            let ent = image.map[index];
            if ent == CUBESTOR_ABSENT || ent == CUBESTOR_ZERO {
                continue;
            }
            if !cubestor_is_block(ent) {
                result.issues.push(issue(
                    &image.label,
                    format!("chunk {chunk} map page {local_page} invalid entry {ent:#x} -> absent"),
                    false,
                    true,
                ));
                image.map[index] = CUBESTOR_ABSENT;
                image.map_dirty = true;
                continue;
            }
            let blk = cubestor_block(ent);
            if blk == 0 || blk > image.info.block_count {
                result.issues.push(issue(
                    &image.label,
                    format!(
                        "chunk {chunk} map page {local_page} block {blk} out of range -> absent"
                    ),
                    false,
                    true,
                ));
                image.map[index] = CUBESTOR_ABSENT;
                image.map_dirty = true;
                continue;
            }
            let mut ent = ent;
            if image.role == Role::Shared && cubestor_is_cached(ent) {
                result.issues.push(issue(
                    &image.label,
                    format!("chunk {chunk} map page {local_page} cached flag on shared -> cleared"),
                    false,
                    true,
                ));
                ent = blk;
                image.map[index] = ent;
                image.map_dirty = true;
            }
            if image.role == Role::Local && cubestor_is_cached(ent) {
                let shared_block = shared
                    .and_then(|view| view.map.get(shared_range.start + local_page))
                    .is_some_and(|shared_ent| cubestor_is_block(*shared_ent));
                if !shared_block {
                    result.issues.push(issue(
                        &image.label,
                        format!(
                            "chunk {chunk} map page {local_page} cached block {blk} is not on shared -> local"
                        ),
                        false,
                        true,
                    ));
                    ent = blk;
                    image.map[index] = ent;
                    image.map_dirty = true;
                    set_delta(image, chunk, local_page as u32);
                }
            }
            used[blk as usize] = true;
        }
        let mut seen = vec![false; image.info.block_count as usize + 1];
        for local_page in 0..image.info.nentries as usize {
            let index = range.start + local_page;
            let ent = image.map[index];
            if !cubestor_is_block(ent) {
                continue;
            }
            let blk = cubestor_block(ent);
            if blk == 0 || blk as usize >= seen.len() {
                continue;
            }
            if !seen[blk as usize] {
                seen[blk as usize] = true;
                continue;
            }
            if let Some(fresh) =
                (1..=image.info.block_count).find(|candidate| !used[*candidate as usize])
            {
                result.issues.push(issue(
                    &image.label,
                    format!("chunk {chunk} map page {local_page} duplicate block {blk} -> block {fresh}"),
                    false,
                    true,
                ));
                if fix {
                    copy_block(image.fd.as_raw_fd(), &image.info, chunk, blk, fresh)?;
                    image.copied = true;
                }
                used[fresh as usize] = true;
                image.map[index] = fresh;
                image.map_dirty = true;
                set_delta(image, chunk, local_page as u32);
            } else {
                result.issues.push(issue(
                    &image.label,
                    format!("chunk {chunk} map page {local_page} duplicate block {blk} -> absent"),
                    false,
                    true,
                ));
                image.map[index] = CUBESTOR_ABSENT;
                image.map_dirty = true;
            }
        }
        used_per_chunk.push(used);
    }

    // For remap images, pre-compute the highest required `alloc_loaded_pages`
    // across all chunks before repairing any chunk's bitmap. Otherwise, when
    // chunk 0 has no mapped blocks (only orphan bits) and chunk 1 raises
    // `alloc_loaded_pages`, chunk 0 would be checked with `loaded == 0` and
    // leave orphan bits behind until a second `check --fix` pass.
    if image.role != Role::Shared && image.info.block_remap() {
        let block_size = image.info.block_size;
        let pages = alloc_page_count(image.info.nentries, block_size);
        let mut required_loaded = image.info.alloc_loaded_pages as usize;
        for (chunk, used) in used_per_chunk.iter().enumerate() {
            for blk in 1..=image.info.block_count {
                if used.get(blk as usize).copied().unwrap_or(false) {
                    let needed = chunk * pages + alloc_page_for_block(blk, block_size) + 1;
                    required_loaded = required_loaded.max(needed);
                }
            }
        }
        if required_loaded > image.info.alloc_loaded_pages as usize {
            result.issues.push(issue(
                &image.label,
                format!(
                    "alloc_loaded_pages {} -> {required_loaded}",
                    image.info.alloc_loaded_pages
                ),
                false,
                true,
            ));
            image.info.alloc_loaded_pages = required_loaded as u32;
            image.local_dirty = true;
            image.alloc_dirty = true;
        }
    }

    for (chunk, used) in used_per_chunk.iter().enumerate() {
        repair_alloc_from_used(image, result, shared, chunk, used);
    }
    Ok(())
}

fn set_delta(image: &mut ImageFix, chunk: usize, page: u32) {
    if image.delta.is_empty() {
        return;
    }
    let index = flat_bitmap_range(&image.info, chunk).start * 8 + page as usize;
    let byte = index / 8;
    if byte >= image.delta.len() {
        return;
    }
    let mask = 1u8 << (index % 8);
    if image.delta[byte] & mask == 0 {
        image.delta[byte] |= mask;
        image.delta_dirty = true;
    }
}

fn repair_alloc_from_used(
    image: &mut ImageFix,
    result: &mut CheckResult,
    shared: Option<&SharedView>,
    chunk: usize,
    used: &[bool],
) {
    let block_size = image.info.block_size;
    let pages = alloc_page_count(image.info.nentries, block_size);
    let remap = image.role != Role::Shared && image.info.block_remap();
    let mut global_loaded = image.info.alloc_loaded_pages as usize;
    let mut loaded =
        crate::backend::overlay::format::alloc_prefix_pages(global_loaded, chunk, pages);
    let bitmap = flat_bitmap_range(&image.info, chunk);
    let alloc = &mut image.alloc[bitmap.clone()];
    for blk in 1..=image.info.block_count {
        if !used.get(blk as usize).copied().unwrap_or(false) {
            continue;
        }
        let page = alloc_page_for_block(blk, block_size);
        if image.role != Role::Shared && page >= loaded {
            let shared_alloc = flat_bitmap_range(&image.info, chunk);
            if !remap
                && image.role == Role::Local
                && shared.is_some_and(|view| alloc_test(&view.alloc[shared_alloc.clone()], blk))
            {
                continue;
            }
            // The durable prefix is contiguous from chunk zero. A later chunk
            // cannot extend it until every earlier allocation page is covered
            // (for remap volumes, earlier unloaded chunks have no shared bits to merge).
            if !remap && global_loaded < chunk.saturating_mul(pages) {
                continue;
            }
            let new_loaded = page + 1;
            if !remap {
                if let Some(view) = shared {
                    copy_alloc_prefix(
                        alloc,
                        &view.alloc[shared_alloc],
                        loaded,
                        new_loaded,
                        block_size,
                    );
                }
            }
            let prev_global = global_loaded;
            let next_global = chunk * pages + new_loaded;
            result.issues.push(issue(
                &image.label,
                if prev_global < chunk.saturating_mul(pages) {
                    format!("alloc_loaded_pages {prev_global} -> {next_global}")
                } else {
                    format!("alloc_loaded_pages {loaded} -> {new_loaded}")
                },
                false,
                true,
            ));
            loaded = new_loaded;
            global_loaded = next_global;
            image.info.alloc_loaded_pages = global_loaded as u32;
            image.local_dirty = true;
            image.alloc_dirty = true;
        }
        let authoritative = image.role == Role::Shared || page < loaded;
        if authoritative && !alloc_test(alloc, blk) {
            alloc_set(alloc, blk);
            image.alloc_dirty = true;
            result.issues.push(issue(
                &image.label,
                format!("alloc block {blk} bit clear -> set"),
                false,
                true,
            ));
        }
    }
    let limit = if image.role == Role::Shared {
        image.info.block_count
    } else {
        blocks_in_loaded_prefix(loaded, block_size, image.info.block_count)
    };
    for blk in 1..=limit {
        if used.get(blk as usize).copied().unwrap_or(false) {
            continue;
        }
        let shared_alloc = flat_bitmap_range(&image.info, chunk);
        if !remap
            && image.role == Role::Local
            && shared.is_some_and(|view| alloc_test(&view.alloc[shared_alloc], blk))
        {
            continue;
        }
        if alloc_test(alloc, blk) {
            alloc_clear(alloc, blk);
            image.alloc_dirty = true;
            result.issues.push(issue(
                &image.label,
                format!("alloc block {blk} orphan -> clear"),
                false,
                true,
            ));
        }
    }
}

fn blocks_in_loaded_prefix(loaded: usize, block_size: u32, block_count: u32) -> u32 {
    let bits = loaded.saturating_mul(block_size as usize).saturating_mul(8) as u32;
    bits.min(block_count)
}

fn copy_alloc_prefix(
    dst: &mut [u8],
    src: &[u8],
    from_page: usize,
    to_page: usize,
    block_size: u32,
) {
    let page = block_size as usize;
    for index in from_page..to_page {
        let start = index.saturating_mul(page);
        if start >= dst.len() {
            break;
        }
        let end = (start + page).min(dst.len());
        let copy = (end - start).min(src.len().saturating_sub(start));
        if copy > 0 {
            dst[start..start + copy].copy_from_slice(&src[start..start + copy]);
        }
    }
}

fn copy_block(fd: RawFd, info: &CubestorInfo, chunk: usize, src: u32, dst: u32) -> Result<()> {
    let size = info.block_size as usize;
    let mut buf = vec![0u8; size];
    let chunk = u32::try_from(chunk).map_err(|_| Error::einval("too many chunks"))?;
    let data = chunk_data_begin(
        info.chunk_meta_offset,
        info.chunk_meta_bytes,
        info.chunk_blocks,
        info.block_size,
        chunk,
    );
    let src_off = data + (src as u64 - 1) * (info.block_size as u64);
    let dst_off = data + (dst as u64 - 1) * (info.block_size as u64);
    pread_full(fd, &mut buf, src_off).map_err(|err| Error::from_io("read block", err))?;
    pwrite_full(fd, &buf, dst_off).map_err(|err| Error::from_io("write block", err))?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs;
    use std::os::fd::AsRawFd;
    use std::path::PathBuf;

    use crate::backend::local;
    use crate::backend::overlay::format::{alloc_set, CUBESTOR_BLOCK_SIZE};
    use crate::io_util::{
        load_alloc_bitmap, load_map_at, open_path, pread_full, pwrite_full, read_header,
        store_map_at,
    };

    fn scratch(tag: &str) -> PathBuf {
        let dir = PathBuf::from(format!(
            "/tmp/cubestor-check-{tag}-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn healthy_file_image_is_clean() {
        let dir = scratch("clean");
        local::create(&dir, "vol", 16384, 0, CUBESTOR_BLOCK_SIZE).unwrap();
        let path = dir.join("vol");
        let result = check(
            Target::Image {
                path: &path,
                role: Role::File,
            },
            false,
        )
        .unwrap();
        assert!(result.issues.is_empty(), "{}", result.render());
        assert_eq!(result.status_code(), 0);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn fix_duplicates_a_block_and_sets_its_allocation_bit() {
        let dir = scratch("dup");
        local::create(&dir, "vol", 16384, 0, CUBESTOR_BLOCK_SIZE).unwrap();
        let path = dir.join("vol");
        let fd = open_path(&path, libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap();
        let info = read_header(fd.as_raw_fd()).unwrap();
        let mut map = load_map_at(
            fd.as_raw_fd(),
            info.nentries,
            info.block_size,
            info.chunk_meta_offset,
        )
        .unwrap();
        map[0] = 1;
        map[1] = 1;
        store_map_at(
            fd.as_raw_fd(),
            &map,
            info.block_size,
            info.chunk_meta_offset,
        )
        .unwrap();
        let mut alloc =
            load_alloc_bitmap(fd.as_raw_fd(), info.alloc_bitmap_begin, info.nentries).unwrap();
        alloc_set(&mut alloc, 1);
        pwrite_full(fd.as_raw_fd(), &alloc, info.alloc_bitmap_begin).unwrap();
        let mut block = vec![0u8; info.block_size as usize];
        block[0] = 0x5a;
        pwrite_full(fd.as_raw_fd(), &block, info.data_begin).unwrap();
        drop(fd);

        let dry = check(
            Target::Image {
                path: &path,
                role: Role::File,
            },
            false,
        )
        .unwrap();
        assert_eq!(dry.status_code(), 1, "{}", dry.render());
        assert!(
            dry.render().contains("duplicate block 1 -> block 2"),
            "{}",
            dry.render()
        );
        let before = fs::read(&path).unwrap();

        let fixed = check(
            Target::Image {
                path: &path,
                role: Role::File,
            },
            true,
        )
        .unwrap();
        assert_eq!(fixed.status_code(), 0, "{}", fixed.render());
        assert!(
            fixed.render().contains("summary status fixed"),
            "{}",
            fixed.render()
        );
        assert_ne!(fs::read(&path).unwrap(), before);

        let fd = open_path(&path, libc::O_RDONLY | libc::O_CLOEXEC, 0).unwrap();
        let info = read_header(fd.as_raw_fd()).unwrap();
        let map = load_map_at(
            fd.as_raw_fd(),
            info.nentries,
            info.block_size,
            info.chunk_meta_offset,
        )
        .unwrap();
        assert_eq!(map[0], 1);
        assert_eq!(map[1], 2);
        let mut first = vec![0u8; info.block_size as usize];
        let mut second = vec![0u8; info.block_size as usize];
        pread_full(fd.as_raw_fd(), &mut first, info.data_begin).unwrap();
        pread_full(
            fd.as_raw_fd(),
            &mut second,
            info.data_begin + info.block_size as u64,
        )
        .unwrap();
        assert_eq!(first[0], 0x5a);
        assert_eq!(second[0], 0x5a);
        let again = check(
            Target::Image {
                path: &path,
                role: Role::File,
            },
            false,
        )
        .unwrap();
        assert!(again.issues.is_empty(), "{}", again.render());
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn fix_duplicate_does_not_clobber_a_later_pages_block() {
        let dir = scratch("dup-later");
        local::create(&dir, "vol", 16384, 0, CUBESTOR_BLOCK_SIZE).unwrap();
        let path = dir.join("vol");
        let fd = open_path(&path, libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap();
        let info = read_header(fd.as_raw_fd()).unwrap();
        let mut map = load_map_at(
            fd.as_raw_fd(),
            info.nentries,
            info.block_size,
            info.chunk_meta_offset,
        )
        .unwrap();
        map[0] = 1;
        map[1] = 1;
        map[2] = 2;
        store_map_at(
            fd.as_raw_fd(),
            &map,
            info.block_size,
            info.chunk_meta_offset,
        )
        .unwrap();
        let mut alloc =
            load_alloc_bitmap(fd.as_raw_fd(), info.alloc_bitmap_begin, info.nentries).unwrap();
        alloc_set(&mut alloc, 1);
        alloc_set(&mut alloc, 2);
        pwrite_full(fd.as_raw_fd(), &alloc, info.alloc_bitmap_begin).unwrap();
        let mut kept = vec![0u8; info.block_size as usize];
        let mut later = vec![0u8; info.block_size as usize];
        kept[0] = 0x11;
        later[0] = 0x22;
        pwrite_full(fd.as_raw_fd(), &kept, info.data_begin).unwrap();
        pwrite_full(
            fd.as_raw_fd(),
            &later,
            info.data_begin + info.block_size as u64,
        )
        .unwrap();
        drop(fd);

        let fixed = check(
            Target::Image {
                path: &path,
                role: Role::File,
            },
            true,
        )
        .unwrap();
        assert_eq!(fixed.status_code(), 0, "{}", fixed.render());

        let fd = open_path(&path, libc::O_RDONLY | libc::O_CLOEXEC, 0).unwrap();
        let info = read_header(fd.as_raw_fd()).unwrap();
        let map = load_map_at(
            fd.as_raw_fd(),
            info.nentries,
            info.block_size,
            info.chunk_meta_offset,
        )
        .unwrap();
        assert_eq!(map[0], 1);
        assert_eq!(map[2], 2);
        assert_ne!(map[1], 1);
        assert_ne!(map[1], 2);
        let mut first = vec![0u8; info.block_size as usize];
        let mut second = vec![0u8; info.block_size as usize];
        let mut relocated = vec![0u8; info.block_size as usize];
        pread_full(fd.as_raw_fd(), &mut first, info.data_begin).unwrap();
        pread_full(
            fd.as_raw_fd(),
            &mut second,
            info.data_begin + info.block_size as u64,
        )
        .unwrap();
        pread_full(
            fd.as_raw_fd(),
            &mut relocated,
            info.data_begin + (u64::from(map[1]) - 1) * info.block_size as u64,
        )
        .unwrap();
        assert_eq!(first[0], 0x11);
        assert_eq!(second[0], 0x22);
        assert_eq!(relocated[0], 0x11);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn check_fix_local_cache_preserves_unknown_fields_and_rejects_short_reads() {
        use crate::backend::overlay::format::CUBESTOR_LOCAL_OFF_ALLOC_LOADED;

        let dir = scratch("cache-repair");
        let path = dir.join("vol");
        local::create(&dir, "vol", 16384, 0, CUBESTOR_BLOCK_SIZE).unwrap();
        let target = Target::Image {
            path: &path,
            role: Role::File,
        };
        let fd = open_path(&path, libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap();
        let mut info = read_header(fd.as_raw_fd()).unwrap();
        info.global_cache_policy = 2;
        info.global_cache_writebehind_threshold = 8192;
        let mut raw = [0; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        pwrite_full(fd.as_raw_fd(), &raw, 0).unwrap();
        info.local_cache_policy = 0x102;
        info.local_cache_writebehind_threshold = 4097;
        info.store_local(&mut raw);
        patch_u32(&mut raw, CUBESTOR_LOCAL_OFF_ALLOC_LOADED, u32::MAX);
        pwrite_full(fd.as_raw_fd(), &raw, info.local_header_begin).unwrap();

        let fixed = check(target, true).unwrap();
        assert_eq!(fixed.status_code(), 0, "{}", fixed.render());
        let repaired = read_header(fd.as_raw_fd()).unwrap();
        assert_eq!(repaired.cache_template(), info.cache_template());
        assert_eq!(repaired.local_cache_policy, 0x102);
        assert_eq!(repaired.local_cache_writebehind_threshold, 4097);

        raw.fill(0);
        pwrite_full(fd.as_raw_fd(), &raw, info.local_header_begin).unwrap();
        let fixed = check(target, true).unwrap();
        assert_eq!(fixed.status_code(), 0, "{}", fixed.render());
        let rebuilt = read_header(fd.as_raw_fd()).unwrap();
        assert_eq!(rebuilt.cache_template(), info.cache_template());
        assert_eq!(rebuilt.local_cache_policy, 2);
        assert_eq!(rebuilt.local_cache_writebehind_threshold, 8192);

        // EOF in the local header is not a missing (all-zero) header.
        ftruncate_fd(fd.as_raw_fd(), info.local_header_begin + 512).unwrap();
        let before = fs::read(&path).unwrap();
        let rejected = check(target, true).unwrap();
        assert_eq!(rejected.status_code(), 2, "{}", rejected.render());
        assert!(rejected.render().contains("read local header"));
        assert_eq!(fs::read(&path).unwrap(), before);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn check_fix_keeps_write_error_when_rebuilding_local_header() {
        use crate::backend::overlay::format::CUBESTOR_LOCAL_OFF_ALLOC_LOADED;

        let dir = scratch("write-error");
        local::create(&dir, "vol", 16384, 0, CUBESTOR_BLOCK_SIZE).unwrap();
        let path = dir.join("vol");
        let fd = open_path(&path, libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap();
        let mut info = read_header(fd.as_raw_fd()).unwrap();
        info.local_flags = CUBESTOR_L_F_WRITE_ERROR_SEEN;
        for (offset, value) in [
            (CUBESTOR_LOCAL_OFF_ALLOC_LOADED, u32::MAX),
            (CUBESTOR_LOCAL_OFF_VERSION, 0),
        ] {
            let mut raw = [0; CUBESTOR_HEADER_SIZE];
            info.store_local(&mut raw);
            patch_u32(&mut raw, offset, value);
            pwrite_full(fd.as_raw_fd(), &raw, info.local_header_begin).unwrap();
            let fixed = check(
                Target::Image {
                    path: &path,
                    role: Role::File,
                },
                true,
            )
            .unwrap();
            assert_eq!(fixed.status_code(), 0, "{}", fixed.render());
            assert!(fixed.render().contains("-> rebuild"));
            let repaired = read_header(fd.as_raw_fd()).unwrap();
            assert_ne!(repaired.local_flags & CUBESTOR_L_F_WRITE_ERROR_SEEN, 0);
        }
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn unknown_local_incompat_feature_is_fatal_and_not_rebuilt() {
        let dir = scratch("unknown-incompat");
        local::create(&dir, "vol", 16384, 0, CUBESTOR_BLOCK_SIZE).unwrap();
        let path = dir.join("vol");
        let fd = open_path(&path, libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap();
        let info = read_header(fd.as_raw_fd()).unwrap();
        let mut local_raw = [0u8; CUBESTOR_HEADER_SIZE];
        pread_full(fd.as_raw_fd(), &mut local_raw, info.local_header_begin).unwrap();
        crate::backend::overlay::format::store_u64(
            &mut local_raw[CUBESTOR_LOCAL_OFF_INCOMPAT..],
            1u64 << 42,
        );
        pwrite_full(fd.as_raw_fd(), &local_raw, info.local_header_begin).unwrap();
        drop(fd);

        let before = fs::read(&path).unwrap();
        let res = check(
            Target::Image {
                path: &path,
                role: Role::File,
            },
            true,
        )
        .unwrap();
        assert_eq!(res.status_code(), 2, "{}", res.render());
        assert!(res.issues.iter().any(|i| i.fatal));
        assert_eq!(
            fs::read(&path).unwrap(),
            before,
            "unknown local_incompat_features must never be overwritten or rebuilt"
        );
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn check_fix_repairs_block_remap_local_alloc_independently_of_shared() {
        use crate::backend::overlay::format::{
            header_store, local_header_store, CUBESTOR_FROM_SHARED, CUBESTOR_L_INCOMPAT_BLOCK_REMAP,
        };

        let dir = scratch("remap-overlay-check");
        let local_path = dir.join("local_vol");
        let shared_path = dir.join("shared_vol");
        let block_size = CUBESTOR_BLOCK_SIZE;
        let virtual_size = 64 * 1024u64;

        // Shared image uses blocks 10 and 15 on pages 5 and 6.
        let mut sh_info =
            CubestorInfo::with_journal(virtual_size, "vol", "", block_size, 0).unwrap();
        sh_info.global_flags |= CUBESTOR_G_F_FULL;
        let len = image_end(&sh_info);
        {
            let f = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&shared_path)
                .unwrap();
            let fd = f.as_raw_fd();
            ftruncate_fd(fd, len).unwrap();
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            header_store(&mut raw, &sh_info);
            pwrite_full(fd, &raw, 0).unwrap();
            let mut smap = vec![CUBESTOR_ABSENT; sh_info.nentries as usize];
            smap[5] = 10;
            smap[6] = 15;
            store_map_at(fd, &smap, block_size, sh_info.chunk_meta_offset).unwrap();
            let mut salloc = vec![0u8; bitmap_bytes(sh_info.nentries) as usize];
            alloc_set(&mut salloc, 10);
            alloc_set(&mut salloc, 15);
            pwrite_full(fd, &salloc, sh_info.alloc_bitmap_begin).unwrap();
        }

        // Local remap image maps page 5 -> lblk 1 (dirty) and page 6 -> lblk 2 | FROM_SHARED,
        // with corrupted local.alloc: bit 1 missing, orphan bit 10 set (same as shared), loaded=0.
        let mut loc_info =
            CubestorInfo::with_journal(virtual_size, "local_vol", "", block_size, 0).unwrap();
        loc_info.uuid = new_volume_uuid().unwrap();
        loc_info.local_incompat_features = CUBESTOR_L_INCOMPAT_BLOCK_REMAP;
        loc_info.alloc_loaded_pages = 0;
        {
            let f = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&local_path)
                .unwrap();
            let fd = f.as_raw_fd();
            ftruncate_fd(fd, len).unwrap();
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            header_store(&mut raw, &loc_info);
            pwrite_full(fd, &raw, 0).unwrap();
            let mut local_raw = [0u8; CUBESTOR_HEADER_SIZE];
            local_header_store(&mut local_raw, &loc_info);
            pwrite_full(fd, &local_raw, loc_info.local_header_begin).unwrap();
            let mut lmap = vec![CUBESTOR_ABSENT; loc_info.nentries as usize];
            lmap[5] = 1;
            lmap[6] = 2 | CUBESTOR_FROM_SHARED;
            store_map_at(fd, &lmap, block_size, loc_info.chunk_meta_offset).unwrap();
            let mut lalloc = vec![0u8; bitmap_bytes(loc_info.nentries) as usize];
            alloc_set(&mut lalloc, 2);
            alloc_set(&mut lalloc, 10); // orphan in local, even though shared uses 10!
            pwrite_full(fd, &lalloc, loc_info.alloc_bitmap_begin).unwrap();
        }

        let fixed = check(
            Target::Overlay {
                local: &local_path,
                shared: &shared_path,
            },
            true,
        )
        .unwrap();
        assert_eq!(fixed.status_code(), 0, "{}", fixed.render());

        let fd = open_path(&local_path, libc::O_RDONLY | libc::O_CLOEXEC, 0).unwrap();
        let reloaded = read_header(fd.as_raw_fd()).unwrap();
        assert!(reloaded.block_remap());
        assert_eq!(reloaded.alloc_loaded_pages, 1);
        let lalloc = load_alloc_bitmap(
            fd.as_raw_fd(),
            reloaded.alloc_bitmap_begin,
            reloaded.nentries,
        )
        .unwrap();
        assert!(alloc_test(&lalloc, 1));
        assert!(alloc_test(&lalloc, 2));
        assert!(
            !alloc_test(&lalloc, 10),
            "remap check --fix must clear orphan bit 10 without copying shared.alloc"
        );
        assert!(
            !alloc_test(&lalloc, 15),
            "remap check --fix must not copy shared.alloc bit 15"
        );
        let lmap = load_map_at(
            fd.as_raw_fd(),
            reloaded.nentries,
            reloaded.block_size,
            reloaded.chunk_meta_offset,
        )
        .unwrap();
        assert_eq!(lmap[5], 1);
        assert_eq!(lmap[6], 2 | CUBESTOR_FROM_SHARED);

        let clean = check(
            Target::Overlay {
                local: &local_path,
                shared: &shared_path,
            },
            false,
        )
        .unwrap();
        assert!(clean.issues.is_empty(), "{}", clean.render());
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn check_fix_preserves_block_remap_when_rebuilding_corrupt_local_header_fields() {
        use crate::backend::overlay::format::{
            header_store, local_header_store, store_u32, CUBESTOR_LOCAL_OFF_ALLOC_LOADED,
            CUBESTOR_L_INCOMPAT_BLOCK_REMAP,
        };

        let dir = scratch("remap-rebuild-preserve");
        let local_path = dir.join("local_vol");
        let shared_path = dir.join("shared_vol");
        let block_size = CUBESTOR_BLOCK_SIZE;
        let virtual_size = 64 * 1024u64;

        let mut sh_info =
            CubestorInfo::with_journal(virtual_size, "vol", "", block_size, 0).unwrap();
        sh_info.global_flags |= CUBESTOR_G_F_FULL;
        let len = image_end(&sh_info);
        {
            let f = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&shared_path)
                .unwrap();
            let fd = f.as_raw_fd();
            ftruncate_fd(fd, len).unwrap();
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            header_store(&mut raw, &sh_info);
            pwrite_full(fd, &raw, 0).unwrap();
            let mut smap = vec![CUBESTOR_ABSENT; sh_info.nentries as usize];
            smap[5] = 10;
            store_map_at(fd, &smap, block_size, sh_info.chunk_meta_offset).unwrap();
            let mut salloc = vec![0u8; bitmap_bytes(sh_info.nentries) as usize];
            alloc_set(&mut salloc, 10);
            pwrite_full(fd, &salloc, sh_info.alloc_bitmap_begin).unwrap();
        }

        // Remap local image with page 5 -> lblk 1, and corrupt alloc_loaded_pages (999)
        // forcing `apply_local_header` to fail and trigger `synthesize_local_header`.
        let mut loc_info =
            CubestorInfo::with_journal(virtual_size, "local_vol", "", block_size, 0).unwrap();
        loc_info.uuid = new_volume_uuid().unwrap();
        loc_info.local_incompat_features = CUBESTOR_L_INCOMPAT_BLOCK_REMAP;
        loc_info.local_cache_policy = 2;
        loc_info.local_cache_writebehind_threshold = 256 * 1024;
        {
            let f = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&local_path)
                .unwrap();
            let fd = f.as_raw_fd();
            ftruncate_fd(fd, len).unwrap();
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            header_store(&mut raw, &loc_info);
            pwrite_full(fd, &raw, 0).unwrap();
            let mut local_raw = [0u8; CUBESTOR_HEADER_SIZE];
            local_header_store(&mut local_raw, &loc_info);
            store_u32(&mut local_raw[CUBESTOR_LOCAL_OFF_ALLOC_LOADED..], 999);
            pwrite_full(fd, &local_raw, loc_info.local_header_begin).unwrap();
            let mut lmap = vec![CUBESTOR_ABSENT; loc_info.nentries as usize];
            lmap[5] = 1;
            store_map_at(fd, &lmap, block_size, loc_info.chunk_meta_offset).unwrap();
        }

        let fixed = check(
            Target::Overlay {
                local: &local_path,
                shared: &shared_path,
            },
            true,
        )
        .unwrap();
        assert_eq!(fixed.status_code(), 0, "{}", fixed.render());

        let fd = open_path(&local_path, libc::O_RDONLY | libc::O_CLOEXEC, 0).unwrap();
        let reloaded = read_header(fd.as_raw_fd()).unwrap();
        assert!(
            reloaded.block_remap(),
            "rebuilt local header must preserve CUBESTOR_L_INCOMPAT_BLOCK_REMAP"
        );
        assert_eq!(reloaded.local_cache_policy, loc_info.local_cache_policy);
        assert_eq!(
            reloaded.local_cache_writebehind_threshold,
            loc_info.local_cache_writebehind_threshold
        );
        let lalloc = load_alloc_bitmap(
            fd.as_raw_fd(),
            reloaded.alloc_bitmap_begin,
            reloaded.nentries,
        )
        .unwrap();
        assert!(alloc_test(&lalloc, 1));
        assert!(
            !alloc_test(&lalloc, 10),
            "rebuilt remap image must not copy shared.alloc bit 10"
        );
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn check_fix_refuses_to_rebuild_untrusted_or_missing_local_header_with_mapped_blocks() {
        use crate::backend::overlay::format::{
            header_store, local_header_store, store_u32, CUBESTOR_L_INCOMPAT_BLOCK_REMAP,
        };

        let dir = scratch("remap-untrusted-hdr");
        let local_path = dir.join("local_vol");
        let shared_path = dir.join("shared_vol");
        let block_size = CUBESTOR_BLOCK_SIZE;
        let virtual_size = 64 * 1024u64;

        let mut sh_info =
            CubestorInfo::with_journal(virtual_size, "vol", "", block_size, 0).unwrap();
        sh_info.global_flags |= CUBESTOR_G_F_FULL;
        let len = image_end(&sh_info);
        {
            let f = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&shared_path)
                .unwrap();
            let fd = f.as_raw_fd();
            ftruncate_fd(fd, len).unwrap();
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            header_store(&mut raw, &sh_info);
            pwrite_full(fd, &raw, 0).unwrap();
        }

        // Case 1: mapped local blocks + zeroed local header -> fatal, untouched.
        let mut loc_info =
            CubestorInfo::with_journal(virtual_size, "local_vol", "", block_size, 0).unwrap();
        loc_info.local_incompat_features = CUBESTOR_L_INCOMPAT_BLOCK_REMAP;
        {
            let f = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&local_path)
                .unwrap();
            let fd = f.as_raw_fd();
            ftruncate_fd(fd, len).unwrap();
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            header_store(&mut raw, &loc_info);
            pwrite_full(fd, &raw, 0).unwrap();
            let mut lmap = vec![CUBESTOR_ABSENT; loc_info.nentries as usize];
            lmap[5] = 1;
            store_map_at(fd, &lmap, block_size, loc_info.chunk_meta_offset).unwrap();
        }
        let before_zeroed = fs::read(&local_path).unwrap();
        let res = check(
            Target::Overlay {
                local: &local_path,
                shared: &shared_path,
            },
            true,
        )
        .unwrap();
        assert_eq!(res.status_code(), 2, "{}", res.render());
        assert_eq!(fs::read(&local_path).unwrap(), before_zeroed);

        // Case 2: mapped local blocks + corrupt version (0) -> fatal, untouched.
        {
            let f = fs::OpenOptions::new()
                .read(true)
                .write(true)
                .open(&local_path)
                .unwrap();
            let mut local_raw = [0u8; CUBESTOR_HEADER_SIZE];
            local_header_store(&mut local_raw, &loc_info);
            store_u32(&mut local_raw[CUBESTOR_LOCAL_OFF_VERSION..], 0);
            pwrite_full(f.as_raw_fd(), &local_raw, loc_info.local_header_begin).unwrap();
        }
        let before_badver = fs::read(&local_path).unwrap();
        let res = check(
            Target::Overlay {
                local: &local_path,
                shared: &shared_path,
            },
            true,
        )
        .unwrap();
        assert_eq!(res.status_code(), 2, "{}", res.render());
        assert_eq!(fs::read(&local_path).unwrap(), before_badver);

        // Case 3: empty local map (no mapped blocks) + missing local header -> still rebuilds cleanly.
        {
            let f = fs::OpenOptions::new()
                .read(true)
                .write(true)
                .open(&local_path)
                .unwrap();
            let zeros = [0u8; CUBESTOR_HEADER_SIZE];
            pwrite_full(f.as_raw_fd(), &zeros, loc_info.local_header_begin).unwrap();
            let empty_map = vec![CUBESTOR_ABSENT; loc_info.nentries as usize];
            store_map_at(
                f.as_raw_fd(),
                &empty_map,
                block_size,
                loc_info.chunk_meta_offset,
            )
            .unwrap();
        }
        let res = check(
            Target::Overlay {
                local: &local_path,
                shared: &shared_path,
            },
            true,
        )
        .unwrap();
        assert_eq!(res.status_code(), 0, "{}", res.render());
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn fix_multi_chunk_remap_clears_chunk0_orphan_bits_in_single_pass() {
        use crate::backend::overlay::format::{
            chunk_alloc_bitmap_begin, chunk_meta_begin, header_store, local_header_store,
            volume_image_len, CUBESTOR_L_F_DELTA, CUBESTOR_L_INCOMPAT_BLOCK_REMAP,
        };
        use crate::io_util::{ftruncate_fd, pwrite_full, store_map_at};

        let dir = scratch("check-remap-multi-chunk-orphan");
        let shared_path = dir.join("shared");
        let local_path = dir.join("local");
        let block_size = 4096u32;
        let base = CubestorInfo::with_journal(8 * 1024 * 1024, "vol", "", block_size, 0).unwrap();
        let mut info = base.grown_to(16 * 1024 * 1024).unwrap();
        assert_eq!(info.chunk_count, 2);
        let len = volume_image_len(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            info.chunk_count,
        );

        // Build clean 2-chunk shared image.
        {
            let f = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&shared_path)
                .unwrap();
            let fd = f.as_raw_fd();
            ftruncate_fd(fd, len).unwrap();
            let mut sh = info.clone();
            sh.global_flags |= CUBESTOR_G_F_FULL;
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            header_store(&mut raw, &sh);
            pwrite_full(fd, &raw, 0).unwrap();
        }

        // Build 2-chunk remap local image where alloc_loaded_pages == 0,
        // chunk 0 has NO mapped blocks but has an orphan alloc bit (blk 3),
        // and chunk 1 has mapped block 1 (which forces alloc_loaded_pages to cover chunk 0 + chunk 1).
        info.local_flags |= CUBESTOR_L_F_DELTA;
        info.local_incompat_features = CUBESTOR_L_INCOMPAT_BLOCK_REMAP;
        info.alloc_loaded_pages = 0;
        {
            let f = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&local_path)
                .unwrap();
            let fd = f.as_raw_fd();
            ftruncate_fd(fd, len).unwrap();
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            header_store(&mut raw, &info);
            pwrite_full(fd, &raw, 0).unwrap();
            let mut lraw = [0u8; CUBESTOR_HEADER_SIZE];
            local_header_store(&mut lraw, &info);
            pwrite_full(fd, &lraw, info.local_header_begin).unwrap();

            // Set orphan bit for blk 3 in chunk 0 alloc bitmap.
            let c0_meta = chunk_meta_begin(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                0,
            );
            let c0_alloc = chunk_alloc_bitmap_begin(c0_meta, info.chunk_blocks, info.block_size);
            pwrite_full(fd, &[1u8 << 2], c0_alloc).unwrap();

            // Map page 0 of chunk 1 -> blk 1.
            let c1_meta = chunk_meta_begin(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                1,
            );
            let mut c1_map = vec![CUBESTOR_ABSENT; info.nentries as usize];
            c1_map[0] = 1;
            store_map_at(fd, &c1_map, block_size, c1_meta).unwrap();
        }

        // Single `check --fix` pass must raise alloc_loaded_pages, clear chunk 0's
        // orphan bit, set chunk 1's blk 1 bit, and pass an immediate recheck cleanly.
        let fixed = check(
            Target::Overlay {
                local: &local_path,
                shared: &shared_path,
            },
            true,
        )
        .unwrap();
        assert_eq!(fixed.status_code(), 0, "{}", fixed.render());

        let recheck = check(
            Target::Overlay {
                local: &local_path,
                shared: &shared_path,
            },
            false,
        )
        .unwrap();
        assert_eq!(recheck.status_code(), 0, "{}", recheck.render());
        assert!(
            recheck.issues.is_empty(),
            "expected clean recheck after single fix pass, got: {}",
            recheck.render()
        );
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn check_fix_preserves_valid_reclaim_flags_and_clears_inconsistent_reclaim_flag() {
        use crate::backend::overlay::format::{
            chunk_alloc_bitmap_begin, chunk_meta_begin, header_store, local_header_store,
            volume_image_len, CUBESTOR_L_F_DELTA, CUBESTOR_L_F_READONLY, CUBESTOR_L_F_RECLAIMABLE,
        };
        use crate::io_util::{ftruncate_fd, pwrite_full};

        let dir = scratch("check-reclaim-flags");
        let shared_path = dir.join("shared");
        let local_valid_path = dir.join("local-valid");
        let local_inconsistent_path = dir.join("local-inconsistent");
        let block_size = 4096u32;

        let mut shared_info =
            CubestorInfo::with_block_size(4096 * 4, "vol", "", block_size).unwrap();
        shared_info.uuid = new_volume_uuid().unwrap();
        shared_info.global_flags = CUBESTOR_G_F_FULL;
        let len = volume_image_len(
            shared_info.chunk_meta_offset,
            shared_info.chunk_meta_bytes,
            shared_info.chunk_blocks,
            shared_info.block_size,
            shared_info.chunk_count,
        );
        {
            let f = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&shared_path)
                .unwrap();
            ftruncate_fd(f.as_raw_fd(), len).unwrap();
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            header_store(&mut raw, &shared_info);
            pwrite_full(f.as_raw_fd(), &raw, 0).unwrap();
        }

        let write_local = |path: &Path, sync_state: u32, local_flags: u64, orphan_alloc: bool| {
            let mut local_info = shared_info.clone();
            local_info.global_flags &= !CUBESTOR_G_F_FULL;
            local_info.local_header_present = true;
            local_info.sync_state = sync_state;
            local_info.local_flags = local_flags;
            local_info.alloc_loaded_pages = 1;
            let f = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(path)
                .unwrap();
            let fd = f.as_raw_fd();
            ftruncate_fd(fd, len).unwrap();
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            header_store(&mut raw, &local_info);
            pwrite_full(fd, &raw, 0).unwrap();
            let mut lraw = [0u8; CUBESTOR_HEADER_SIZE];
            local_header_store(&mut lraw, &local_info);
            pwrite_full(fd, &lraw, local_info.local_header_begin).unwrap();
            if orphan_alloc {
                let c0_meta = chunk_meta_begin(
                    local_info.chunk_meta_offset,
                    local_info.chunk_meta_bytes,
                    local_info.chunk_blocks,
                    local_info.block_size,
                    0,
                );
                let c0_alloc = chunk_alloc_bitmap_begin(
                    c0_meta,
                    local_info.chunk_blocks,
                    local_info.block_size,
                );
                pwrite_full(fd, &[1u8], c0_alloc).unwrap();
            }
        };

        // 1. Valid READONLY | RECLAIMABLE cache with an orphan alloc bit:
        //    check --fix repairs the alloc bit and preserves READONLY | RECLAIMABLE.
        write_local(
            &local_valid_path,
            CUBESTOR_SYNC_SYNCED,
            CUBESTOR_L_F_DELTA | CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE,
            true,
        );
        let fixed = check(
            Target::Overlay {
                local: &local_valid_path,
                shared: &shared_path,
            },
            true,
        )
        .unwrap();
        assert_eq!(fixed.status_code(), 0, "{}", fixed.render());
        let repaired_valid = crate::io_util::read_header(
            open_path(&local_valid_path, libc::O_RDONLY | libc::O_CLOEXEC, 0)
                .unwrap()
                .as_raw_fd(),
        )
        .unwrap();
        assert_eq!(repaired_valid.sync_state, CUBESTOR_SYNC_UNSYNCED);
        assert_eq!(
            repaired_valid.local_flags & (CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE),
            CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE,
            "check --fix must preserve valid READONLY | RECLAIMABLE flags so read-only caches remain reclaimable"
        );

        // 2. Inconsistent writable volume carrying RECLAIMABLE without READONLY:
        //    check --fix detects the inconsistency and clears RECLAIMABLE.
        write_local(
            &local_inconsistent_path,
            CUBESTOR_SYNC_UNSYNCED,
            CUBESTOR_L_F_DELTA | CUBESTOR_L_F_RECLAIMABLE,
            false,
        );
        let fixed = check(
            Target::Overlay {
                local: &local_inconsistent_path,
                shared: &shared_path,
            },
            true,
        )
        .unwrap();
        assert_eq!(fixed.status_code(), 0, "{}", fixed.render());
        let repaired_bad = crate::io_util::read_header(
            open_path(
                &local_inconsistent_path,
                libc::O_RDONLY | libc::O_CLOEXEC,
                0,
            )
            .unwrap()
            .as_raw_fd(),
        )
        .unwrap();
        assert_eq!(
            repaired_bad.local_flags & CUBESTOR_L_F_RECLAIMABLE,
            0,
            "check --fix must clear inconsistent RECLAIMABLE without READONLY"
        );
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn check_overlay_rejects_mismatched_metadata_without_touching_local() {
        use crate::backend::overlay::format::{header_store, local_header_store};
        let dir = std::env::temp_dir().join(format!(
            "cubestor-check-overlay-mismatch-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        fs::create_dir_all(&dir).unwrap();
        let shared_path = dir.join("shared.img");
        let local_path = dir.join("local.img");

        // Shared has DATA_VERIFY, local does not (both 4 MiB / 4 KiB => same chunk_meta_bytes).
        let mut sh = CubestorInfo::with_journal_verify(4 << 20, "vol", "", 4096, 0, true).unwrap();
        sh.global_flags |= CUBESTOR_G_F_FULL;
        let loc = CubestorInfo::with_journal_verify(4 << 20, "vol", "", 4096, 0, false).unwrap();
        let write_img = |path: &Path, info: &CubestorInfo, with_local: bool| {
            let f = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(path)
                .unwrap();
            f.set_len(image_end(info)).unwrap();
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            header_store(&mut raw, info);
            pwrite_full(f.as_raw_fd(), &raw, 0).unwrap();
            if with_local {
                let mut lraw = [0u8; CUBESTOR_HEADER_SIZE];
                local_header_store(&mut lraw, info);
                pwrite_full(f.as_raw_fd(), &lraw, info.local_header_begin).unwrap();
            }
        };
        write_img(&shared_path, &sh, false);
        write_img(&local_path, &loc, true);

        let res = check(
            Target::Overlay {
                local: &local_path,
                shared: &shared_path,
            },
            false,
        )
        .unwrap();
        assert_eq!(res.status_code(), 2, "{}", res.render());
        assert!(
            res.render().contains("data_verify"),
            "expected data_verify mismatch, got:\n{}",
            res.render()
        );
        let _ = fs::remove_dir_all(&dir);
    }
}
