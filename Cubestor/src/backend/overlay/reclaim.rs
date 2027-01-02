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

//! Conservative local-image reclaim shared by the daemon and `cubestorcli`.
//!
//! A local file is removed only after it has been re-opened without following
//! symlinks, exclusively locked, checked against the directory entry's inode,
//! and revalidated against the shared image. Any ambiguity is a skip, never a
//! deletion.

use std::collections::{HashMap, HashSet, VecDeque};
use std::ffi::CString;
use std::fs;
use std::io;
use std::os::fd::{AsRawFd, OwnedFd};
use std::os::unix::fs::MetadataExt;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Condvar, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use super::format::{
    overlay_pair_mismatch, valid_export_name, volume_image_len, CubestorInfo, CUBESTOR_G_F_FULL,
    CUBESTOR_L_F_FALLBACK, CUBESTOR_L_F_FOLLOW, CUBESTOR_L_F_READONLY, CUBESTOR_L_F_RECLAIMABLE,
    CUBESTOR_SYNC_SYNCED,
};
use super::shared::{
    is_mount_loss_errno, read_volume_header, DirectoryIdentity, MountFingerprint, SharedStore,
};
use crate::io_util::{fstat_fd, fsync_dir, lock_file_try, open_path, openat_fd, read_header};
use crate::observe;

pub const GIB: u64 = 1024 * 1024 * 1024;
pub const RECLAIM_LOCK_NAME: &str = ".reclaim.lock";
pub const DEFAULT_ORPHAN_GRACE_SECS: u64 = 600;
const WATERMARK_POLL_INTERVAL: Duration = Duration::from_secs(1);

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ReclaimSettings {
    pub level: u8,
    pub low_bytes: Option<u64>,
    pub high_bytes: Option<u64>,
    pub interval_secs: u64,
    /// Minimum duration a local volume must stay continuously absent from a
    /// healthy shared mount before daemon level-1 reclaim deletes it as an
    /// orphan. Zero disables the grace period.
    pub orphan_grace_secs: u64,
}

impl Default for ReclaimSettings {
    fn default() -> Self {
        Self {
            level: 2,
            low_bytes: None,
            high_bytes: None,
            interval_secs: 60,
            orphan_grace_secs: DEFAULT_ORPHAN_GRACE_SECS,
        }
    }
}

impl ReclaimSettings {
    pub fn disabled() -> Self {
        Self {
            level: 0,
            ..Self::default()
        }
    }

    /// Resolve daemon settings. Level 2 needs a reachable high watermark to
    /// resume cache fills and rearm early reclaim after a low-space episode.
    pub fn resolve(&self, filesystem_total_bytes: u64) -> Result<EffectiveReclaimSettings, String> {
        if self.level > 2 {
            return Err(format!("reclaim level {} is not supported", self.level));
        }
        if self.interval_secs == 0 {
            return Err("reclaim-interval must be greater than 0".to_string());
        }
        let (low_bytes, high_bytes) =
            resolve_watermarks(filesystem_total_bytes, self.low_bytes, self.high_bytes)?;
        if self.level == 2 && high_bytes >= filesystem_total_bytes {
            return Err(format!(
                "level-2 reclaim requires reclaim-low < reclaim-high < local filesystem capacity \
                 (bytes: low={low_bytes}, high={high_bytes}, capacity={filesystem_total_bytes})"
            ));
        }
        Ok(EffectiveReclaimSettings {
            level: self.level,
            low_bytes,
            high_bytes,
            interval: Duration::from_secs(self.interval_secs),
            orphan_grace: Duration::from_secs(self.orphan_grace_secs),
        })
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct EffectiveReclaimSettings {
    pub level: u8,
    pub low_bytes: u64,
    pub high_bytes: u64,
    pub interval: Duration,
    pub orphan_grace: Duration,
}

pub fn validate_watermark_pair(
    low_bytes: Option<u64>,
    high_bytes: Option<u64>,
) -> Result<(), String> {
    if low_bytes == Some(0) || high_bytes == Some(0) {
        return Err("reclaim watermarks must be greater than 0".to_string());
    }
    if let (Some(low), Some(high)) = (low_bytes, high_bytes) {
        if high <= low {
            return Err(format!(
                "reclaim-high must be greater than reclaim-low (bytes: high={high}, low={low})"
            ));
        }
    }
    Ok(())
}

pub fn default_low_bytes(filesystem_total_bytes: u64) -> u64 {
    bounded_low_bytes(filesystem_total_bytes, filesystem_total_bytes / 5)
}

fn bounded_low_bytes(filesystem_total_bytes: u64, target: u64) -> u64 {
    // Keep the default 2*low high watermark at or below half the filesystem so
    // small local volumes (< 4 GiB) can still reach high and resume cache fills.
    let max_low = (filesystem_total_bytes / 4).max(1);
    target.max(GIB).min(max_low)
}

/// Fill only missing thresholds. One-shot CLI reclaim can deliberately use
/// watermarks above capacity to process all eligible volumes.
pub fn resolve_watermarks(
    filesystem_total_bytes: u64,
    explicit_low: Option<u64>,
    explicit_high: Option<u64>,
) -> Result<(u64, u64), String> {
    if filesystem_total_bytes == 0 {
        return Err("could not determine the local filesystem size".to_string());
    }

    let low = match (explicit_low, explicit_high) {
        (Some(low), _) => low,
        (None, Some(high)) => {
            // Preserve the previous low watermark for high-only configurations.
            let low = bounded_low_bytes(filesystem_total_bytes, filesystem_total_bytes / 10);
            if low >= high {
                high / 2
            } else {
                low
            }
        }
        (None, None) => default_low_bytes(filesystem_total_bytes),
    };

    let high = match explicit_high {
        Some(high) => high,
        // When doubling low would require an empty disk, use the midpoint.
        None if low < filesystem_total_bytes && low >= filesystem_total_bytes - low => {
            low + (filesystem_total_bytes - low) / 2
        }
        None => low
            .checked_mul(2)
            .ok_or_else(|| "reclaim-low is too large".to_string())?,
    };
    validate_watermark_pair(Some(low), Some(high))?;
    Ok((low, high))
}

pub fn filesystem_total_bytes(path: &Path) -> io::Result<u64> {
    let stat = statvfs(path)?;
    Ok((stat.f_blocks as u64).saturating_mul(stat.f_frsize as u64))
}

pub fn filesystem_available_bytes(path: &Path) -> io::Result<u64> {
    let stat = statvfs(path)?;
    Ok((stat.f_bavail as u64).saturating_mul(stat.f_frsize as u64))
}

fn statvfs(path: &Path) -> io::Result<libc::statvfs> {
    let cpath = CString::new(path.to_string_lossy().as_bytes())
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "path contains NUL"))?;
    // SAFETY: `libc::statvfs` is a plain C struct initialized by `statvfs` below.
    let mut stat: libc::statvfs = unsafe { std::mem::zeroed() };
    // SAFETY: `cpath` is a valid NUL-terminated path string and `stat` is valid for writes.
    if unsafe { libc::statvfs(cpath.as_ptr(), &mut stat) } != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(stat)
}

#[derive(Clone, Debug)]
pub enum ReclaimError {
    Busy(String),
    SharedUnavailable(String),
    Errno { errno: i32, message: String },
    Message(String),
}

impl ReclaimError {
    pub fn errno(&self) -> i32 {
        match self {
            Self::Busy(_) => libc::EBUSY,
            Self::SharedUnavailable(_) => libc::EIO,
            Self::Errno { errno, .. } if *errno > 0 => *errno,
            Self::Errno { .. } | Self::Message(_) => libc::EIO,
        }
    }

    fn with_errno(errno: i32, message: impl Into<String>) -> Self {
        Self::Errno {
            errno: if errno > 0 { errno } else { libc::EIO },
            message: message.into(),
        }
    }

    fn from_io(prefix: impl std::fmt::Display, error: io::Error) -> Self {
        Self::with_errno(
            error.raw_os_error().unwrap_or(libc::EIO),
            format!("{prefix}: {error}"),
        )
    }
}

impl std::fmt::Display for ReclaimError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::Busy(holder) => {
                if holder.is_empty() {
                    write!(f, "reclaim is already running")
                } else {
                    write!(f, "reclaim is already running ({holder})")
                }
            }
            Self::SharedUnavailable(message)
            | Self::Errno { message, .. }
            | Self::Message(message) => write!(f, "{message}"),
        }
    }
}

impl std::error::Error for ReclaimError {}

impl From<String> for ReclaimError {
    fn from(message: String) -> Self {
        Self::with_errno(libc::EINVAL, message)
    }
}

impl From<io::Error> for ReclaimError {
    fn from(error: io::Error) -> Self {
        Self::with_errno(error.raw_os_error().unwrap_or(libc::EIO), error.to_string())
    }
}

type ReclaimResult<T> = std::result::Result<T, ReclaimError>;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ReclaimRole {
    Daemon,
    Cli,
}

impl ReclaimRole {
    fn as_str(self) -> &'static str {
        match self {
            Self::Daemon => "daemon",
            Self::Cli => "cli",
        }
    }
}

/// In-memory grace tracker for daemon level-1 orphan deletion.
///
/// A local file is eligible for orphan deletion only after it has been
/// continuously observed absent on a healthy shared mount for at least
/// `orphan_grace`. An unhealthy mount or a change of mount resets the tracker.
#[derive(Clone, Debug, Default)]
pub struct OrphanTracker {
    directory: Option<DirectoryIdentity>,
    first_seen_absent: HashMap<String, Instant>,
}

impl OrphanTracker {
    pub fn new() -> Self {
        Self::default()
    }

    pub fn clear(&mut self) {
        self.directory = None;
        self.first_seen_absent.clear();
    }

    fn observe_directory(&mut self, identity: DirectoryIdentity) {
        // A complete remount can happen between passes without any failed I/O.
        if self.directory != Some(identity) {
            self.first_seen_absent.clear();
            self.directory = Some(identity);
        }
    }

    pub fn observe_present(&mut self, name: &str) {
        self.first_seen_absent.remove(name);
    }

    pub fn observe_absent(&mut self, name: &str, now: Instant, grace: Duration) -> bool {
        let first = *self
            .first_seen_absent
            .entry(name.to_string())
            .or_insert(now);
        now.saturating_duration_since(first) >= grace
    }

    pub fn retain_absent(&mut self, absent: &HashSet<String>) {
        self.first_seen_absent
            .retain(|name, _| absent.contains(name));
    }

    #[cfg(test)]
    pub fn is_empty(&self) -> bool {
        self.first_seen_absent.is_empty()
    }
}

pub struct ReclaimRequest<'a> {
    pub local_dir: &'a Path,
    pub shared_dir: &'a Path,
    /// When set, shared presence and headers come from this store. Reclaim
    /// still deletes only local files. `None` reads `shared_dir` directly.
    pub shared_store: Option<&'a dyn SharedStore>,
    /// Optional startup mount fingerprint for `shared_dir`. When present,
    /// reclaim verifies `shared_dir` still sits on a healthy mount before
    /// acquiring `.reclaim.lock` and before treating any `ENOENT` as absent.
    pub expected_mount: Option<&'a MountFingerprint>,
    /// Grace window for level-1 orphan deletion. Zero deletes immediately.
    /// Level-2 synced/reclaimable eviction is never delayed by this setting.
    pub orphan_grace: Duration,
    /// `1` reclaims orphans, `2` additionally reclaims synced images.
    pub level: u8,
    pub dry_run: bool,
    pub low_bytes: u64,
    pub high_bytes: u64,
    pub role: ReclaimRole,
    pub stop: &'a AtomicBool,
    pub mapped: &'a (dyn Fn(&str) -> bool + Sync),
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ReclaimReport {
    pub scanned: usize,
    pub candidates: usize,
    pub deleted: usize,
    pub skipped: usize,
    pub freed_bytes: u64,
    pub available_before: Option<u64>,
    pub available_after: Option<u64>,
}

fn event_candidate(sink: &mut dyn FnMut(String), level: u8, candidate: &Candidate, reason: &str) {
    sink(format!(
        "reclaim action=candidate level={level} name={} path={} reason={reason} priority={} dynamic_priority={} follow_children={} parent_of_follow={} sync_state={} virtual_size={}",
        candidate.name,
        candidate.path.display(),
        candidate.info.priority,
        candidate.dynamic_priority,
        candidate.follow_children,
        candidate.parent_of_follow,
        candidate.info.sync_state,
        candidate.info.virtual_size
    ));
}

fn event_skip(sink: &mut dyn FnMut(String), level: u8, name: &str, path: &Path, reason: &str) {
    sink(format!(
        "reclaim action=skip level={level} name={name} path={} reason={reason}",
        path.display()
    ));
}

fn open_reclaim_lock(path: &Path) -> io::Result<OwnedFd> {
    open_path(
        path,
        libc::O_RDWR | libc::O_CREAT | libc::O_CLOEXEC | libc::O_NOFOLLOW,
        0o600,
    )
}

pub(super) fn prepare_reclaim_lock(local_dir: &Path) {
    // Create the inode before local-dir fills up. Do not take the lock or
    // disturb an active holder's diagnostic record.
    let path = local_dir.join(RECLAIM_LOCK_NAME);
    if let Err(error) = open_reclaim_lock(&path) {
        observe::warn(format_args!("cannot prepare {}: {error}", path.display()));
    }
}

struct ReclaimLock {
    fd: OwnedFd,
}

