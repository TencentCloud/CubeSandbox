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

//! Process-wide log and counters.
//!
//! Slow I/O is counted in full; repetitive warnings are sampled.
//! `SIGUSR1` and a configured stats file publish the same text
//! in Prometheus exposition format.

use std::fmt::{self, Write as _};
use std::fs::{self, File, OpenOptions};
use std::io::{self, Write};
use std::os::unix::fs::MetadataExt;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicU8, Ordering};
use std::sync::{Mutex, OnceLock};
use std::time::{Duration, Instant};

use crate::stats::{self, VolumeStats};

const SLOW: Duration = Duration::from_millis(100);
const STATS_POLL_MS: i32 = 10_000;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(u8)]
pub enum Level {
    Error = 1,
    Warn = 2,
    Info = 3,
    Debug = 4,
}

impl Level {
    fn name(self) -> &'static str {
        match self {
            Level::Error => "error",
            Level::Warn => "warn",
            Level::Info => "info",
            Level::Debug => "debug",
        }
    }

    fn syslog(self) -> libc::c_int {
        match self {
            Level::Error => libc::LOG_ERR,
            Level::Warn => libc::LOG_WARNING,
            Level::Info => libc::LOG_INFO,
            Level::Debug => libc::LOG_DEBUG,
        }
    }
}

impl fmt::Display for Level {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.name())
    }
}

static LEVEL: AtomicU8 = AtomicU8::new(Level::Info as u8);
static SYSLOG: AtomicBool = AtomicBool::new(false);
static METRICS_ON: AtomicBool = AtomicBool::new(false);
static LOG_FILE: OnceLock<Mutex<LogFile>> = OnceLock::new();
static STATS_PATH: OnceLock<PathBuf> = OnceLock::new();

pub fn parse_level(value: &str) -> std::result::Result<Level, String> {
    match value.to_ascii_lowercase().as_str() {
        "error" => Ok(Level::Error),
        "warn" | "warning" => Ok(Level::Warn),
        "info" => Ok(Level::Info),
        "debug" => Ok(Level::Debug),
        _ => Err(format!("invalid log-level '{value}'")),
    }
}

pub fn set_level(level: Level) {
    LEVEL.store(level as u8, Ordering::Relaxed);
}

/// Per-request counters and latency samples. Off unless `metrics` or `--debug` is set.
pub fn set_metrics_enabled(enabled: bool) {
    METRICS_ON.store(enabled, Ordering::Relaxed);
}

#[inline]
pub fn metrics_enabled() -> bool {
    METRICS_ON.load(Ordering::Relaxed)
}

pub fn enabled(level: Level) -> bool {
    (level as u8) <= LEVEL.load(Ordering::Relaxed)
}

pub fn enable_syslog() {
    if SYSLOG.swap(true, Ordering::AcqRel) {
        return;
    }
    let ident = std::ffi::CString::new("cubestord").unwrap();
    // ident must live for the process; leak the one copy openlog keeps.
    let ident = Box::leak(Box::new(ident));
    // SAFETY: `ident` is leaked so the NUL-terminated pointer remains valid for process lifetime.
    unsafe {
        libc::openlog(ident.as_ptr(), libc::LOG_PID, libc::LOG_DAEMON);
    }
}

struct LogFile {
    path: PathBuf,
    file: File,
    last_check: std::time::Instant,
}

fn open_append(path: &Path) -> std::result::Result<File, String> {
    OpenOptions::new()
        .create(true)
        .append(true)
        .open(path)
        .map_err(|e| format!("open log file {}: {e}", path.display()))
}

/// The open descriptor still refers to the file at `path`.
fn log_matches(file: &File, path: &Path) -> bool {
    let Ok(open_meta) = file.metadata() else {
        return false;
    };
    let Ok(path_meta) = fs::metadata(path) else {
        return false;
    };
    open_meta.dev() == path_meta.dev() && open_meta.ino() == path_meta.ino()
}

/// Reopen after rotation or deletion. An unchanged file keeps its descriptor.
fn refresh_log(log: &mut LogFile) {
    log.last_check = std::time::Instant::now();
    if log_matches(&log.file, &log.path) {
        return;
    }
    if let Ok(file) = open_append(&log.path) {
        log.file = file;
    }
}

/// Open the log and append to that descriptor until the path names a different file.
pub fn open_log_file(path: &Path) -> std::result::Result<(), String> {
    let file = open_append(path)?;
    LOG_FILE
        .set(Mutex::new(LogFile {
            path: path.to_path_buf(),
            file,
            last_check: std::time::Instant::now(),
        }))
        .map_err(|_| "log file is already open".to_string())
}

pub fn set_stats_path(path: PathBuf) {
    let _ = STATS_PATH.set(path);
}

pub fn stats_poll_timeout_ms() -> i32 {
    if STATS_PATH.get().is_some() {
        STATS_POLL_MS
    } else {
        -1
    }
}

pub fn log(level: Level, args: fmt::Arguments<'_>) {
    if !enabled(level) {
        return;
    }
    let text = format!("cubestord: {level}: {args}");
    if let Some(slot) = LOG_FILE.get() {
        let mut log_file = slot.lock().unwrap_or_else(|err| err.into_inner());
        if log_file.last_check.elapsed() >= std::time::Duration::from_secs(1) {
            refresh_log(&mut log_file);
        }
        let _ = writeln!(log_file.file, "{text}");
    } else {
        let mut err = io::stderr().lock();
        let _ = writeln!(err, "{text}");
    }
    if SYSLOG.load(Ordering::Relaxed) {
        if let Ok(c) = std::ffi::CString::new(text) {
            // SAFETY: Format string is a static literal `c"%s"` and `c` is a valid C string.
            unsafe {
                libc::syslog(level.syslog(), c"%s".as_ptr(), c.as_ptr());
            }
        }
    }
}

pub fn error(args: fmt::Arguments<'_>) {
    log(Level::Error, args);
}
pub fn warn(args: fmt::Arguments<'_>) {
    log(Level::Warn, args);
}
pub fn info(args: fmt::Arguments<'_>) {
    log(Level::Info, args);
}
pub fn debug(args: fmt::Arguments<'_>) {
    log(Level::Debug, args);
}

#[derive(Clone, Copy)]
pub enum BackendOp {
    Read,
    Write,
    Flush,
    Zero,
    Extents,
}

impl BackendOp {
    fn name(self) -> &'static str {
        match self {
            BackendOp::Read => "read",
            BackendOp::Write => "write",
            BackendOp::Flush => "flush",
            BackendOp::Zero => "zero",
            BackendOp::Extents => "extents",
        }
    }

    fn index(self) -> usize {
        self as usize
    }
}

