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
    load_u32, local_header_update, local_header_written, new_volume_uuid, patch_u32,
    set_global_flag, set_name, unix_time, volume_image_len, CubestorInfo, CUBESTOR_ABSENT,
    CUBESTOR_G_F_FULL, CUBESTOR_HEADER_SIZE, CUBESTOR_LOCAL_OFF_HEADER_SIZE, CUBESTOR_L_F_DELTA,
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
    /// Self-contained image. It has a local header and no shared peer.
    File,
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
    virtual_size: u64,
    block_size: u32,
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
    let local_meta = fs::metadata(local).map_err(|err| Error::from_io("stat local", err))?;
    let shared_meta = fs::metadata(shared).map_err(|err| Error::from_io("stat shared", err))?;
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
        if local_info.virtual_size != view.virtual_size || local_info.block_size != view.block_size
        {
            result.issues.push(issue(
                &local.display().to_string(),
                format!(
                    "local virtual_size {} block_size {} does not match shared virtual_size {} block_size {}",
                    local_info.virtual_size,
                    local_info.block_size,
                    view.virtual_size,
                    view.block_size
                ),
                true,
                false,
            ));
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
        virtual_size: info.virtual_size,
        block_size: info.block_size,
        full: (info.global_flags & CUBESTOR_G_F_FULL) != 0,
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
    let fd = open_path(path, flags, 0).map_err(|err| Error::from_io("open image", err))?;
    if fix {
        match lock_file_try(fd.as_raw_fd()) {
            Ok(true) => {}
            Ok(false) => return Err(Error::ebusy(format!("{label} is in use"))),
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
    if image.info.local_header_begin == 0 {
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
            let _ = pread_full(fd, &mut page, self.info.local_header_begin);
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

fn repair_local_header(image: &mut ImageFix, result: &mut CheckResult) -> Result<()> {
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    let readable = pread_full(
        image.fd.as_raw_fd(),
        &mut raw,
        image.info.local_header_begin,
    )
    .is_ok();
    let written = readable && local_header_written(&raw);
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
    if written {
        if let Err(err) = crate::backend::overlay::format::apply_local_header(&mut image.info, &raw)
        {
            result.issues.push(issue(
                &image.label,
                format!("local header: {} -> rebuild", err.message),
                false,
                true,
            ));
            if let Err(detail) = synthesize_local_header(image) {
                result.issues.push(issue(&image.label, detail, true, false));
                return Ok(());
            }
        }
    } else {
        result.issues.push(issue(
            &image.label,
            "local header missing -> rebuild".to_string(),
            false,
            true,
        ));
        if let Err(detail) = synthesize_local_header(image) {
            result.issues.push(issue(&image.label, detail, true, false));
            return Ok(());
        }
    }
    repair_header_fields(image, result)?;
    Ok(())
}

fn synthesize_local_header(image: &mut ImageFix) -> std::result::Result<(), String> {
    image.info.local_flags = 0;
    if image.role == Role::File {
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
    Ok(())
}

fn repair_map(
    image: &mut ImageFix,
    result: &mut CheckResult,
    shared: Option<&SharedView>,
    fix: bool,
) -> Result<()> {
    for chunk in 0..chunk_count(&image.info) {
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
        repair_alloc_from_used(image, result, shared, chunk, &used);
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
            if image.role == Role::Local
                && shared.is_some_and(|view| alloc_test(&view.alloc[shared_alloc.clone()], blk))
            {
                continue;
            }
            // The durable prefix is contiguous from chunk zero. A later chunk
            // cannot extend it until every earlier allocation page is covered.
            if global_loaded < chunk.saturating_mul(pages) {
                continue;
            }
            let new_loaded = page + 1;
            if let Some(view) = shared {
                copy_alloc_prefix(
                    alloc,
                    &view.alloc[shared_alloc],
                    loaded,
                    new_loaded,
                    block_size,
                );
            }
            result.issues.push(issue(
                &image.label,
                format!("alloc_loaded_pages {loaded} -> {new_loaded}"),
                false,
                true,
            ));
            loaded = new_loaded;
            global_loaded = chunk * pages + new_loaded;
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
        if image.role == Role::Local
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
}