impl Drop for ReclaimLock {
    fn drop(&mut self) {
        // SAFETY: `self.fd` is a valid open lockfile descriptor owned by `self`.
        let _ = unsafe { libc::ftruncate(self.fd.as_raw_fd(), 0) };
    }
}

impl ReclaimLock {
    fn acquire(local_dir: &Path, role: ReclaimRole, level: u8) -> ReclaimResult<Self> {
        let path = local_dir.join(RECLAIM_LOCK_NAME);
        let fd = open_reclaim_lock(&path)
            .map_err(|error| ReclaimError::from_io(format!("open {}", path.display()), error))?;
        match lock_file_try(fd.as_raw_fd()) {
            Ok(true) => {}
            Ok(false) => {
                let holder = fs::read_to_string(&path)
                    .unwrap_or_default()
                    .trim()
                    .to_string();
                return Err(ReclaimError::Busy(holder));
            }
            Err(error) => {
                return Err(ReclaimError::from_io(
                    format!("lock {}", path.display()),
                    error,
                ));
            }
        }
        let started = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|duration| duration.as_secs())
            .unwrap_or(0);
        let text = format!(
            "pid={} role={} level={} started={}\n",
            std::process::id(),
            role.as_str(),
            level,
            started
        );
        // The diagnostic record never participates in lock decisions; flock
        // state owned by the kernel is the only authority.
        // SAFETY: `fd` is a valid open lockfile descriptor acquired above.
        let _ = unsafe { libc::ftruncate(fd.as_raw_fd(), 0) };
        let _ = crate::io_util::pwrite_full(fd.as_raw_fd(), text.as_bytes(), 0);
        let _ = crate::io_util::fdatasync_fd(fd.as_raw_fd());
        Ok(Self { fd })
    }
}

#[derive(Clone, Debug)]
#[allow(dead_code)] // The detail is retained for future per-file diagnostics.
enum SharedState {
    Absent,
    Present {
        info: Box<CubestorInfo>,
        file_len: u64,
    },
    Unavailable(String),
    MountUnhealthy(String),
}

#[derive(Clone, Debug)]
struct Candidate {
    name: String,
    path: PathBuf,
    info: CubestorInfo,
    created_key: u64,
    dynamic_priority: u64,
    follow_children: u64,
    parent_of_follow: bool,
    reason: &'static str,
    target_level: u8,
}

#[derive(Clone, Debug)]
struct LocalRecord {
    name: String,
    path: PathBuf,
    info: CubestorInfo,
    created_key: u64,
}

fn valid_candidate_name(name: &str) -> bool {
    !name.starts_with('.') && valid_export_name(name)
}

fn expected_file_len(info: &CubestorInfo) -> Option<u64> {
    Some(volume_image_len(
        info.chunk_meta_offset,
        info.chunk_meta_bytes,
        info.chunk_blocks,
        info.block_size,
        info.chunk_count,
    ))
}

fn compatible(local: &CubestorInfo, shared: &CubestorInfo, shared_len: u64) -> bool {
    if overlay_pair_mismatch(local, shared).is_some() {
        return false;
    }
    match expected_file_len(shared) {
        Some(end) => shared_len >= end,
        None => false,
    }
}

fn local_ineligible_reason(info: &CubestorInfo) -> Option<&'static str> {
    if !info.local_header_present {
        return Some("local-header-missing");
    }
    if info.local_flags & CUBESTOR_L_F_FALLBACK != 0 {
        return Some("legacy-fallback");
    }
    if info.journal_size != 0 {
        return Some("journal-present");
    }
    None
}

fn scan_local_records(local_dir: &Path, report: &mut ReclaimReport) -> Vec<LocalRecord> {
    let mut records = Vec::new();
    let entries = match fs::read_dir(local_dir) {
        Ok(entries) => entries,
        Err(_) => return records,
    };
    for entry in entries.flatten() {
        let name = match entry.file_name().into_string() {
            Ok(name) => name,
            Err(_) => continue,
        };
        if !valid_candidate_name(&name) {
            continue;
        }
        let metadata = match entry.metadata() {
            Ok(metadata) => metadata,
            Err(_) => continue,
        };
        if !metadata.file_type().is_file() {
            continue;
        }
        report.scanned += 1;
        let path = local_dir.join(&name);
        let fd = match open_path(
            &path,
            libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK,
            0,
        ) {
            Ok(fd) => fd,
            Err(_) => continue,
        };
        let info = match read_header(fd.as_raw_fd()) {
            Ok(info) => info,
            Err(_) => continue,
        };
        if info.name_str() != name {
            continue;
        }
        let created_key = if info.local_clone_time != 0 {
            info.local_clone_time
        } else {
            metadata.ctime().max(0) as u64
        };
        records.push(LocalRecord {
            name,
            path,
            info,
            created_key,
        });
    }
    records
}

#[derive(Clone, Copy, Debug, Default)]
struct FollowRank {
    /// Valid follow descendants, including indirect descendants.
    descendants: u64,
    /// Valid direct follow children.
    direct_children: u64,
    /// The volume participates in a follow cycle, so this pass must not delete it.
    cycle: bool,
}

fn follow_parent_index(
    record: &LocalRecord,
    by_name: &HashMap<&str, usize>,
    records: &[LocalRecord],
) -> Option<usize> {
    if record.info.local_flags & CUBESTOR_L_F_FOLLOW == 0 {
        return None;
    }
    let base = record.info.base_name_str();
    // The same checks `open_base` uses before it will actually read a parent.
    // A same-name or uuid mismatch is not a live follow relationship.
    if !valid_candidate_name(base) || base == record.name {
        return None;
    }
    let parent = *by_name.get(base)?;
    if records[parent].info.uuid != record.info.base_uuid {
        return None;
    }
    Some(parent)
}

fn follow_ranks(records: &[LocalRecord]) -> HashMap<String, FollowRank> {
    let count = records.len();
    let mut by_name = HashMap::with_capacity(count);
    for (index, record) in records.iter().enumerate() {
        by_name.insert(record.name.as_str(), index);
    }
    // Each child has at most one parent, so this is a set of trees plus cycles.
    let mut children = vec![Vec::<usize>::new(); count];
    let mut direct = vec![0u64; count];
    for (index, record) in records.iter().enumerate() {
        let Some(parent) = follow_parent_index(record, &by_name, records) else {
            continue;
        };
        children[parent].push(index);
        direct[parent] = direct[parent].saturating_add(1);
    }

    #[derive(Clone, Copy, PartialEq, Eq)]
    enum Color {
        White,
        Gray,
        Black,
    }
    let mut color = vec![Color::White; count];
    let mut on_cycle = vec![false; count];
    let mut descendants = vec![0u64; count];
    let mut stack = Vec::new();

    fn walk(
        node: usize,
        children: &[Vec<usize>],
        color: &mut [Color],
        on_cycle: &mut [bool],
        descendants: &mut [u64],
        stack: &mut Vec<usize>,
    ) {
        color[node] = Color::Gray;
        stack.push(node);
        let mut total = 0u64;
        for &child in &children[node] {
            if color[child] == Color::Gray {
                if let Some(start) = stack.iter().position(|&item| item == child) {
                    for &cycle_node in &stack[start..] {
                        on_cycle[cycle_node] = true;
                    }
                }
                continue;
            }
            if color[child] == Color::White {
                walk(child, children, color, on_cycle, descendants, stack);
            }
            total = total.saturating_add(1).saturating_add(descendants[child]);
        }
        descendants[node] = total;
        color[node] = Color::Black;
        stack.pop();
    }

    for index in 0..count {
        if color[index] == Color::White {
            walk(
                index,
                &children,
                &mut color,
                &mut on_cycle,
                &mut descendants,
                &mut stack,
            );
        }
    }

    records
        .iter()
        .enumerate()
        .map(|(index, record)| {
            (
                record.name.clone(),
                FollowRank {
                    descendants: descendants[index],
                    direct_children: direct[index],
                    cycle: on_cycle[index],
                },
            )
        })
        .collect()
}

fn report_follow_cycles(
    sink: &mut dyn FnMut(String),
    level: u8,
    records: &[LocalRecord],
    ranks: &HashMap<String, FollowRank>,
    report: &mut ReclaimReport,
) {
    let mut cyclic: Vec<&LocalRecord> = records
        .iter()
        .filter(|record| ranks.get(&record.name).is_some_and(|rank| rank.cycle))
        .collect();
    cyclic.sort_by(|left, right| left.name.cmp(&right.name));
    for record in cyclic {
        report.skipped += 1;
        event_skip(sink, level, &record.name, &record.path, "follow-cycle");
    }
}

struct ReclaimDirectory<'a> {
    dirfd: OwnedFd,
    shared_dir: &'a Path,
    expected_mount: Option<&'a MountFingerprint>,
    identity: DirectoryIdentity,
}