struct Family {
    ops: [AtomicU64; 9],
    errors: AtomicU64,
    bytes_read: AtomicU64,
    bytes_written: AtomicU64,
    slow: AtomicU64,
    latency: [AtomicU64; 5],
}

impl Family {
    const fn new() -> Self {
        Self {
            ops: [
                AtomicU64::new(0),
                AtomicU64::new(0),
                AtomicU64::new(0),
                AtomicU64::new(0),
                AtomicU64::new(0),
                AtomicU64::new(0),
                AtomicU64::new(0),
                AtomicU64::new(0),
                AtomicU64::new(0),
            ],
            errors: AtomicU64::new(0),
            bytes_read: AtomicU64::new(0),
            bytes_written: AtomicU64::new(0),
            slow: AtomicU64::new(0),
            latency: [
                AtomicU64::new(0),
                AtomicU64::new(0),
                AtomicU64::new(0),
                AtomicU64::new(0),
                AtomicU64::new(0),
            ],
        }
    }
}

struct Metrics {
    nbd_accepted: AtomicU64,
    nbd_current: AtomicU64,
    nbd_handshake_rejected: AtomicU64,
    nvme_handshake_rejected: AtomicU64,
    control_rejected: AtomicU64,
    ublk_control_rejected: AtomicU64,
    nbd: Family,
    backend: Family,
    backend_opens: AtomicU64,
    backend_open_errors: AtomicU64,
}

static METRICS: Metrics = Metrics {
    nbd_accepted: AtomicU64::new(0),
    nbd_current: AtomicU64::new(0),
    nbd_handshake_rejected: AtomicU64::new(0),
    nvme_handshake_rejected: AtomicU64::new(0),
    control_rejected: AtomicU64::new(0),
    ublk_control_rejected: AtomicU64::new(0),
    nbd: Family::new(),
    backend: Family::new(),
    backend_opens: AtomicU64::new(0),
    backend_open_errors: AtomicU64::new(0),
};

fn bucket(elapsed: Duration) -> usize {
    let ns = elapsed.as_nanos();
    if ns < 100_000 {
        0
    } else if ns < 1_000_000 {
        1
    } else if ns < 10_000_000 {
        2
    } else if ns < 100_000_000 {
        3
    } else {
        4
    }
}

pub fn nbd_op(cmd: u16) -> &'static str {
    match cmd {
        0 => "read",
        1 => "write",
        2 => "disc",
        3 => "flush",
        5 => "cache",
        6 => "write_zeroes",
        7 => "block_status",
        _ => "other",
    }
}

fn nbd_index(cmd: u16) -> usize {
    if matches!(cmd, 0..=3 | 5..=7) {
        cmd as usize
    } else {
        8
    }
}

pub fn connection_accepted() {
    if !metrics_enabled() {
        return;
    }
    METRICS.nbd_accepted.fetch_add(1, Ordering::Relaxed);
    METRICS.nbd_current.fetch_add(1, Ordering::Relaxed);
}

pub fn connection_closed() {
    if !metrics_enabled() {
        return;
    }
    let _ = METRICS
        .nbd_current
        .fetch_update(Ordering::Relaxed, Ordering::Relaxed, |n| {
            Some(n.saturating_sub(1))
        });
}

pub fn handshake_rejected() -> u64 {
    METRICS
        .nbd_handshake_rejected
        .fetch_add(1, Ordering::Relaxed)
        + 1
}

pub fn nvme_handshake_rejected() -> u64 {
    METRICS
        .nvme_handshake_rejected
        .fetch_add(1, Ordering::Relaxed)
        + 1
}

pub fn control_rejected() -> u64 {
    METRICS.control_rejected.fetch_add(1, Ordering::Relaxed) + 1
}

#[cfg(test)]
pub fn control_rejected_total() -> u64 {
    METRICS.control_rejected.load(Ordering::Relaxed)
}

pub fn ublk_control_rejected() -> u64 {
    METRICS
        .ublk_control_rejected
        .fetch_add(1, Ordering::Relaxed)
        + 1
}

#[cfg(test)]
pub fn ublk_control_rejected_total() -> u64 {
    METRICS.ublk_control_rejected.load(Ordering::Relaxed)
}

pub fn record_nbd(
    volume: &VolumeStats,
    cmd: u16,
    offset: u64,
    len: u32,
    elapsed: Duration,
    errno: i32,
) {
    if !metrics_enabled() {
        return;
    }
    let idx = nbd_index(cmd);
    let front = stats::frontend_op_from_nbd(cmd);
    let lat = bucket(elapsed);
    METRICS.nbd.ops[idx].fetch_add(1, Ordering::Relaxed);
    METRICS.nbd.latency[lat].fetch_add(1, Ordering::Relaxed);
    volume.frontend_ops[front].fetch_add(1, Ordering::Relaxed);
    volume.frontend_latency[lat].fetch_add(1, Ordering::Relaxed);
    if cmd == 0 && errno == 0 {
        METRICS
            .nbd
            .bytes_read
            .fetch_add(len as u64, Ordering::Relaxed);
        volume
            .frontend_read_bytes
            .fetch_add(len as u64, Ordering::Relaxed);
    } else if cmd == 1 && errno == 0 {
        METRICS
            .nbd
            .bytes_written
            .fetch_add(len as u64, Ordering::Relaxed);
        volume
            .frontend_written_bytes
            .fetch_add(len as u64, Ordering::Relaxed);
    }
    if errno != 0 {
        METRICS.nbd.errors.fetch_add(1, Ordering::Relaxed);
        volume.frontend_errors.fetch_add(1, Ordering::Relaxed);
    }
    let export = volume.name.as_str();
    if elapsed >= SLOW {
        METRICS.nbd.slow.fetch_add(1, Ordering::Relaxed);
        volume.frontend_slow.fetch_add(1, Ordering::Relaxed);
        log_slow_io("nbd", nbd_op(cmd), export, offset, len, elapsed, errno);
    } else {
        debug(format_args!(
            "nbd {} export {export} offset {offset} len {len} {}us errno {errno}",
            nbd_op(cmd),
            elapsed.as_micros()
        ));
    }
}