impl<'a> ReclaimDirectory<'a> {
    fn open_and_verify(request: &ReclaimRequest<'a>, local_dir: &Path) -> ReclaimResult<Self> {
        let shared_dir = request.shared_dir;
        let expected_mount = request.expected_mount;
        let resolved = fs::canonicalize(shared_dir)
            .map_err(|error| classify_shared_open_error(request, "stat", error))?;
        if local_dir == resolved {
            return Err("local-dir and shared-dir must be different directories"
                .to_string()
                .into());
        }
        let dirfd = open_path(
            &resolved,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .map_err(|error| classify_shared_open_error(request, "open", error))?;
        let identity = Self::checked_identity(&dirfd, shared_dir, expected_mount)
            .map_err(ReclaimError::SharedUnavailable)?;
        Ok(Self {
            dirfd,
            shared_dir,
            expected_mount,
            identity,
        })
    }

    fn checked_identity(
        fd: &OwnedFd,
        path: &Path,
        expected: Option<&MountFingerprint>,
    ) -> std::result::Result<DirectoryIdentity, String> {
        let result = match expected {
            Some(fp) => fp.checked_dir_identity(fd.as_raw_fd()),
            None => DirectoryIdentity::from_dirfd(fd.as_raw_fd()).map(Some),
        };
        match result {
            Ok(Some(identity)) => Ok(identity),
            Ok(None) => Err(format!(
                "shared mount {} is unhealthy (unmounted or unexpected filesystem)",
                path.display()
            )),
            Err(error) => Err(format!("check shared mount {}: {error}", path.display())),
        }
    }

    fn verify_fd(&self, fd: &OwnedFd) -> std::result::Result<(), String> {
        // A detached dirfd and a fresh mount may both be healthy. Never use
        // the old directory's contents to authorize deletion on the new one.
        if Self::checked_identity(fd, self.shared_dir, self.expected_mount)? != self.identity {
            return Err(format!(
                "shared directory {} changed during reclaim",
                self.shared_dir.display()
            ));
        }
        Ok(())
    }

    fn verify_path_health(&self) -> std::result::Result<(), String> {
        let probe = open_path(
            self.shared_dir,
            libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
            0,
        )
        .map_err(|error| format!("probe shared mount {}: {error}", self.shared_dir.display()))?;
        self.verify_fd(&probe)
    }

    fn inspect(&self, name: &str) -> SharedState {
        // `open_and_verify` already validated `self.dirfd` for this pass, and
        // deletion re-checks `verify_path_health` before unlinking. Avoid
        // re-parsing `/proc/self/mountinfo` on every healthy file; re-verify
        // immediately on `ENOENT` or I/O errors.
        let fd = match openat_fd(
            self.dirfd.as_raw_fd(),
            name,
            libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK,
            0,
        ) {
            Ok(fd) => fd,
            Err(error) if error.kind() == io::ErrorKind::NotFound => {
                // Re-verify both the pinned dirfd and the current mount path
                // immediately after ENOENT so an unmount mid-pass never turns
                // into a false orphan deletion.
                if let Err(reason) = self.verify_fd(&self.dirfd) {
                    return SharedState::MountUnhealthy(reason);
                }
                if let Err(reason) = self.verify_path_health() {
                    return SharedState::MountUnhealthy(reason);
                }
                return SharedState::Absent;
            }
            Err(error) if is_mount_loss_errno(error.raw_os_error()) => {
                return SharedState::MountUnhealthy(format!(
                    "open {}: {error}",
                    self.shared_dir.join(name).display()
                ));
            }
            Err(error) => {
                if let Err(reason) = self.verify_fd(&self.dirfd) {
                    return SharedState::MountUnhealthy(reason);
                }
                return SharedState::Unavailable(format!(
                    "open {}: {error}",
                    self.shared_dir.join(name).display()
                ));
            }
        };
        let stat = match fstat_fd(fd.as_raw_fd()) {
            Ok(stat) => stat,
            Err(error) if is_mount_loss_errno(error.raw_os_error()) => {
                return SharedState::MountUnhealthy(format!("stat shared: {error}"));
            }
            Err(error) => return SharedState::Unavailable(format!("stat shared: {error}")),
        };
        if stat.st_mode & libc::S_IFMT != libc::S_IFREG || stat.st_nlink == 0 {
            return SharedState::Unavailable("shared is not a linked regular file".to_string());
        }
        match read_header(fd.as_raw_fd()) {
            Ok(info) => SharedState::Present {
                info: Box::new(info),
                file_len: stat.st_size as u64,
            },
            Err(error) if is_mount_loss_errno(Some(error.errno)) => {
                SharedState::MountUnhealthy(format!("read shared header: {error}"))
            }
            Err(error) => SharedState::Unavailable(format!("read shared header: {error}")),
        }
    }
}

fn classify_shared_open_error(
    request: &ReclaimRequest<'_>,
    operation: &str,
    error: io::Error,
) -> ReclaimError {
    let context = format!("{operation} {}", request.shared_dir.display());
    // Only the daemon needs a distinct pause signal. CLI callers rely on
    // the original errno for both the exit status and JSON error code.
    if request.role == ReclaimRole::Daemon
        && matches!(
            error.raw_os_error(),
            Some(libc::ENOTCONN)
                | Some(libc::ECONNABORTED)
                | Some(libc::ENODEV)
                | Some(libc::ENOENT)
                | Some(libc::EIO)
                | Some(libc::ESTALE)
                | Some(libc::ETIMEDOUT)
        )
    {
        return ReclaimError::SharedUnavailable(format!("{context}: {error}"));
    }
    ReclaimError::from_io(context, error)
}

enum SharedView<'a> {
    Directory(ReclaimDirectory<'a>),
    Store(&'a dyn SharedStore),
}

impl SharedView<'_> {
    fn inspect(&self, name: &str) -> SharedState {
        match self {
            Self::Directory(dir) => dir.inspect(name),
            Self::Store(store) => inspect_store(*store, name),
        }
    }
}

fn is_store_unhealthy_errno(errno: i32) -> bool {
    matches!(
        errno,
        libc::EBADF
            | libc::ENOTCONN
            | libc::ECONNABORTED
            | libc::ENODEV
            | libc::ESTALE
            | libc::ETIMEDOUT
            | libc::ECONNREFUSED
            | libc::ECONNRESET
            | libc::EHOSTUNREACH
            | libc::ENETUNREACH
            | libc::EPIPE
            | libc::ECANCELED
            | libc::EXDEV
    )
}

fn is_store_unhealthy_io(error: &io::Error) -> bool {
    error.raw_os_error().is_some_and(is_store_unhealthy_errno)
        || matches!(
            error.kind(),
            io::ErrorKind::ConnectionAborted
                | io::ErrorKind::ConnectionRefused
                | io::ErrorKind::ConnectionReset
                | io::ErrorKind::BrokenPipe
                | io::ErrorKind::NotConnected
                | io::ErrorKind::TimedOut
        )
}

fn inspect_store(store: &dyn SharedStore, name: &str) -> SharedState {
    let volume = match store.open_volume(name, false) {
        Ok(volume) => volume,
        Err(error) if error.errno == libc::ENOENT => return SharedState::Absent,
        Err(error) if is_store_unhealthy_errno(error.errno) => {
            return SharedState::MountUnhealthy(format!("open shared {name}: {}", error.message));
        }
        Err(error) => {
            return SharedState::Unavailable(format!("open shared {name}: {}", error.message))
        }
    };
    let file_len = match volume.get_size() {
        Ok(len) => len,
        Err(error) if is_store_unhealthy_io(&error) => {
            return SharedState::MountUnhealthy(format!("stat shared {name}: {error}"));
        }
        Err(error) => return SharedState::Unavailable(format!("stat shared {name}: {error}")),
    };
    match read_volume_header(volume.as_ref()) {
        Ok(info) => SharedState::Present {
            info: Box::new(info),
            file_len,
        },
        Err(error)
            if error.code != Some(crate::ErrorCode::VolumeCorrupt)
                && is_store_unhealthy_errno(error.errno) =>
        {
            SharedState::MountUnhealthy(format!("read shared header {name}: {error}"))
        }
        Err(error) => SharedState::Unavailable(format!("read shared header {name}: {error}")),
    }
}

#[inline]
fn local_reclaimable(info: &CubestorInfo) -> bool {
    info.sync_state == CUBESTOR_SYNC_SYNCED
        || ((info.local_flags & CUBESTOR_L_F_RECLAIMABLE) != 0
            && (info.local_flags & CUBESTOR_L_F_READONLY) != 0)
}

#[allow(clippy::too_many_arguments)]
fn build_candidates(
    records: &[LocalRecord],
    ranks: &HashMap<String, FollowRank>,
    shared: &SharedView<'_>,
    max_level: u8,
    dry_run: bool,
    orphan_grace: Duration,
    now: Instant,
    mut tracker: Option<&mut OrphanTracker>,
    sink: &mut dyn FnMut(String),
    report: &mut ReclaimReport,
) -> ReclaimResult<(Vec<Candidate>, HashSet<String>)> {
    let mut candidates = Vec::new();
    let mut absent_seen = HashSet::new();
    for record in records {
        let rank = ranks.get(&record.name).copied().unwrap_or_default();
        // A cycle makes the follow relationship ambiguous. Skip the file
        // instead of guessing which end is safe to remove.
        if rank.cycle {
            continue;
        }
        if let Some(_reason) = local_ineligible_reason(&record.info) {
            continue;
        }
        let state = shared.inspect(&record.name);
        let (reason, target_level) = match state {
            SharedState::MountUnhealthy(reason) => {
                if let Some(t) = tracker.as_deref_mut() {
                    t.clear();
                }
                return Err(ReclaimError::SharedUnavailable(reason));
            }
            SharedState::Absent => {
                absent_seen.insert(record.name.clone());
                if !dry_run && !orphan_grace.is_zero() {
                    if let Some(t) = tracker.as_deref_mut() {
                        if !t.observe_absent(&record.name, now, orphan_grace) {
                            report.skipped += 1;
                            event_skip(sink, max_level, &record.name, &record.path, "orphan-grace");
                            continue;
                        }
                    }
                }
                ("orphan", 1)
            }
            SharedState::Present { info, file_len } => {
                if let Some(t) = tracker.as_deref_mut() {
                    t.observe_present(&record.name);
                }
                if max_level < 2
                    || info.global_flags & CUBESTOR_G_F_FULL == 0
                    || !local_reclaimable(&record.info)
                    || !compatible(&record.info, &info, file_len)
                {
                    continue;
                }
                let reason = if record.info.sync_state == CUBESTOR_SYNC_SYNCED {
                    "synced"
                } else {
                    "reclaimable"
                };
                (reason, 2)
            }
            SharedState::Unavailable(_) => continue,
        };
        if target_level > max_level {
            continue;
        }
        candidates.push(Candidate {
            name: record.name.clone(),
            path: record.path.clone(),
            info: record.info.clone(),
            created_key: record.created_key,
            // Descendant count is only compared after static priority, so a
            // busy parent cannot jump over a higher static-priority tier.
            dynamic_priority: rank.descendants,
            follow_children: rank.direct_children,
            parent_of_follow: rank.direct_children != 0,
            reason,
            target_level,
        });
    }
    sort_candidates(&mut candidates);
    Ok((candidates, absent_seen))
}

fn sort_candidates(candidates: &mut [Candidate]) {
    candidates.sort_by(|a, b| {
        a.target_level
            .cmp(&b.target_level)
            .then_with(|| a.info.priority.cmp(&b.info.priority))
            .then_with(|| a.dynamic_priority.cmp(&b.dynamic_priority))
            .then_with(|| a.created_key.cmp(&b.created_key))
            .then_with(|| a.name.cmp(&b.name))
    });
}

struct Validated {
    // Held only to keep the flock until unlink completes.
    #[allow(dead_code)]
    fd: OwnedFd,
    info: CubestorInfo,
    #[allow(dead_code)]
    file_len: u64,
    allocated_bytes: u64,
    dev: u64,
    ino: u64,
    nlink: u64,
}

fn fstatat_no_follow(dirfd: &OwnedFd, name: &str) -> io::Result<libc::stat> {
    let cname = CString::new(name)
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "name contains NUL"))?;
    // SAFETY: `libc::stat` is a plain C struct initialized by `fstatat` below.
    let mut stat: libc::stat = unsafe { std::mem::zeroed() };
    // SAFETY: `dirfd` is a valid open directory fd and `cname` is NUL-terminated.
    let rc = unsafe {
        libc::fstatat(
            dirfd.as_raw_fd(),
            cname.as_ptr(),
            &mut stat,
            libc::AT_SYMLINK_NOFOLLOW,
        )
    };
    if rc != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(stat)
}

fn unlinkat(dirfd: &OwnedFd, name: &str) -> io::Result<()> {
    let cname = CString::new(name)
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidInput, "name contains NUL"))?;
    // SAFETY: `dirfd` is a valid open directory fd and `cname` is NUL-terminated.
    if unsafe { libc::unlinkat(dirfd.as_raw_fd(), cname.as_ptr(), 0) } != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(())
}

enum ValidateError {
    Skip(&'static str),
    MountUnhealthy(String),
}

#[allow(clippy::too_many_arguments)]
fn validate_candidate(
    candidate: &Candidate,
    local_dirfd: &OwnedFd,
    shared: &SharedView<'_>,
    mapped: &(dyn Fn(&str) -> bool + Sync),
) -> std::result::Result<Validated, ValidateError> {
    if (mapped)(&candidate.name) {
        return Err(ValidateError::Skip("mapped"));
    }
    let fd = openat_fd(
        local_dirfd.as_raw_fd(),
        &candidate.name,
        libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK,
        0,
    )
    .map_err(|_| ValidateError::Skip("changed"))?;
    match lock_file_try(fd.as_raw_fd()) {
        Ok(true) => {}
        Ok(false) => return Err(ValidateError::Skip("in-use")),
        Err(_) => return Err(ValidateError::Skip("lock-failed")),
    }
    let opened = fstat_fd(fd.as_raw_fd()).map_err(|_| ValidateError::Skip("changed"))?;
    let directory = fstatat_no_follow(local_dirfd, &candidate.name)
        .map_err(|_| ValidateError::Skip("changed"))?;
    if opened.st_mode & libc::S_IFMT != libc::S_IFREG
        || directory.st_mode & libc::S_IFMT != libc::S_IFREG
        || opened.st_dev != directory.st_dev
        || opened.st_ino != directory.st_ino
        || opened.st_nlink == 0
        || directory.st_nlink == 0
    {
        return Err(ValidateError::Skip("changed"));
    }
    let info =
        read_header(fd.as_raw_fd()).map_err(|_| ValidateError::Skip("invalid-local-header"))?;
    if info.name_str() != candidate.name || !info.local_header_present {
        return Err(ValidateError::Skip("invalid-local-header"));
    }
    if let Some(reason) = local_ineligible_reason(&info) {
        return Err(ValidateError::Skip(reason));
    }
    match shared.inspect(&candidate.name) {
        SharedState::MountUnhealthy(reason) => return Err(ValidateError::MountUnhealthy(reason)),
        SharedState::Absent => {
            if candidate.reason != "orphan" {
                return Err(ValidateError::Skip("changed"));
            }
        }
        SharedState::Present {
            info: shared_info,
            file_len,
        } => {
            if candidate.target_level != 2
                || shared_info.global_flags & CUBESTOR_G_F_FULL == 0
                || !local_reclaimable(&info)
                || !compatible(&info, &shared_info, file_len)
            {
                return Err(ValidateError::Skip("changed"));
            }
            if let SharedView::Directory(dir) = shared {
                dir.verify_path_health()
                    .map_err(ValidateError::MountUnhealthy)?;
            }
        }
        SharedState::Unavailable(_) => return Err(ValidateError::Skip("shared-unavailable")),
    }
    Ok(Validated {
        fd,
        info,
        file_len: opened.st_size as u64,
        allocated_bytes: (opened.st_blocks as u64).saturating_mul(512),
        dev: opened.st_dev as u64,
        ino: opened.st_ino as u64,
        nlink: opened.st_nlink as u64,
    })
}

pub fn run_reclaim(
    request: &ReclaimRequest<'_>,
    sink: &mut dyn FnMut(String),
) -> ReclaimResult<ReclaimReport> {
    run_reclaim_with_tracker(request, None, sink)
}

pub fn run_reclaim_with_tracker(
    request: &ReclaimRequest<'_>,
    mut orphan_tracker: Option<&mut OrphanTracker>,
    sink: &mut dyn FnMut(String),
) -> ReclaimResult<ReclaimReport> {
    if request.level > 2 {
        return Err(format!("reclaim level {} is not supported", request.level).into());
    }
    if !request.dry_run && request.level == 0 {
        return Err("reclaim level 0 is dry-run only".to_string().into());
    }
    if request.low_bytes == 0 || request.high_bytes <= request.low_bytes {
        return Err("reclaim-high must be greater than reclaim-low"
            .to_string()
            .into());
    }
    let local_dir = fs::canonicalize(request.local_dir).map_err(|error| {
        ReclaimError::from_io(format!("stat {}", request.local_dir.display()), error)
    })?;
    if !local_dir.is_dir() {
        return Err(ReclaimError::with_errno(
            libc::ENOTDIR,
            "local-dir must be a directory",
        ));
    }
    // Check shared mount health BEFORE taking `.reclaim.lock` so an unhealthy
    // shared mount pauses reclaim immediately without blocking `cubestorcli sync`.
    let shared = if let Some(store) = request.shared_store {
        SharedView::Store(store)
    } else {
        let view = ReclaimDirectory::open_and_verify(request, &local_dir)?;
        if let Some(tracker) = orphan_tracker.as_deref_mut() {
            tracker.observe_directory(view.identity);
        }
        SharedView::Directory(view)
    };

    let _lock = ReclaimLock::acquire(&local_dir, request.role, request.level)?;
    let local_dirfd = open_path(
        &local_dir,
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
        0,
    )
    .map_err(|error| ReclaimError::from_io(format!("open {}", local_dir.display()), error))?;
    let mut report = ReclaimReport {
        available_before: filesystem_available_bytes(&local_dir).ok(),
        ..ReclaimReport::default()
    };
    let scan_level = if request.dry_run { 2 } else { request.level };
    let records = scan_local_records(&local_dir, &mut report);
    let ranks = follow_ranks(&records);
    report_follow_cycles(
        sink,
        if request.dry_run { 0 } else { request.level },
        &records,
        &ranks,
        &mut report,
    );
    let now = Instant::now();
    let (candidates, mut absent_seen) = build_candidates(
        &records,
        &ranks,
        &shared,
        scan_level,
        request.dry_run,
        request.orphan_grace,
        now,
        orphan_tracker.as_deref_mut(),
        sink,
        &mut report,
    )?;
    report.candidates = candidates.len();

    if request.dry_run {
        for candidate in &candidates {
            if request.stop.load(Ordering::Relaxed) {
                break;
            }
            match validate_candidate(candidate, &local_dirfd, &shared, request.mapped) {
                Ok(_) => event_candidate(sink, 0, candidate, candidate.reason),
                Err(ValidateError::Skip(reason)) => {
                    report.skipped += 1;
                    event_skip(sink, 0, &candidate.name, &candidate.path, reason);
                }
                Err(ValidateError::MountUnhealthy(reason)) => {
                    if let Some(t) = orphan_tracker.as_deref_mut() {
                        t.clear();
                    }
                    return Err(ReclaimError::SharedUnavailable(reason));
                }
            }
        }
        report.available_after = filesystem_available_bytes(&local_dir).ok();
        sink(format!(
            "reclaim summary scanned={} candidates={} deleted={} skipped={} freed_bytes={} dry_run=true",
            report.scanned, report.candidates, report.deleted, report.skipped, report.freed_bytes
        ));
        return Ok(report);
    }

    let mut queue: VecDeque<Candidate> = candidates.into();
    let mut deleted_any = false;
    let mut synced_reclaim_started = false;
    // One scan fixes this pass: order and dynamic priority stay as scanned.
    // A file that disappears before its turn is skipped by validation.
    while let Some(candidate) = queue.pop_front() {
        if request.stop.load(Ordering::Relaxed) {
            break;
        }

        if candidate.target_level == 2 {
            let available = filesystem_available_bytes(&local_dir)
                .ok()
                .map(|now| report.available_after.map_or(now, |est| now.max(est)));
            report.available_after = available;
            match available {
                Some(bytes) if synced_reclaim_started && bytes >= request.high_bytes => {
                    report.skipped += 1;
                    event_skip(
                        sink,
                        request.level,
                        &candidate.name,
                        &candidate.path,
                        "high-watermark-reached",
                    );
                    continue;
                }
                Some(bytes) if bytes < request.low_bytes || synced_reclaim_started => {
                    synced_reclaim_started = true;
                }
                Some(_) => {
                    report.skipped += 1;
                    event_skip(
                        sink,
                        request.level,
                        &candidate.name,
                        &candidate.path,
                        "above-low-watermark",
                    );
                    continue;
                }
                None => {
                    report.skipped += 1;
                    event_skip(
                        sink,
                        request.level,
                        &candidate.name,
                        &candidate.path,
                        "space-unavailable",
                    );
                    continue;
                }
            }
        }

        let validated = match validate_candidate(&candidate, &local_dirfd, &shared, request.mapped)
        {
            Ok(validated) => validated,
            Err(ValidateError::Skip(reason)) => {
                report.skipped += 1;
                event_skip(
                    sink,
                    request.level,
                    &candidate.name,
                    &candidate.path,
                    reason,
                );
                continue;
            }
            Err(ValidateError::MountUnhealthy(reason)) => {
                if let Some(t) = orphan_tracker.as_deref_mut() {
                    t.clear();
                }
                if deleted_any {
                    let _ = fsync_dir(&local_dir);
                }
                return Err(ReclaimError::SharedUnavailable(reason));
            }
        };

        // One last identity check immediately before unlink. Cooperative
        // creators hold the file lock from creation, so a legitimate
        // replacement cannot be the unlocked directory entry validated here.
        let still_same = fstatat_no_follow(&local_dirfd, &candidate.name)
            .map(|stat| {
                stat.st_dev == validated.dev && stat.st_ino == validated.ino && stat.st_nlink > 0
            })
            .unwrap_or(false);
        if !still_same {
            report.skipped += 1;
            event_skip(
                sink,
                request.level,
                &candidate.name,
                &candidate.path,
                "changed",
            );
            continue;
        }

        match unlinkat(&local_dirfd, &candidate.name) {
            Ok(()) => {
                absent_seen.remove(&candidate.name);
                if let Some(t) = orphan_tracker.as_deref_mut() {
                    t.observe_present(&candidate.name);
                }
                let prev_available = report.available_after.or(report.available_before);
                deleted_any = true;
                report.deleted += 1;
                let freed = validated.allocated_bytes;
                let nlink = validated.nlink;
                let priority = validated.info.priority;
                let sync_state = validated.info.sync_state;
                let virtual_size = validated.info.virtual_size;
                report.freed_bytes = report.freed_bytes.saturating_add(freed);
                // Close the last fd before sampling: an unlinked file's
                // blocks are not actually free while this fd remains open.
                // On XFS (`xfs_inodegc`), extent freeing is deferred to a
                // background workqueue, so credit `freed` against `prev_available`
                // when `nlink == 1` if `statvfs` has not caught up yet.
                drop(validated);
                let raw_after = filesystem_available_bytes(&local_dir).ok();
                let available_after = match (raw_after, prev_available) {
                    (Some(now), Some(prev)) if nlink == 1 => {
                        Some(now.max(prev.saturating_add(freed)))
                    }
                    (other, _) => other,
                };
                report.available_after = available_after;
                sink(format!(
                    "reclaim action=delete level={} name={} path={} reason={} priority={} dynamic_priority={} follow_children={} parent_of_follow={} sync_state={} virtual_size={} freed_bytes={freed} available_before={} available_after={}",
                    request.level,
                    candidate.name,
                    candidate.path.display(),
                    candidate.reason,
                    priority,
                    candidate.dynamic_priority,
                    candidate.follow_children,
                    candidate.parent_of_follow,
                    sync_state,
                    virtual_size,
                    report.available_before.map(|value| value.to_string()).unwrap_or_else(|| "unknown".to_string()),
                    available_after.map(|value| value.to_string()).unwrap_or_else(|| "unknown".to_string()),
                ));
                if candidate.target_level == 2 {
                    if let Some(bytes) = available_after {
                        if bytes >= request.high_bytes {
                            // Stop immediately at the high watermark. Report
                            // but do not process the remaining candidates.
                            for remaining in queue.drain(..) {
                                report.skipped += 1;
                                event_skip(
                                    sink,
                                    request.level,
                                    &remaining.name,
                                    &remaining.path,
                                    "high-watermark-reached",
                                );
                            }
                            break;
                        }
                    }
                }
            }
            Err(error) => {
                report.skipped += 1;
                event_skip(
                    sink,
                    request.level,
                    &candidate.name,
                    &candidate.path,
                    &format!("unlink-failed-{error}"),
                );
            }
        }
    }

    if let Some(t) = orphan_tracker {
        t.retain_absent(&absent_seen);
    }
    if deleted_any {
        let _ = fsync_dir(&local_dir);
    }
    report.available_after = filesystem_available_bytes(&local_dir).ok();
    sink(format!(
        "reclaim summary scanned={} candidates={} deleted={} skipped={} freed_bytes={} dry_run=false",
        report.scanned, report.candidates, report.deleted, report.skipped, report.freed_bytes
    ));
    Ok(report)
}

/// Where a reclaim pass reads shared volume metadata. It never deletes shared data.
pub enum ReclaimTarget {
    Directory {
        path: PathBuf,
        expected_mount: Option<MountFingerprint>,
    },
    Store(Arc<dyn SharedStore>),
}

pub struct ReclaimThread {
    stop: Arc<AtomicBool>,
    wake: Arc<(Mutex<()>, Condvar)>,
    handle: Option<JoinHandle<()>>,
    pub(super) cache_fill_paused: Option<Arc<AtomicBool>>,
}

impl ReclaimThread {
    pub fn start(
        settings: EffectiveReclaimSettings,
        local_dir: PathBuf,
        shared: ReclaimTarget,
    ) -> Self {
        let stop = Arc::new(AtomicBool::new(false));
        let wake = Arc::new((Mutex::new(()), Condvar::new()));
        let thread_stop = Arc::clone(&stop);
        let thread_wake = Arc::clone(&wake);
        // Gate fills before the first read, without starting a reclaim pass
        // until the first poll. Only level 2 has a poller to resume fills.
        let mut watermark = WatermarkPoll::default();
        let cache_fill_paused = (settings.level == 2).then(|| {
            watermark.observe_space(&settings, filesystem_available_bytes(&local_dir).ok());
            Arc::clone(&watermark.cache_fill_paused)
        });
        let handle = thread::Builder::new()
            .name("cubestor-reclaim".to_string())
            .spawn(move || {
                run_reclaim_thread(
                    settings,
                    local_dir,
                    shared,
                    thread_stop,
                    thread_wake,
                    watermark,
                );
            })
            .ok();
        Self {
            stop,
            wake,
            cache_fill_paused: cache_fill_paused.filter(|_| handle.is_some()),
            handle,
        }
    }

    pub fn stop(&mut self) {
        self.stop.store(true, Ordering::Relaxed);
        let (_guard, condvar) = &*self.wake;
        condvar.notify_all();
        if let Some(handle) = self.handle.take() {
            let _ = handle.join();
        }
    }
}

impl Drop for ReclaimThread {
    fn drop(&mut self) {
        self.stop();
    }
}

// Poll local space between passes without scanning volumes or touching shared
// storage. One early pass per low-space episode; periodic scans still run.
#[derive(Default)]
struct WatermarkPoll {
    // A busy reclaim lock can rearm the scan, but must not resume cache fills.
    early_pass_started: bool,
    // Suppress repeated 1-second early-pass Busy logs while the same holder
    // keeps `.reclaim.lock` (e.g. a long `cubestorcli sync`).
    early_busy_holder: Option<String>,
    cache_fill_paused: Arc<AtomicBool>,
}

impl WatermarkPoll {
    fn observe_space(&mut self, settings: &EffectiveReclaimSettings, available: Option<u64>) {
        match available {
            Some(bytes) if bytes >= settings.high_bytes => {
                self.early_pass_started = false;
                self.early_busy_holder = None;
                self.cache_fill_paused.store(false, Ordering::Relaxed);
            }
            Some(bytes) if bytes >= settings.low_bytes => {}
            _ => self.cache_fill_paused.store(true, Ordering::Relaxed),
        }
    }

    fn update(&mut self, settings: &EffectiveReclaimSettings, available: Option<u64>) -> bool {
        self.observe_space(settings, available);
        if !self.early_pass_started && available.is_some_and(|bytes| bytes < settings.low_bytes) {
            self.early_pass_started = true;
            return true;
        }
        false
    }

    fn note_early_busy(&mut self, holder: &str, scheduled_due: bool) -> bool {
        self.early_pass_started = false;
        let holder_changed = self.early_busy_holder.as_deref() != Some(holder);
        if holder_changed {
            self.early_busy_holder = Some(holder.to_string());
        }
        holder_changed || scheduled_due
    }