/// Record one non-NBD frontend request (e.g. ublk) against per-volume stats.
/// `op_slot` indexes `stats::FRONTEND_OPS`: 0=read, 1=write, 2=flush, 3=zero, 4=other.
pub fn record_frontend(
    frontend: &'static str,
    volume: &VolumeStats,
    op_slot: usize,
    offset: u64,
    len: u32,
    elapsed: Duration,
    errno: i32,
) {
    if !metrics_enabled() {
        return;
    }
    let slot = op_slot.min(stats::FRONTEND_OPS.len() - 1);
    let lat = bucket(elapsed);
    volume.frontend_ops[slot].fetch_add(1, Ordering::Relaxed);
    volume.frontend_latency[lat].fetch_add(1, Ordering::Relaxed);
    if slot == 0 && errno == 0 {
        volume
            .frontend_read_bytes
            .fetch_add(len as u64, Ordering::Relaxed);
    } else if slot == 1 && errno == 0 {
        volume
            .frontend_written_bytes
            .fetch_add(len as u64, Ordering::Relaxed);
    }
    if errno != 0 {
        volume.frontend_errors.fetch_add(1, Ordering::Relaxed);
    }
    let export = volume.name.as_str();
    let op_name = stats::FRONTEND_OPS[slot];
    if elapsed >= SLOW {
        volume.frontend_slow.fetch_add(1, Ordering::Relaxed);
        log_slow_io(frontend, op_name, export, offset, len, elapsed, errno);
    } else {
        debug(format_args!(
            "{frontend} {op_name} export {export} offset {offset} len {len} {}us errno {errno}",
            elapsed.as_micros()
        ));
    }
}

pub fn record_backend(
    volume: &VolumeStats,
    op: BackendOp,
    offset: u64,
    len: u64,
    elapsed: Option<Duration>,
    result: Result<(), &crate::core::Error>,
) {
    let Some(elapsed) = elapsed else {
        if let Err(err) = result {
            log_backend_failure(volume, op, offset, len, err);
        }
        return;
    };
    if !metrics_enabled() {
        if let Err(err) = result {
            log_backend_failure(volume, op, offset, len, err);
        }
        return;
    }
    let lat = bucket(elapsed);
    METRICS.backend.ops[op.index()].fetch_add(1, Ordering::Relaxed);
    METRICS.backend.latency[lat].fetch_add(1, Ordering::Relaxed);
    volume.backend_ops[op.index()].fetch_add(1, Ordering::Relaxed);
    volume.backend_latency[lat].fetch_add(1, Ordering::Relaxed);
    let export = volume.name.as_str();
    match result {
        Ok(()) => {
            if matches!(op, BackendOp::Read) {
                METRICS.backend.bytes_read.fetch_add(len, Ordering::Relaxed);
                volume.backend_read_bytes.fetch_add(len, Ordering::Relaxed);
            } else if matches!(op, BackendOp::Write) {
                METRICS
                    .backend
                    .bytes_written
                    .fetch_add(len, Ordering::Relaxed);
                volume
                    .backend_written_bytes
                    .fetch_add(len, Ordering::Relaxed);
            }
            debug(format_args!(
                "backend {} export {export} offset {offset} len {len} {}us",
                op.name(),
                elapsed.as_micros()
            ));
        }
        Err(err) => {
            METRICS.backend.errors.fetch_add(1, Ordering::Relaxed);
            volume.backend_errors.fetch_add(1, Ordering::Relaxed);
            log_backend_failure(volume, op, offset, len, err);
        }
    }
}

const LOG_SLOT_CAP: usize = 256;
const LOG_INTERVAL: Duration = Duration::from_secs(1);

struct LogSlot {
    key: String,
    op: &'static str,
    errno: i32,
    last: Instant,
    suppressed: u64,
}

fn check_log_slot(
    slots: &mut Vec<LogSlot>,
    cap: usize,
    key: &str,
    op: &'static str,
    errno: i32,
    interval: Duration,
    now: Instant,
) -> Option<u64> {
    if let Some(slot) = slots
        .iter_mut()
        .find(|slot| slot.errno == errno && slot.op == op && slot.key == key)
    {
        if now.saturating_duration_since(slot.last) < interval {
            slot.suppressed = slot.suppressed.saturating_add(1);
            return None;
        }
        let suppressed = slot.suppressed;
        slot.suppressed = 0;
        slot.last = now;
        return Some(suppressed);
    }
    if slots.len() >= cap {
        slots.retain(|slot| now.saturating_duration_since(slot.last) < interval);
        if slots.len() >= cap {
            if let Some((oldest_idx, _)) =
                slots.iter().enumerate().min_by_key(|(_, slot)| slot.last)
            {
                slots.swap_remove(oldest_idx);
            }
        }
    }
    slots.push(LogSlot {
        key: key.to_string(),
        op,
        errno,
        last: now,
        suppressed: 0,
    });
    Some(0)
}

// Keep separate windows for slow I/O, handshakes and backend errors. Never
// hold a limiter lock across log formatting or a write to the sink.
fn log_sampled(
    slots: &Mutex<Vec<LogSlot>>,
    level: Level,
    key: &str,
    op: &'static str,
    args: fmt::Arguments<'_>,
) {
    if enabled(Level::Debug) {
        log(level, args);
        return;
    }
    let suppressed = {
        let mut slots = slots.lock().unwrap_or_else(|e| e.into_inner());
        check_log_slot(
            &mut slots,
            LOG_SLOT_CAP,
            key,
            op,
            0,
            LOG_INTERVAL,
            Instant::now(),
        )
    };
    match suppressed {
        Some(0) => log(level, args),
        Some(n) => log(level, format_args!("{args} suppressed {n}")),
        None => {}
    }
}

pub(crate) fn handshake_failed(frontend: &'static str, err: &io::Error) {
    static SLOTS: Mutex<Vec<LogSlot>> = Mutex::new(Vec::new());
    if enabled(Level::Info) {
        let reason = err.to_string();
        log_sampled(
            &SLOTS,
            Level::Info,
            &reason,
            frontend,
            format_args!("{frontend} handshake failed: {reason}"),
        );
    }
}

fn log_slow_io(
    frontend: &'static str,
    op: &'static str,
    export: &str,
    offset: u64,
    len: u32,
    elapsed: Duration,
    errno: i32,
) {
    static SLOTS: Mutex<Vec<LogSlot>> = Mutex::new(Vec::new());
    if !enabled(Level::Warn) {
        return;
    }
    let us = elapsed.as_micros();
    let args = format_args!(
        "slow {frontend} {op} export {export} offset {offset} len {len} {us}us errno {errno}"
    );
    if errno != 0 || elapsed >= Duration::from_secs(1) {
        warn(args);
    } else {
        // A burst across hundreds of volumes should only emit one sample per op.
        log_sampled(&SLOTS, Level::Warn, frontend, op, args);
    }
}

/// `Some(n)` means log this failure and `n` earlier copies were dropped.
/// `None` means this copy is inside the throttle window.
fn backend_failure_suppressed(
    export: &str,
    op: &'static str,
    errno: i32,
    interval: Duration,
) -> Option<u64> {
    static SLOTS: Mutex<Vec<LogSlot>> = Mutex::new(Vec::new());
    let mut slots = SLOTS.lock().unwrap_or_else(|err| err.into_inner());
    check_log_slot(
        &mut slots,
        LOG_SLOT_CAP,
        export,
        op,
        errno,
        interval,
        Instant::now(),
    )
}