    fn note_pass_finished(&mut self) {
        self.early_busy_holder = None;
    }
}

fn run_reclaim_thread(
    settings: EffectiveReclaimSettings,
    local_dir: PathBuf,
    shared: ReclaimTarget,
    stop: Arc<AtomicBool>,
    wake: Arc<(Mutex<()>, Condvar)>,
    mut watermark: WatermarkPoll,
) {
    let shared_label = match &shared {
        ReclaimTarget::Directory { path, .. } => path.display().to_string(),
        ReclaimTarget::Store(_) => "plugin".to_string(),
    };
    observe::info(format_args!(
        "reclaim thread started level={} low={} high={} interval={}s orphan_grace={}s local={} shared={}",
        settings.level,
        settings.low_bytes,
        settings.high_bytes,
        settings.interval.as_secs(),
        settings.orphan_grace.as_secs(),
        local_dir.display(),
        shared_label
    ));
    let never_mapped = |_: &str| false;
    let mut orphan_tracker = OrphanTracker::new();
    let mut shared_unavailable_msg: Option<String> = None;
    let mut next_tick = Instant::now() + settings.interval;
    loop {
        let wake_at = if settings.level == 2 {
            next_tick.min(Instant::now() + WATERMARK_POLL_INTERVAL)
        } else {
            next_tick
        };
        {
            let (mutex, condvar) = &*wake;
            let mut guard = mutex.lock().unwrap_or_else(|error| error.into_inner());
            loop {
                if stop.load(Ordering::Relaxed) {
                    observe::info(format_args!("reclaim thread stopped"));
                    return;
                }
                let now = Instant::now();
                if now >= wake_at {
                    break;
                }
                let (new_guard, _) = condvar
                    .wait_timeout(guard, wake_at - now)
                    .unwrap_or_else(|error| error.into_inner());
                guard = new_guard;
            }
        }
        if stop.load(Ordering::Relaxed) {
            break;
        }
        let entered_low = settings.level == 2
            && watermark.update(&settings, filesystem_available_bytes(&local_dir).ok());
        if !entered_low && Instant::now() < next_tick {
            continue;
        }
        let plugin_dir = Path::new("plugin");
        let (shared_dir, shared_store, expected_mount) = match &shared {
            ReclaimTarget::Directory {
                path,
                expected_mount,
            } => (path.as_path(), None, expected_mount.as_ref()),
            ReclaimTarget::Store(store) => (plugin_dir, Some(store.as_ref()), None),
        };
        let request = ReclaimRequest {
            local_dir: &local_dir,
            shared_dir,
            shared_store,
            expected_mount,
            orphan_grace: settings.orphan_grace,
            level: settings.level,
            dry_run: false,
            low_bytes: settings.low_bytes,
            high_bytes: settings.high_bytes,
            role: ReclaimRole::Daemon,
            stop: &stop,
            mapped: &never_mapped,
        };
        let scheduled_due = Instant::now() >= next_tick;
        match run_reclaim_with_tracker(&request, Some(&mut orphan_tracker), &mut |line| {
            observe::info(format_args!("{line}"))
        }) {
            Ok(report) => {
                shared_unavailable_msg = None;
                watermark.note_pass_finished();
                watermark.observe_space(&settings, report.available_after);
            }
            Err(ReclaimError::Busy(holder)) => {
                // A concurrent sync prevented the early pass. Retry on the next poll,
                // but avoid spamming the same holder every second until a scheduled tick.
                let should_log = if entered_low {
                    watermark.note_early_busy(&holder, scheduled_due)
                } else {
                    watermark.note_pass_finished();
                    true
                };
                if should_log {
                    observe::info(format_args!(
                        "reclaim action=skip level={} reason=already-running holder={}",
                        settings.level,
                        if holder.is_empty() {
                            "unknown".to_string()
                        } else {
                            holder.replace(' ', "_")
                        }
                    ));
                }
            }
            Err(ReclaimError::SharedUnavailable(msg)) => {
                orphan_tracker.clear();
                watermark.note_pass_finished();
                let changed = shared_unavailable_msg.as_deref() != Some(msg.as_str());
                if changed || scheduled_due {
                    shared_unavailable_msg = Some(msg.clone());
                    observe::warn(format_args!(
                        "reclaim paused: shared mount unavailable: {msg}"
                    ));
                }
            }
            Err(error) => {
                orphan_tracker.clear();
                shared_unavailable_msg = None;
                watermark.note_pass_finished();
                observe::warn(format_args!("reclaim pass failed: {error}"));
            }
        }
        let now = Instant::now();
        let mut skipped_ticks = 0u64;
        while next_tick <= now {
            skipped_ticks += 1;
            next_tick += settings.interval;
        }
        if skipped_ticks > 1 {
            observe::info(format_args!("reclaim skipped_ticks={}", skipped_ticks - 1));
        }
    }
    observe::info(format_args!("reclaim thread stopped"));
}

#[cfg(test)]
mod tests {
    use super::super::format::{
        set_name, CUBESTOR_G_F_DATA_VERIFY, CUBESTOR_G_F_JOURNAL, CUBESTOR_ID_HASH_LEN,
        CUBESTOR_L_F_WRITE_ERROR_SEEN, CUBESTOR_SYNC_UNSYNCED,
    };
    use super::*;

    const MIB: u64 = 1024 * 1024;

    #[test]
    fn reclaim_poll_triggers_once_until_space_recovers() {
        let settings = ReclaimSettings::default().resolve(100 * GIB).unwrap();
        assert_eq!(settings.low_bytes, 20 * GIB);
        assert_eq!(settings.high_bytes, 40 * GIB);
        assert_eq!(WATERMARK_POLL_INTERVAL, Duration::from_secs(1));
        assert_eq!(settings.interval, Duration::from_secs(60));
        let mut poll = WatermarkPoll::default();
        assert!(!poll.update(&settings, Some(settings.low_bytes)));
        assert!(!poll.cache_fill_paused.load(Ordering::Relaxed));
        assert!(!poll.update(&settings, None));
        assert!(poll.cache_fill_paused.load(Ordering::Relaxed));
        assert!(!poll.update(&settings, Some(settings.high_bytes)));
        assert!(!poll.cache_fill_paused.load(Ordering::Relaxed));
        assert!(!poll.update(&settings, Some(settings.low_bytes)));
        assert!(poll.update(&settings, Some(settings.low_bytes - 1)));
        assert!(poll.cache_fill_paused.load(Ordering::Relaxed));
        assert!(!poll.update(&settings, None));
        assert!(!poll.update(&settings, Some(0)));
        assert!(!poll.update(&settings, Some(settings.high_bytes - 1)));
        assert!(poll.cache_fill_paused.load(Ordering::Relaxed));
        assert!(!poll.update(&settings, Some(0)));
        assert!(!poll.update(&settings, Some(settings.high_bytes)));
        assert!(!poll.cache_fill_paused.load(Ordering::Relaxed));
        assert!(poll.update(&settings, Some(0)));
    }

    #[test]
    fn reclaim_poll_deduplicates_early_busy_logs_per_holder_and_tick() {
        let settings = ReclaimSettings::default().resolve(40 * GIB).unwrap();
        let mut poll = WatermarkPoll::default();
        assert!(poll.update(&settings, Some(settings.low_bytes - 1)));
        assert!(poll.note_early_busy("pid=100 sync", false));
        assert!(poll.cache_fill_paused.load(Ordering::Relaxed));
        // Rearmed so the next 1-second poll retries, but the same holder stays silent.
        assert!(poll.update(&settings, Some(settings.low_bytes - 1)));
        assert!(!poll.note_early_busy("pid=100 sync", false));
        // A scheduled tick or a new holder logs again.
        assert!(poll.update(&settings, Some(settings.low_bytes - 1)));
        assert!(poll.note_early_busy("pid=100 sync", true));
        assert!(poll.update(&settings, Some(settings.low_bytes - 1)));
        assert!(poll.note_early_busy("pid=200 sync", false));
        assert!(poll.update(&settings, Some(settings.low_bytes - 1)));
        assert!(!poll.note_early_busy("pid=200 sync", false));
        // A completed pass resets busy tracking, and recovery clears early_pass_started.
        poll.note_pass_finished();
        poll.observe_space(&settings, Some(settings.high_bytes));
        assert!(!poll.cache_fill_paused.load(Ordering::Relaxed));
        assert!(poll.update(&settings, Some(settings.low_bytes - 1)));
        assert!(poll.note_early_busy("pid=200 sync", false));
    }

    #[test]
    fn default_watermarks_use_twenty_and_forty_percent_with_small_fs_bounds() {
        for (total, low) in [
            (256 * MIB, 64 * MIB),
            (GIB, 256 * MIB),
            (2 * GIB, 512 * MIB),
            (4 * GIB, GIB),
            (5 * GIB, GIB),
            (10 * GIB, 2 * GIB),
            (40 * GIB, 8 * GIB),
            (100 * GIB, 20 * GIB),
            (1024 * GIB, 1024 * GIB / 5),
            (u64::MAX, u64::MAX / 5),
        ] {
            let (got_low, got_high) = resolve_watermarks(total, None, None).unwrap();
            assert_eq!((got_low, got_high), (low, 2 * low));
            assert!(got_high <= total / 2);
        }
    }

    #[test]
    fn explicit_watermarks_override_defaults() {
        assert_eq!(
            resolve_watermarks(100 * GIB, None, Some(15 * GIB)).unwrap(),
            (10 * GIB, 15 * GIB)
        );
        assert_eq!(
            resolve_watermarks(100 * GIB, Some(MIB), None).unwrap(),
            (MIB, 2 * MIB)
        );
        assert_eq!(
            resolve_watermarks(100 * GIB, Some(MIB), Some(3 * MIB)).unwrap(),
            (MIB, 3 * MIB)
        );
    }

    #[test]
    fn watermarks_reject_invalid_ranges_and_overflow() {
        assert!(resolve_watermarks(0, None, None).is_err());
        assert!(resolve_watermarks(2, None, None).is_err());
        assert!(resolve_watermarks(100 * GIB, Some(0), None).is_err());
        assert!(resolve_watermarks(100 * GIB, None, Some(0)).is_err());
        assert!(resolve_watermarks(100 * GIB, Some(GIB), Some(GIB)).is_err());
        assert!(resolve_watermarks(100 * GIB, Some(2 * GIB), Some(GIB)).is_err());
        assert!(resolve_watermarks(100 * GIB, Some(u64::MAX), None).is_err());
    }

    #[test]
    fn only_daemon_level_two_requires_watermarks_below_capacity() {
        for (low, high) in [
            (None, Some(8 * GIB)),
            (Some(10 * GIB), Some(100 * GIB)),
            (Some(8 * GIB), None),
        ] {
            let mut settings = ReclaimSettings {
                low_bytes: low,
                high_bytes: high,
                ..ReclaimSettings::default()
            };
            assert!(settings.resolve(8 * GIB).unwrap_err().contains("capacity"));
            settings.level = 1;
            assert!(settings.resolve(8 * GIB).is_ok());
        }
        assert_eq!(
            resolve_watermarks(8 * GIB, Some(10 * GIB), Some(100 * GIB)).unwrap(),
            (10 * GIB, 100 * GIB)
        );
    }

    #[test]
    fn watermarks_only_derive_missing_values() {
        // Total, configured low/high, effective low/high, all in GiB.
        for (total, low, high, expected) in [
            (1024, None, Some(100), (50, 100)),
            (100, None, Some(10), (5, 10)),
            (100, None, Some(40), (10, 40)),
            (100, Some(10), None, (10, 20)),
            (100, Some(60), None, (60, 80)),
            (100, Some(60), Some(95), (60, 95)),
        ] {
            let (actual_low, actual_high) =
                resolve_watermarks(total * GIB, low.map(|v| v * GIB), high.map(|v| v * GIB))
                    .unwrap();
            assert_eq!(
                (actual_low, actual_high),
                (expected.0 * GIB, expected.1 * GIB),
                "total={total} low={low:?} high={high:?}"
            );
        }
        assert_eq!(
            resolve_watermarks(u64::MAX, Some(1 << 63), None).unwrap(),
            (1 << 63, (1 << 63) + (1 << 62) - 1)
        );
    }

    #[test]
    fn derived_high_resumes_cache_fills_and_rearms_early_reclaim() {
        let settings = ReclaimSettings {
            low_bytes: Some(50 * GIB),
            ..ReclaimSettings::default()
        }
        .resolve(100 * GIB)
        .unwrap();
        let mut poll = WatermarkPoll::default();
        assert!(poll.update(&settings, Some(50 * GIB - 4096)));
        poll.observe_space(&settings, Some(75 * GIB - 4096));
        assert!(poll.cache_fill_paused.load(Ordering::Relaxed));
        poll.observe_space(&settings, Some(75 * GIB));
        assert!(!poll.cache_fill_paused.load(Ordering::Relaxed));
        assert!(poll.update(&settings, Some(50 * GIB - 4096)));
    }

    struct TestDirs {
        root: PathBuf,
        local: PathBuf,
        shared: PathBuf,
    }

    impl TestDirs {
        fn new(tag: &str) -> Self {
            let root = std::env::temp_dir().join(format!(
                "cubestor-reclaim-{}-{}-{}",
                std::process::id(),
                tag,
                SystemTime::now()
                    .duration_since(UNIX_EPOCH)
                    .unwrap()
                    .as_nanos()
            ));
            let local = root.join("local");
            let shared = root.join("shared");
            fs::create_dir_all(&local).unwrap();
            fs::create_dir_all(&shared).unwrap();
            Self {
                root,
                local,
                shared,
            }
        }
    }

    impl Drop for TestDirs {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.root);
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn write_image(
        dir: &Path,
        name: &str,
        base: &str,
        priority: u32,
        sync_state: u32,
        global_flags: u64,
        local_flags: u64,
        write_local: bool,
    ) {
        write_image_at(
            dir,
            name,
            base,
            priority,
            sync_state,
            global_flags,
            local_flags,
            write_local,
            0,
        );
    }

    #[allow(clippy::too_many_arguments)]
    fn write_image_at(
        dir: &Path,
        name: &str,
        base: &str,
        priority: u32,
        sync_state: u32,
        global_flags: u64,
        local_flags: u64,
        write_local: bool,
        created: u64,
    ) {
        write_image_id(
            dir,
            name,
            base,
            priority,
            sync_state,
            global_flags,
            local_flags,
            write_local,
            created,
            [0u8; CUBESTOR_ID_HASH_LEN],
            [0u8; CUBESTOR_ID_HASH_LEN],
        );
    }

    #[allow(clippy::too_many_arguments)]
    fn write_image_id(
        dir: &Path,
        name: &str,
        base: &str,
        priority: u32,
        sync_state: u32,
        global_flags: u64,
        local_flags: u64,
        write_local: bool,
        created: u64,
        uuid: [u8; CUBESTOR_ID_HASH_LEN],
        base_uuid: [u8; CUBESTOR_ID_HASH_LEN],
    ) {
        let mut info = CubestorInfo::new_empty(4096, name, base).unwrap();
        info.priority = priority;
        info.local_clone_time = created;
        info.uuid = uuid;
        info.base_uuid = base_uuid;
        info.block_count = info.nentries;
        info.global_flags = global_flags;
        info.local_flags = local_flags;
        info.sync_state = sync_state;
        info.local_header_present = write_local;
        let path = dir.join(name);
        let file = fs::OpenOptions::new()
            .write(true)
            .create_new(true)
            .open(&path)
            .unwrap();
        let end = info.data_begin + (info.block_count as u64) * (info.block_size as u64);
        file.set_len(end).unwrap();
        let mut raw = [0u8; 4096];
        info.store(&mut raw);
        std::os::unix::fs::FileExt::write_all_at(&file, &raw, 0).unwrap();
        if write_local {
            let mut local = [0u8; 4096];
            info.store_local(&mut local);
            std::os::unix::fs::FileExt::write_all_at(&file, &local, info.local_header_begin)
                .unwrap();
        }
    }