fn backend_failure_level(errno: i32) -> Level {
    if matches!(
        errno,
        libc::EINVAL | libc::EROFS | libc::ENOSPC | libc::EPERM | libc::EBUSY | libc::ENOTSUP
    ) {
        Level::Info
    } else {
        Level::Warn
    }
}

fn log_backend_failure(
    volume: &VolumeStats,
    op: BackendOp,
    offset: u64,
    len: u64,
    err: &crate::core::Error,
) {
    let export = volume.name.as_str();
    let level = backend_failure_level(err.errno);
    if !enabled(level) {
        return;
    }
    let Some(suppressed) =
        backend_failure_suppressed(export, op.name(), err.errno, Duration::from_secs(1))
    else {
        return;
    };
    if suppressed == 0 {
        log(
            level,
            format_args!(
                "backend {} export {export} offset {offset} len {len} errno {}: {}",
                op.name(),
                err.errno,
                err.message
            ),
        );
    } else {
        log(
            level,
            format_args!(
                "backend {} export {export} offset {offset} len {len} errno {}: {} suppressed {suppressed}",
                op.name(),
                err.errno,
                err.message
            ),
        );
    }
}

pub fn volume_opened() {
    if !metrics_enabled() {
        return;
    }
    METRICS.backend_opens.fetch_add(1, Ordering::Relaxed);
}

pub fn volume_open_failed(export: &str, err: &crate::core::Error) {
    if metrics_enabled() {
        METRICS.backend_open_errors.fetch_add(1, Ordering::Relaxed);
    }
    warn(format_args!(
        "open export {export} failed errno {}: {}",
        err.errno, err.message
    ));
}

pub fn render() -> String {
    let mut out = String::with_capacity(2048);
    gauge(
        &mut out,
        "cubestor_nbd_connections_current",
        METRICS.nbd_current.load(Ordering::Relaxed),
    );
    counter(
        &mut out,
        "cubestor_nbd_connections_accepted_total",
        METRICS.nbd_accepted.load(Ordering::Relaxed),
    );
    counter(
        &mut out,
        "cubestor_nbd_handshake_rejected_total",
        METRICS.nbd_handshake_rejected.load(Ordering::Relaxed),
    );
    counter(
        &mut out,
        "cubestor_nvme_handshake_rejected_total",
        METRICS.nvme_handshake_rejected.load(Ordering::Relaxed),
    );
    counter(
        &mut out,
        "cubestor_control_rejected_total",
        METRICS.control_rejected.load(Ordering::Relaxed),
    );
    counter(
        &mut out,
        "cubestor_ublk_control_rejected_total",
        METRICS.ublk_control_rejected.load(Ordering::Relaxed),
    );
    out.push_str("# TYPE cubestor_nbd_requests_total counter\n");
    for cmd in [0, 1, 2, 3, 5, 6, 7, 8] {
        let name = if cmd == 8 { "other" } else { nbd_op(cmd) };
        counter_label(
            &mut out,
            "cubestor_nbd_requests_total",
            "op",
            name,
            METRICS.nbd.ops[cmd as usize].load(Ordering::Relaxed),
        );
    }
    counter(
        &mut out,
        "cubestor_nbd_request_errors_total",
        METRICS.nbd.errors.load(Ordering::Relaxed),
    );
    counter(
        &mut out,
        "cubestor_nbd_read_bytes_total",
        METRICS.nbd.bytes_read.load(Ordering::Relaxed),
    );
    counter(
        &mut out,
        "cubestor_nbd_written_bytes_total",
        METRICS.nbd.bytes_written.load(Ordering::Relaxed),
    );
    counter(
        &mut out,
        "cubestor_nbd_slow_requests_total",
        METRICS.nbd.slow.load(Ordering::Relaxed),
    );
    latency(
        &mut out,
        "cubestor_nbd_request_latency_seconds",
        &METRICS.nbd.latency,
    );

    out.push_str("# TYPE cubestor_backend_ops_total counter\n");
    for op in [
        BackendOp::Read,
        BackendOp::Write,
        BackendOp::Flush,
        BackendOp::Zero,
        BackendOp::Extents,
    ] {
        counter_label(
            &mut out,
            "cubestor_backend_ops_total",
            "op",
            op.name(),
            METRICS.backend.ops[op.index()].load(Ordering::Relaxed),
        );
    }
    counter(
        &mut out,
        "cubestor_backend_errors_total",
        METRICS.backend.errors.load(Ordering::Relaxed),
    );
    counter(
        &mut out,
        "cubestor_backend_read_bytes_total",
        METRICS.backend.bytes_read.load(Ordering::Relaxed),
    );
    counter(
        &mut out,
        "cubestor_backend_written_bytes_total",
        METRICS.backend.bytes_written.load(Ordering::Relaxed),
    );
    latency(
        &mut out,
        "cubestor_backend_op_latency_seconds",
        &METRICS.backend.latency,
    );
    counter(
        &mut out,
        "cubestor_backend_opens_total",
        METRICS.backend_opens.load(Ordering::Relaxed),
    );
    counter(
        &mut out,
        "cubestor_backend_open_errors_total",
        METRICS.backend_open_errors.load(Ordering::Relaxed),
    );
    out
}

/// Format a `STATS` control-channel snapshot.
///
/// When `export` is `Some(name)`, returns `Err("no such export <name>")` if the
/// volume has never been opened by this daemon or has aged out of the bounded
/// idle stats cache after disconnecting.
pub fn control_snapshot(export: Option<&str>) -> Result<String, String> {
    control_snapshot_with_backend(export, None)
}

pub(crate) fn control_snapshot_with_backend(
    export: Option<&str>,
    backend: Option<&dyn crate::core::Backend>,
) -> Result<String, String> {
    if let Some(name) = export {
        let Some(volume) = stats::volume(name) else {
            return Err(format!("no such export {name}"));
        };
        let mut out = String::new();
        out.push_str("ok\n");
        emit_volume(&mut out, &volume);
        out.push_str("end\n");
        return Ok(out);
    }
    let mut out = String::new();
    out.push_str("ok\n");
    out.push_str("scope global\n");
    if let Some(backend) = backend {
        backend.append_space_stats(&mut out);
    }
    kv(
        &mut out,
        "connections_current",
        METRICS.nbd_current.load(Ordering::Relaxed),
    );
    kv(
        &mut out,
        "connections_accepted",
        METRICS.nbd_accepted.load(Ordering::Relaxed),
    );
    kv(
        &mut out,
        "handshake_rejected",
        METRICS.nbd_handshake_rejected.load(Ordering::Relaxed),
    );
    kv(
        &mut out,
        "nvme_handshake_rejected",
        METRICS.nvme_handshake_rejected.load(Ordering::Relaxed),
    );
    kv(
        &mut out,
        "control_rejected",
        METRICS.control_rejected.load(Ordering::Relaxed),
    );
    kv(
        &mut out,
        "ublk_control_rejected",
        METRICS.ublk_control_rejected.load(Ordering::Relaxed),
    );
    emit_nbd_family(&mut out, "nbd", &METRICS.nbd);
    emit_backend_family(&mut out, "backend", &METRICS.backend);
    kv(
        &mut out,
        "backend.opens",
        METRICS.backend_opens.load(Ordering::Relaxed),
    );
    kv(
        &mut out,
        "backend.open_errors",
        METRICS.backend_open_errors.load(Ordering::Relaxed),
    );
    for volume in stats::volumes() {
        emit_volume(&mut out, &volume);
    }
    out.push_str("end\n");
    Ok(out)
}