    fn write_synced_pair(dirs: &TestDirs, name: &str, priority: u32) {
        write_image(
            &dirs.shared,
            name,
            "",
            priority,
            1,
            CUBESTOR_G_F_FULL,
            0,
            false,
        );
        write_image(
            &dirs.local,
            name,
            "",
            priority,
            1,
            CUBESTOR_G_F_FULL,
            0,
            true,
        );
    }

    fn run(
        dirs: &TestDirs,
        level: u8,
        dry_run: bool,
        low: u64,
        high: u64,
    ) -> (ReclaimReport, Vec<String>) {
        let stop = AtomicBool::new(false);
        let mapped = |_: &str| false;
        let request = ReclaimRequest {
            local_dir: &dirs.local,
            shared_dir: &dirs.shared,
            shared_store: None,
            expected_mount: None,
            orphan_grace: Duration::ZERO,
            level,
            dry_run,
            low_bytes: low,
            high_bytes: high,
            role: ReclaimRole::Cli,
            stop: &stop,
            mapped: &mapped,
        };
        let mut events = Vec::new();
        let report = run_reclaim(&request, &mut |line| events.push(line)).unwrap();
        (report, events)
    }

    #[test]
    fn orphan_level_zero_lists_without_deleting_and_level_one_deletes() {
        let dirs = TestDirs::new("orphan");
        write_image(&dirs.local, "orphan", "", 0, 0, 0, 0, true);
        let (report, events) = run(&dirs, 0, true, GIB, 2 * GIB);
        assert_eq!(report.deleted, 0);
        assert!(events.iter().any(|line| line.contains("action=candidate")));
        assert!(dirs.local.join("orphan").exists());

        let (report, events) = run(&dirs, 1, false, GIB, 2 * GIB);
        assert_eq!(report.deleted, 1);
        assert!(events.iter().any(|line| line.contains("action=delete")));
        assert!(!dirs.local.join("orphan").exists());
    }

    #[test]
    fn plugin_store_presence_controls_local_reclaim() {
        use super::super::shared::{SharedCapabilities, SharedVolume};
        use crate::core::Error;
        use std::io;

        struct BytesVolume(Vec<u8>);
        impl SharedVolume for BytesVolume {
            fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
                let start = usize::try_from(offset).unwrap_or(usize::MAX);
                let end = start.saturating_add(buf.len());
                if end > self.0.len() {
                    return Err(io::Error::from_raw_os_error(libc::EIO));
                }
                buf.copy_from_slice(&self.0[start..end]);
                Ok(())
            }
            fn write_at(&self, _offset: u64, _buf: &[u8]) -> io::Result<()> {
                Err(io::Error::from_raw_os_error(libc::EROFS))
            }
            fn get_size(&self) -> io::Result<u64> {
                Ok(self.0.len() as u64)
            }
            fn sync_data(&self) -> io::Result<()> {
                Ok(())
            }
        }

        struct MapStore {
            volumes: Mutex<HashMap<String, Vec<u8>>>,
        }
        impl SharedStore for MapStore {
            fn capabilities(&self) -> SharedCapabilities {
                SharedCapabilities {
                    shared_fallback: false,
                }
            }
            fn open_volume(
                &self,
                name: &str,
                _writable: bool,
            ) -> crate::core::Result<Box<dyn SharedVolume>> {
                match self.volumes.lock().unwrap().get(name) {
                    Some(bytes) => Ok(Box::new(BytesVolume(bytes.clone()))),
                    None => Err(Error::new(libc::ENOENT, format!("open shared {name}"))),
                }
            }
            fn list_volumes(&self) -> crate::core::Result<Vec<String>> {
                Ok(self.volumes.lock().unwrap().keys().cloned().collect())
            }
        }

        let dirs = TestDirs::new("plugin-reclaim");
        write_image(&dirs.local, "orphan", "", 0, 0, 0, 0, true);
        write_synced_pair(&dirs, "cached", 0);
        let cached = fs::read(dirs.shared.join("cached")).unwrap();
        fs::remove_file(dirs.shared.join("cached")).unwrap();
        let store = MapStore {
            volumes: Mutex::new(HashMap::from([("cached".to_string(), cached.clone())])),
        };
        let stop = AtomicBool::new(false);
        let mapped = |_: &str| false;
        let mut request = ReclaimRequest {
            local_dir: &dirs.local,
            shared_dir: Path::new("plugin"),
            shared_store: Some(&store),
            expected_mount: None,
            orphan_grace: Duration::ZERO,
            level: 1,
            dry_run: false,
            low_bytes: GIB,
            high_bytes: 2 * GIB,
            role: ReclaimRole::Cli,
            stop: &stop,
            mapped: &mapped,
        };
        let report = run_reclaim(&request, &mut |_| {}).unwrap();
        assert_eq!(report.deleted, 1);
        assert!(!dirs.local.join("orphan").exists());
        assert!(dirs.local.join("cached").exists());

        request.level = 2;
        request.low_bytes = u64::MAX / 4;
        request.high_bytes = u64::MAX / 2;
        let report = run_reclaim(&request, &mut |_| {}).unwrap();
        assert_eq!(report.deleted, 1);
        assert!(!dirs.local.join("cached").exists());
        assert_eq!(
            store.volumes.lock().unwrap().get("cached").unwrap(),
            &cached
        );
    }

    #[test]
    fn synced_requires_level_two_and_space_below_low() {
        let dirs = TestDirs::new("synced-watermark");
        write_synced_pair(&dirs, "cached", 0);
        let (report, _) = run(&dirs, 1, false, GIB, 2 * GIB);
        assert_eq!(report.deleted, 0);
        assert!(dirs.local.join("cached").exists());

        let (report, events) = run(&dirs, 2, false, u64::MAX / 4, u64::MAX / 2);
        assert_eq!(report.deleted, 1, "{events:?}");
        assert!(!dirs.local.join("cached").exists());
    }

    #[test]
    fn write_error_does_not_change_reclaim_eligibility() {
        let dirs = TestDirs::new("write-error");
        for (name, state, flags) in [
            ("orphan", CUBESTOR_SYNC_UNSYNCED, 0),
            ("unpublished", CUBESTOR_SYNC_UNSYNCED, 0),
            ("synced", CUBESTOR_SYNC_SYNCED, 0),
            (
                "cache",
                CUBESTOR_SYNC_UNSYNCED,
                CUBESTOR_L_F_READONLY | CUBESTOR_L_F_RECLAIMABLE,
            ),
        ] {
            if name != "orphan" {
                write_image(
                    &dirs.shared,
                    name,
                    "",
                    0,
                    CUBESTOR_SYNC_SYNCED,
                    CUBESTOR_G_F_FULL,
                    0,
                    false,
                );
            }
            write_image(
                &dirs.local,
                name,
                "",
                0,
                state,
                0,
                flags | CUBESTOR_L_F_WRITE_ERROR_SEEN,
                true,
            );
        }
        let (report, events) = run(&dirs, 1, false, GIB, 2 * GIB);
        assert_eq!(report.deleted, 1, "{events:?}");
        assert!(!dirs.local.join("orphan").exists());

        let (report, events) = run(&dirs, 2, false, u64::MAX / 4, u64::MAX / 2);
        assert_eq!(report.deleted, 2, "{events:?}");
        for name in ["synced", "cache"] {
            assert!(!dirs.local.join(name).exists());
            assert!(dirs.shared.join(name).exists());
        }
        assert!(dirs.local.join("unpublished").exists());
    }

    #[test]
    fn unsafe_synced_images_are_never_deleted() {
        let dirs = TestDirs::new("unsafe");
        write_synced_pair(&dirs, "fallback", 0);
        // Rewrite the local copy with FALLBACK set.
        let _ = fs::remove_file(dirs.local.join("fallback"));
        write_image(
            &dirs.local,
            "fallback",
            "",
            0,
            1,
            CUBESTOR_G_F_FULL,
            CUBESTOR_L_F_FALLBACK,
            true,
        );
        write_synced_pair(&dirs, "unsynced", 0);
        let _ = fs::remove_file(dirs.local.join("unsynced"));
        write_image(
            &dirs.local,
            "unsynced",
            "",
            0,
            0,
            CUBESTOR_G_F_FULL,
            0,
            true,
        );
        write_image(&dirs.local, "notfull", "", 0, 1, CUBESTOR_G_F_FULL, 0, true);
        write_image(&dirs.shared, "notfull", "", 0, 1, 0, 0, false);
        let (report, _) = run(&dirs, 2, false, u64::MAX / 4, u64::MAX / 2);
        assert_eq!(report.deleted, 0);
        assert!(dirs.local.join("fallback").exists());
        assert!(dirs.local.join("unsynced").exists());
        assert!(dirs.local.join("notfull").exists());
    }

    #[test]
    fn reclaim_flag_enables_level_two_without_sync_state_and_respects_safety() {
        let dirs = TestDirs::new("reclaim-flag");

        // 1. Prepared image-like volume: UNSYNCED + RECLAIMABLE + READONLY + FULL shared (priority 40).
        write_image(
            &dirs.shared,
            "imgvol",
            "",
            40,
            1,
            CUBESTOR_G_F_FULL,
            0,
            false,
        );
        write_image(
            &dirs.local,
            "imgvol",
            "",
            40,
            0,
            0,
            CUBESTOR_L_F_RECLAIMABLE | CUBESTOR_L_F_READONLY,
            true,
        );

        // 2. Legacy SYNCED volume without RECLAIMABLE flag (priority 30): must still be
        // reclaimed and evicted before priority-40 image.
        write_synced_pair(&dirs, "tplvol", 30);

        // 3. UNSYNCED + RECLAIMABLE + READONLY + FALLBACK: must NOT be reclaimed.
        write_image(
            &dirs.shared,
            "reclaim-fb",
            "",
            0,
            1,
            CUBESTOR_G_F_FULL,
            0,
            false,
        );
        write_image(
            &dirs.local,
            "reclaim-fb",
            "",
            0,
            0,
            0,
            CUBESTOR_L_F_RECLAIMABLE | CUBESTOR_L_F_READONLY | CUBESTOR_L_F_FALLBACK,
            true,
        );

        // 4. UNSYNCED + RECLAIMABLE + READONLY + non-FULL shared: must NOT be reclaimed.
        write_image(&dirs.shared, "reclaim-notfull", "", 0, 0, 0, 0, false);
        write_image(
            &dirs.local,
            "reclaim-notfull",
            "",
            0,
            0,
            0,
            CUBESTOR_L_F_RECLAIMABLE | CUBESTOR_L_F_READONLY,
            true,
        );

        // 5. UNSYNCED + RECLAIMABLE without READONLY (writable): must NOT be reclaimed.
        write_image(
            &dirs.shared,
            "reclaim-writable",
            "",
            0,
            1,
            CUBESTOR_G_F_FULL,
            0,
            false,
        );
        write_image(
            &dirs.local,
            "reclaim-writable",
            "",
            0,
            0,
            0,
            CUBESTOR_L_F_RECLAIMABLE,
            true,
        );

        // 6. UNSYNCED + READONLY without RECLAIMABLE (pinned read-only): must NOT be reclaimed.
        write_image(
            &dirs.shared,
            "readonly-pinned",
            "",
            0,
            1,
            CUBESTOR_G_F_FULL,
            0,
            false,
        );
        write_image(
            &dirs.local,
            "readonly-pinned",
            "",
            0,
            0,
            0,
            CUBESTOR_L_F_READONLY,
            true,
        );

        // 7. Plain UNSYNCED without flags: must NOT be reclaimed.
        write_image(
            &dirs.shared,
            "plain-unsynced",
            "",
            0,
            1,
            CUBESTOR_G_F_FULL,
            0,
            false,
        );
        write_image(&dirs.local, "plain-unsynced", "", 0, 0, 0, 0, true);

        let (report, events) = run(&dirs, 2, false, u64::MAX / 4, u64::MAX / 2);
        assert_eq!(report.deleted, 2, "{events:?}");
        assert!(!dirs.local.join("tplvol").exists());
        assert!(!dirs.local.join("imgvol").exists());
        assert!(dirs.local.join("reclaim-fb").exists());
        assert!(dirs.local.join("reclaim-notfull").exists());
        assert!(dirs.local.join("reclaim-writable").exists());
        assert!(dirs.local.join("readonly-pinned").exists());
        assert!(dirs.local.join("plain-unsynced").exists());

        let deletes: Vec<&String> = events
            .iter()
            .filter(|line| line.contains("action=delete"))
            .collect();
        assert_eq!(deletes.len(), 2, "{events:?}");
        assert!(deletes[0].contains("name=tplvol") && deletes[0].contains("reason=synced"));
        assert!(deletes[1].contains("name=imgvol") && deletes[1].contains("reason=reclaimable"));
    }

    #[test]
    fn follow_parent_gets_dynamic_priority_but_can_be_reclaimed() {
        let dirs = TestDirs::new("follow-parent");
        write_synced_pair(&dirs, "parent", 0);
        write_image(
            &dirs.shared,
            "child",
            "parent",
            0,
            1,
            CUBESTOR_G_F_FULL,
            0,
            false,
        );
        write_image(
            &dirs.local,
            "child",
            "parent",
            0,
            1,
            CUBESTOR_G_F_FULL,
            CUBESTOR_L_F_FOLLOW,
            true,
        );
        let (_, dry_run_events) = run(&dirs, 0, true, u64::MAX / 4, u64::MAX / 2);
        let parent_candidate = dry_run_events
            .iter()
            .find(|line| line.contains("name=parent"))
            .expect("parent candidate");
        assert!(parent_candidate.contains("dynamic_priority=1"));
        assert!(parent_candidate.contains("follow_children=1"));
        let (report, events) = run(&dirs, 2, false, u64::MAX / 4, u64::MAX / 2);
        assert_eq!(report.deleted, 2, "{events:?}");
        assert!(!dirs.local.join("parent").exists());
        assert!(!dirs.local.join("child").exists());
        let deletes: Vec<_> = events
            .iter()
            .filter(|line| line.contains("action=delete"))
            .collect();
        assert!(deletes[0].contains("name=child"));
        assert!(deletes[1].contains("name=parent"));
        // The parent's score stays at the value from the single scan.
        assert!(deletes[1].contains("dynamic_priority=1"));
        assert!(deletes[1].contains("follow_children=1"));
    }

    #[test]
    fn dynamic_priority_stays_inside_the_static_priority_tier() {
        let dirs = TestDirs::new("priority-tier");
        write_image_at(
            &dirs.shared,
            "parent",
            "",
            0,
            1,
            CUBESTOR_G_F_FULL,
            0,
            false,
            5,
        );
        write_image_at(
            &dirs.local,
            "parent",
            "",
            0,
            1,
            CUBESTOR_G_F_FULL,
            0,
            true,
            5,
        );
        write_image_at(
            &dirs.shared,
            "child",
            "parent",
            0,
            1,
            CUBESTOR_G_F_FULL,
            0,
            false,
            10,
        );
        write_image_at(
            &dirs.local,
            "child",
            "parent",
            0,
            1,
            CUBESTOR_G_F_FULL,
            CUBESTOR_L_F_FOLLOW,
            true,
            10,
        );
        write_image_at(
            &dirs.shared,
            "peer",
            "",
            0,
            1,
            CUBESTOR_G_F_FULL,
            0,
            false,
            50,
        );
        write_image_at(
            &dirs.local,
            "peer",
            "",
            0,
            1,
            CUBESTOR_G_F_FULL,
            0,
            true,
            50,
        );
        write_image_at(
            &dirs.shared,
            "higher",
            "",
            1,
            1,
            CUBESTOR_G_F_FULL,
            0,
            false,
            1,
        );
        write_image_at(
            &dirs.local,
            "higher",
            "",
            1,
            1,
            CUBESTOR_G_F_FULL,
            0,
            true,
            1,
        );

        let (report, events) = run(&dirs, 2, false, u64::MAX / 4, u64::MAX / 2);
        assert_eq!(report.deleted, 4, "{events:?}");
        let deletes: Vec<_> = events
            .iter()
            .filter(|line| line.contains("action=delete"))
            .map(|line| line.as_str())
            .collect();
        // Same static priority: fewer follow children first, then older time.
        // A higher static priority stays behind even when it is older and has
        // no follow children.
        assert!(deletes[0].contains("name=child"));
        assert!(deletes[1].contains("name=peer"));
        assert!(deletes[2].contains("name=parent") && deletes[2].contains("priority=0"));
        assert!(deletes[3].contains("name=higher") && deletes[3].contains("priority=1"));
    }

    fn id(byte: u8) -> [u8; CUBESTOR_ID_HASH_LEN] {
        [byte; CUBESTOR_ID_HASH_LEN]
    }

    fn local_record(name: &str, base: &str, uuid: u8, base_uuid: u8, follow: bool) -> LocalRecord {
        let mut info = CubestorInfo::default();
        set_name(&mut info.name, name);
        set_name(&mut info.base_name, base);
        info.uuid = id(uuid);
        info.base_uuid = id(base_uuid);
        if follow {
            info.local_flags |= CUBESTOR_L_F_FOLLOW;
        }
        LocalRecord {
            name: name.to_string(),
            path: PathBuf::from(name),
            info,
            created_key: 0,
        }
    }

    #[test]
    fn follow_descendants_ignore_stale_identity_and_cycles() {
        let records = vec![
            local_record("root", "", 1, 0, false),
            local_record("mid", "root", 2, 1, true),
            local_record("leaf", "mid", 3, 2, true),
            local_record("stale", "root", 4, 9, true),
            local_record("selfish", "selfish", 5, 5, true),
            local_record("left", "right", 6, 7, true),
            local_record("right", "left", 7, 6, true),
        ];
        let ranks = follow_ranks(&records);
        assert_eq!(ranks["leaf"].descendants, 0);
        assert_eq!(ranks["mid"].descendants, 1);
        assert_eq!(ranks["mid"].direct_children, 1);
        assert_eq!(ranks["root"].descendants, 2);
        assert_eq!(ranks["root"].direct_children, 1);
        assert!(!ranks["root"].cycle);
        assert_eq!(ranks["stale"].descendants, 0);
        assert_eq!(ranks["selfish"].direct_children, 0);
        assert!(ranks["left"].cycle && ranks["right"].cycle);
    }

    #[test]
    fn follow_chain_is_reclaimed_from_leaf_to_root() {
        let dirs = TestDirs::new("follow-chain");
        let root = id(1);
        let mid = id(2);
        let leaf = id(3);
        for (dir, local) in [(&dirs.shared, false), (&dirs.local, true)] {
            write_image_id(
                dir,
                "root",
                "",
                0,
                1,
                CUBESTOR_G_F_FULL,
                0,
                local,
                1,
                root,
                id(0),
            );
            write_image_id(
                dir,
                "mid",
                "root",
                0,
                1,
                CUBESTOR_G_F_FULL,
                if local { CUBESTOR_L_F_FOLLOW } else { 0 },
                local,
                2,
                mid,
                root,
            );
            write_image_id(
                dir,
                "leaf",
                "mid",
                0,
                1,
                CUBESTOR_G_F_FULL,
                if local { CUBESTOR_L_F_FOLLOW } else { 0 },
                local,
                3,
                leaf,
                mid,
            );
            write_image_id(
                dir,
                "stale",
                "root",
                0,
                1,
                CUBESTOR_G_F_FULL,
                if local { CUBESTOR_L_F_FOLLOW } else { 0 },
                local,
                4,
                id(4),
                id(9),
            );
            write_image_id(
                dir,
                "higher",
                "",
                1,
                1,
                CUBESTOR_G_F_FULL,
                0,
                local,
                0,
                id(8),
                id(0),
            );
        }

        let (_, dry_run) = run(&dirs, 0, true, u64::MAX / 4, u64::MAX / 2);
        let root_line = dry_run
            .iter()
            .find(|line| line.contains("name=root"))
            .expect("root candidate");
        assert!(root_line.contains("dynamic_priority=2"));
        assert!(root_line.contains("follow_children=1"));
        let (report, events) = run(&dirs, 2, false, u64::MAX / 4, u64::MAX / 2);
        assert_eq!(report.deleted, 5, "{events:?}");
        let deletes: Vec<_> = events
            .iter()
            .filter(|line| line.contains("action=delete"))
            .collect();
        assert!(deletes[0].contains("name=leaf"));
        assert!(deletes[1].contains("name=stale"));
        assert!(deletes[2].contains("name=mid"));
        assert!(deletes[3].contains("name=root"));
        assert!(deletes[4].contains("name=higher"));
    }

    #[test]
    fn follow_cycle_is_skipped() {
        let dirs = TestDirs::new("follow-cycle");
        let left = id(6);
        let right = id(7);
        for (dir, local) in [(&dirs.shared, false), (&dirs.local, true)] {
            write_image_id(
                dir,
                "left",
                "right",
                0,
                1,
                CUBESTOR_G_F_FULL,
                if local { CUBESTOR_L_F_FOLLOW } else { 0 },
                local,
                1,
                left,
                right,
            );
            write_image_id(
                dir,
                "right",
                "left",
                0,
                1,
                CUBESTOR_G_F_FULL,
                if local { CUBESTOR_L_F_FOLLOW } else { 0 },
                local,
                2,
                right,
                left,
            );
            write_image_id(
                dir,
                "plain",
                "",
                0,
                1,
                CUBESTOR_G_F_FULL,
                0,
                local,
                3,
                id(8),
                id(0),
            );
        }
        let (report, events) = run(&dirs, 2, false, u64::MAX / 4, u64::MAX / 2);
        assert_eq!(report.deleted, 1, "{events:?}");
        assert!(!dirs.local.join("plain").exists());
        assert!(dirs.local.join("left").exists());
        assert!(dirs.local.join("right").exists());
        assert!(events
            .iter()
            .any(|line| line.contains("name=left") && line.contains("follow-cycle")));
        assert!(events
            .iter()
            .any(|line| line.contains("name=right") && line.contains("follow-cycle")));
    }

    #[test]
    fn locked_and_corrupt_shared_images_are_skipped() {
        let dirs = TestDirs::new("locked-corrupt");
        write_synced_pair(&dirs, "locked", 0);
        write_synced_pair(&dirs, "corrupt", 0);
        fs::write(dirs.shared.join("corrupt"), b"not a cubestor image").unwrap();
        let locked_fd = open_path(
            &dirs.local.join("locked"),
            libc::O_RDONLY | libc::O_CLOEXEC,
            0,
        )
        .unwrap();
        crate::io_util::lock_file_ex(locked_fd.as_raw_fd()).unwrap();
        let (report, events) = run(&dirs, 2, false, u64::MAX / 4, u64::MAX / 2);
        assert_eq!(report.deleted, 0, "{events:?}");
        assert!(dirs.local.join("locked").exists());
        assert!(dirs.local.join("corrupt").exists());
        assert!(events
            .iter()
            .any(|line| line.contains("name=locked") && line.contains("in-use")));
    }

    #[test]
    fn symlink_and_hidden_files_are_ignored() {
        let dirs = TestDirs::new("nonregular");
        write_synced_pair(&dirs, "linked", 0);
        fs::remove_file(dirs.local.join("linked")).unwrap();
        std::os::unix::fs::symlink(dirs.shared.join("linked"), dirs.local.join("linked")).unwrap();
        write_image(&dirs.local, ".hidden", "", 0, 0, 0, 0, true);
        let (report, _) = run(&dirs, 2, false, u64::MAX / 4, u64::MAX / 2);
        assert_eq!(report.deleted, 0);
        assert!(fs::symlink_metadata(dirs.local.join("linked"))
            .unwrap()
            .file_type()
            .is_symlink());
        assert!(dirs.shared.join("linked").exists());
        assert!(dirs.local.join(".hidden").exists());
    }

    #[test]
    fn prepare_reclaim_lock_creates_inode_and_preserves_active_holder() {
        let dirs = TestDirs::new("prepare-lock");
        let path = dirs.local.join(RECLAIM_LOCK_NAME);
        prepare_reclaim_lock(&dirs.local);
        let inode = fs::metadata(&path).unwrap().ino();
        assert_eq!(fs::read(&path).unwrap().len(), 0);
        let _holder = ReclaimLock::acquire(&dirs.local, ReclaimRole::Cli, 1).unwrap();
        let record = fs::read_to_string(&path).unwrap();
        assert!(!record.is_empty());

        prepare_reclaim_lock(&dirs.local);
        assert_eq!(fs::metadata(&path).unwrap().ino(), inode);
        assert_eq!(fs::read_to_string(&path).unwrap(), record);
        assert!(matches!(
            ReclaimLock::acquire(&dirs.local, ReclaimRole::Cli, 1),
            Err(ReclaimError::Busy(holder)) if holder == record.trim()
        ));
    }

    #[test]
    fn reclaim_lock_busy_is_reported() {
        let dirs = TestDirs::new("lock-busy");
        let lock_path = dirs.local.join(RECLAIM_LOCK_NAME);
        let fd = open_path(
            &lock_path,
            libc::O_RDWR | libc::O_CREAT | libc::O_CLOEXEC,
            0o600,
        )
        .unwrap();
        assert!(lock_file_try(fd.as_raw_fd()).unwrap());
        let stop = AtomicBool::new(false);
        let mapped = |_: &str| false;
        let request = ReclaimRequest {
            local_dir: &dirs.local,
            shared_dir: &dirs.shared,
            shared_store: None,
            expected_mount: None,
            orphan_grace: Duration::ZERO,
            level: 1,
            dry_run: false,
            low_bytes: GIB,
            high_bytes: 2 * GIB,
            role: ReclaimRole::Cli,
            stop: &stop,
            mapped: &mapped,
        };
        let error = run_reclaim(&request, &mut |_| {}).unwrap_err();
        assert!(matches!(error, ReclaimError::Busy(_)), "{error}");
    }

    #[test]
    fn settings_reject_invalid_level_and_interval() {
        let mut settings = ReclaimSettings {
            level: 3,
            ..ReclaimSettings::default()
        };
        assert!(settings.resolve(100 * GIB).is_err());
        settings.level = 1;
        settings.interval_secs = 0;
        assert!(settings.resolve(100 * GIB).is_err());
    }