fn emit_volume(out: &mut String, volume: &VolumeStats) {
    out.push_str("scope export ");
    out.push_str(&volume.name);
    out.push('\n');
    kv(out, "sessions", volume.sessions.load(Ordering::Relaxed));
    kv(out, "opens", volume.opens.load(Ordering::Relaxed));
    for (i, name) in stats::FRONTEND_OPS.iter().enumerate() {
        writeln!(
            out,
            "frontend.{name}.ops {}",
            volume.frontend_ops[i].load(Ordering::Relaxed)
        )
        .unwrap();
    }
    kv(
        out,
        "frontend.read.bytes",
        volume.frontend_read_bytes.load(Ordering::Relaxed),
    );
    kv(
        out,
        "frontend.write.bytes",
        volume.frontend_written_bytes.load(Ordering::Relaxed),
    );
    kv(
        out,
        "frontend.errors",
        volume.frontend_errors.load(Ordering::Relaxed),
    );
    kv(
        out,
        "frontend.slow",
        volume.frontend_slow.load(Ordering::Relaxed),
    );
    emit_latency(out, "frontend", &volume.frontend_latency);
    for (i, name) in stats::BACKEND_OPS.iter().enumerate() {
        writeln!(
            out,
            "backend.{name}.ops {}",
            volume.backend_ops[i].load(Ordering::Relaxed)
        )
        .unwrap();
    }
    kv(
        out,
        "backend.read.bytes",
        volume.backend_read_bytes.load(Ordering::Relaxed),
    );
    kv(
        out,
        "backend.write.bytes",
        volume.backend_written_bytes.load(Ordering::Relaxed),
    );
    kv(
        out,
        "backend.errors",
        volume.backend_errors.load(Ordering::Relaxed),
    );
    emit_latency(out, "backend", &volume.backend_latency);
}

fn emit_nbd_family(out: &mut String, prefix: &str, family: &Family) {
    for cmd in [0, 1, 2, 3, 5, 6, 7, 8] {
        let name = if cmd == 8 { "other" } else { nbd_op(cmd) };
        writeln!(
            out,
            "{prefix}.{name}.ops {}",
            family.ops[cmd as usize].load(Ordering::Relaxed)
        )
        .unwrap();
    }
    writeln!(
        out,
        "{prefix}.read.bytes {}",
        family.bytes_read.load(Ordering::Relaxed)
    )
    .unwrap();
    writeln!(
        out,
        "{prefix}.write.bytes {}",
        family.bytes_written.load(Ordering::Relaxed)
    )
    .unwrap();
    writeln!(
        out,
        "{prefix}.errors {}",
        family.errors.load(Ordering::Relaxed)
    )
    .unwrap();
    writeln!(out, "{prefix}.slow {}", family.slow.load(Ordering::Relaxed)).unwrap();
    emit_latency(out, prefix, &family.latency);
}

fn emit_backend_family(out: &mut String, prefix: &str, family: &Family) {
    for op in [
        BackendOp::Read,
        BackendOp::Write,
        BackendOp::Flush,
        BackendOp::Zero,
        BackendOp::Extents,
    ] {
        writeln!(
            out,
            "{prefix}.{}.ops {}",
            op.name(),
            family.ops[op.index()].load(Ordering::Relaxed)
        )
        .unwrap();
    }
    writeln!(
        out,
        "{prefix}.read.bytes {}",
        family.bytes_read.load(Ordering::Relaxed)
    )
    .unwrap();
    writeln!(
        out,
        "{prefix}.write.bytes {}",
        family.bytes_written.load(Ordering::Relaxed)
    )
    .unwrap();
    writeln!(
        out,
        "{prefix}.errors {}",
        family.errors.load(Ordering::Relaxed)
    )
    .unwrap();
    emit_latency(out, prefix, &family.latency);
}

fn emit_latency(out: &mut String, prefix: &str, buckets: &[AtomicU64; 5]) {
    for (name, cell) in stats::LATENCY.iter().zip(buckets.iter()) {
        writeln!(
            out,
            "{prefix}.latency.{name} {}",
            cell.load(Ordering::Relaxed)
        )
        .unwrap();
    }
}

fn kv(out: &mut String, key: &str, value: u64) {
    writeln!(out, "{key} {value}").unwrap();
}

fn counter(out: &mut String, name: &str, value: u64) {
    out.push_str("# TYPE ");
    out.push_str(name);
    out.push_str(" counter\n");
    out.push_str(name);
    out.push(' ');
    out.push_str(&value.to_string());
    out.push('\n');
}

fn gauge(out: &mut String, name: &str, value: u64) {
    out.push_str("# TYPE ");
    out.push_str(name);
    out.push_str(" gauge\n");
    out.push_str(name);
    out.push(' ');
    out.push_str(&value.to_string());
    out.push('\n');
}

fn counter_label(out: &mut String, name: &str, label: &str, label_value: &str, value: u64) {
    out.push_str(name);
    out.push('{');
    out.push_str(label);
    out.push_str("=\"");
    out.push_str(label_value);
    out.push_str("\"} ");
    out.push_str(&value.to_string());
    out.push('\n');
}

fn latency(out: &mut String, name: &str, buckets: &[AtomicU64; 5]) {
    const BOUNDS: [&str; 5] = ["0.0001", "0.001", "0.01", "0.1", "+Inf"];
    out.push_str("# TYPE ");
    out.push_str(name);
    out.push_str(" histogram\n");
    let mut cumulative = 0u64;
    for (bound, cell) in BOUNDS.iter().zip(buckets.iter()) {
        cumulative += cell.load(Ordering::Relaxed);
        out.push_str(name);
        out.push_str("_bucket{le=\"");
        out.push_str(bound);
        out.push_str("\"} ");
        out.push_str(&cumulative.to_string());
        out.push('\n');
    }
    out.push_str(name);
    out.push_str("_count ");
    out.push_str(&cumulative.to_string());
    out.push('\n');
}

pub struct MetricsServer {
    addr: std::net::SocketAddr,
    stop: std::sync::Arc<AtomicBool>,
    handle: Option<std::thread::JoinHandle<()>>,
}

impl MetricsServer {
    pub fn start(addr: std::net::SocketAddr) -> io::Result<Self> {
        let listener = std::net::TcpListener::bind(addr)?;
        listener.set_nonblocking(true)?;
        let bound = listener.local_addr()?;
        let stop = std::sync::Arc::new(AtomicBool::new(false));
        let stop_flag = std::sync::Arc::clone(&stop);
        let handle = std::thread::Builder::new()
            .name("cubestor-metrics".into())
            .spawn(move || {
                use std::io::Read as _;
                while !stop_flag.load(Ordering::Acquire) {
                    let mut stream = match listener.accept() {
                        Ok((stream, _)) => stream,
                        Err(err) if err.kind() == io::ErrorKind::WouldBlock => {
                            std::thread::sleep(Duration::from_millis(50));
                            continue;
                        }
                        Err(_) => {
                            std::thread::sleep(Duration::from_millis(50));
                            continue;
                        }
                    };
                    let _ = stream.set_nonblocking(false);
                    let _ = stream.set_read_timeout(Some(Duration::from_secs(2)));
                    let _ = stream.set_write_timeout(Some(Duration::from_secs(2)));
                    let mut req = [0u8; 512];
                    let n = stream.read(&mut req).unwrap_or(0);
                    let first_line = std::str::from_utf8(&req[..n])
                        .ok()
                        .and_then(|s| s.lines().next())
                        .unwrap_or("");
                    let path = first_line.split_whitespace().nth(1).unwrap_or("");
                    if path == "/metrics" || path.starts_with("/metrics?") {
                        let body = render();
                        let header = format!(
                            "HTTP/1.1 200 OK\r\nContent-Type: text/plain; version=0.0.4; charset=utf-8\r\nContent-Length: {}\r\nConnection: close\r\n\r\n",
                            body.len()
                        );
                        let _ = stream.write_all(header.as_bytes());
                        let _ = stream.write_all(body.as_bytes());
                    } else {
                        let _ = stream.write_all(
                            b"HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
                        );
                    }
                }
            })?;
        Ok(Self {
            addr: bound,
            stop,
            handle: Some(handle),
        })
    }

    pub fn local_addr(&self) -> std::net::SocketAddr {
        self.addr
    }
}

impl Drop for MetricsServer {
    fn drop(&mut self) {
        self.stop.store(true, Ordering::Release);
        if let Some(handle) = self.handle.take() {
            let _ = handle.join();
        }
    }
}

pub fn refresh_stats() {
    let Some(path) = STATS_PATH.get() else {
        return;
    };
    if let Err(err) = write_stats(path) {
        warn(format_args!("write stats {}: {err}", path.display()));
    }
}

pub fn log_snapshot() {
    info(format_args!("metrics\n{}", render()));
    refresh_stats();
}

fn stats_tmp_path(path: &Path) -> PathBuf {
    static SEQ: AtomicU64 = AtomicU64::new(0);
    let seq = SEQ.fetch_add(1, Ordering::Relaxed);
    let mut tmp = path.as_os_str().to_os_string();
    tmp.push(format!(".tmp.{}.{seq}", std::process::id()));
    PathBuf::from(tmp)
}