    #[test]
    fn compatible_rejects_mismatched_chunk_geometry_and_journal_flag() {
        let local = CubestorInfo::with_block_size(4 * 1024 * 1024, "vol", "", 4096).unwrap();
        let shared = local.clone();
        let len = expected_file_len(&shared).unwrap();
        assert!(compatible(&local, &shared, len));

        let mut bad_chunks = shared.clone();
        bad_chunks.chunk_count += 1;
        assert!(!compatible(
            &local,
            &bad_chunks,
            expected_file_len(&bad_chunks).unwrap()
        ));

        let mut bad_blocks = shared.clone();
        bad_blocks.chunk_blocks *= 2;
        assert!(!compatible(
            &local,
            &bad_blocks,
            expected_file_len(&bad_blocks).unwrap()
        ));

        let mut bad_meta_off = shared.clone();
        bad_meta_off.chunk_meta_offset += 4096;
        assert!(!compatible(
            &local,
            &bad_meta_off,
            expected_file_len(&bad_meta_off).unwrap()
        ));

        let mut bad_meta_bytes = shared.clone();
        bad_meta_bytes.chunk_meta_bytes += 4096;
        assert!(!compatible(
            &local,
            &bad_meta_bytes,
            expected_file_len(&bad_meta_bytes).unwrap()
        ));

        let mut bad_journal_flag = shared.clone();
        bad_journal_flag.global_flags |= CUBESTOR_G_F_JOURNAL;
        assert!(!compatible(&local, &bad_journal_flag, len));

        let mut bad_verify_flag = shared.clone();
        bad_verify_flag.global_flags |= CUBESTOR_G_F_DATA_VERIFY;
        assert!(!compatible(&local, &bad_verify_flag, len));

        let mut bad_global_meta = shared.clone();
        bad_global_meta.global_meta_offset = 8192;
        bad_global_meta.global_meta_bytes = 4096;
        assert!(!compatible(&local, &bad_global_meta, len));
    }

    fn daemon_request<'a>(dirs: &'a TestDirs, stop: &'a AtomicBool) -> ReclaimRequest<'a> {
        ReclaimRequest {
            local_dir: &dirs.local,
            shared_dir: &dirs.shared,
            shared_store: None,
            expected_mount: None,
            orphan_grace: Duration::ZERO,
            level: 2,
            dry_run: false,
            low_bytes: u64::MAX / 4,
            high_bytes: u64::MAX / 2,
            role: ReclaimRole::Daemon,
            stop,
            mapped: &|_| false,
        }
    }

    #[test]
    fn missing_shared_directory_pauses_daemon_but_preserves_cli_errno() {
        let dirs = TestDirs::new("missing-shared");
        fs::remove_dir(&dirs.shared).unwrap();
        let stop = AtomicBool::new(false);
        let mut request = daemon_request(&dirs, &stop);
        assert!(matches!(
            run_reclaim(&request, &mut |_| {}),
            Err(ReclaimError::SharedUnavailable(_))
        ));
        request.role = ReclaimRole::Cli;
        assert_eq!(
            run_reclaim(&request, &mut |_| {}).unwrap_err().errno(),
            libc::ENOENT
        );
        assert!(!dirs.local.join(RECLAIM_LOCK_NAME).exists());
    }

    #[test]
    fn non_fuse_reclaim_rejects_changed_device_or_directory() {
        let dirs = TestDirs::new("directory-identity");
        write_image(&dirs.local, "unsynced", "", 0, 0, 0, 0, true);
        let original = fs::File::open(&dirs.shared).unwrap();
        let fp = MountFingerprint::from_dirfd(original.as_raw_fd()).unwrap();
        let stop = AtomicBool::new(false);
        let mut request = daemon_request(&dirs, &stop);
        let mut other_device = fp.clone();
        other_device.expect_fuse = false;
        other_device.initial_dev ^= 1;
        request.expected_mount = Some(&other_device);
        assert!(matches!(
            run_reclaim(&request, &mut |_| {}),
            Err(ReclaimError::SharedUnavailable(_))
        ));

        let saved = dirs.root.join("original");
        fs::rename(&dirs.shared, &saved).unwrap();
        fs::create_dir(&dirs.shared).unwrap();
        request.expected_mount = Some(&fp);
        assert!(matches!(
            run_reclaim(&request, &mut |_| {}),
            Err(ReclaimError::SharedUnavailable(_))
        ));
        assert!(dirs.local.join("unsynced").exists());

        fs::remove_dir(&dirs.shared).unwrap();
        fs::rename(saved, &dirs.shared).unwrap();
        assert_eq!(run_reclaim(&request, &mut |_| {}).unwrap().deleted, 1);
    }

    #[test]
    fn directory_switch_during_validation_aborts_both_reclaim_levels() {
        for name in ["orphan", "synced"] {
            let dirs = TestDirs::new("directory-switch");
            if name == "synced" {
                write_synced_pair(&dirs, name, 0);
            } else {
                write_image(&dirs.local, name, "", 0, 0, 0, 0, true);
            }
            // Both directories are individually valid. Switch after scanning
            // so the pinned descriptor still sees the original contents.
            let replace = |_: &str| {
                fs::rename(&dirs.shared, dirs.root.join("old")).unwrap();
                fs::create_dir(&dirs.shared).unwrap();
                false
            };
            let stop = AtomicBool::new(false);
            let mut request = daemon_request(&dirs, &stop);
            request.mapped = &replace;
            let err = run_reclaim(&request, &mut |_| {}).unwrap_err();
            assert!(matches!(err, ReclaimError::SharedUnavailable(_)));
            assert!(dirs.local.join(name).exists());
        }
    }

    #[test]
    fn remount_between_healthy_passes_restarts_orphan_grace_once() {
        let dirs = TestDirs::new("remount-grace");
        write_image(&dirs.local, "orphan", "", 0, 0, 0, 0, true);
        let dir = fs::File::open(&dirs.shared).unwrap();
        let fp = MountFingerprint::from_dirfd(dir.as_raw_fd()).unwrap();
        let stop = AtomicBool::new(false);
        let mut request = daemon_request(&dirs, &stop);
        request.expected_mount = Some(&fp);
        request.orphan_grace = Duration::from_secs(600);
        let mut tracker = OrphanTracker::new();
        let run_pass = |tracker: &mut OrphanTracker| {
            run_reclaim_with_tracker(&request, Some(tracker), &mut |_| {})
                .unwrap()
                .deleted
        };
        assert_eq!(run_pass(&mut tracker), 0);
        // Simulate a previous mount with the same device and inode. Age the
        // observation without sleeping, then change only the mount ID.
        tracker.directory.as_mut().unwrap().mnt_id = Some(fp.initial_mnt_id.unwrap_or(0) ^ 1);
        let expired = Instant::now() - request.orphan_grace;
        tracker.first_seen_absent.insert("orphan".into(), expired);
        assert_eq!(run_pass(&mut tracker), 0);
        assert!(tracker.first_seen_absent["orphan"] > expired);
        assert!(dirs.local.join("orphan").exists());

        tracker.first_seen_absent.insert("orphan".into(), expired);
        assert_eq!(run_pass(&mut tracker), 1);
        assert!(!dirs.local.join("orphan").exists());
    }

    #[test]
    fn unhealthy_shared_mount_pauses_reclaim_before_taking_lock() {
        let dirs = TestDirs::new("unhealthy-mount");
        // Local unsynced file whose shared baseline is missing (simulating an
        // empty underlying directory exposed when JuiceFS is unmounted).
        write_image(&dirs.local, "unsynced", "", 0, 0, 0, 0, true);
        // Also hold `.reclaim.lock` like an active `cubestorcli sync` to prove
        // mount health is checked before touching the lock.
        let lock_fd = open_path(
            &dirs.local.join(RECLAIM_LOCK_NAME),
            libc::O_RDWR | libc::O_CREAT | libc::O_CLOEXEC,
            0o600,
        )
        .unwrap();
        assert!(lock_file_try(lock_fd.as_raw_fd()).unwrap());

        let expected_fuse = MountFingerprint {
            f_type: 0x6573_5546,
            fstype: Some("fuse.juicefs".to_string()),
            expect_fuse: true,
            expect_mountpoint: true,
            initial_mnt_id: Some(999_999),
            initial_dev: 999_999,
            initial_ino: 1,
        };
        let stop = AtomicBool::new(false);
        let mut request = daemon_request(&dirs, &stop);
        request.expected_mount = Some(&expected_fuse);
        let err = run_reclaim(&request, &mut |_| {}).unwrap_err();
        assert!(
            matches!(err, ReclaimError::SharedUnavailable(_)),
            "expected SharedUnavailable before lock acquisition, got: {err}"
        );
        assert!(dirs.local.join("unsynced").exists());
    }

    #[test]
    fn orphan_grace_delays_only_level1_resets_on_reappear_and_allows_level2() {
        let dirs = TestDirs::new("orphan-grace");
        // Level-1 orphan candidate (unsynced, absent from shared).
        write_image(&dirs.local, "orphan", "", 0, 0, 0, 0, true);
        // Level-2 synced candidate (present & FULL on shared).
        write_image(
            &dirs.local,
            "synced",
            "",
            0,
            CUBESTOR_SYNC_SYNCED,
            0,
            0,
            true,
        );
        write_image(
            &dirs.shared,
            "synced",
            "",
            0,
            0,
            CUBESTOR_G_F_FULL,
            0,
            false,
        );

        let mut tracker = OrphanTracker::new();
        let stop = AtomicBool::new(false);
        let mut request = daemon_request(&dirs, &stop);
        request.orphan_grace = Duration::from_millis(120);

        // Pass 1: synced volume is evicted immediately (level 2), while orphan
        // is held in the grace window.
        let mut events = Vec::new();
        let report =
            run_reclaim_with_tracker(&request, Some(&mut tracker), &mut |line| events.push(line))
                .unwrap();
        assert_eq!(report.deleted, 1);
        assert!(!dirs.local.join("synced").exists());
        assert!(dirs.local.join("orphan").exists());
        assert!(
            events
                .iter()
                .any(|e| e.contains("name=orphan") && e.contains("reason=orphan-grace")),
            "events: {events:?}"
        );

        // If the shared file reappears before grace expires, the timer resets.
        write_image(
            &dirs.shared,
            "orphan",
            "",
            0,
            0,
            CUBESTOR_G_F_FULL,
            0,
            false,
        );
        let report = run_reclaim_with_tracker(&request, Some(&mut tracker), &mut |_| {}).unwrap();
        assert_eq!(report.deleted, 0);
        assert!(tracker.is_empty());
        assert!(dirs.local.join("orphan").exists());

        // Remove shared again: fresh grace period starts.
        fs::remove_file(dirs.shared.join("orphan")).unwrap();
        let report = run_reclaim_with_tracker(&request, Some(&mut tracker), &mut |_| {}).unwrap();
        assert_eq!(report.deleted, 0);
        assert!(dirs.local.join("orphan").exists());

        // After continuous absence >= grace on a healthy mount, orphan is deleted.
        thread::sleep(Duration::from_millis(140));
        let report = run_reclaim_with_tracker(&request, Some(&mut tracker), &mut |_| {}).unwrap();
        assert_eq!(report.deleted, 1);
        assert!(!dirs.local.join("orphan").exists());
        assert!(tracker.is_empty());
    }

    #[test]
    fn default_orphan_grace_is_ten_minutes() {
        let settings = ReclaimSettings::default();
        assert_eq!(settings.orphan_grace_secs, DEFAULT_ORPHAN_GRACE_SECS);
        assert_eq!(DEFAULT_ORPHAN_GRACE_SECS, 600);
        let eff = settings.resolve(100 * GIB).unwrap();
        assert_eq!(eff.orphan_grace, Duration::from_secs(600));
    }

    #[test]
    fn store_unhealthy_errors_pause_reclaim_and_clear_orphan_tracker() {
        struct ErrorStore {
            open_errno: i32,
        }
        impl SharedStore for ErrorStore {
            fn capabilities(&self) -> super::super::shared::SharedCapabilities {
                super::super::shared::SharedCapabilities {
                    shared_fallback: true,
                }
            }
            fn open_volume(
                &self,
                _name: &str,
                _writable: bool,
            ) -> crate::core::Result<Box<dyn super::super::shared::SharedVolume>> {
                Err(crate::core::Error::new(
                    self.open_errno,
                    "injected store error",
                ))
            }
            fn list_volumes(&self) -> crate::core::Result<Vec<String>> {
                Err(crate::core::Error::new(
                    self.open_errno,
                    "injected list error",
                ))
            }
        }

        let dirs = TestDirs::new("store-unhealthy");
        write_image(&dirs.local, "orphan", "", 0, 0, 0, 0, true);
        let stop = AtomicBool::new(false);

        for errno in [
            libc::ENOTCONN,
            libc::ECONNABORTED,
            libc::ETIMEDOUT,
            libc::EXDEV,
            libc::EBADF,
        ] {
            let store = ErrorStore { open_errno: errno };
            let mut tracker = OrphanTracker::new();
            tracker.observe_absent("orphan", Instant::now(), Duration::from_secs(60));
            assert!(!tracker.is_empty());

            let mut request = daemon_request(&dirs, &stop);
            request.shared_store = Some(&store);
            let err =
                run_reclaim_with_tracker(&request, Some(&mut tracker), &mut |_| {}).unwrap_err();
            assert!(
                matches!(err, ReclaimError::SharedUnavailable(_)),
                "errno {errno} expected SharedUnavailable, got: {err}"
            );
            assert!(
                tracker.is_empty(),
                "errno {errno} must clear orphan tracker"
            );
            assert!(dirs.local.join("orphan").exists());
        }

        // Per-file permission/invalid errors stay Unavailable (skip) rather than
        // aborting the entire pass as MountUnhealthy.
        let per_file = ErrorStore {
            open_errno: libc::EACCES,
        };
        assert!(matches!(
            inspect_store(&per_file, "orphan"),
            SharedState::Unavailable(_)
        ));
    }
}