fn write_stats(path: &Path) -> io::Result<()> {
    let tmp = stats_tmp_path(path);
    let text = render();
    if let Err(err) = fs::write(&tmp, text) {
        let _ = fs::remove_file(&tmp);
        return Err(err);
    }
    if let Err(err) = fs::rename(&tmp, path) {
        let _ = fs::remove_file(&tmp);
        return Err(err);
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn log_file_reopens_after_the_path_is_replaced() {
        let dir = std::env::temp_dir().join(format!(
            "cubestor-log-rotate-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap_or_default()
                .as_nanos()
        ));
        fs::create_dir_all(&dir).unwrap();
        let path = dir.join("cubestord.log");
        let mut log_file = LogFile {
            path: path.clone(),
            file: open_append(&path).unwrap(),
            last_check: std::time::Instant::now(),
        };
        writeln!(log_file.file, "first").unwrap();
        let rotated = dir.join("cubestord.log.1");
        fs::rename(&path, &rotated).unwrap();
        refresh_log(&mut log_file);
        writeln!(log_file.file, "second").unwrap();
        log_file.file.sync_all().unwrap();
        let old = fs::read_to_string(&rotated).unwrap();
        let new = fs::read_to_string(&path).unwrap();
        assert!(old.contains("first"), "{old}");
        assert!(!old.contains("second"), "{old}");
        assert!(new.contains("second"), "{new}");
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn levels_parse() {
        assert_eq!(parse_level("debug").unwrap(), Level::Debug);
        assert_eq!(parse_level("WARN").unwrap(), Level::Warn);
        assert!(parse_level("loud").is_err());
    }

    #[test]
    fn frontend_log_sampling_preserves_errors_outliers_and_metrics() {
        // Isolate the process-wide levels, counters and log windows from other tests.
        const CHILD: &str = "CUBESTOR_TEST_FRONTEND_LOG_CHILD";
        const TEST_NAME: &str =
            "observe::tests::frontend_log_sampling_preserves_errors_outliers_and_metrics";
        if std::env::var_os(CHILD).is_none() {
            let output = std::process::Command::new(std::env::current_exe().unwrap())
                .args(["--exact", TEST_NAME, "--nocapture"])
                .env(CHILD, "1")
                .output()
                .unwrap();
            let log = String::from_utf8(output.stderr).unwrap();
            assert!(output.status.success(), "{log}");
            assert_eq!(log.matches("slow nvme flush").count(), 4, "{log}");
            assert!(log.contains("errno 5"), "{log}");
            assert!(log.contains("1000000us errno 0"), "{log}");
            assert_eq!(log.matches("slow ublk flush").count(), 1, "{log}");
            assert_eq!(log.matches("slow nbd flush").count(), 1, "{log}");
            assert_eq!(
                log.matches("nvme handshake failed: first").count(),
                2,
                "{log}"
            );
            assert!(log.contains("nvme handshake failed: second"), "{log}");
            assert!(log.contains("nbd handshake failed: first"), "{log}");
            return;
        }

        set_metrics_enabled(true);
        let a = stats::volume_stats("a");
        let b = stats::volume_stats("b");
        for volume in [&a, &b] {
            record_frontend("nvme", volume, 2, 0, 0, SLOW, 0);
            record_frontend("ublk", volume, 2, 0, 0, SLOW, 0);
            record_nbd(volume, 3, 0, 0, SLOW, 0);
            handshake_failed("nvme", &io::Error::other("first"));
            assert_eq!(volume.frontend_slow.load(Ordering::Relaxed), 3);
        }
        record_frontend("nvme", &a, 2, 0, 0, SLOW, libc::EIO);
        record_frontend("nvme", &a, 2, 0, 0, Duration::from_secs(1), 0);
        handshake_failed("nvme", &io::Error::other("second"));
        handshake_failed("nbd", &io::Error::other("first"));
        set_level(Level::Debug);
        record_frontend("nvme", &b, 2, 0, 0, SLOW, 0);
        handshake_failed("nvme", &io::Error::other("first"));
    }

    #[test]
    fn render_contains_backend_and_nbd_series() {
        set_metrics_enabled(true);
        record_nbd(
            stats::volume_stats("vol").as_ref(),
            0,
            0,
            4096,
            Duration::from_micros(50),
            0,
        );
        let text = render();
        assert!(text.contains("cubestor_nbd_requests_total{op=\"read\"} "));
        assert!(text.contains("cubestor_nbd_request_latency_seconds_bucket{le=\"0.0001\"} "));
        assert!(text.contains("cubestor_backend_ops_total{op=\"read\"}"));
    }

    #[test]
    fn metrics_http_server_serves_prometheus_text() {
        use std::io::Read as _;
        let srv = MetricsServer::start("127.0.0.1:0".parse().unwrap()).unwrap();
        let mut conn = std::net::TcpStream::connect(srv.local_addr()).unwrap();
        conn.write_all(b"GET /metrics HTTP/1.1\r\nHost: localhost\r\n\r\n")
            .unwrap();
        let mut resp = String::new();
        conn.read_to_string(&mut resp).unwrap();
        assert!(resp.starts_with("HTTP/1.1 200 OK\r\n"), "{resp}");
        assert!(resp.contains("cubestor_nbd_connections_current "), "{resp}");
    }

    #[test]
    fn repeated_backend_warnings_are_throttled() {
        let export = format!("throttle-{}", std::process::id());
        let interval = Duration::from_secs(60);
        assert_eq!(
            backend_failure_suppressed(&export, "read", 9, interval),
            Some(0)
        );
        assert_eq!(
            backend_failure_suppressed(&export, "read", 9, interval),
            None
        );
        assert_eq!(
            backend_failure_suppressed(&export, "read", 9, interval),
            None
        );
        assert_eq!(
            backend_failure_suppressed(&export, "write", 9, interval),
            Some(0)
        );
    }

    #[test]
    fn backend_failure_levels_and_suppressed_counts() {
        for errno in [
            libc::EINVAL,
            libc::EROFS,
            libc::ENOSPC,
            libc::EPERM,
            libc::EBUSY,
            libc::ENOTSUP,
        ] {
            assert_eq!(backend_failure_level(errno), Level::Info);
        }
        assert_eq!(backend_failure_level(libc::EIO), Level::Warn);

        let mut slots = Vec::new();
        let interval = Duration::from_secs(1);
        let t0 = Instant::now();
        let mut hit = |export, op, errno, ms| {
            check_log_slot(
                &mut slots,
                LOG_SLOT_CAP,
                export,
                op,
                errno,
                interval,
                t0 + Duration::from_millis(ms),
            )
        };

        assert_eq!(hit("vol-a", "write", libc::ENOSPC, 0), Some(0));
        assert_eq!(hit("vol-a", "write", libc::ENOSPC, 200), None);
        assert_eq!(hit("vol-a", "write", libc::ENOSPC, 500), None);
        assert_eq!(hit("vol-a", "write", libc::EROFS, 500), Some(0));
        assert_eq!(hit("vol-a", "write", libc::EROFS, 800), None);
        assert_eq!(hit("vol-a", "write", libc::ENOSPC, 1000), Some(2));
        assert_eq!(hit("vol-a", "write", libc::EROFS, 1500), Some(1));
    }

    #[test]
    fn failure_slot_eviction_and_expiry_preserve_active_windows() {
        let interval = Duration::from_secs(1);
        let t0 = Instant::now();

        // Full of active slots: evict only the oldest (vol-a); keep vol-b..vol-d intact.
        let mut slots = Vec::new();
        let mut hit = |exp, ms| {
            check_log_slot(
                &mut slots,
                3,
                exp,
                "write",
                libc::ENOSPC,
                interval,
                t0 + Duration::from_millis(ms),
            )
        };
        assert_eq!(hit("vol-a", 0), Some(0));
        assert_eq!(hit("vol-b", 100), Some(0));
        assert_eq!(hit("vol-c", 200), Some(0));
        assert_eq!(hit("vol-b", 250), None);
        assert_eq!(hit("vol-d", 300), Some(0));
        assert_eq!(hit("vol-b", 350), None);
        assert_eq!(hit("vol-c", 360), None);
        assert_eq!(hit("vol-d", 370), None);
        assert_eq!(hit("vol-b", 1100), Some(2));
        assert_eq!(slots.len(), 3);
        assert!(!slots.iter().any(|slot| slot.key == "vol-a"));

        // Expired slots are purged before evicting any active slot.
        let mut slots = Vec::new();
        let mut hit = |exp, ms| {
            check_log_slot(
                &mut slots,
                3,
                exp,
                "read",
                libc::EIO,
                interval,
                t0 + Duration::from_millis(ms),
            )
        };
        assert_eq!(hit("exp-1", 0), Some(0));
        assert_eq!(hit("exp-2", 50), Some(0));
        assert_eq!(hit("active", 700), Some(0));
        assert_eq!(hit("active", 800), None);
        assert_eq!(hit("fresh", 1100), Some(0));
        assert_eq!(hit("active", 1200), None);
        assert_eq!(hit("active", 1700), Some(2));
        assert_eq!(slots.len(), 2);
        assert!(slots.iter().any(|slot| slot.key == "active"));
        assert!(slots.iter().any(|slot| slot.key == "fresh"));
    }

    #[test]
    fn control_snapshot_formats_active_and_idle_volumes() {
        let active_name = format!("observe-active-{}", std::process::id());
        let closed_name = format!("observe-closed-{}", std::process::id());
        let missing_name = format!("observe-missing-{}", std::process::id());

        let active = stats::volume_stats(&active_name);
        active.session_open();
        active.opens.store(7, Ordering::Relaxed);
        for (i, slot) in active.frontend_ops.iter().enumerate() {
            slot.store((i + 1) as u64, Ordering::Relaxed);
        }
        active.frontend_read_bytes.store(4096, Ordering::Relaxed);
        active.frontend_written_bytes.store(8192, Ordering::Relaxed);
        active.frontend_errors.store(2, Ordering::Relaxed);
        active.frontend_slow.store(3, Ordering::Relaxed);
        for (i, slot) in active.frontend_latency.iter().enumerate() {
            slot.store((i + 10) as u64, Ordering::Relaxed);
        }
        for (i, slot) in active.backend_ops.iter().enumerate() {
            slot.store((i + 20) as u64, Ordering::Relaxed);
        }
        active.backend_read_bytes.store(16384, Ordering::Relaxed);
        active.backend_written_bytes.store(32768, Ordering::Relaxed);
        active.backend_errors.store(4, Ordering::Relaxed);
        for (i, slot) in active.backend_latency.iter().enumerate() {
            slot.store((i + 30) as u64, Ordering::Relaxed);
        }

        let closed = stats::volume_stats(&closed_name);
        closed.session_open();
        closed.frontend_written_bytes.store(4096, Ordering::Relaxed);
        closed.session_close();
        drop(closed);

        let expected_volume = format!(
            "scope export {active_name}\n\
             sessions 1\n\
             opens 7\n\
             frontend.read.ops 1\n\
             frontend.write.ops 2\n\
             frontend.flush.ops 3\n\
             frontend.zero.ops 4\n\
             frontend.other.ops 5\n\
             frontend.read.bytes 4096\n\
             frontend.write.bytes 8192\n\
             frontend.errors 2\n\
             frontend.slow 3\n\
             frontend.latency.lt_100us 10\n\
             frontend.latency.lt_1ms 11\n\
             frontend.latency.lt_10ms 12\n\
             frontend.latency.lt_100ms 13\n\
             frontend.latency.ge_100ms 14\n\
             backend.read.ops 20\n\
             backend.write.ops 21\n\
             backend.flush.ops 22\n\
             backend.zero.ops 23\n\
             backend.extents.ops 24\n\
             backend.read.bytes 16384\n\
             backend.write.bytes 32768\n\
             backend.errors 4\n\
             backend.latency.lt_100us 30\n\
             backend.latency.lt_1ms 31\n\
             backend.latency.lt_10ms 32\n\
             backend.latency.lt_100ms 33\n\
             backend.latency.ge_100ms 34\n"
        );

        let single = control_snapshot(Some(&active_name)).unwrap();
        assert_eq!(single, format!("ok\n{expected_volume}end\n"));

        // Disconnected volume stays inspectable with sessions 0 and cumulative counters preserved.
        let closed_snap = control_snapshot(Some(&closed_name)).unwrap();
        assert!(
            closed_snap.contains(&format!(
                "scope export {closed_name}\nsessions 0\nopens 1\n"
            )),
            "{closed_snap}"
        );
        assert!(
            closed_snap.contains("frontend.write.bytes 4096\n"),
            "{closed_snap}"
        );

        let err = control_snapshot(Some(&missing_name)).unwrap_err();
        assert_eq!(err, format!("no such export {missing_name}"));

        let all = control_snapshot(None).unwrap();
        assert!(all.starts_with("ok\nscope global\n"), "{all}");
        assert!(all.ends_with("end\n"), "{all}");
        for expected_key in [
            "nbd.read.ops ",
            "nbd.other.ops ",
            "nbd.read.bytes ",
            "nbd.write.bytes ",
            "nbd.errors ",
            "nbd.slow ",
            "nbd.latency.lt_100us ",
            "nbd.latency.ge_100ms ",
            "backend.read.ops ",
            "backend.extents.ops ",
            "backend.read.bytes ",
            "backend.write.bytes ",
            "backend.errors ",
            "backend.latency.lt_100us ",
            "backend.latency.ge_100ms ",
        ] {
            assert!(
                all.contains(expected_key),
                "missing {expected_key} in {all}"
            );
        }
        assert!(all.contains(&expected_volume), "{all}");
        assert!(
            all.contains(&format!("scope export {closed_name}\n")),
            "{all}"
        );

        active.session_close();
        drop(active);
        let active_after = control_snapshot(Some(&active_name)).unwrap();
        assert!(
            active_after.contains(&format!(
                "scope export {active_name}\nsessions 0\nopens 7\n"
            )),
            "{active_after}"
        );
    }

    #[test]
    fn write_stats_uses_unique_temp_name_without_clobbering_extensions() {
        let dir = std::env::temp_dir().join(format!(
            "cubestor-write-stats-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap_or_default()
                .as_nanos()
        ));
        fs::create_dir_all(&dir).unwrap();

        let no_ext = dir.join("stats");
        let multi_dot = dir.join("cubestor.stats.txt");
        let dotfile = dir.join(".hidden.stats");
        let sentinel_no_ext = dir.join("stats.tmp");
        let sentinel_multi_dot = dir.join("cubestor.stats.tmp");
        fs::write(&sentinel_no_ext, "sentinel-no-ext").unwrap();
        fs::write(&sentinel_multi_dot, "sentinel-multi-dot").unwrap();

        let tmp1 = stats_tmp_path(&multi_dot);
        let tmp2 = stats_tmp_path(&multi_dot);
        assert_ne!(tmp1, tmp2);
        let prefix = format!("{}.tmp.{}.", multi_dot.display(), std::process::id());
        assert!(tmp1.to_string_lossy().starts_with(&prefix), "{tmp1:?}");
        assert!(tmp2.to_string_lossy().starts_with(&prefix), "{tmp2:?}");

        for target in [&no_ext, &multi_dot, &dotfile] {
            write_stats(target).unwrap();
            let content = fs::read_to_string(target).unwrap();
            assert!(
                content.contains("cubestor_backend_ops_total"),
                "unexpected stats content for {}: {content}",
                target.display()
            );
        }

        // Sibling `*.tmp` files must remain untouched.
        assert_eq!(
            fs::read_to_string(&sentinel_no_ext).unwrap(),
            "sentinel-no-ext"
        );
        assert_eq!(
            fs::read_to_string(&sentinel_multi_dot).unwrap(),
            "sentinel-multi-dot"
        );

        // Rename failure (target is a directory) must clean up its temp file.
        let target_dir = dir.join("stats-as-dir");
        fs::create_dir_all(&target_dir).unwrap();
        assert!(write_stats(&target_dir).is_err());

        // No leftover `*.tmp.<pid>.*` files should remain.
        let pid_marker = format!(".tmp.{}.", std::process::id());
        for entry in fs::read_dir(&dir).unwrap() {
            let name = entry.unwrap().file_name().to_string_lossy().into_owned();
            assert!(
                !name.contains(&pid_marker),
                "leftover temp stats file found: {name}"
            );
        }

        let _ = fs::remove_dir_all(&dir);
    }
}
