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

//! `cubestorcli` — create, clone, sync, inspect, and attach/detach `cubestor` volumes.
//!
//! Supports both `cubenbd` and `nbdkit` servers.

use std::collections::BTreeMap;
use std::env;
use std::ffi::{CStr, CString};
use std::fs;
use std::io::{self, Read, Write};
use std::net::{SocketAddr, TcpStream};
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::os::unix::fs::MetadataExt;
use std::os::unix::net::UnixStream;
use std::path::{Path, PathBuf};
use std::process;
use std::sync::atomic::{AtomicBool, AtomicU32, AtomicU64, Ordering};
use std::sync::{Arc, OnceLock};
use std::thread;
use std::time::Duration;

use cubestor::backend::overlay::format::{
    align4096, alloc_page_count, alloc_page_for_block, alloc_set, alloc_test, apply_local_header,
    bitmap_bytes, cache_policy_name, chunk_alloc_bitmap_begin, chunk_crc_begin, chunk_data_begin,
    chunk_delta_bitmap_begin, chunk_map_begin, chunk_meta_begin, crc32c, crc32c_zero_page,
    crc_bytes, cubestor_block as block_index, cubestor_is_block as is_block,
    cubestor_is_cached as is_cached, data_alignment, decode_u32s, encode_u32s, format_local_flags,
    header_load, local_header_update, local_header_written, map_bytes, new_volume_uuid,
    overlay_pair_mismatch, overlay_pair_structural_mismatch, parse_size, patch_u32, patch_u64,
    set_global_flag, set_name, store_crc32c, unix_time, valid_block_size,
    valid_export_name as valid_name, volume_image_len, CacheTemplate,
    CubestorInfo as CubestorHeader, CUBESTOR_ABSENT, CUBESTOR_BLOCK_SIZE, CUBESTOR_FROM_SHARED,
    CUBESTOR_G_F_FULL, CUBESTOR_HEADER_SIZE, CUBESTOR_ID_HASH_LEN, CUBESTOR_L_F_DELTA,
    CUBESTOR_L_F_FALLBACK, CUBESTOR_L_F_FOLLOW, CUBESTOR_L_F_READONLY, CUBESTOR_L_F_RECLAIMABLE,
    CUBESTOR_L_F_WRITE_ERROR_SEEN, CUBESTOR_L_INCOMPAT_BLOCK_REMAP, CUBESTOR_MAGIC,
    CUBESTOR_MAX_BLOCK_SIZE, CUBESTOR_MIN_BLOCK_SIZE, CUBESTOR_OFF_CACHE_POLICY,
    CUBESTOR_OFF_LAST_SYNC_TIME, CUBESTOR_OFF_MAGIC, CUBESTOR_OFF_PRIORITY, CUBESTOR_SYNC_SYNCED,
    CUBESTOR_SYNC_UNSYNCED, CUBESTOR_ZERO, IMPORT_PREFIX, PREPARE_PREFIX,
};
use cubestor::backend::overlay::shared::{
    read_volume_header, volume_read, volume_write, DirectoryShared, SharedStore, SharedVolume,
};
use cubestor::backend::overlay::{
    persist_write_error, LocalCacheOptions, LocalCachePolicy, LocalFlagsLock, WriteBehindConfig,
};
use cubestor::bindings::{self, DeviceBinding};
use cubestor::core::WriteCheck;
use cubestor::frontend::nbd::protocol::{
    read_msg_or_eof, write_all_intr, NBD_CMD_DISC, NBD_CMD_FLUSH, NBD_FLAG_CAN_MULTI_CONN,
    NBD_FLAG_C_FIXED_NEWSTYLE, NBD_FLAG_C_NO_ZEROES, NBD_FLAG_HAS_FLAGS, NBD_FLAG_READ_ONLY,
    NBD_FLAG_SEND_FLUSH, NBD_INFO_BLOCK_SIZE, NBD_INFO_EXPORT, NBD_MAGIC, NBD_NEW_VERSION,
    NBD_OPT_GO, NBD_REP_ACK, NBD_REP_ERR_INVALID, NBD_REP_ERR_PLATFORM, NBD_REP_ERR_POLICY,
    NBD_REP_ERR_UNKNOWN, NBD_REP_ERR_UNSUP, NBD_REP_INFO, NBD_REP_MAGIC, NBD_REQUEST_MAGIC,
    NBD_SIMPLE_REPLY_MAGIC,
};
use cubestor::frontend::{
    default_worker_threads, max_io_queues_for, online_cpus, DEFAULT_FRONTEND_IO_QUEUES,
    MAX_FRONTEND_IO_QUEUES,
};
use cubestor::io_util::{
    fdatasync_fd, fstat_fd, fsync_dir, fsync_fd, ftruncate_fd, load_alloc_bitmap, load_delta,
    load_map_at, lock_file_ex, lock_file_try, lock_file_try_shared, next_file_extent, open_path,
    pread_full, punch_hole_or_zero, pwrite_full, read_header, store_map_at, FileExtentKind,
};
use cubestor::ratelimit::DirectionLimit;
use cubestor::{Error, ErrorCode};

// Linux block ioctl BLKROSET (_IO(0x12, 93)).
const BLKROSET: libc::c_ulong = 0x125d;
const NBD_BIND_DIR: &str = cubestor::frontend::nbd::BIND_DIR;

const OP_COPY_FILE_RANGE: usize = 0;
const OP_READ_WRITE: usize = 1;
const OP_FSYNC: usize = 2;
const OP_FLOCK: usize = 3;
const OP_N: usize = 6;

const OP_NAMES: [&str; OP_N] = [
    "copy_file_range",
    "read/write",
    "fsync",
    "flock",
    "rename",
    "page-copy",
];

static DEBUG_ON: AtomicBool = AtomicBool::new(false);
static QUIET_ON: AtomicBool = AtomicBool::new(false);
static DIFF_MODE: AtomicBool = AtomicBool::new(false);
static ERROR_FORMAT_JSON: AtomicBool = AtomicBool::new(false);
static CLI_COMMAND: OnceLock<String> = OnceLock::new();

macro_rules! say {
    ($($arg:tt)*) => {{
        if !QUIET_ON.load(Ordering::Relaxed) {
            println!($($arg)*);
        }
    }};
}

enum StoredBackend {
    Overlay {
        local: String,
        shared: String,
        plugin: String,
        plugin_config: String,
        grpc: String,
    },
    Local {
        dir: String,
    },
}

#[derive(Clone)]
enum ConfiguredFrontend {
    Nbd { io_queues: u16 },
    Nvme { listen: String, io_queues: u16 },
    Ublk { listen: String, io_queues: u16 },
}

struct ToolConfig {
    #[cfg_attr(not(test), allow(dead_code))]
    config_path: String,
    backend: StoredBackend,
    socket: String,
    control: String,
    frontend: ConfiguredFrontend,
    threads: usize,
    sync_iops: u64,
    sync_bandwidth: u64,
    reclaim: cubestor::backend::overlay::reclaim::ReclaimSettings,
    follow_enabled: bool,
    local_block_remap: bool,
}

static TOOL_CONFIG: OnceLock<ToolConfig> = OnceLock::new();
static CLI_FRONTEND: OnceLock<String> = OnceLock::new();

#[derive(Clone, Copy, PartialEq, Eq)]
enum FrontendKind {
    Nbd,
    Nvme,
    Ublk,
}

fn parse_frontend_kind(value: &str) -> FrontendKind {
    match value {
        "nbd" => FrontendKind::Nbd,
        "nvme" => FrontendKind::Nvme,
        "ublk" => FrontendKind::Ublk,
        other => die(format!("unknown frontend '{other}'")),
    }
}

fn resolve_frontend() -> FrontendKind {
    if let Some(value) = CLI_FRONTEND.get() {
        return parse_frontend_kind(value);
    }
    if let Some(cfg) = tool_config() {
        return match &cfg.frontend {
            ConfiguredFrontend::Nbd { .. } => FrontendKind::Nbd,
            ConfiguredFrontend::Nvme { .. } => FrontendKind::Nvme,
            ConfiguredFrontend::Ublk { .. } => FrontendKind::Ublk,
        };
    }
    match env::var("CUBESTOR_FRONTEND") {
        Ok(value) if !value.is_empty() => parse_frontend_kind(&value),
        _ => FrontendKind::Nvme,
    }
}

fn include_nbd_kernel_devices(listen: Option<&str>) -> bool {
    listen.is_some() || resolve_frontend() == FrontendKind::Nbd || default_socket().is_some()
}

fn default_nvme_listen() -> Option<String> {
    if let Some(cfg) = tool_config() {
        if let ConfiguredFrontend::Nvme { listen, .. } = &cfg.frontend {
            if !listen.is_empty() {
                return Some(listen.clone());
            }
        }
    }
    match (env::var("nvme_addr"), env::var("nvme_port")) {
        (Ok(addr), Ok(port)) if !addr.is_empty() && !port.is_empty() => {
            Some(format!("{addr}:{port}"))
        }
        _ => None,
    }
}

fn default_ublk_listen() -> Option<String> {
    if let Some(cfg) = tool_config() {
        if let ConfiguredFrontend::Ublk { listen, .. } = &cfg.frontend {
            if !listen.is_empty() {
                return Some(listen.clone());
            }
        }
    }
    match (env::var("ublk_addr"), env::var("ublk_port")) {
        (Ok(addr), Ok(port)) if !addr.is_empty() && !port.is_empty() => {
            Some(format!("{addr}:{port}"))
        }
        _ => None,
    }
}

fn default_io_queues(kind: FrontendKind) -> u16 {
    if let Some(cfg) = tool_config() {
        match (kind, &cfg.frontend) {
            (FrontendKind::Nbd, ConfiguredFrontend::Nbd { io_queues })
            | (FrontendKind::Nvme, ConfiguredFrontend::Nvme { io_queues, .. })
            | (FrontendKind::Ublk, ConfiguredFrontend::Ublk { io_queues, .. }) => {
                return *io_queues
            }
            _ => {}
        }
    }
    DEFAULT_FRONTEND_IO_QUEUES
}

fn effective_worker_threads() -> usize {
    tool_config()
        .map(|cfg| cfg.threads)
        .unwrap_or_else(default_worker_threads)
}

fn parse_io_queues_opt(flag: &str, raw: &str) -> u16 {
    parse_ublk_u16_opt(flag, raw, 1, MAX_FRONTEND_IO_QUEUES)
}

fn resolve_effective_io_queues(
    requested: Option<u16>,
    default_queues: u16,
    cpus: usize,
    worker_threads: usize,
) -> u16 {
    let want = requested.unwrap_or(default_queues);
    let max_queues = max_io_queues_for(cpus, worker_threads);
    want.clamp(1, max_queues)
}

fn resolve_nbd_multi_conn_queues(
    want_queues: u16,
    explicit: bool,
    eflags: u16,
) -> Result<u16, &'static str> {
    if want_queues <= 1 {
        return Ok(1);
    }
    if (eflags & NBD_FLAG_CAN_MULTI_CONN) != 0 {
        return Ok(want_queues);
    }
    if explicit {
        return Err(
            "nbd server does not advertise NBD_FLAG_CAN_MULTI_CONN; cannot attach with --io-queues > 1",
        );
    }
    Ok(1)
}

fn nbd_multi_conn_metadata_matches(
    first: (u64, u16, u32, Option<u32>),
    extra: (u64, u16, u32, Option<u32>),
) -> bool {
    first == extra
}

#[derive(Clone, Copy)]
enum DirFamily {
    Image,
    Local,
}

fn tool_config() -> Option<&'static ToolConfig> {
    TOOL_CONFIG.get()
}

fn require_backend(expected: &str) {
    let Some(cfg) = tool_config() else {
        return;
    };
    let actual = match cfg.backend {
        StoredBackend::Overlay { .. } => "overlay",
        StoredBackend::Local { .. } => "local",
    };
    if actual != expected {
        die(format!(
            "--config selects {actual} backend; use {actual} commands"
        ));
    }
}

fn pick<'a>(given: Option<&'a str>, fallback: Option<&'static str>) -> Option<&'a str> {
    match given {
        Some(v) => Some(v),
        None => fallback,
    }
}

fn default_local() -> Option<&'static str> {
    match &tool_config()?.backend {
        StoredBackend::Overlay { local, .. } => Some(local.as_str()),
        StoredBackend::Local { .. } => None,
    }
}

fn default_shared() -> Option<&'static str> {
    match &tool_config()?.backend {
        StoredBackend::Overlay { shared, .. } if !shared.is_empty() => Some(shared.as_str()),
        _ => None,
    }
}

fn default_local_block_remap() -> bool {
    tool_config().is_none_or(|cfg| cfg.local_block_remap)
}

fn configured_shared_plugin() -> Option<(&'static str, &'static str)> {
    match &tool_config()?.backend {
        StoredBackend::Overlay {
            plugin,
            plugin_config,
            ..
        } if !plugin.is_empty() => Some((plugin.as_str(), plugin_config.as_str())),
        _ => None,
    }
}

fn configured_shared_grpc() -> Option<&'static str> {
    match &tool_config()?.backend {
        StoredBackend::Overlay { grpc, .. } if !grpc.is_empty() => Some(grpc.as_str()),
        _ => None,
    }
}

fn nonempty(value: Option<&str>) -> Option<&str> {
    value.filter(|text| !text.is_empty())
}

enum SharedEnd {
    Directory(String),
    Store(Arc<dyn SharedStore>, String),
}

fn shared_label(shared: &SharedEnd) -> &str {
    match shared {
        SharedEnd::Directory(dir) => dir,
        SharedEnd::Store(_, label) => label,
    }
}

fn open_configured_store() -> SharedEnd {
    if let Some((path, config)) = configured_shared_plugin() {
        let store = cubestor::plugins::shared_plugin::load_shared_plugin(Path::new(path), config)
            .unwrap_or_else(|error| die_errno(error.errno, format!("load shared plugin: {error}")));
        return SharedEnd::Store(store, config.to_string());
    }
    if let Some(endpoint) = configured_shared_grpc() {
        let store =
            cubestor::plugins::shared_grpc::connect_shared_grpc(endpoint).unwrap_or_else(|error| {
                die_errno(
                    error.errno,
                    format!("connect shared grpc {endpoint}: {error}"),
                )
            });
        return SharedEnd::Store(store, endpoint.to_string());
    }
    die("shared store is not configured");
}

fn resolve_shared(explicit: Option<&str>) -> Option<SharedEnd> {
    if let Some(dir) = nonempty(explicit).or_else(|| nonempty(default_shared())) {
        return Some(SharedEnd::Directory(dir.to_string()));
    }
    if configured_shared_plugin().is_some() || configured_shared_grpc().is_some() {
        return Some(open_configured_store());
    }
    None
}

fn shared_same_as_local(local: &str, shared: &SharedEnd) -> bool {
    let label = shared_label(shared);
    Path::new(label).is_dir() && same_directory(local, label)
}

fn store_error(prefix: &str, mut error: Error) -> Error {
    if error.errno == libc::EEXIST {
        error.message = format!("{prefix} already exists");
        if error.code.is_none() {
            error.code = Some(ErrorCode::VolumeAlreadyExists);
        }
    } else if error.errno == libc::ENOENT {
        error.message = format!("{prefix}: not found");
    } else {
        error.message = format!("{prefix}: {}", error.message);
    }
    error
}

fn store_open_error(prefix: &str, error: Error) -> Error {
    let mut err = store_error(prefix, error);
    if err.errno == libc::ENOENT && err.code.is_none() {
        err.code = Some(ErrorCode::VolumeNotFound);
    }
    err
}

fn store_source_error(prefix: &str, error: Error) -> Error {
    let mut err = store_error(prefix, error);
    if err.errno == libc::ENOENT && err.code.is_none() {
        err.code = Some(ErrorCode::SourceNotFound);
    }
    err
}

fn default_local_backend_dir() -> Option<&'static str> {
    match &tool_config()?.backend {
        StoredBackend::Local { dir } => Some(dir.as_str()),
        StoredBackend::Overlay { .. } => None,
    }
}

fn default_data_dir() -> Option<&'static str> {
    match &tool_config()?.backend {
        StoredBackend::Overlay { local, .. } => Some(local.as_str()),
        StoredBackend::Local { dir } => Some(dir.as_str()),
    }
}

fn default_plugin() -> Option<&'static str> {
    match &tool_config()?.backend {
        StoredBackend::Overlay { .. } => Some("cubestor"),
        StoredBackend::Local { .. } => Some("local"),
    }
}

fn nbd_config_endpoint(nbd: &cubestor::config::NbdConfig) -> String {
    nbd.listen.to_string()
}

fn control_config_endpoint(control: &Option<cubestor::control::ListenAddr>, data: &str) -> String {
    if let Some(addr) = control {
        return addr.to_string_lossy();
    }
    cubestor::control::default_control_for_endpoint(data)
        .map(|addr| addr.to_string_lossy())
        .unwrap_or_default()
}

fn default_socket() -> Option<&'static str> {
    let socket = tool_config()?.socket.as_str();
    if socket.is_empty() || socket == "-" {
        None
    } else {
        Some(socket)
    }
}

fn default_frontend_listen() -> Option<&'static str> {
    let cfg = tool_config()?;
    let listen = match &cfg.frontend {
        ConfiguredFrontend::Nbd { .. } => cfg.socket.as_str(),
        ConfiguredFrontend::Nvme { listen, .. } => listen.as_str(),
        ConfiguredFrontend::Ublk { listen, .. } => listen.as_str(),
    };
    if listen.is_empty() || listen == "-" {
        None
    } else {
        Some(listen)
    }
}

fn default_control() -> Option<&'static str> {
    let control = tool_config()?.control.as_str();
    if control.is_empty() || control == "-" {
        None
    } else {
        Some(control)
    }
}

fn default_create_dir(family: DirFamily) -> Option<&'static str> {
    match (family, &tool_config()?.backend) {
        (DirFamily::Local, StoredBackend::Local { dir }) => Some(dir.as_str()),
        (DirFamily::Image, StoredBackend::Overlay { shared, .. }) => Some(shared.as_str()),
        (DirFamily::Local, StoredBackend::Overlay { .. }) => None,
        (DirFamily::Image, StoredBackend::Local { .. }) => None,
    }
}

fn default_named_dir(name: &str, family: DirFamily) -> Option<&'static str> {
    let cfg = tool_config()?;
    match (family, &cfg.backend) {
        (DirFamily::Local, StoredBackend::Local { dir }) => Some(dir.as_str()),
        (DirFamily::Image, StoredBackend::Overlay { local, shared, .. }) => {
            let local_path = path_join_str(local, name);
            if Path::new(&local_path).exists() {
                Some(local.as_str())
            } else {
                Some(shared.as_str())
            }
        }
        (DirFamily::Local, StoredBackend::Overlay { .. }) => None,
        (DirFamily::Image, StoredBackend::Local { .. }) => None,
    }
}

static DEBUG_T0: AtomicU64 = AtomicU64::new(0);
static OP_NS: [AtomicU64; OP_N] = [
    AtomicU64::new(0),
    AtomicU64::new(0),
    AtomicU64::new(0),
    AtomicU64::new(0),
    AtomicU64::new(0),
    AtomicU64::new(0),
];
static OP_CALLS: [AtomicU32; OP_N] = [
    AtomicU32::new(0),
    AtomicU32::new(0),
    AtomicU32::new(0),
    AtomicU32::new(0),
    AtomicU32::new(0),
    AtomicU32::new(0),
];
#[inline]
fn mono_ns() -> u64 {
    let mut ts = libc::timespec {
        tv_sec: 0,
        tv_nsec: 0,
    };
    // SAFETY: `&mut ts` is a valid `libc::timespec` pointer.
    if unsafe { libc::clock_gettime(libc::CLOCK_MONOTONIC, &mut ts) } == -1 {
        0
    } else {
        (ts.tv_sec as u64) * 1_000_000_000 + (ts.tv_nsec as u64)
    }
}

/// Bound polling after a delete request, not the sysfs write itself. A concurrent
/// detach may still be removing namespaces. Match NBD's 30s wait_device_free.
const NVME_DISCONNECT_TIMEOUT_NS: u64 = 30_000_000_000;

#[inline]
fn debug_start() -> u64 {
    if DEBUG_ON.load(Ordering::Relaxed) {
        mono_ns()
    } else {
        0
    }
}

#[inline]
fn account(op: usize, start: u64) {
    if start != 0 && DEBUG_ON.load(Ordering::Relaxed) {
        let elapsed = mono_ns().saturating_sub(start);
        OP_NS[op].fetch_add(elapsed, Ordering::Relaxed);
        OP_CALLS[op].fetch_add(1, Ordering::Relaxed);
    }
}

fn debug_report() {
    if !DEBUG_ON.load(Ordering::Relaxed) {
        return;
    }
    eprintln!("cubestorcli: timing");
    for i in 0..OP_N {
        let calls = OP_CALLS[i].load(Ordering::Relaxed);
        if calls == 0 {
            continue;
        }
        let ns = OP_NS[i].load(Ordering::Relaxed);
        eprintln!(
            "  {:<16} {:8} {:10.3} ms",
            OP_NAMES[i],
            calls,
            ns as f64 / 1e6
        );
    }
    let total_ns = mono_ns().saturating_sub(DEBUG_T0.load(Ordering::Relaxed));
    eprintln!(
        "  {:<16}          {:10.3} ms",
        "total",
        total_ns as f64 / 1e6
    );
}

fn context(error: impl Into<Error>, prefix: impl std::fmt::Display) -> Error {
    let mut error = error.into();
    error.message = format!("{prefix}: {error}");
    error
}

// Shells reserve 126..=255 (126/127 command errors, 128+N signal termination).
// Limit encoded failures to 1..=125 (falling back to EIO) so command errors
// never alias success (0) or shell-reserved codes. In diff mode, map EPERM (1)
// to EACCES (13) so exit 1 exclusively means "contents differ" like POSIX diff.
fn errno_status_for(errno: i32, diff_mode: bool) -> i32 {
    let code = match errno {
        1..=125 => errno,
        _ => libc::EIO,
    };
    if diff_mode && code == libc::EPERM {
        libc::EACCES
    } else {
        code
    }
}

fn errno_status(errno: i32) -> i32 {
    errno_status_for(errno, DIFF_MODE.load(Ordering::Relaxed))
}

fn parse_error_format(raw: &str) -> Option<bool> {
    match raw {
        "text" => Some(false),
        "json" => Some(true),
        _ => None,
    }
}

fn detect_command_name(args: &[String]) -> Option<String> {
    let first = args.first()?.as_str();
    if first.starts_with('-') {
        return None;
    }
    match first {
        "local" | "overlay" => args
            .get(1)
            .filter(|s| !s.starts_with('-'))
            .cloned()
            .or_else(|| Some(first.to_string())),
        "list" => match args.get(1).map(String::as_str) {
            Some(sub) if !sub.starts_with('-') => Some(format!("list {sub}")),
            _ => Some("list".to_string()),
        },
        _ => Some(first.to_string()),
    }
}

fn errno_name(errno: i32) -> std::borrow::Cow<'static, str> {
    use std::borrow::Cow;
    let name = match errno {
        libc::EPERM => "EPERM",
        libc::ENOENT => "ENOENT",
        libc::ESRCH => "ESRCH",
        libc::EINTR => "EINTR",
        libc::EIO => "EIO",
        libc::ENXIO => "ENXIO",
        libc::E2BIG => "E2BIG",
        libc::EAGAIN => "EAGAIN",
        libc::ENOMEM => "ENOMEM",
        libc::EACCES => "EACCES",
        libc::EBUSY => "EBUSY",
        libc::EEXIST => "EEXIST",
        libc::EXDEV => "EXDEV",
        libc::ENODEV => "ENODEV",
        libc::ENOTDIR => "ENOTDIR",
        libc::EISDIR => "EISDIR",
        libc::EINVAL => "EINVAL",
        libc::ENFILE => "ENFILE",
        libc::EMFILE => "EMFILE",
        libc::ETXTBSY => "ETXTBSY",
        libc::EFBIG => "EFBIG",
        libc::ENOSPC => "ENOSPC",
        libc::ESPIPE => "ESPIPE",
        libc::EROFS => "EROFS",
        libc::EPIPE => "EPIPE",
        libc::ERANGE => "ERANGE",
        libc::EDEADLK => "EDEADLK",
        libc::ENAMETOOLONG => "ENAMETOOLONG",
        libc::ENOLCK => "ENOLCK",
        libc::ENOSYS => "ENOSYS",
        libc::ENOTEMPTY => "ENOTEMPTY",
        libc::ELOOP => "ELOOP",
        libc::EPROTO => "EPROTO",
        libc::EOVERFLOW => "EOVERFLOW",
        libc::ENOTSUP => "ENOTSUP",
        libc::EADDRINUSE => "EADDRINUSE",
        libc::EADDRNOTAVAIL => "EADDRNOTAVAIL",
        libc::ENETDOWN => "ENETDOWN",
        libc::ENETUNREACH => "ENETUNREACH",
        libc::ECONNABORTED => "ECONNABORTED",
        libc::ECONNRESET => "ECONNRESET",
        libc::ENOBUFS => "ENOBUFS",
        libc::ENOTCONN => "ENOTCONN",
        libc::ETIMEDOUT => "ETIMEDOUT",
        libc::ECONNREFUSED => "ECONNREFUSED",
        libc::EHOSTUNREACH => "EHOSTUNREACH",
        libc::EALREADY => "EALREADY",
        libc::EINPROGRESS => "EINPROGRESS",
        libc::ESTALE => "ESTALE",
        libc::EDQUOT => "EDQUOT",
        libc::ECANCELED => "ECANCELED",
        _ => return Cow::Owned(format!("ERRNO_{errno}")),
    };
    Cow::Borrowed(name)
}

fn json_escape(input: &str) -> String {
    let mut out = String::with_capacity(input.len() + 8);
    for ch in input.chars() {
        match ch {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\u{08}' => out.push_str("\\b"),
            '\u{0c}' => out.push_str("\\f"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            c if (c as u32) < 0x20 => {
                out.push_str(&format!("\\u{:04x}", c as u32));
            }
            c => out.push(c),
        }
    }
    out
}

fn format_error_json(code: ErrorCode, errno: i32, command: Option<&str>, message: &str) -> String {
    let normalized = if errno > 0 { errno } else { libc::EIO };
    let ename = errno_name(normalized);
    let mut out = format!(
        "{{\"version\":1,\"code\":\"{}\",\"errno\":{},\"errno_name\":\"{}\"",
        code.as_str(),
        normalized,
        json_escape(&ename),
    );
    if let Some(cmd) = command.filter(|c| !c.is_empty()) {
        out.push_str(",\"command\":\"");
        out.push_str(&json_escape(cmd));
        out.push('"');
    }
    out.push_str(",\"message\":\"");
    out.push_str(&json_escape(message));
    out.push_str("\"}");
    out
}

// Fallback mapping from errno alone — never inspect error message text, so
// attacker- or user-controlled paths/volume names cannot hijack semantic codes.
// Specific codes (Volume*, SourceNotFound, DeviceNotAttached, MetadataMismatch,
// ReclaimBusy, Config*, etc.) are tagged at the error source.
fn infer_error_code(errno: i32) -> ErrorCode {
    match errno {
        libc::EINVAL => ErrorCode::InvalidArgument,
        libc::ENOENT => ErrorCode::NotFound,
        libc::EEXIST => ErrorCode::AlreadyExists,
        libc::EBUSY => ErrorCode::Busy,
        libc::EACCES | libc::EPERM => ErrorCode::PermissionDenied,
        libc::EROFS => ErrorCode::ReadOnly,
        libc::ENOSPC | libc::EDQUOT => ErrorCode::NoSpace,
        libc::ENOTSUP => ErrorCode::Unsupported,
        libc::ETIMEDOUT => ErrorCode::Timeout,
        libc::ECONNREFUSED
        | libc::ECONNRESET
        | libc::EHOSTUNREACH
        | libc::ENETUNREACH
        | libc::ENOTCONN
        | libc::EPIPE => ErrorCode::DaemonUnavailable,
        _ => ErrorCode::IoError,
    }
}

fn die_coded(code: ErrorCode, errno: i32, msg: impl AsRef<str>) -> ! {
    let text = msg.as_ref();
    if ERROR_FORMAT_JSON.load(Ordering::Relaxed) {
        let cmd = CLI_COMMAND.get().map(String::as_str);
        eprintln!("{}", format_error_json(code, errno, cmd, text));
    } else {
        debug_report();
        eprintln!("cubestorcli: {text}");
    }
    process::exit(errno_status(errno));
}

fn die_errno(errno: i32, msg: impl AsRef<str>) -> ! {
    die_coded(infer_error_code(errno), errno, msg);
}

fn die_error(error: Error) -> ! {
    if let Some(code) = error.code {
        die_coded(code, error.errno, error.message);
    }
    die_errno(error.errno, error.message)
}

// Invalid arguments and configuration have no underlying OS error.
fn die(msg: impl AsRef<str>) -> ! {
    die_coded(ErrorCode::InvalidArgument, libc::EINVAL, msg)
}

fn format_io_error(ctx: impl AsRef<str>, err: &io::Error) -> (i32, String) {
    let raw = err.raw_os_error();
    let msg = if let Some(code) = raw {
        // SAFETY: `cubestorcli` is single-threaded when reporting fatal errors and `strerror` returns a NUL-terminated string.
        let cstr = unsafe { CStr::from_ptr(libc::strerror(code)) };
        format!("{}: {}", ctx.as_ref(), cstr.to_string_lossy())
    } else {
        format!("{}: {err}", ctx.as_ref())
    };
    (raw.unwrap_or(libc::EIO), msg)
}

fn io_error(ctx: impl AsRef<str>, err: io::Error) -> Error {
    let (errno, msg) = format_io_error(ctx, &err);
    Error::new(errno, msg)
}

fn die_io_coded(code: ErrorCode, ctx: impl AsRef<str>, err: io::Error) -> ! {
    let (errno, msg) = format_io_error(ctx, &err);
    die_coded(code, errno, msg)
}

fn die_io(ctx: impl AsRef<str>, err: io::Error) -> ! {
    let (errno, msg) = format_io_error(ctx, &err);
    die_errno(errno, msg)
}

fn io_volume_error(dir: &Path, ctx: impl AsRef<str>, err: io::Error) -> Error {
    let (errno, msg) = format_io_error(ctx, &err);
    if errno == libc::ENOENT && dir.is_dir() {
        return Error::new(errno, msg).with_code(ErrorCode::VolumeNotFound);
    }
    Error::new(errno, msg)
}

fn die_io_volume(dir: &Path, ctx: impl AsRef<str>, err: io::Error) -> ! {
    die_error(io_volume_error(dir, ctx, err))
}

fn need<'a>(args: &'a [String], i: &mut usize) -> &'a str {
    if *i + 1 >= args.len() {
        die(format!("option '{}' needs a value", args[*i]));
    }
    *i += 1;
    &args[*i]
}

fn parse_cache_option(args: &[String], i: &mut usize, cache: &mut LocalCacheOptions) -> bool {
    let mut parts = args[*i].splitn(2, '=');
    let flag = parts.next().unwrap();
    match flag {
        "--local-cache-policy" => {
            let value = parts.next().unwrap_or_else(|| need(args, i));
            cache.policy = Some(if value == "inherit" {
                0
            } else {
                LocalCachePolicy::parse(value).unwrap_or_else(|e| die(format!("{flag}: {e}")))
                    as u32
            });
        }
        "--local-cache-writebehind-threshold" => {
            let value = parts.next().unwrap_or_else(|| need(args, i));
            let bytes =
                parse_size(value).unwrap_or_else(|e| die_errno(e.errno, format!("{flag}: {e}")));
            if bytes != 0 {
                WriteBehindConfig::validate_threshold(bytes)
                    .unwrap_or_else(|e| die(format!("{flag}: {e}")));
            }
            cache.writebehind_threshold = Some(bytes as u32);
        }
        _ => return false,
    }
    true
}

fn parse_priority(raw: &str) -> u32 {
    match raw.parse::<u32>() {
        Ok(value) => value,
        Err(_) => die("priority must be an integer from 0 to 4294967295"),
    }
}

fn parse_volume_type(raw: &str) -> u32 {
    match raw.to_ascii_lowercase().as_str() {
        "temporary" => 0,
        "snapshot" => 10,
        "checkpoint" => 20,
        "template" => 30,
        "image" => 40,
        _ => die("--type must be temporary, snapshot, checkpoint, template, or image"),
    }
}

fn resolve_volume_priority(priority: Option<u32>, volume_type: Option<&str>) -> u32 {
    if priority.is_some() && volume_type.is_some() {
        die("--priority and --type are mutually exclusive");
    }
    if let Some(priority) = priority {
        return priority;
    }
    volume_type.map(parse_volume_type).unwrap_or(0)
}

fn parse_reclaim_level(raw: &str) -> u8 {
    match raw.parse::<u8>() {
        Ok(level) if level <= 2 => level,
        _ => die("reclaim --level must be 0, 1, or 2"),
    }
}

fn parse_nonzero_mib(flag: &str, raw: &str) -> u64 {
    let mb = match raw.parse::<u64>() {
        Ok(value) if value > 0 => value,
        _ => die(format!("{flag} must be a positive integer number of MiB")),
    };
    mb.checked_mul(1024 * 1024)
        .unwrap_or_else(|| die(format!("{flag} is too large")))
}

fn parse_block_size(raw: &str) -> u32 {
    match parse_size(raw) {
        Ok(v) if v <= u32::MAX as u64 && valid_block_size(v as u32) => v as u32,
        _ => die(format!(
            "block size must be a power of two from {CUBESTOR_MIN_BLOCK_SIZE} to {CUBESTOR_MAX_BLOCK_SIZE}"
        )),
    }
}

fn parse_journal_size(raw: &str) -> u64 {
    match parse_size(raw) {
        Ok(v) if v <= u32::MAX as u64 && v % 4096 == 0 => v,
        _ => die("journal size must be a multiple of 4096 and fit in 4 bytes"),
    }
}

fn parse_follow(raw: &str) -> bool {
    match raw {
        "true" => true,
        "false" => false,
        _ => die("--follow must be true or false"),
    }
}

fn check_valid_name(name: &str) {
    if !valid_name(name) {
        die("invalid file name");
    }
}

fn path_join_str(dir: &str, name: &str) -> String {
    format!("{dir}/{name}")
}

fn load_info(fd: RawFd, path: &str) -> CubestorHeader {
    match read_header(fd) {
        Ok(h) => h,
        Err(e) => die_error(context(e, path)),
    }
}

fn check_publishable(info: &CubestorHeader, path: &str) -> cubestor::Result<()> {
    if info.local_flags & CUBESTOR_L_F_WRITE_ERROR_SEEN != 0 {
        return Err(Error::volume_write_error_seen(path));
    }
    Ok(())
}

fn load_publishable_info(fd: RawFd, path: &str) -> CubestorHeader {
    let info = load_info(fd, path);
    check_publishable(&info, path).unwrap_or_else(|e| die_error(e));
    info
}

fn load_info_sink(shared: &dyn SharedSink, path: &str) -> CubestorHeader {
    decode_info_sink(shared, path).unwrap_or_else(|error| die_error(context(error, path)))
}

// Keep malformed metadata distinct from I/O errors for check's fatal status.
fn try_decode_info_sink(
    shared: &dyn SharedSink,
    path: &str,
) -> Result<CubestorHeader, StageSharedError> {
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    shared
        .read_exact(0, &mut raw)
        .map_err(|error| StageSharedError::Fatal(io_error(format!("read header {path}"), error)))?;
    let mut info = header_load(&raw).map_err(StageSharedError::Header)?;
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    shared
        .read_exact(info.local_header_begin, &mut local)
        .map_err(|error| {
            StageSharedError::Fatal(io_error(format!("read local header {path}"), error))
        })?;
    if local_header_written(&local) {
        apply_local_header(&mut info, &local).map_err(StageSharedError::Header)?;
    }
    Ok(info)
}

fn decode_info_sink(
    shared: &dyn SharedSink,
    path: &str,
) -> Result<CubestorHeader, cubestor::Error> {
    match try_decode_info_sink(shared, path) {
        Ok(info) => Ok(info),
        Err(StageSharedError::Header(error)) => Err(error),
        Err(StageSharedError::Fatal(error)) => die_error(error),
    }
}

fn try_load_map_sink(
    shared: &dyn SharedSink,
    info: &CubestorHeader,
    path: &str,
) -> cubestor::Result<Vec<u32>> {
    let total = info.nentries as usize;
    let mut map = Vec::with_capacity(total * info.chunk_count.max(1) as usize);
    // Match the gRPC client's 1 MiB read limit without overallocating for small maps.
    let mut buf = vec![0u8; map_bytes(info.nentries).min(1024 * 1024) as usize];
    for chunk in 0..info.chunk_count.max(1) {
        let base = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        );
        let mut done = 0usize;
        while done < total {
            let n = (total - done).min(buf.len() / 4);
            let bytes = n * 4;
            let off = base + (done as u64) * 4;
            let old_len = map.len();
            map.resize(old_len + n, 0);
            shared
                .read_exact(off, &mut buf[..bytes])
                .map_err(|error| io_error(format!("read map {path}"), error))?;
            decode_u32s(&buf[..bytes], &mut map[old_len..old_len + n]);
            done += n;
        }
    }
    Ok(map)
}

fn load_map_sink(shared: &dyn SharedSink, info: &CubestorHeader, path: &str) -> Vec<u32> {
    try_load_map_sink(shared, info, path).unwrap_or_else(|error| die_error(error))
}

fn write_headers(
    fd: RawFd,
    info: &CubestorHeader,
    path: &str,
    write_local: bool,
) -> cubestor::Result<()> {
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    info.store(&mut raw);
    pwrite_full(fd, &raw, 0).map_err(|e| context(e, format!("write header {path}")))?;
    if write_local {
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store_local(&mut local);
        pwrite_full(fd, &local, info.local_header_begin)
            .map_err(|e| context(e, format!("write local header {path}")))?;
    }
    Ok(())
}

fn load_map_or_die(fd: RawFd, info: &CubestorHeader, path: &str) -> Vec<u32> {
    let mut map = Vec::new();
    for chunk in 0..info.chunk_count.max(1) {
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        );
        match load_map_at(fd, info.nentries, info.block_size, meta) {
            Ok(m) => map.extend(m),
            Err(e) => die_io(format!("read map {path}"), e),
        }
    }
    map
}

fn store_map_or_die(fd: RawFd, info: &CubestorHeader, map: &[u32], path: &str) {
    let n = info.nentries as usize;
    for chunk in 0..info.chunk_count.max(1) as usize {
        let start = chunk * n;
        let end = start + n;
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk as u32,
        );
        store_map_at(fd, &map[start..end], info.block_size, meta)
            .unwrap_or_else(|e| die_io(format!("write map {path}"), e));
    }
}

fn load_delta_or_die(fd: RawFd, info: &CubestorHeader, path: &str) -> Vec<u8> {
    let mut delta = Vec::new();
    for chunk in 0..info.chunk_count.max(1) {
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        );
        match load_delta(
            fd,
            chunk_delta_bitmap_begin(meta, info.nentries, info.block_size),
            info.nentries,
        ) {
            Ok(bits) => delta.extend(bits),
            Err(e) => die_io(format!("read delta {path}"), e),
        }
    }
    delta
}

fn load_alloc_or_die(fd: RawFd, info: &CubestorHeader, path: &str) -> Vec<u8> {
    let mut alloc = Vec::new();
    for chunk in 0..info.chunk_count.max(1) {
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        );
        match load_alloc_bitmap(
            fd,
            chunk_alloc_bitmap_begin(meta, info.nentries, info.block_size),
            info.nentries,
        ) {
            Ok(bits) => alloc.extend(bits),
            Err(e) => die_io(format!("read allocation bitmap {path}"), e),
        }
    }
    alloc
}

#[cfg(test)]
thread_local! {
    static FAIL_FDATASYNC: std::cell::Cell<Option<i32>> = const { std::cell::Cell::new(None) };
}

fn try_fsync_fd_timed(fd: RawFd, path: &str) -> cubestor::Result<()> {
    #[cfg(test)]
    if let Some(errno) = FAIL_FDATASYNC.take() {
        return Err(io_error(
            format!("fdatasync {path}"),
            io::Error::from_raw_os_error(errno),
        ));
    }
    let t = debug_start();
    fdatasync_fd(fd).map_err(|e| io_error(format!("fdatasync {path}"), e))?;
    account(OP_FSYNC, t);
    Ok(())
}

fn fsync_fd_timed(fd: RawFd, path: &str) {
    if let Err(e) = try_fsync_fd_timed(fd, path) {
        die_error(e);
    }
}

fn fsync_dir_timed(dir: &str) {
    let t = debug_start();
    if let Err(e) = fsync_dir(Path::new(dir)) {
        die_io(format!("fsync {dir}"), e);
    }
    account(OP_FSYNC, t);
}

fn acquire_reclaim_lock_blocking(local_dir: &str) -> OwnedFd {
    let path = path_join_str(local_dir, ".reclaim.lock");
    let fd = open_path(
        Path::new(&path),
        libc::O_RDWR | libc::O_CREAT | libc::O_CLOEXEC | libc::O_NOFOLLOW,
        0o600,
    )
    .unwrap_or_else(|e| die_io(format!("open {path}"), e));
    // Sync takes a shared flock so concurrent syncs run in parallel while
    // reclaim (which takes an exclusive flock) stays mutually excluded.
    loop {
        match lock_file_try_shared(fd.as_raw_fd()) {
            Ok(true) => break,
            Ok(false) => thread::sleep(Duration::from_millis(10)),
            Err(e) => die_io(format!("flock {path}"), e),
        }
    }
    if matches!(fstat_fd(fd.as_raw_fd()), Ok(st) if st.st_size == 0) {
        let _ = pwrite_full(fd.as_raw_fd(), b"role=sync\n", 0);
    }
    fd
}

fn lock_nb_or_die(fd: RawFd, path: &str) {
    let t = debug_start();
    match lock_file_try(fd) {
        Ok(true) => account(OP_FLOCK, t),
        Ok(false) => die_coded(
            ErrorCode::VolumeBusy,
            libc::EBUSY,
            format!("{path} is in use"),
        ),
        Err(e) => die_io(format!("flock {path}"), e),
    }
}

// ============================================================================
// create
// ============================================================================

fn endpoints_match(left: &str, right: &str) -> bool {
    if left == right {
        return true;
    }
    match (fs::canonicalize(left), fs::canonicalize(right)) {
        (Ok(left), Ok(right)) => left == right,
        _ => false,
    }
}

fn binding_claims_volume(
    binding: &ClientBinding,
    name: &str,
    dirs: &[&str],
    owner: Option<&str>,
) -> bool {
    if binding.name != name {
        return false;
    }
    if !binding.local_dir.is_empty()
        && dirs
            .iter()
            .any(|dir| !dir.is_empty() && same_directory(&binding.local_dir, dir))
    {
        return true;
    }
    match owner {
        Some(socket) => endpoints_match(&binding.socket, socket),
        None => true,
    }
}

fn nvme_export_mapped(name: &str, listen: Option<&str>) -> bool {
    let Ok(controllers) = fs::read_dir("/sys/class/nvme") else {
        return false;
    };
    for controller in controllers.flatten() {
        let dir = controller.path();
        let Some(ctrl_name) = dir.file_name().and_then(|n| n.to_str()) else {
            continue;
        };
        if is_nvme_namespace(ctrl_name) {
            continue;
        }
        let Ok(raw) = fs::read_to_string(dir.join("subsysnqn")) else {
            continue;
        };
        let Some(export) = cubestor::frontend::nvme::export_from_nqn(raw.trim()) else {
            continue;
        };
        if export != name {
            continue;
        }
        if let Some(listen) = listen {
            let Ok(address) = fs::read_to_string(dir.join("address")) else {
                continue;
            };
            if !nvme_address_matches(address.trim(), listen) {
                continue;
            }
        }
        return true;
    }
    false
}

fn ublk_binding_matches_kernel(binding: &cubestor::frontend::ublk::UblkBinding) -> bool {
    if !Path::new(&format!("/sys/block/ublkb{}", binding.dev_id)).exists() {
        return false;
    }
    if binding.sysfs_ino != 0 {
        return cubestor::frontend::ublk::ublk_block_sysfs_ino(binding.dev_id)
            == Some(binding.sysfs_ino);
    }
    true
}

fn ublk_export_mapped(name: &str) -> bool {
    let listen_filter = default_ublk_listen();
    if let Some(ref listen) = listen_filter {
        if let Ok(Some(_)) = cubestor::frontend::ublk::rpc_lookup(listen, name) {
            return true;
        }
    }
    for binding in
        cubestor::frontend::ublk::list_bindings(Path::new(cubestor::frontend::ublk::BIND_DIR))
    {
        if binding.export != name {
            continue;
        }
        if let Some(ref listen) = listen_filter {
            if !recorded_endpoint_matches(&binding.listen, listen) {
                continue;
            }
        }
        if ublk_binding_matches_kernel(&binding) {
            return true;
        }
    }
    false
}

fn export_name_mapped(name: &str, dirs: &[&str]) -> bool {
    if nvme_export_mapped(name, default_nvme_listen().as_deref()) {
        return true;
    }
    if ublk_export_mapped(name) {
        return true;
    }
    let owner = default_socket();
    for (nbd, _sectors) in list_active_nbd_disks() {
        let Some(binding) = device_client_info(&nbd) else {
            continue;
        };
        if binding_claims_volume(&binding, name, dirs, owner) {
            return true;
        }
    }
    false
}

fn local_replace_block(dir: &str, name: &str) -> cubestor::Result<()> {
    let path = path_join_str(dir, name);
    match fs::symlink_metadata(&path) {
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(()),
        Err(e) => return Err(context(e, format!("stat {path}"))),
        Ok(meta) if !meta.file_type().is_file() => {
            return Err(Error::einval(format!("{path} is not a regular file")));
        }
        Ok(_) => {}
    }
    if export_name_mapped(name, &[dir]) {
        Err(Error::ebusy(format!("{path} is mapped to a device"))
            .with_code(ErrorCode::VolumeMapped))
    } else {
        Ok(())
    }
}

fn replace_unmapped_local(dir: &str, name: &str) -> cubestor::Result<()> {
    local_replace_block(dir, name)?;
    let path = path_join_str(dir, name);
    if fs::symlink_metadata(&path).is_err() {
        return Ok(());
    }
    let fd = open_path(
        Path::new(&path),
        libc::O_RDWR | libc::O_NOFOLLOW | libc::O_CLOEXEC,
        0,
    )
    .map_err(|e| context(e, format!("open {path}")))?;
    match lock_file_try(fd.as_raw_fd()) {
        Ok(true) => {}
        Ok(false) => {
            return Err(Error::ebusy(format!("{path} is in use")).with_code(ErrorCode::VolumeBusy))
        }
        Err(e) => return Err(context(e, format!("flock {path}"))),
    }
    fs::remove_file(&path).map_err(|e| context(e, format!("unlink {path}")))?;
    drop(fd);
    fsync_dir(Path::new(dir)).map_err(|e| context(e, format!("fsync {dir}")))?;
    Ok(())
}

fn same_directory(a: &str, b: &str) -> bool {
    match (fs::canonicalize(a), fs::canonicalize(b)) {
        (Ok(left), Ok(right)) => left == right,
        _ => a == b,
    }
}

/// Create one image with a single directory entry. The file stays an invalid
/// header until the final `pwrite`, so a directory scan skips it. A hole
/// stands in for the zero map and delta bitmap.
fn open_directory_volume(
    dir: &str,
    name: &str,
    flags: i32,
    mode: u32,
) -> cubestor::Result<OwnedFd> {
    let store = DirectoryShared::open(Path::new(dir))?;
    Ok(store.open_file(name, flags, mode)?.into_fd())
}

fn open_directory_volume_or_die(dir: &str, name: &str, flags: i32) -> OwnedFd {
    let store = DirectoryShared::open(Path::new(dir))
        .unwrap_or_else(|error| die_error(context(error, format!("open {dir}/{name}"))));
    store
        .open_file(name, flags, 0)
        .unwrap_or_else(|error| {
            let mut err = context(error, format!("open {dir}/{name}"));
            if err.errno == libc::ENOENT && err.code.is_none() {
                err.code = Some(ErrorCode::VolumeNotFound);
            }
            die_error(err)
        })
        .into_fd()
}

fn create_sparse_image(
    dir: &str,
    name: &str,
    info: &CubestorHeader,
    write_local: bool,
) -> cubestor::Result<OwnedFd> {
    let dest = path_join_str(dir, name);
    let fd = match open_directory_volume(
        dir,
        name,
        libc::O_RDWR | libc::O_CREAT | libc::O_EXCL | libc::O_CLOEXEC,
        0o644,
    ) {
        Ok(fd) => fd,
        Err(e) if e.errno == libc::EEXIST => {
            return Err(Error::eexist(format!("{dest} already exists"))
                .with_code(ErrorCode::VolumeAlreadyExists));
        }
        Err(e) => return Err(context(e, format!("create {dest}"))),
    };
    if let Err(e) = lock_file_ex(fd.as_raw_fd()) {
        drop(fd);
        let _ = fs::remove_file(&dest);
        return Err(context(e, format!("flock {dest}")));
    }
    let remove = || {
        let _ = fs::remove_file(&dest);
    };
    let end = volume_image_len(
        info.chunk_meta_offset,
        info.chunk_meta_bytes,
        info.chunk_blocks,
        info.block_size,
        info.chunk_count,
    );
    // SAFETY: `fd` is a valid open writable image descriptor.
    if unsafe { libc::ftruncate(fd.as_raw_fd(), end as libc::off_t) } < 0 {
        let err = io::Error::last_os_error();
        drop(fd);
        remove();
        return Err(context(err, format!("ftruncate {dest}")));
    }
    if info.data_verify() {
        if let Err(e) = write_crc_table_zeros(fd.as_raw_fd(), info) {
            drop(fd);
            remove();
            return Err(context(e, format!("write CRC table {dest}")));
        }
    }
    if let Err(e) = write_headers(fd.as_raw_fd(), info, &dest, write_local) {
        drop(fd);
        remove();
        return Err(e);
    }
    if let Err(e) = fdatasync_fd(fd.as_raw_fd()) {
        drop(fd);
        remove();
        return Err(context(e, format!("fdatasync {dest}")));
    }
    if let Err(e) = fsync_dir(Path::new(dir)) {
        drop(fd);
        remove();
        let _ = fsync_dir(Path::new(dir));
        return Err(context(e, format!("fsync {dir}")));
    }
    Ok(fd)
}

fn zero_crc_table(info: &CubestorHeader) -> Vec<u8> {
    let mut raw = vec![0u8; crc_bytes(info.chunk_blocks) as usize];
    let crc = crc32c_zero_page(info.block_size);
    for word in raw.chunks_exact_mut(4) {
        store_crc32c(word, crc);
    }
    raw
}

fn write_crc_table_zeros(fd: RawFd, info: &CubestorHeader) -> cubestor::Result<()> {
    let raw = zero_crc_table(info);
    for chunk in 0..info.chunk_count.max(1) {
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        );
        pwrite_full(
            fd,
            &raw,
            chunk_crc_begin(meta, info.chunk_blocks, info.block_size),
        )?;
    }
    Ok(())
}

fn write_volume_crc_table_zeros(
    volume: &dyn SharedVolume,
    info: &CubestorHeader,
) -> cubestor::Result<()> {
    let raw = zero_crc_table(info);
    for chunk in 0..info.chunk_count.max(1) {
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        );
        volume_write(
            volume,
            chunk_crc_begin(meta, info.chunk_blocks, info.block_size),
            &raw,
        )?;
    }
    Ok(())
}

fn cmd_create(args: &[String]) {
    let mut size_arg: Option<&str> = None;
    let mut dir: Option<&str> = None;
    let mut local_dir: Option<&str> = None;
    let mut name: Option<&str> = None;
    let mut priority_arg: Option<u32> = None;
    let mut type_arg: Option<&str> = None;
    let mut block_size = CUBESTOR_BLOCK_SIZE;
    let mut journal_size = 0u64;
    let mut verify = false;
    let mut cache = LocalCacheOptions::default();

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--size" => size_arg = Some(need(args, &mut i)),
            "--dir" | "--shared-dir" => dir = Some(need(args, &mut i)),
            "--local-dir" => local_dir = Some(need(args, &mut i)),
            "--name" => name = Some(need(args, &mut i)),
            "--priority" => priority_arg = Some(parse_priority(need(args, &mut i))),
            "--type" => type_arg = Some(need(args, &mut i)),
            "--block-size" => block_size = parse_block_size(need(args, &mut i)),
            "--journal-size" => journal_size = parse_journal_size(need(args, &mut i)),
            "--verify" => verify = true,
            _ if parse_cache_option(args, &mut i, &mut cache) => {}
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }

    let priority = resolve_volume_priority(priority_arg, type_arg);
    cache
        .validate_block_size(block_size, 0)
        .unwrap_or_else(|e| die_error(e));
    let local_dir = pick(local_dir, default_local());
    let shared = match nonempty(dir).or_else(|| nonempty(default_create_dir(DirFamily::Image))) {
        Some(path) => SharedEnd::Directory(path.to_string()),
        None if configured_shared_plugin().is_some() || configured_shared_grpc().is_some() => {
            open_configured_store()
        }
        None => die("create needs --size, --dir, and --name"),
    };
    let (Some(size_arg), Some(name)) = (size_arg, name) else {
        die("create needs --size, --dir, and --name");
    };
    check_valid_name(name);
    let shared_name = shared_label(&shared).to_string();

    let virtual_size = match parse_size(size_arg) {
        Ok(v) if v > 0 && v % (block_size as u64) == 0 => v,
        _ => die(format!("size must be a positive multiple of {block_size}")),
    };

    if let Some(local) = local_dir {
        if shared_same_as_local(local, &shared) {
            die("local-dir and shared-dir must be different directories");
        }
    }

    let mut info = match CubestorHeader::with_journal_verify(
        virtual_size,
        name,
        "",
        block_size,
        journal_size,
        verify,
    ) {
        Ok(h) => h,
        Err(e) => die_error(context(e, "size")),
    };
    info.uuid = new_volume_uuid().unwrap_or_else(|e| die_io("uuid", e));
    // A newly created shared image has no published priority yet. The local
    // image carries the requested value until sync publishes it.
    info.priority = 0;
    info.block_count = info.nentries;
    info.sync_state = CUBESTOR_SYNC_UNSYNCED;
    let Some(local) = local_dir else {
        die("create needs --local-dir");
    };
    if let Err(e) = local_replace_block(local, name) {
        die_error(e);
    }
    cache.resolve(&info).initialize_volume(&mut info);
    let _shared_guard = match &shared {
        SharedEnd::Directory(dir) => {
            CreatedShared::Fd(match create_sparse_image(dir, name, &info, false) {
                Ok(fd) => fd,
                Err(error) => die_error(error),
            })
        }
        SharedEnd::Store(store, label) => {
            CreatedShared::Volume(match create_store_image(store, label, name, &info) {
                Ok(volume) => volume,
                Err(error) => die_error(error),
            })
        }
    };
    let mut local_info = info.clone();
    local_info.priority = priority;
    local_info.global_flags |= CUBESTOR_G_F_FULL;
    local_info.alloc_loaded_pages = 0;
    local_info.sync_state = CUBESTOR_SYNC_UNSYNCED;
    local_info.last_meta_write_time = unix_time();
    let _local_guard = match replace_unmapped_local(local, name)
        .and_then(|_| create_sparse_image(local, name, &local_info, true))
    {
        Ok(fd) => fd,
        Err(e) => {
            drop(_shared_guard);
            match &shared {
                SharedEnd::Directory(dir) => {
                    let shared_path = path_join_str(dir, name);
                    let _ = fs::remove_file(&shared_path);
                    let _ = fsync_dir(Path::new(dir));
                }
                SharedEnd::Store(store, _) => {
                    let _ = store.remove_volume(name);
                    let _ = store.sync_namespace();
                }
            }
            die_error(e);
        }
    };
    if journal_size != 0 {
        eprintln!(
            "warning: journal recording is not implemented; --journal-size {journal_size} reserves space and sets the journal flag"
        );
    }
    say!(
        "created {shared_name}/{name} and {local}/{name} virtual_size {virtual_size} block_size {block_size} journal_size {journal_size} name {}",
        info.name_str()
    );
}

#[allow(dead_code)]
enum CreatedShared {
    Fd(OwnedFd),
    Volume(Box<dyn SharedVolume>),
}

fn write_volume_headers(
    volume: &dyn SharedVolume,
    info: &CubestorHeader,
    path: &str,
    write_local: bool,
) -> cubestor::Result<()> {
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    info.store(&mut raw);
    volume
        .write_at(0, &raw)
        .map_err(|error| context(error, format!("write header {path}")))?;
    if write_local {
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        info.store_local(&mut local);
        volume
            .write_at(info.local_header_begin, &local)
            .map_err(|error| context(error, format!("write local header {path}")))?;
    }
    Ok(())
}

fn create_store_image(
    store: &Arc<dyn SharedStore>,
    label: &str,
    name: &str,
    info: &CubestorHeader,
) -> cubestor::Result<Box<dyn SharedVolume>> {
    let end = volume_image_len(
        info.chunk_meta_offset,
        info.chunk_meta_bytes,
        info.chunk_blocks,
        info.block_size,
        info.chunk_count,
    );
    let dest = format!("{label}/{name}");
    let volume = store
        .create_volume(name, end)
        .map_err(|error| store_error(&format!("create {dest}"), error))?;
    let fail = |volume: Box<dyn SharedVolume>, message: Error| {
        drop(volume);
        let _ = store.remove_volume(name);
        let _ = store.sync_namespace();
        message
    };
    if let Err(error) = volume.lock_exclusive(false) {
        return Err(fail(volume, context(error, format!("flock {dest}"))));
    }
    if info.data_verify() {
        if let Err(error) = write_volume_crc_table_zeros(volume.as_ref(), info) {
            return Err(fail(
                volume,
                context(error, format!("write CRC table {dest}")),
            ));
        }
    }
    if let Err(error) = write_volume_headers(volume.as_ref(), info, &dest, false) {
        return Err(fail(volume, error));
    }
    if let Err(error) = volume.sync_data() {
        return Err(fail(volume, context(error, format!("fdatasync {dest}"))));
    }
    if let Err(error) = store.sync_namespace() {
        return Err(fail(volume, context(error, format!("fsync {label}"))));
    }
    Ok(volume)
}

fn resize_overlay_image(
    local_dir: &str,
    shared: &SharedEnd,
    name: &str,
    new_size: u64,
) -> cubestor::Result<()> {
    let mut mapped_dirs = vec![local_dir];
    if let SharedEnd::Directory(dir) = shared {
        mapped_dirs.push(dir.as_str());
    }
    if export_name_mapped(name, &mapped_dirs) {
        return Err(Error::ebusy(format!("{name} is mapped to a device"))
            .with_code(ErrorCode::VolumeMapped));
    }
    let local_path = Path::new(local_dir).join(name);
    let local_fd = open_path(&local_path, libc::O_RDWR | libc::O_CLOEXEC, 0).map_err(|e| {
        let err = context(e, format!("open local {name}"));
        if err.errno == libc::ENOENT && Path::new(local_dir).is_dir() {
            err.with_code(ErrorCode::VolumeNotFound)
        } else {
            err
        }
    })?;
    if !lock_file_try(local_fd.as_raw_fd())
        .map_err(|e| context(e, format!("flock local {name}")))?
    {
        return Err(Error::ebusy(format!("{name} is in use")).with_code(ErrorCode::VolumeBusy));
    }
    let local_info = read_header(local_fd.as_raw_fd())?;
    if (local_info.local_flags & CUBESTOR_L_F_READONLY) != 0 {
        return Err(Error::erofs(format!(
            "{name}: readonly volume cannot be resized"
        )));
    }
    // Fail fast on clearly invalid target sizes before opening/locking shared.
    // Recovery only accepts `shared > local` with `new_size >= shared.virtual_size`,
    // so `new_size <= local_info.virtual_size` is always invalid.
    if new_size <= local_info.virtual_size {
        return Err(Error::einval("resize only supports growth"));
    }
    if new_size % u64::from(local_info.block_size) != 0 {
        return Err(Error::einval(
            "virtual size is not a multiple of the block size",
        ));
    }
    if new_size > i64::MAX as u64 {
        return Err(Error::einval("virtual size does not fit in an NBD export"));
    }
    let shared_volume: Box<dyn SharedVolume> = match shared {
        SharedEnd::Directory(dir) => {
            let store = DirectoryShared::open(Path::new(dir))?;
            store.open_volume(name, true).map_err(|e| {
                let err = context(e, format!("open shared {name}"));
                if err.errno == libc::ENOENT && err.code.is_none() {
                    err.with_code(ErrorCode::VolumeNotFound)
                } else {
                    err
                }
            })?
        }
        SharedEnd::Store(store, _) => store.open_volume(name, true).map_err(|e| {
            let err = context(e, format!("open shared {name}"));
            if err.errno == libc::ENOENT && err.code.is_none() {
                err.with_code(ErrorCode::VolumeNotFound)
            } else {
                err
            }
        })?,
    };
    shared_volume
        .lock_exclusive(false)
        .map_err(|e| context(e, format!("flock shared {name}")))?;
    let shared_info = read_volume_header(shared_volume.as_ref())?;
    if let Some(field) = overlay_pair_structural_mismatch(&local_info, &shared_info) {
        return Err(Error::eio(format!(
            "{name}: local and shared metadata field {field} differs"
        ))
        .with_code(ErrorCode::MetadataMismatch));
    }
    let next = if local_info.virtual_size == shared_info.virtual_size
        && local_info.chunk_count == shared_info.chunk_count
    {
        local_info.grown_to(new_size)?
    } else if local_info.virtual_size < shared_info.virtual_size {
        // 2PC always commits shared before local, so only `shared > local`
        // represents a resumable interrupted resize.
        let advanced = local_info.grown_to(shared_info.virtual_size).map_err(|_| {
            Error::eio(format!(
                "{name}: local and shared metadata field virtual_size differs"
            ))
            .with_code(ErrorCode::MetadataMismatch)
        })?;
        if advanced.chunk_count != shared_info.chunk_count {
            return Err(Error::eio(format!(
                "{name}: local and shared metadata field chunk_count differs"
            ))
            .with_code(ErrorCode::MetadataMismatch));
        }
        if new_size < shared_info.virtual_size {
            return Err(Error::einval("resize only supports growth"));
        }
        if DEBUG_ON.load(Ordering::Relaxed) {
            eprintln!(
                "cubestorcli: {name}: recovering interrupted resize (local={} shared={} -> target={new_size})",
                local_info.virtual_size, shared_info.virtual_size
            );
        }
        if new_size == shared_info.virtual_size {
            advanced
        } else {
            shared_info.grown_to(new_size)?
        }
    } else {
        let field = if local_info.virtual_size == shared_info.virtual_size {
            "chunk_count"
        } else {
            "virtual_size"
        };
        return Err(Error::eio(format!(
            "{name}: local and shared metadata field {field} differs"
        ))
        .with_code(ErrorCode::MetadataMismatch));
    };
    let end = volume_image_len(
        next.chunk_meta_offset,
        next.chunk_meta_bytes,
        next.chunk_blocks,
        next.block_size,
        next.chunk_count,
    );
    let orig_local_st =
        fstat_fd(local_fd.as_raw_fd()).map_err(|e| context(e, format!("stat local {name}")))?;
    let orig_local_len = u64::try_from(orig_local_st.st_size)
        .map_err(|_| Error::eio(format!("stat local {name}: negative file size")))?;
    let orig_shared_len = shared_volume
        .get_size()
        .map_err(|e| context(e, format!("stat shared {name}")))?;
    let mut orig_shared_raw = [0u8; CUBESTOR_HEADER_SIZE];
    volume_read(shared_volume.as_ref(), 0, &mut orig_shared_raw)
        .map_err(|e| context(e, format!("read shared {name}")))?;

    // Phase 1: prepare local layer first without touching either header.
    let prepare_local = || -> cubestor::Result<()> {
        if orig_local_len != end {
            ftruncate_fd(local_fd.as_raw_fd(), end)
                .map_err(|e| context(e, format!("resize local {name}")))?;
        }
        if next.data_verify() && next.chunk_count > local_info.chunk_count {
            let raw = zero_crc_table(&next);
            for chunk in local_info.chunk_count..next.chunk_count {
                let meta = chunk_meta_begin(
                    next.chunk_meta_offset,
                    next.chunk_meta_bytes,
                    next.chunk_blocks,
                    next.block_size,
                    chunk,
                );
                pwrite_full(
                    local_fd.as_raw_fd(),
                    &raw,
                    chunk_crc_begin(meta, next.chunk_blocks, next.block_size),
                )
                .map_err(|e| context(e, format!("write local CRC table {name}")))?;
            }
        }
        fdatasync_fd(local_fd.as_raw_fd()).map_err(|e| context(e, format!("sync local {name}")))?;
        Ok(())
    };
    if let Err(err) = prepare_local() {
        if orig_local_len < end {
            let _ = ftruncate_fd(local_fd.as_raw_fd(), orig_local_len);
        }
        return Err(err);
    }
    crash_at("resize-after-local-prepare");

    // Phase 1b: prepare shared layer without touching either header.
    let prepare_shared = || -> cubestor::Result<()> {
        if orig_shared_len != end {
            shared_volume
                .set_size(end)
                .map_err(|e| context(e, format!("resize shared {name}")))?;
        }
        if next.data_verify() && next.chunk_count > shared_info.chunk_count {
            let raw = zero_crc_table(&next);
            for chunk in shared_info.chunk_count..next.chunk_count {
                let meta = chunk_meta_begin(
                    next.chunk_meta_offset,
                    next.chunk_meta_bytes,
                    next.chunk_blocks,
                    next.block_size,
                    chunk,
                );
                volume_write(
                    shared_volume.as_ref(),
                    chunk_crc_begin(meta, next.chunk_blocks, next.block_size),
                    &raw,
                )
                .map_err(|e| context(e, format!("write shared CRC table {name}")))?;
            }
        }
        shared_volume
            .sync_data()
            .map_err(|e| context(e, format!("sync shared {name}")))?;
        Ok(())
    };
    if let Err(err) = prepare_shared() {
        if orig_shared_len < end {
            let _ = shared_volume.set_size(orig_shared_len);
        }
        if orig_local_len < end {
            let _ = ftruncate_fd(local_fd.as_raw_fd(), orig_local_len);
        }
        return Err(err);
    }
    crash_at("resize-after-prepare");

    // Phase 2: commit shared header, then commit local header.
    let shared_header_changed = shared_info.virtual_size != next.virtual_size
        || shared_info.chunk_count != next.chunk_count;
    if shared_header_changed {
        // Patch the two grown fields. Rewriting the page would drop header bytes
        // this version does not define.
        let mut shared_raw = orig_shared_raw;
        patch_u64(
            &mut shared_raw,
            cubestor::backend::overlay::format::CUBESTOR_OFF_VIRTUAL_SIZE,
            next.virtual_size,
        );
        patch_u32(
            &mut shared_raw,
            cubestor::backend::overlay::format::CUBESTOR_OFF_CHUNK_COUNT,
            next.chunk_count,
        );
        let commit_shared = || -> cubestor::Result<()> {
            volume_write(shared_volume.as_ref(), 0, &shared_raw)
                .map_err(|e| context(e, format!("write shared {name}")))?;
            shared_volume
                .sync_data()
                .map_err(|e| context(e, format!("sync shared {name}")))?;
            Ok(())
        };
        if let Err(err) = commit_shared() {
            if volume_write(shared_volume.as_ref(), 0, &orig_shared_raw).is_ok()
                && shared_volume.sync_data().is_ok()
            {
                if orig_shared_len < end {
                    let _ = shared_volume.set_size(orig_shared_len);
                }
                if orig_local_len < end {
                    let _ = ftruncate_fd(local_fd.as_raw_fd(), orig_local_len);
                }
                return Err(err);
            }
            return Err(context(
                err,
                format!(
                    "{name}: resize incomplete; run `cubestorcli check` and re-run resize with --size >= {} if headers differ",
                    next.virtual_size
                ),
            ));
        }
    }
    crash_at("resize-after-shared-header");

    let local_header_changed =
        local_info.virtual_size != next.virtual_size || local_info.chunk_count != next.chunk_count;
    let mut orig_local_raw: Option<[u8; CUBESTOR_HEADER_SIZE]> = None;
    let mut local_header_written = false;
    let mut commit_local = || -> cubestor::Result<()> {
        if local_info.local_header_present
            && (local_info.local_flags & CUBESTOR_L_F_RECLAIMABLE) != 0
        {
            let mut updated = local_info.clone();
            updated.local_flags &= !CUBESTOR_L_F_RECLAIMABLE;
            updated.last_meta_write_time = unix_time();
            let mut local_raw = [0u8; CUBESTOR_HEADER_SIZE];
            pread_full(
                local_fd.as_raw_fd(),
                &mut local_raw,
                updated.local_header_begin,
            )
            .map_err(|e| context(e, format!("read local flags header {name}")))?;
            local_header_update(&mut local_raw, &updated);
            pwrite_full(local_fd.as_raw_fd(), &local_raw, updated.local_header_begin)
                .map_err(|e| context(e, format!("write local flags header {name}")))?;
        }
        if local_header_changed {
            let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
            pread_full(local_fd.as_raw_fd(), &mut raw, 0)
                .map_err(|e| context(e, format!("read local header {name}")))?;
            orig_local_raw = Some(raw);
            patch_u64(
                &mut raw,
                cubestor::backend::overlay::format::CUBESTOR_OFF_VIRTUAL_SIZE,
                next.virtual_size,
            );
            patch_u32(
                &mut raw,
                cubestor::backend::overlay::format::CUBESTOR_OFF_CHUNK_COUNT,
                next.chunk_count,
            );
            local_header_written = true;
            pwrite_full(local_fd.as_raw_fd(), &raw, 0)
                .map_err(|e| context(e, format!("write local header {name}")))?;
        }
        fdatasync_fd(local_fd.as_raw_fd()).map_err(|e| context(e, format!("sync local {name}")))?;
        Ok(())
    };
    if let Err(err) = commit_local() {
        let local_restored = if !local_header_written {
            true
        } else if let Some(orig) = orig_local_raw.as_ref() {
            pwrite_full(local_fd.as_raw_fd(), orig, 0).is_ok()
                && fdatasync_fd(local_fd.as_raw_fd()).is_ok()
        } else {
            false
        };
        if local_restored {
            let shared_restored = if shared_header_changed {
                volume_write(shared_volume.as_ref(), 0, &orig_shared_raw).is_ok()
                    && shared_volume.sync_data().is_ok()
            } else {
                true
            };
            if shared_restored {
                if orig_shared_len < end {
                    let _ = shared_volume.set_size(orig_shared_len);
                }
                if orig_local_len < end {
                    let _ = ftruncate_fd(local_fd.as_raw_fd(), orig_local_len);
                }
                return Err(err);
            }
        }
        return Err(context(
            err,
            format!(
                "{name}: resize incomplete; run `cubestorcli check` and re-run resize with --size >= {} if headers differ",
                next.virtual_size
            ),
        ));
    }
    Ok(())
}

fn cmd_resize(args: &[String]) {
    let mut local_dir = None;
    let mut shared_dir = None;
    let mut name = None;
    let mut size = None;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--local-dir" => local_dir = Some(need_flag(args, &mut i)),
            "--shared-dir" | "--dir" => shared_dir = Some(need_flag(args, &mut i)),
            "--name" => name = Some(need_flag(args, &mut i)),
            "--size" => size = Some(need_flag(args, &mut i)),
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    let local_dir =
        pick(local_dir, default_local()).unwrap_or_else(|| die("resize needs --local-dir"));
    let (Some(name), Some(size)) = (name, size) else {
        die("resize needs --name and --size");
    };
    check_valid_name(name);
    let bytes = parse_size(size).unwrap_or_else(|e| die_error(e));
    let shared = resolve_shared(shared_dir);
    let Some(shared) = shared else {
        die("resize needs a configured shared store or --shared-dir");
    };
    resize_overlay_image(local_dir, &shared, name, bytes).unwrap_or_else(|e| die_error(e));
}

fn copy_volume_span(
    src: &dyn SharedVolume,
    dst: &dyn SharedSink,
    offset: u64,
    len: u64,
    buf: &mut [u8],
) -> cubestor::Result<()> {
    let mut done = 0u64;
    while done < len {
        let n = ((len - done) as usize).min(buf.len());
        src.read_at(offset + done, &mut buf[..n])
            .map_err(|error| context(error, format!("read shared at {}", offset + done)))?;
        dst.write_exact(offset + done, &buf[..n])
            .map_err(|error| context(error, format!("write image at {}", offset + done)))?;
        done += n as u64;
    }
    Ok(())
}

fn volume_blocks_to_copy(info: &CubestorHeader, map: &[u32], bitmap: &[u8]) -> Vec<u32> {
    let mut needed = vec![0u8; (info.block_count as usize).div_ceil(8)];
    for &ent in map {
        if !is_block(ent) {
            continue;
        }
        let blk = block_index(ent);
        if blk >= 1 && blk <= info.block_count {
            let bit = (blk - 1) as usize;
            needed[bit / 8] |= 1u8 << (bit % 8);
        }
    }
    let mut blocks = Vec::new();
    for blk in 1..=info.block_count {
        let bit = (blk - 1) as usize;
        let referenced = bit / 8 < needed.len() && (needed[bit / 8] & (1u8 << (bit % 8))) != 0;
        if referenced || alloc_test(bitmap, blk) {
            blocks.push(blk);
        }
    }
    blocks
}

// Plugin clone fallback and check staging both need the exact physical
// layout, including allocated blocks not referenced by the map.
fn copy_volume_image(
    src: &dyn SharedVolume,
    dst: &dyn SharedSink,
    info: &CubestorHeader,
    len: u64,
) -> cubestor::Result<()> {
    let mut buf = vec![0u8; IMAGE_BATCH];
    let prefix = info.chunk_meta_offset.min(len);
    copy_volume_span(src, dst, 0, prefix, &mut buf)?;
    let bitmap_len = bitmap_bytes(info.nentries) as usize;
    let map = try_load_map_sink(&VolSink(src), info, "shared")?;
    let block_bytes = info.block_size as u64;
    let mut bitmap = vec![0u8; bitmap_len];
    for chunk in 0..info.chunk_count.max(1) as usize {
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk as u32,
        );
        let chunk_end = (meta + info.chunk_meta_bytes).min(len);
        if chunk_end > meta {
            copy_volume_span(src, dst, meta, chunk_end - meta, &mut buf)?;
        }
        if bitmap_len > 0 {
            src.read_at(
                chunk_alloc_bitmap_begin(meta, info.nentries, info.block_size),
                &mut bitmap,
            )
            .map_err(|error| context(error, "read shared allocation bitmap"))?;
        }
        let start = chunk * info.nentries as usize;
        let end = start + info.nentries as usize;
        let data_base = chunk_data_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk as u32,
        );
        let blocks = volume_blocks_to_copy(info, &map[start..end], &bitmap);
        let mut idx = 0usize;
        while idx < blocks.len() {
            let first_blk = blocks[idx];
            let mut last_blk = first_blk;
            while idx + 1 < blocks.len() && blocks[idx + 1] == last_blk + 1 {
                idx += 1;
                last_blk = blocks[idx];
            }
            let off = data_base + (u64::from(first_blk) - 1) * block_bytes;
            if off >= len {
                break;
            }
            let run_bytes = u64::from(last_blk - first_blk + 1) * block_bytes;
            copy_volume_span(src, dst, off, run_bytes.min(len - off), &mut buf)?;
            idx += 1;
        }
    }
    Ok(())
}

fn copy_store_volume(
    store: &Arc<dyn SharedStore>,
    src_name: &str,
    dst_name: &str,
    patch: Option<CacheTemplate>,
) -> cubestor::Result<()> {
    let (dst, source) = match store.clone_volume(src_name, dst_name) {
        Ok(()) if patch.is_none() => return Ok(()),
        Ok(()) => (store.open_volume(dst_name, true), None),
        Err(error) if matches!(error.errno, libc::ENOTSUP | libc::ENOSYS) => {
            let src = store
                .open_volume(src_name, false)
                .map_err(|error| store_source_error(&format!("open shared {src_name}"), error))?;
            let len = src
                .get_size()
                .map_err(|error| context(error, format!("stat shared {src_name}")))?;
            let dst = store
                .create_volume(dst_name, len)
                .map_err(|error| store_error(&format!("create shared {dst_name}"), error))?;
            (Ok(dst), Some((src, len)))
        }
        Err(error) => {
            return Err(store_source_error(
                &format!("clone shared {src_name} -> {dst_name}"),
                error,
            ));
        }
    };
    // Both paths now own a newly created destination. Never remove a pre-existing
    // volume on a failed clone/create, but roll back a failed header patch.
    let result = (|| {
        let dst =
            dst.map_err(|error| store_open_error(&format!("open shared {dst_name}"), error))?;
        if let Some((src, len)) = source {
            let info = read_volume_header(src.as_ref())?;
            copy_volume_image(src.as_ref(), &VolSink(dst.as_ref()), &info, len)?;
        }
        if let Some(template) = patch {
            volume_write(
                dst.as_ref(),
                CUBESTOR_OFF_CACHE_POLICY as u64,
                &template.bytes(),
            )
            .map_err(|error| context(error, format!("write cache template {dst_name}")))?;
        }
        dst.sync_data()
            .map_err(|error| context(error, format!("fdatasync shared {dst_name}")))?;
        store
            .sync_namespace()
            .map_err(|error| context(error, "fsync shared"))
    })();
    if result.is_err() {
        let _ = store.remove_volume(dst_name);
        let _ = store.sync_namespace();
    }
    result
}

struct StagedShared {
    dir: PathBuf,
}

impl Drop for StagedShared {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.dir);
    }
}

enum StageSharedError {
    Header(cubestor::Error),
    Fatal(cubestor::Error),
}

fn stage_shared_volume(
    store: &dyn SharedStore,
    name: &str,
    prepare_cache: Option<LocalCacheOptions>,
) -> StagedShared {
    match try_stage_shared_volume(store, name, prepare_cache) {
        Ok(staged) => staged,
        Err(StageSharedError::Header(error)) => die_error(context(error, format!("shared {name}"))),
        Err(StageSharedError::Fatal(error)) => die_error(error),
    }
}

fn try_stage_shared_volume(
    store: &dyn SharedStore,
    name: &str,
    prepare_cache: Option<LocalCacheOptions>,
) -> Result<StagedShared, StageSharedError> {
    let volume = store.open_volume(name, false).map_err(|error| {
        StageSharedError::Fatal(store_open_error(&format!("open shared {name}"), error))
    })?;
    // Never substitute a partial copy for an undecodable image: check --fix
    // can publish the staged file back to the store.
    let info = try_decode_info_sink(&VolSink(volume.as_ref()), &format!("shared {name}"))?;
    if let Some(cache) = prepare_cache {
        // Validate before creating the temporary directory and staging the image.
        // The copied header is checked again in materialize_local.
        cache
            .validate_block_size(info.block_size, info.global_cache_policy)
            .map_err(|error| StageSharedError::Fatal(context(error, format!("shared {name}"))))?;
    }
    let len = volume
        .get_size()
        .map_err(|error| StageSharedError::Fatal(io_error(format!("stat shared {name}"), error)))?;
    let stamp = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|time| time.as_nanos())
        .unwrap_or(0);
    let dir =
        std::env::temp_dir().join(format!("cubestor-shared-{}-{name}-{stamp}", process::id()));
    fs::create_dir_all(&dir).map_err(|error| {
        StageSharedError::Fatal(io_error(format!("create {}", dir.display()), error))
    })?;
    let staged = StagedShared { dir };
    let path = staged.dir.join(name);
    let fd = open_path(
        &path,
        libc::O_RDWR | libc::O_CREAT | libc::O_EXCL | libc::O_CLOEXEC,
        0o644,
    )
    .map_err(|error| {
        StageSharedError::Fatal(io_error(format!("create {}", path.display()), error))
    })?;
    // SAFETY: `fd` is a valid open writable descriptor created above.
    if unsafe { libc::ftruncate(fd.as_raw_fd(), len as libc::off_t) } < 0 {
        return Err(StageSharedError::Fatal(io_error(
            format!("ftruncate {}", path.display()),
            io::Error::last_os_error(),
        )));
    }
    let dst = FdSink(fd.as_raw_fd());
    if prepare_cache.is_some() {
        let prefix = info.chunk_meta_offset.min(len);
        let mut buf = vec![0; prefix.min(IMAGE_BATCH as u64) as usize];
        copy_volume_span(volume.as_ref(), &dst, 0, prefix, &mut buf)
    } else {
        copy_volume_image(volume.as_ref(), &dst, &info, len)
    }
    .map_err(|error| StageSharedError::Fatal(context(error, format!("stage shared {name}"))))?;
    try_fsync_fd_timed(fd.as_raw_fd(), &path.display().to_string())
        .map_err(StageSharedError::Fatal)?;
    Ok(staged)
}

fn publish_staged_volume(
    store: &dyn SharedStore,
    name: &str,
    staged: &Path,
) -> cubestor::Result<()> {
    let volume = store
        .open_volume(name, true)
        .map_err(|error| store_open_error(&format!("open shared {name}"), error))?;
    let len = fs::metadata(staged)
        .map_err(|error| io_error(format!("stat {}", staged.display()), error))?
        .len();
    volume
        .set_size(len)
        .map_err(|error| io_error(format!("truncate shared {name}"), error))?;
    let fd = open_path(staged, libc::O_RDONLY | libc::O_CLOEXEC, 0)
        .map_err(|error| io_error(format!("open {}", staged.display()), error))?;
    copy_fd_extents_to_volume(fd.as_raw_fd(), volume.as_ref(), 4096, len, name)?;
    volume
        .sync_data()
        .map_err(|error| io_error(format!("fdatasync shared {name}"), error))?;
    copy_fd_extents_to_volume(fd.as_raw_fd(), volume.as_ref(), 0, 4096.min(len), name)?;
    volume
        .sync_data()
        .map_err(|error| io_error(format!("fdatasync shared {name}"), error))?;
    store
        .sync_namespace()
        .map_err(|error| context(error, "fsync shared"))?;
    Ok(())
}

fn copy_fd_extents_to_volume(
    fd: RawFd,
    volume: &dyn SharedVolume,
    start: u64,
    end: u64,
    name: &str,
) -> cubestor::Result<()> {
    if start >= end {
        return Ok(());
    }
    let mut pos = start;
    let mut buf = vec![0u8; 1024 * 1024];
    while pos < end {
        let extent = match next_file_extent(fd, pos, end) {
            Ok(None) => break,
            Ok(Some(extent)) => extent,
            Err(error) if extent_seek_unsupported(&error) => (FileExtentKind::Data, end - pos),
            Err(error) => return Err(io_error(format!("seek staged {name}"), error)),
        };
        match extent {
            (FileExtentKind::Hole, n) => {
                volume
                    .zero_range(pos, n)
                    .map_err(|error| io_error(format!("zero shared {name}"), error))?;
                pos += n;
            }
            (FileExtentKind::Data, n) => {
                let mut left = n;
                while left > 0 {
                    let chunk = (left as usize).min(buf.len());
                    pread_full(fd, &mut buf[..chunk], pos)
                        .map_err(|error| io_error(format!("read staged {name}"), error))?;
                    volume
                        .write_at(pos, &buf[..chunk])
                        .map_err(|error| io_error(format!("write shared {name}"), error))?;
                    pos += chunk as u64;
                    left -= chunk as u64;
                }
            }
        }
    }
    Ok(())
}

// A multiple of every supported block size. Bound both data and metadata I/O.
const IMAGE_BATCH: usize = 4 * 1024 * 1024;

enum ImageSource {
    Raw { fd: OwnedFd, size: u64 },
    Cubestor(Box<ExportImage>),
}

fn peek_cubestor_magic(fd: RawFd) -> bool {
    let mut magic = [0u8; 8];
    pread_full(fd, &mut magic, CUBESTOR_OFF_MAGIC as u64).is_ok() && magic == *CUBESTOR_MAGIC
}

fn open_import_source(path: &str) -> ImageSource {
    let fd = open_path(Path::new(path), libc::O_RDONLY | libc::O_CLOEXEC, 0).unwrap_or_else(|e| {
        if e.raw_os_error() == Some(libc::ENOENT) {
            die_io_coded(ErrorCode::SourceNotFound, format!("open {path}"), e);
        }
        die_io(format!("open {path}"), e)
    });
    let st = fstat_fd(fd.as_raw_fd()).unwrap_or_else(|e| die_io(format!("fstat {path}"), e));
    if (st.st_mode & libc::S_IFMT) != libc::S_IFREG {
        die(format!("{path} is not a regular file"));
    }
    if !peek_cubestor_magic(fd.as_raw_fd()) {
        return ImageSource::Raw {
            fd,
            size: st.st_size as u64,
        };
    }
    let info = load_info(fd.as_raw_fd(), path);
    if (info.global_flags & CUBESTOR_G_F_FULL) == 0 {
        die(format!(
            "{path}: Cubestor volume is incomplete (FULL unset); export the volume or import a complete image"
        ));
    }
    if info.virtual_size == 0 {
        die(format!("{path}: Cubestor volume virtual size is 0"));
    }
    ImageSource::Cubestor(Box::new(ExportImage::from_file(fd, info, path)))
}

impl ImageSource {
    fn virtual_size(&self) -> u64 {
        match self {
            Self::Raw { size, .. } => *size,
            Self::Cubestor(image) => image.info.virtual_size,
        }
    }

    fn default_block_size(&self) -> u32 {
        match self {
            Self::Raw { .. } => CUBESTOR_BLOCK_SIZE,
            Self::Cubestor(image) => image.info.block_size,
        }
    }

    fn read_at(&self, offset: u64, buf: &mut [u8]) -> cubestor::Result<()> {
        match self {
            Self::Raw { fd, .. } => {
                pread_full(fd.as_raw_fd(), buf, offset).map_err(|e| context(e, "read source"))
            }
            Self::Cubestor(image) => ExportSources::single(image).read_at(offset, buf),
        }
    }
}

fn image_len(info: &CubestorHeader) -> u64 {
    volume_image_len(
        info.chunk_meta_offset,
        info.chunk_meta_bytes,
        info.chunk_blocks,
        info.block_size,
        info.chunk_count,
    )
}

// Build the body once. All destinations have identical data and metadata;
// the caller publishes their distinct headers only after syncing the body.
fn populate_cubestor_image(
    info: &CubestorHeader,
    mut read: impl FnMut(u64, &mut [u8]) -> cubestor::Result<()>,
    mut write: impl FnMut(u64, &[u8]) -> cubestor::Result<()>,
) -> cubestor::Result<u64> {
    let bs = info.block_size as usize;
    let mut buf = vec![0u8; info.virtual_size.min(IMAGE_BATCH as u64) as usize];
    let mut offset = 0u64;
    let mut filled = 0u64;
    for chunk in 0..info.chunk_count {
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        );
        let mut map = vec![0u8; map_bytes(info.nentries) as usize];
        let mut alloc = vec![0u8; bitmap_bytes(info.nentries) as usize];
        let mut crcs = info.data_verify().then(|| zero_crc_table(info));
        let mut data_off = meta + info.chunk_meta_bytes;
        let mut blk = 0u32;
        let mut page = 0usize;
        while page < info.nentries as usize && offset < info.virtual_size {
            let n = buf
                .len()
                .min((info.nentries as usize - page) * bs)
                .min((info.virtual_size - offset) as usize);
            read(offset, &mut buf[..n])?;
            // Logical holes consume no physical blocks. Compact in place so even
            // interspersed nonzero pages form a single write within this chunk.
            let mut packed = 0;
            for start in (0..n).step_by(bs) {
                let bytes = &buf[start..start + bs];
                if !is_all_zero(bytes) {
                    blk += 1;
                    patch_u32(&mut map, page * 4, blk);
                    alloc_set(&mut alloc, blk);
                    if let Some(crcs) = &mut crcs {
                        store_crc32c(&mut crcs[page * 4..], crc32c(bytes));
                    }
                    if packed != start {
                        buf.copy_within(start..start + bs, packed);
                    }
                    packed += bs;
                }
                page += 1;
            }
            if packed != 0 {
                write(data_off, &buf[..packed])?;
                data_off += packed as u64;
            }
            offset += n as u64;
        }
        filled += u64::from(blk);
        let mut write_meta = |base: u64, bytes: &[u8]| -> cubestor::Result<()> {
            for (i, batch) in bytes.chunks(IMAGE_BATCH).enumerate() {
                write(base + (i * IMAGE_BATCH) as u64, batch)?;
            }
            Ok(())
        };
        write_meta(meta, &map)?;
        write_meta(
            chunk_alloc_bitmap_begin(meta, info.nentries, info.block_size),
            &alloc,
        )?;
        if let Some(crcs) = crcs {
            write_meta(
                chunk_crc_begin(meta, info.chunk_blocks, info.block_size),
                &crcs,
            )?;
        }
    }
    Ok(filled)
}

// The whole allocation bitmap is initialized, including its zero tail.
fn mark_alloc_loaded(info: &mut CubestorHeader) {
    info.alloc_loaded_pages =
        (alloc_page_count(info.nentries, info.block_size) as u32).saturating_mul(info.chunk_count);
}

fn import_temp_name(uuid: [u8; 16], node_id: &str) -> cubestor::Result<String> {
    let tmp = format!(
        "{IMPORT_PREFIX}{:032x}.{node_id}",
        u128::from_be_bytes(uuid)
    );
    if node_id.is_empty()
        || matches!(node_id, "." | "..")
        || !node_id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"._-".contains(&b))
        || tmp.len() > 255
    {
        return Err(Error::einval(
            "invalid --node-id: expected 1-214 ASCII letters, digits, '.', '_' or '-'",
        ));
    }
    Ok(tmp)
}

struct ImportTarget<'a> {
    store: &'a dyn SharedStore,
    path: String,
    // Only a primary destination conflict means the requested volume exists.
    // A local cache collision must not tell Cubelet to reuse a shared image.
    secondary: bool,
}

impl ImportTarget<'_> {
    fn conflict(&self) -> Error {
        Error::eexist(format!("{} already exists", self.path)).with_code(if self.secondary {
            ErrorCode::AlreadyExists
        } else {
            ErrorCode::VolumeAlreadyExists
        })
    }

    fn preflight(&self, name: &str) -> cubestor::Result<()> {
        if !self.store.supports_rename_noreplace() {
            return Err(Error::enotsup(format!(
                "{}: import requires atomic no-replace rename",
                self.path
            )));
        }
        // This is only a fast path. The atomic rename arbitrates concurrent imports.
        match self.store.open_volume(name, false) {
            Ok(_) => Err(self.conflict()),
            Err(e) if e.errno == libc::ENOENT => Ok(()),
            Err(e) => Err(context(e, format!("lookup {}", self.path))),
        }
    }
}

struct StagedImport<'a> {
    target: &'a ImportTarget<'a>,
    volume: Option<Box<dyn SharedVolume>>,
    temporary: Option<&'a str>,
}

impl StagedImport<'_> {
    fn volume(&self) -> &dyn SharedVolume {
        self.volume.as_deref().expect("import stage is open")
    }

    fn publish(&mut self, name: &str) -> cubestor::Result<()> {
        let target = self.target;
        let tmp = self.temporary.expect("import published only once");
        target
            .store
            .rename_volume_noreplace(tmp, name)
            .map_err(|e| {
                if e.errno == libc::EEXIST {
                    target.conflict()
                } else {
                    context(e, format!("publish {}", target.path))
                }
            })?;
        // The rename is irreversible, even if fsync or the next target fails.
        self.temporary = None;
        target
            .store
            .sync_namespace()
            .map_err(|e| context(e, format!("fsync {}", target.path)))
    }
}

impl Drop for StagedImport<'_> {
    fn drop(&mut self) {
        // Drop runs before the fields, and some stores reject unlink while open.
        drop(self.volume.take());
        // On an ambiguous RPC failure the rename may already have committed.
        // Never remove the final name, only our own exclusively created stage.
        if let Some(tmp) = self.temporary {
            if let Ok(true) = self.target.store.remove_volume(tmp) {
                let _ = self.target.store.sync_namespace();
            }
        }
    }
}

fn write_imported_images(
    shared: &SharedEnd,
    local_dir: Option<&str>,
    overlay: bool,
    name: &str,
    tmp: &str,
    info: &CubestorHeader,
    source: &ImageSource,
) -> cubestor::Result<u64> {
    let directory;
    let first: &dyn SharedStore = match shared {
        SharedEnd::Directory(dir) => {
            directory = DirectoryShared::open(Path::new(dir))?;
            &directory
        }
        SharedEnd::Store(store, _) => store.as_ref(),
    };
    let local = local_dir
        .map(|dir| DirectoryShared::open(Path::new(dir)))
        .transpose()?;
    let primary = ImportTarget {
        store: first,
        path: path_join_str(shared_label(shared), name),
        secondary: false,
    };
    let secondary = local
        .as_ref()
        .zip(local_dir)
        .map(|(store, dir)| ImportTarget {
            store,
            path: path_join_str(dir, name),
            secondary: true,
        });

    // Check in reverse publication order, but report shared conflicts first.
    // A peer that already published its local copy also published shared.
    let local_check = secondary.as_ref().map_or(Ok(()), |t| t.preflight(name));
    primary.preflight(name)?;
    local_check?;
    let mut staged = Vec::new();
    for target in std::iter::once(&primary).chain(&secondary) {
        let volume = target
            .store
            .create_volume(tmp, image_len(info))
            .map_err(|e| context(e, format!("stage {} as {tmp}", target.path)))?;
        staged.push(StagedImport {
            target,
            volume: Some(volume),
            temporary: Some(tmp),
        });
    }
    crash_at("import-after-create");
    let filled = populate_cubestor_image(
        info,
        |offset, buf| source.read_at(offset, buf),
        |offset, buf| {
            for stage in &staged {
                stage
                    .volume()
                    .write_at(offset, buf)
                    .map_err(|e| context(e, format!("write {}", stage.target.path)))?;
            }
            Ok(())
        },
    )?;
    for stage in &mut staged {
        let path = &stage.target.path;
        let volume = stage.volume();
        let sync = || {
            volume
                .sync_data()
                .map_err(|e| context(e, format!("fdatasync {path}")))
        };
        sync()?;
        let mut header = info.clone();
        let write_local = !overlay || stage.target.secondary;
        if write_local {
            mark_alloc_loaded(&mut header);
            if overlay {
                header.local_flags |= CUBESTOR_L_F_RECLAIMABLE | CUBESTOR_L_F_READONLY;
            }
        }
        write_volume_headers(volume, &header, path, write_local)?;
        sync()?;
        // Close both layers before publishing either name.
        drop(stage.volume.take());
    }
    crash_at("import-before-publish");
    for stage in &mut staged {
        stage.publish(name)?;
        if overlay && !stage.target.secondary {
            crash_at("import-after-shared");
        }
    }
    Ok(filled)
}

fn cmd_import(args: &[String], overlay: bool) {
    let mut file: Option<&str> = None;
    let mut node_id = "unknown";
    let mut dir: Option<&str> = None;
    let mut local_dir: Option<&str> = None;
    let mut name: Option<&str> = None;
    let mut priority_arg: Option<u32> = None;
    let mut type_arg: Option<&str> = None;
    let mut block_size_arg: Option<u32> = None;
    let mut journal_size = 0u64;
    let mut verify = false;
    let mut cache = LocalCacheOptions::default();
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--file" => file = Some(need(args, &mut i)),
            "--node-id" => node_id = need(args, &mut i),
            "--dir" => dir = Some(need(args, &mut i)),
            "--shared-dir" if overlay => dir = Some(need(args, &mut i)),
            "--local-dir" => local_dir = Some(need(args, &mut i)),
            "--name" => name = Some(need(args, &mut i)),
            "--priority" => priority_arg = Some(parse_priority(need(args, &mut i))),
            "--type" => type_arg = Some(need(args, &mut i)),
            "--block-size" => block_size_arg = Some(parse_block_size(need(args, &mut i))),
            "--journal-size" => journal_size = parse_journal_size(need(args, &mut i)),
            "--verify" => verify = true,
            _ if parse_cache_option(args, &mut i, &mut cache) => {}
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    let priority = resolve_volume_priority(priority_arg, type_arg);
    if !overlay && local_dir.is_some() {
        die("local import does not use --local-dir");
    }
    if overlay {
        local_dir = pick(local_dir, default_local());
    }
    let shared = if overlay {
        match nonempty(dir).or_else(|| nonempty(default_create_dir(DirFamily::Image))) {
            Some(path) => SharedEnd::Directory(path.to_string()),
            None if configured_shared_plugin().is_some() || configured_shared_grpc().is_some() => {
                open_configured_store()
            }
            None => die("import needs --file, --dir, and --name"),
        }
    } else {
        match pick(dir, default_create_dir(DirFamily::Local)) {
            Some(path) => SharedEnd::Directory(path.to_string()),
            None => die("import needs --file, --dir, and --name"),
        }
    };
    let (Some(file), Some(name)) = (file, name) else {
        die("import needs --file, --dir, and --name");
    };
    check_valid_name(name);
    if let Some(local) = local_dir {
        if shared_same_as_local(local, &shared) {
            die("local-dir and shared-dir must be different directories");
        }
    }
    let shared_name = shared_label(&shared).to_string();

    let uuid = new_volume_uuid().unwrap_or_else(|e| die_io("uuid", e));
    let tmp = import_temp_name(uuid, node_id).unwrap_or_else(|e| die_error(e));
    let source = open_import_source(file);
    let block_size = block_size_arg.unwrap_or_else(|| source.default_block_size());
    cache
        .validate_block_size(block_size, 0)
        .unwrap_or_else(|e| die_error(e));
    let virtual_size = source.virtual_size();
    if virtual_size == 0 || virtual_size % (block_size as u64) != 0 {
        die(format!(
            "virtual size must be a positive multiple of {block_size}"
        ));
    }
    if !overlay && journal_size != 0 {
        die("local import does not use --journal-size");
    }
    let mut info = match CubestorHeader::with_journal_verify(
        virtual_size,
        name,
        "",
        block_size,
        journal_size,
        verify,
    ) {
        Ok(h) => h,
        Err(e) => die_error(context(e, "size")),
    };
    info.uuid = uuid;
    // Import publishes a complete image immediately, so its shared copy must
    // carry the priority that a later prepare should recover.
    info.priority = priority;
    info.block_count = info.nentries;
    info.global_flags |= CUBESTOR_G_F_FULL;
    info.sync_state = CUBESTOR_SYNC_SYNCED;
    let imported_at = unix_time();
    info.last_sync_time = imported_at;
    info.last_meta_write_time = imported_at;
    // An import is a new volume even for a FULL Cubestor source.
    cache.resolve(&info).initialize_volume(&mut info);

    let blocks = write_imported_images(&shared, local_dir, overlay, name, &tmp, &info, &source)
        .unwrap_or_else(|e| die_error(e));
    if let Some(local) = local_dir {
        say!(
            "imported {file} -> {shared_name}/{name} and {local}/{name} bytes {virtual_size} blocks {blocks}"
        );
    } else {
        say!("imported {file} -> {shared_name}/{name} bytes {virtual_size} blocks {blocks}");
    }
}

// ============================================================================
// clone
// ============================================================================

fn copy_range_timed(in_fd: RawFd, out_fd: RawFd, start: u64, len: u64) -> cubestor::Result<()> {
    let mut in_off: libc::off_t = start as libc::off_t;
    let mut out_off: libc::off_t = start as libc::off_t;
    let mut left = len;
    let mut fallback = false;
    let mut buf: Vec<u8> = Vec::new();

    // Use Linux's MAX_RW_COUNT (~2 GiB - 4 KiB) so FUSE/JuiceFS filesystems
    // complete a multi-gigabyte clone in 1-2 copy_file_range round trips
    // instead of dozens of 16 MiB chunks.
    const COPY_FILE_RANGE_CHUNK: u64 = 0x7fff_f000;

    while left > 0 {
        let chunk = left.min(COPY_FILE_RANGE_CHUNK) as usize;
        let n: usize;
        if !fallback {
            let t = debug_start();
            // SAFETY: `in_off` and `out_off` point to valid local `off_t` values; kernel validates fds.
            let rc = unsafe {
                libc::syscall(
                    libc::SYS_copy_file_range,
                    in_fd,
                    &mut in_off as *mut libc::off_t,
                    out_fd,
                    &mut out_off as *mut libc::off_t,
                    chunk,
                    0u32,
                )
            };
            account(OP_COPY_FILE_RANGE, t);
            if rc < 0 {
                let err = io::Error::last_os_error();
                match err.raw_os_error() {
                    Some(libc::EINTR) => continue,
                    Some(libc::EXDEV | libc::ENOSYS | libc::EINVAL | libc::EOPNOTSUPP) => {
                        if !ERROR_FORMAT_JSON.load(Ordering::Relaxed) {
                            eprintln!("cubestorcli: copy_file_range: {}, using read/write", err);
                        }
                        fallback = true;
                        buf = vec![0u8; 1024 * 1024];
                        continue;
                    }
                    _ => return Err(context(err, "copy_file_range")),
                }
            }
            if rc == 0 {
                return Err(Error::eio("short copy"));
            }
            n = rc as usize;
        } else {
            let nread = chunk.min(buf.len());
            let t = debug_start();
            pread_full(in_fd, &mut buf[..nread], in_off as u64)
                .map_err(|e| context(e, "read source"))?;
            pwrite_full(out_fd, &buf[..nread], out_off as u64)
                .map_err(|e| context(e, "write destination"))?;
            in_off += nread as libc::off_t;
            out_off += nread as libc::off_t;
            n = nread;
            account(OP_READ_WRITE, t);
        }
        left -= n as u64;
    }
    Ok(())
}

// A retry on a newly opened fd may not see a previous writeback error.
// Only a local source with device writes has authoritative data at risk.
fn sync_local_source(
    fd: &OwnedFd,
    path: &str,
    info: &CubestorHeader,
    mark: impl FnOnce(u64) -> io::Result<()>,
) -> cubestor::Result<()> {
    try_fsync_fd_timed(fd.as_raw_fd(), path).map_err(|mut err| {
        if info.last_dev_write_time != 0 {
            if let Err(marker) = mark(info.local_header_begin) {
                err.message
                    .push_str(&format!("; cannot persist WRITE_ERROR_SEEN: {marker}"));
            }
        }
        err
    })
}

struct CloneSide<'a> {
    dir: String,
    src_path: String,
    dst_path: String,
    src_fd: OwnedFd,
    src_size: u64,
    name: String,
    base_name: String,
    uuid: [u8; CUBESTOR_ID_HASH_LEN],
    base_uuid: [u8; CUBESTOR_ID_HASH_LEN],
    priority: u32,
    local_source: Option<&'a CubestorHeader>,
    follow: bool,
    /// The local source was already `SYNCED` and its shared file is `FULL`.
    /// Only the cloned local image uses this. An unsynced source stays
    /// non-delta so its next sync republishes the whole local image.
    delta: bool,
    extra_local_flags: u64,
    dst_fd: Option<OwnedFd>,
}

impl<'a> CloneSide<'a> {
    fn cleanup(&self) {
        let _ = fs::remove_file(&self.dst_path);
        let _ = fsync_dir(Path::new(&self.dir));
    }

    #[allow(clippy::too_many_arguments)]
    fn prepare(
        dir: &str,
        src_name: &str,
        dst_name: &str,
        src_fd: OwnedFd,
        src_size: u64,
        name: &str,
        base_name: &str,
        uuid: [u8; CUBESTOR_ID_HASH_LEN],
        base_uuid: [u8; CUBESTOR_ID_HASH_LEN],
        priority: u32,
        local_source: Option<&'a CubestorHeader>,
        follow: bool,
        delta: bool,
        extra_local_flags: u64,
        cleanup_other: Option<&mut CloneSide<'_>>,
    ) -> Self {
        let fail_with = |cleanup: Option<&mut CloneSide<'_>>, msg: Error| -> ! {
            if let Some(c) = cleanup {
                c.cleanup();
            }
            die_error(msg)
        };

        let src_path = path_join_str(dir, src_name);
        let dst_path = path_join_str(dir, dst_name);

        let dst_fd = match open_path(
            Path::new(&dst_path),
            libc::O_RDWR | libc::O_CREAT | libc::O_EXCL | libc::O_CLOEXEC,
            0o644,
        ) {
            Ok(fd) => fd,
            Err(e) => {
                let msg = if e.raw_os_error() == Some(libc::EEXIST) {
                    Error::eexist(format!("{dst_path} already exists"))
                        .with_code(ErrorCode::VolumeAlreadyExists)
                } else {
                    context(e, format!("create {dst_path}"))
                };
                fail_with(cleanup_other, msg);
            }
        };
        // Only local images participate in flock coordination with cubestord,
        // sync, and reclaim. Taking LOCK_EX on a newly O_CREAT|O_EXCL shared
        // file adds a remote distributed flock round trip on FUSE backends
        // without protecting against any reader or reclaim worker.
        if local_source.is_some() {
            if let Err(e) = lock_file_ex(dst_fd.as_raw_fd()) {
                drop(dst_fd);
                let _ = fs::remove_file(&dst_path);
                let _ = fsync_dir(Path::new(dir));
                fail_with(cleanup_other, context(e, format!("flock {dst_path}")));
            }
        }

        Self {
            dir: dir.to_string(),
            src_path,
            dst_path,
            src_fd,
            src_size,
            name: name.to_string(),
            base_name: base_name.to_string(),
            uuid,
            base_uuid,
            priority,
            local_source,
            follow,
            delta,
            extra_local_flags,
            dst_fd: Some(dst_fd),
        }
    }

    /// A shared clone only patches changed template fields. A local clone
    /// also initializes its local header and clears the copied delta bitmap.
    /// The bitmap starts empty so follow still tracks the parent; `DELTA` is
    /// set only when that parent was already a synced baseline.
    fn copy_in_place(&self, template: Option<CacheTemplate>) -> cubestor::Result<()> {
        let src_fd = self.src_fd.as_raw_fd();
        let copy_size = if let Some(parent) = self.local_source {
            sync_local_source(&self.src_fd, &self.src_path, parent, |begin| {
                // Cloning only requires read access. On failure, reopen the
                // pinned inode for marking, never a replacement at src_path.
                let file = fs::OpenOptions::new()
                    .read(true)
                    .write(true)
                    .open(format!("/proc/self/fd/{src_fd}"))?;
                persist_write_error(&file.into(), begin)
            })?;
            let st =
                fstat_fd(src_fd).map_err(|e| context(e, format!("fstat {}", self.src_path)))?;
            st.st_size.max(0) as u64
        } else {
            self.src_size
        };

        let dst_fd = self
            .dst_fd
            .as_ref()
            .ok_or_else(|| Error::eio(format!("clone destination {} is closed", self.dst_path)))?;
        // SAFETY: `dst_fd` is a valid open writable destination descriptor.
        if copy_size < CUBESTOR_HEADER_SIZE as u64
            && unsafe { libc::ftruncate(dst_fd.as_raw_fd(), CUBESTOR_HEADER_SIZE as libc::off_t) }
                < 0
        {
            return Err(context(
                io::Error::last_os_error(),
                format!("ftruncate {}", self.dst_path),
            ));
        }
        if copy_size > 0 {
            copy_range_timed(src_fd, dst_fd.as_raw_fd(), 0, copy_size)?;
        }
        if self.local_source.is_none() {
            if let Some(template) = template {
                pwrite_full(
                    dst_fd.as_raw_fd(),
                    &template.bytes(),
                    CUBESTOR_OFF_CACHE_POLICY as u64,
                )
                .map_err(|e| context(e, format!("write cache template {}", self.dst_path)))?;
            }
            return Ok(());
        }

        let mut info = read_header(src_fd).map_err(|e| context(e, &self.src_path))?;
        // A live parent can latch a write error while the copy is in progress.
        check_publishable(&info, &self.src_path)?;

        set_name(&mut info.name, &self.name);
        set_name(&mut info.base_name, &self.base_name);
        info.uuid = self.uuid;
        info.base_uuid = self.base_uuid;
        info.priority = self.priority;
        let template = template.unwrap_or_else(|| info.cache_template());
        template.initialize_volume(&mut info);
        info.sync_state = CUBESTOR_SYNC_UNSYNCED;
        let mut local_flags = 0;
        if self.follow {
            local_flags |= CUBESTOR_L_F_FOLLOW;
        }
        if self.delta {
            local_flags |= CUBESTOR_L_F_DELTA;
        }
        local_flags |= self.extra_local_flags;
        info.local_flags = local_flags;
        info.local_header_present = true;
        let cloned_at = unix_time();
        info.last_dev_write_time = 0;
        info.last_copyup_time = 0;
        info.local_clone_time = cloned_at;
        info.last_meta_write_time = cloned_at;

        let delta_len = align4096(bitmap_bytes(info.nentries));
        for chunk in 0..info.chunk_count.max(1) {
            let meta = chunk_meta_begin(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                chunk,
            );
            punch_hole_or_zero(
                dst_fd.as_raw_fd(),
                chunk_delta_bitmap_begin(meta, info.nentries, info.block_size),
                delta_len,
            )
            .map_err(|e| context(e, format!("clear delta bitmap {}", self.dst_path)))?;
        }
        // The copy already holds the source global header, including fields
        // this version does not define. Patch only priority and the template.
        let mut global = [0u8; CUBESTOR_HEADER_SIZE];
        pread_full(dst_fd.as_raw_fd(), &mut global, 0)
            .map_err(|e| context(e, format!("read global header {}", self.dst_path)))?;
        patch_u32(&mut global, CUBESTOR_OFF_PRIORITY, self.priority);
        template.patch_global(&mut global);
        pwrite_full(dst_fd.as_raw_fd(), &global, 0)
            .map_err(|e| context(e, format!("write global header {}", self.dst_path)))?;
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        pread_full(dst_fd.as_raw_fd(), &mut local, info.local_header_begin)
            .map_err(|e| context(e, format!("read local header {}", self.dst_path)))?;
        local_header_update(&mut local, &info);
        pwrite_full(dst_fd.as_raw_fd(), &local, info.local_header_begin)
            .map_err(|e| context(e, format!("write local header {}", self.dst_path)))?;
        Ok(())
    }
}

fn clone_template(cache: LocalCacheOptions, parent: &CubestorHeader) -> CacheTemplate {
    cache
        .validate_block_size(parent.block_size, parent.global_cache_policy)
        .unwrap_or_else(|e| die_error(e));
    cache.resolve(parent)
}

#[allow(clippy::too_many_arguments)]
fn clone_through_store(
    local_dir: &str,
    store: &Arc<dyn SharedStore>,
    label: &str,
    src_name: &str,
    dst_name: &str,
    priority: u32,
    follow: bool,
    cache: LocalCacheOptions,
    extra_local_flags: u64,
) {
    if shared_same_as_local(
        local_dir,
        &SharedEnd::Store(Arc::clone(store), label.to_string()),
    ) {
        die("local and shared directories are the same");
    }
    let src = store.open_volume(src_name, false).unwrap_or_else(|error| {
        die_error(store_source_error(
            &format!("open {label}/{src_name}"),
            error,
        ))
    });
    let src_info = read_volume_header(src.as_ref())
        .unwrap_or_else(|error| die_error(context(error, format!("{label}/{src_name}"))));
    check_publishable(&src_info, &format!("{label}/{src_name}")).unwrap_or_else(|e| die_error(e));
    drop(src);

    let local_src = path_join_str(local_dir, src_name);
    let local_src_exists = match fs::metadata(&local_src) {
        Ok(_) => true,
        Err(error) if error.kind() == io::ErrorKind::NotFound => false,
        Err(error) => die_io(format!("stat {local_src}"), error),
    };
    if !local_src_exists {
        if extra_local_flags != 0 {
            die("cannot set local flags on shared-only clone without local source");
        }
        let template = clone_template(cache, &src_info);
        let patch = (template != src_info.cache_template()).then_some(template);
        let local_dst = path_join_str(local_dir, dst_name);
        match fs::symlink_metadata(&local_dst) {
            Ok(_) => die_coded(
                ErrorCode::VolumeAlreadyExists,
                libc::EEXIST,
                format!("{local_dst} already exists"),
            ),
            Err(error) if error.kind() == io::ErrorKind::NotFound => {}
            Err(error) => die_io(format!("stat {local_dst}"), error),
        }
        if let Err(error) = copy_store_volume(store, src_name, dst_name, patch) {
            die_error(context(error, "clone failed"));
        }
        say!("cloned {label}/{src_name} -> {label}/{dst_name}");
        return;
    }

    let parent_fd = open_path(Path::new(&local_src), libc::O_RDONLY | libc::O_CLOEXEC, 0)
        .unwrap_or_else(|error| die_io(format!("open {local_src}"), error));
    let local_st = fstat_fd(parent_fd.as_raw_fd())
        .unwrap_or_else(|error| die_io(format!("fstat {local_src}"), error));
    if (local_st.st_mode & libc::S_IFMT) != libc::S_IFREG {
        die(format!("{local_src} is not a regular file"));
    }
    let local_size = local_st.st_size.max(0) as u64;
    match lock_file_try_shared(parent_fd.as_raw_fd()) {
        Ok(_) => {}
        Err(error) => die_io(format!("flock {local_src}"), error),
    }
    let parent = load_publishable_info(parent_fd.as_raw_fd(), &local_src);
    check_overlay_pair_metadata(
        &parent,
        &src_info,
        &local_src,
        &format!("{label}/{src_name}"),
    );
    let template = clone_template(cache, &parent);
    let patch = (template != src_info.cache_template()).then_some(template);
    let delta = parent.sync_state == CUBESTOR_SYNC_SYNCED
        && (src_info.global_flags & CUBESTOR_G_F_FULL) != 0;
    let uuid = new_volume_uuid().unwrap_or_else(|error| die_io("uuid", error));
    let local = CloneSide::prepare(
        local_dir,
        src_name,
        dst_name,
        parent_fd,
        local_size,
        dst_name,
        parent.name_str(),
        uuid,
        parent.uuid,
        priority,
        Some(&parent),
        follow,
        delta,
        extra_local_flags,
        None,
    );
    let (lres, sres) = thread::scope(|s| {
        let lh = s.spawn(|| local.copy_in_place(Some(template)));
        let sh = s.spawn(|| copy_store_volume(store, src_name, dst_name, patch));
        (lh.join(), sh.join())
    });
    let failed = match (&lres, &sres) {
        (Ok(Ok(_)), Ok(Ok(_))) => None,
        (Ok(Err(e)), _) => Some(e.clone()),
        (_, Ok(Err(e))) => Some(e.clone()),
        _ => Some(Error::eio("clone thread panicked")),
    };
    if let Some(error) = failed {
        local.cleanup();
        if matches!(sres, Ok(Ok(_))) {
            let _ = store.remove_volume(dst_name);
            let _ = store.sync_namespace();
        }
        die_error(context(error, "clone failed"));
    }
    say!("cloned {} -> {}", local.src_path, local.dst_path);
    say!("cloned {label}/{src_name} -> {label}/{dst_name}");
}

fn cmd_clone(args: &[String]) {
    let mut local_dir: Option<&str> = None;
    let mut shared_dir: Option<&str> = None;
    let mut src_name: Option<&str> = None;
    let mut dst_name: Option<&str> = None;
    let mut priority_arg: Option<u32> = None;
    let mut type_arg: Option<&str> = None;
    let mut follow = false;
    let mut cache = LocalCacheOptions::default();
    let mut extra_local_flags: u64 = 0;

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--local-dir" => local_dir = Some(need(args, &mut i)),
            "--shared-dir" | "--dir" => shared_dir = Some(need(args, &mut i)),
            "--src" => src_name = Some(need(args, &mut i)),
            "--dst" => dst_name = Some(need(args, &mut i)),
            "--priority" => priority_arg = Some(parse_priority(need(args, &mut i))),
            "--type" => type_arg = Some(need(args, &mut i)),
            "--follow" => follow = parse_follow(need(args, &mut i)),
            "--readonly" => extra_local_flags |= CUBESTOR_L_F_READONLY,
            _ if parse_cache_option(args, &mut i, &mut cache) => {}
            s if !s.starts_with('-') => {
                if src_name.is_none() {
                    src_name = Some(s);
                } else if dst_name.is_none() {
                    dst_name = Some(s);
                } else {
                    die("too many file names for clone");
                }
            }
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }

    let priority = resolve_volume_priority(priority_arg, type_arg);
    let local_dir = pick(local_dir, default_local());
    let shared = match resolve_shared(shared_dir) {
        Some(shared) => shared,
        None => die("clone needs --local-dir, --shared-dir, and two file names (SRC DST)"),
    };
    let (Some(local_dir), Some(src_name), Some(dst_name)) = (local_dir, src_name, dst_name) else {
        die("clone needs --local-dir, --shared-dir, and two file names (SRC DST)");
    };

    check_valid_name(src_name);
    check_valid_name(dst_name);
    if src_name == dst_name {
        die("clone source and destination must be different names");
    }
    if let SharedEnd::Store(store, label) = &shared {
        clone_through_store(
            local_dir,
            store,
            label,
            src_name,
            dst_name,
            priority,
            follow,
            cache,
            extra_local_flags,
        );
        return;
    }
    let shared_dir = match &shared {
        SharedEnd::Directory(dir) => dir.as_str(),
        SharedEnd::Store(_, _) => unreachable!("store clone returned above"),
    };

    let lmeta = fs::metadata(local_dir).unwrap_or_else(|e| die_io(format!("stat {local_dir}"), e));
    let smeta =
        fs::metadata(shared_dir).unwrap_or_else(|e| die_io(format!("stat {shared_dir}"), e));
    if lmeta.dev() == smeta.dev() && lmeta.ino() == smeta.ino() {
        die("local and shared directories are the same");
    }

    let shared_src = path_join_str(shared_dir, src_name);
    let sfd = open_path(Path::new(&shared_src), libc::O_RDONLY | libc::O_CLOEXEC, 0)
        .unwrap_or_else(|e| {
            if e.raw_os_error() == Some(libc::ENOENT) {
                die_io_coded(ErrorCode::SourceNotFound, format!("open {shared_src}"), e);
            }
            die_io(format!("open {shared_src}"), e)
        });
    let shared_st =
        fstat_fd(sfd.as_raw_fd()).unwrap_or_else(|e| die_io(format!("fstat {shared_src}"), e));
    if (shared_st.st_mode & libc::S_IFMT) != libc::S_IFREG {
        die(format!("{shared_src} is not a regular file"));
    }
    let shared_size = shared_st.st_size.max(0) as u64;
    let src_info = load_publishable_info(sfd.as_raw_fd(), &shared_src);

    let local_src = path_join_str(local_dir, src_name);
    let uuid = new_volume_uuid().unwrap_or_else(|e| die_io("uuid", e));
    let base_uuid = [0u8; CUBESTOR_ID_HASH_LEN];
    let parent_fd = match open_path(Path::new(&local_src), libc::O_RDONLY | libc::O_CLOEXEC, 0) {
        Ok(fd) => Some(fd),
        Err(e) if e.kind() == io::ErrorKind::NotFound => None,
        Err(e) => die_io(format!("open {local_src}"), e),
    };

    // A volume may exist only in shared-dir when this node has not materialized
    // it yet. In that case clone the shared baseline and let prepare/attach
    // create the destination local file on the node that will run it.
    let Some(parent_fd) = parent_fd else {
        if extra_local_flags != 0 {
            die("cannot set local flags on shared-only clone without local source");
        }
        let template = clone_template(cache, &src_info);
        let patch = (template != src_info.cache_template()).then_some(template);
        let local_dst = path_join_str(local_dir, dst_name);
        match fs::symlink_metadata(&local_dst) {
            Ok(_) => die_coded(
                ErrorCode::VolumeAlreadyExists,
                libc::EEXIST,
                format!("{local_dst} already exists"),
            ),
            Err(e) if e.kind() == io::ErrorKind::NotFound => {}
            Err(e) => die_io(format!("stat {local_dst}"), e),
        }

        let shared = CloneSide::prepare(
            shared_dir,
            src_name,
            dst_name,
            sfd,
            shared_size,
            dst_name,
            src_info.name_str(),
            uuid,
            base_uuid,
            priority,
            None,
            follow,
            false,
            0,
            None,
        );
        if let Err(e) = shared.copy_in_place(patch) {
            shared.cleanup();
            die_error(context(e, "clone failed"));
        }
        say!("cloned {} -> {}", shared.src_path, shared.dst_path);
        return;
    };

    let local_st =
        fstat_fd(parent_fd.as_raw_fd()).unwrap_or_else(|e| die_io(format!("fstat {local_src}"), e));
    if (local_st.st_mode & libc::S_IFMT) != libc::S_IFREG {
        die(format!("{local_src} is not a regular file"));
    }
    let local_size = local_st.st_size.max(0) as u64;
    // A shared lock keeps reclaim from taking its exclusive lock while this
    // clone reads the parent. If an exclusive holder already exists (for
    // example a daemon session), that holder itself blocks reclaim, so keep
    // using this same open file description rather than reopening by name.
    match lock_file_try_shared(parent_fd.as_raw_fd()) {
        Ok(_) => {}
        Err(e) => die_io(format!("flock {local_src}"), e),
    }
    let parent = load_publishable_info(parent_fd.as_raw_fd(), &local_src);
    check_overlay_pair_metadata(&parent, &src_info, &local_src, &shared_src);
    let template = clone_template(cache, &parent);
    let patch = (template != src_info.cache_template()).then_some(template);
    let base_uuid = parent.uuid;
    let base_name = parent.name_str().to_string();
    // `SYNCED` is written only after shared data, map, and allocation bits are
    // durable. A synced local is therefore a stable baseline and the child can
    // publish later writes only. An unsynced local, including one whose sync is
    // still publishing into an already-FULL shared file, is not that baseline:
    // the two copied files together hold the full image, and the child's own
    // sync must publish it instead of trusting the copied delta bitmap.
    let delta = parent.sync_state == CUBESTOR_SYNC_SYNCED
        && (src_info.global_flags & CUBESTOR_G_F_FULL) != 0;

    let mut local = CloneSide::prepare(
        local_dir,
        src_name,
        dst_name,
        parent_fd,
        local_size,
        dst_name,
        &base_name,
        uuid,
        base_uuid,
        priority,
        Some(&parent),
        follow,
        delta,
        extra_local_flags,
        None,
    );
    let shared = CloneSide::prepare(
        shared_dir,
        src_name,
        dst_name,
        sfd,
        shared_size,
        dst_name,
        src_info.name_str(),
        uuid,
        base_uuid,
        priority,
        None,
        follow,
        false,
        0,
        Some(&mut local),
    );

    let (lres, sres) = thread::scope(|s| {
        let lh = s.spawn(|| local.copy_in_place(Some(template)));
        let sh = s.spawn(|| shared.copy_in_place(patch));
        (lh.join(), sh.join())
    });

    let failed = match (&lres, &sres) {
        (Ok(Ok(_)), Ok(Ok(_))) => None,
        (Ok(Err(e)), _) => Some(e.clone()),
        (_, Ok(Err(e))) => Some(e.clone()),
        _ => Some(Error::eio("clone thread panicked")),
    };
    if let Some(err) = failed {
        local.cleanup();
        shared.cleanup();
        die_error(context(err, "clone failed"));
    }
    say!("cloned {} -> {}", local.src_path, local.dst_path);
    say!("cloned {} -> {}", shared.src_path, shared.dst_path);
}

// ============================================================================
// sync
// ============================================================================

fn crash_at(point: &str) {
    if env::var("CUBESTOR_CRASH_AT").ok().as_deref() == Some(point) {
        process::exit(99);
    }
}

fn check_overlay_pair_metadata(
    local_info: &CubestorHeader,
    shared_info: &CubestorHeader,
    local_path: &str,
    shared_path: &str,
) {
    if let Some(field) = overlay_pair_mismatch(local_info, shared_info) {
        die_coded(
            ErrorCode::MetadataMismatch,
            libc::EIO,
            format!("{local_path} and {shared_path} metadata field {field} differs"),
        );
    }
}

trait SharedSink {
    fn read_exact(&self, offset: u64, buf: &mut [u8]) -> io::Result<()>;
    fn write_exact(&self, offset: u64, buf: &[u8]) -> io::Result<()>;
    fn file_len(&self) -> io::Result<u64>;
    fn datasync(&self) -> io::Result<()>;
    fn discard(&self, offset: u64, len: u64) -> io::Result<()>;
    fn try_lock(&self) -> io::Result<bool>;
}

struct FdSink(RawFd);

impl SharedSink for FdSink {
    fn read_exact(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
        pread_full(self.0, buf, offset)
    }
    fn write_exact(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
        pwrite_full(self.0, buf, offset)
    }
    fn file_len(&self) -> io::Result<u64> {
        Ok(fstat_fd(self.0)?.st_size as u64)
    }
    fn datasync(&self) -> io::Result<()> {
        fdatasync_fd(self.0)
    }
    fn discard(&self, offset: u64, len: u64) -> io::Result<()> {
        punch_hole_or_zero(self.0, offset, len)
    }
    fn try_lock(&self) -> io::Result<bool> {
        lock_file_try(self.0)
    }
}

struct VolSink<'a>(&'a dyn SharedVolume);

impl SharedSink for VolSink<'_> {
    fn read_exact(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
        self.0.read_at(offset, buf)
    }
    fn write_exact(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
        self.0.write_at(offset, buf)
    }
    fn file_len(&self) -> io::Result<u64> {
        self.0.get_size()
    }
    fn datasync(&self) -> io::Result<()> {
        self.0.sync_data()
    }
    fn discard(&self, offset: u64, len: u64) -> io::Result<()> {
        self.0.zero_range(offset, len)
    }
    fn try_lock(&self) -> io::Result<bool> {
        self.0.lock_exclusive(true)
    }
}

fn check_sync_file_length(
    local_fd: RawFd,
    shared: &dyn SharedSink,
    local_path: &str,
    shared_path: &str,
) {
    let local_stat =
        fstat_fd(local_fd).unwrap_or_else(|e| die_io(format!("fstat {local_path}"), e));
    let shared_len = shared
        .file_len()
        .unwrap_or_else(|e| die_io(format!("fstat {shared_path}"), e));
    if local_stat.st_size as u64 != shared_len {
        die_coded(
            ErrorCode::MetadataMismatch,
            libc::EIO,
            format!(
                "{local_path} and {shared_path} lengths differ: local {} shared {shared_len}",
                local_stat.st_size
            ),
        );
    }
}

fn delta_bit(bitmap: &[u8], page: usize, nentries: u32) -> bool {
    let n = nentries as usize;
    if n == 0 {
        return false;
    }
    let stride = bitmap_bytes(nentries) as usize;
    let chunk = page / n;
    let local = page % n;
    let byte = chunk * stride + local / 8;
    byte < bitmap.len() && (bitmap[byte] & (1u8 << (local % 8))) != 0
}

/// Split one run of map pages into per-chunk entry ranges.
///
/// A map page holds `entries_per_page` entries and can cover more than one
/// chunk when a chunk is smaller than that page. The file offset of each
/// piece is in that chunk's own map.
fn map_run_slices(
    start_page: usize,
    run_pages: usize,
    entries_per_page: usize,
    nentries: usize,
    map_len: usize,
) -> Vec<(usize, usize)> {
    let mut out = Vec::new();
    if entries_per_page == 0 || nentries == 0 || run_pages == 0 {
        return out;
    }
    let end_entry = start_page
        .saturating_add(run_pages)
        .saturating_mul(entries_per_page)
        .min(map_len);
    let mut entry = start_page.saturating_mul(entries_per_page).min(map_len);
    while entry < end_entry {
        let next_chunk = (entry / nentries + 1) * nentries;
        let last = end_entry.min(next_chunk);
        if last <= entry {
            break;
        }
        out.push((entry, last));
        entry = last;
    }
    out
}

fn merge_alloc_bitmap_prefix(
    local_fd: RawFd,
    shared_sink: &dyn SharedSink,
    offset: u64,
    len: u64,
    local_path: &str,
    shared_path: &str,
) {
    const CHUNK: usize = 1024 * 1024;
    let mut local = vec![0u8; CHUNK];
    let mut shared = vec![0u8; CHUNK];
    let mut done = 0u64;
    while done < len {
        let n = (len - done).min(CHUNK as u64) as usize;
        let off = offset + done;
        pread_full(local_fd, &mut local[..n], off)
            .unwrap_or_else(|e| die_io(format!("read allocation bitmap {local_path}"), e));
        shared_sink
            .read_exact(off, &mut shared[..n])
            .unwrap_or_else(|e| die_io(format!("read allocation bitmap {shared_path}"), e));
        let mut changed = false;
        for i in 0..n {
            let merged = shared[i] | local[i];
            changed |= merged != shared[i];
            shared[i] = merged;
        }
        if changed {
            shared_sink
                .write_exact(off, &shared[..n])
                .unwrap_or_else(|e| die_io(format!("write allocation bitmap {shared_path}"), e));
        }
        done += n as u64;
    }
}

const SYNC_IO_CHUNK_BYTES: usize = 4 * 1024 * 1024;
const SYNC_MAX_BRIDGE_BYTES: usize = 256 * 1024;

/// Partition a sorted, deduplicated slice of dirty block indices into
/// `(start_blk, count)` runs capped at `max_run` blocks per I/O.
///
/// Gaps up to `max_gap` blocks between dirty blocks may be bridged into one
/// sequential I/O only when `can_bridge(blk)` confirms every intervening block
/// in `local_fd` holds the exact baseline bytes already stored in `shared_fd`.
fn coalesce_u32_runs_bridged<F>(
    sorted_unique: &[u32],
    max_run: usize,
    max_gap: usize,
    can_bridge: F,
) -> Vec<(u32, usize)>
where
    F: Fn(u32) -> bool,
{
    let max_run = max_run.max(1);
    let mut runs = Vec::new();
    let mut i = 0usize;
    while i < sorted_unique.len() {
        let start = sorted_unique[i];
        let mut end = start;
        let mut j = i + 1;
        while j < sorted_unique.len() {
            let next = sorted_unique[j];
            let gap = next.saturating_sub(end + 1) as usize;
            let span = (next - start) as usize + 1;
            if span > max_run || gap > max_gap {
                break;
            }
            let mut ok = true;
            for b in (end + 1)..next {
                if !can_bridge(b) {
                    ok = false;
                    break;
                }
            }
            if !ok {
                break;
            }
            end = next;
            j += 1;
        }
        runs.push((start, (end - start) as usize + 1));
        i = j;
    }
    runs
}

fn extent_seek_unsupported(err: &io::Error) -> bool {
    matches!(
        err.raw_os_error(),
        Some(libc::EINVAL | libc::ENOSYS | libc::EOPNOTSUPP)
    )
}

fn copy_file_range_bytes(
    ctx: &mut PublishCtx<'_>,
    run_off: u64,
    start_blk: u32,
    mut off: u64,
    mut len: u64,
    buf: &mut [u8],
    record_crc: bool,
) {
    while len > 0 {
        let n = (len as usize).min(buf.len());
        if n == 0 {
            die(format!("{}: copy buffer is empty", ctx.local_path));
        }
        if let Err(e) = pread_full(ctx.local_fd, &mut buf[..n], off) {
            die_io(format!("read {}", ctx.local_path), e);
        }
        if record_crc {
            if let Some(crcs) = ctx.precomputed_crcs.as_deref_mut() {
                let block_bytes = ctx.block_bytes;
                let chunk_start = off;
                let chunk_end = off + n as u64;
                let first_idx = (chunk_start - run_off).div_ceil(block_bytes);
                let mut blk_off = run_off + first_idx * block_bytes;
                let mut blk = start_blk + first_idx as u32;
                let mut di = ctx.dirty_blocks.partition_point(|&b| b < blk);
                while blk_off + block_bytes <= chunk_end {
                    while di < ctx.dirty_blocks.len() && ctx.dirty_blocks[di] < blk {
                        di += 1;
                    }
                    if di < ctx.dirty_blocks.len() && ctx.dirty_blocks[di] == blk {
                        let buf_start = (blk_off - chunk_start) as usize;
                        let buf_end = buf_start + block_bytes as usize;
                        crcs.insert((ctx.chunk, blk), crc32c(&buf[buf_start..buf_end]));
                        di += 1;
                    }
                    blk_off += block_bytes;
                    blk += 1;
                }
            }
        }
        if let Err(e) = ctx.shared_fd.write_exact(off, &buf[..n]) {
            die_io(format!("write {}", ctx.shared_path), e);
        }
        off += n as u64;
        len -= n as u64;
    }
}

/// Publish one coalesced local run. A hole in a dirty block is punched on
/// shared so a write-zero is not uploaded as a zero payload. Holes in bridged
/// blocks are still copied: those blocks are unchanged baseline, and a sparse
/// local gap must not delete shared data. The shared map keeps the block number.
struct PublishCtx<'a> {
    local_fd: RawFd,
    shared_fd: &'a dyn SharedSink,
    local_path: &'a str,
    shared_path: &'a str,
    block_bytes: u64,
    chunk: usize,
    dirty_blocks: &'a [u32],
    zero_crc: u32,
    precomputed_crcs: Option<&'a mut std::collections::HashMap<(usize, u32), u32>>,
}

fn publish_local_run(
    ctx: &mut PublishCtx<'_>,
    off: u64,
    len: usize,
    start_blk: u32,
    buf: &mut [u8],
) {
    let end = off + len as u64;
    let mut pos = off;
    while pos < end {
        match next_file_extent(ctx.local_fd, pos, end) {
            Ok(None) => break,
            Ok(Some((FileExtentKind::Hole, n))) => {
                if n == 0 {
                    die_errno(
                        libc::EIO,
                        format!("{}: hole extent did not advance", ctx.local_path),
                    );
                }
                publish_hole_range(ctx, off, start_blk, pos, pos + n, buf);
                pos += n;
            }
            Ok(Some((FileExtentKind::Data, n))) => {
                if n == 0 {
                    die_errno(
                        libc::EIO,
                        format!("{}: data extent did not advance", ctx.local_path),
                    );
                }
                copy_file_range_bytes(ctx, off, start_blk, pos, n, buf, true);
                pos += n;
            }
            Err(e) if extent_seek_unsupported(&e) => {
                copy_file_range_bytes(ctx, off, start_blk, pos, end - pos, buf, true);
                break;
            }
            Err(e) => die_io(format!("seek {}", ctx.local_path), e),
        }
    }
}

fn publish_hole_range(
    ctx: &mut PublishCtx<'_>,
    run_off: u64,
    start_blk: u32,
    hole_off: u64,
    hole_end: u64,
    buf: &mut [u8],
) {
    if ctx.block_bytes == 0 || hole_off < run_off {
        die(format!(
            "{}: hole range is outside the copy run",
            ctx.local_path
        ));
    }
    let first = start_blk + ((hole_off - run_off) / ctx.block_bytes) as u32;
    let last = start_blk + ((hole_end - run_off - 1) / ctx.block_bytes) as u32;
    let mut blk = first;
    let mut pos = hole_off;
    while blk <= last {
        let dirty = ctx.dirty_blocks.binary_search(&blk).is_ok();
        let mut end_blk = blk;
        while end_blk < last && ctx.dirty_blocks.binary_search(&(end_blk + 1)).is_ok() == dirty {
            end_blk += 1;
        }
        let end_pos = if end_blk == last {
            hole_end
        } else {
            run_off + u64::from(end_blk - start_blk + 1) * ctx.block_bytes
        };
        if dirty {
            if let Err(e) = ctx.shared_fd.discard(pos, end_pos - pos) {
                die_io(format!("discard {}", ctx.shared_path), e);
            }
            if let Some(crcs) = ctx.precomputed_crcs.as_deref_mut() {
                for b in blk..=end_blk {
                    let blk_off = run_off + u64::from(b - start_blk) * ctx.block_bytes;
                    if blk_off >= hole_off && blk_off + ctx.block_bytes <= hole_end {
                        crcs.insert((ctx.chunk, b), ctx.zero_crc);
                    }
                }
            }
        } else {
            copy_file_range_bytes(ctx, run_off, start_blk, pos, end_pos - pos, buf, false);
        }
        if end_blk == last {
            break;
        }
        pos = end_pos;
        blk = end_blk + 1;
    }
}

/// Partition a sorted, deduplicated slice of map page indices into runs
/// bridging gaps up to `max_gap` pages and capped at `max_run` pages per I/O.
/// Bridging gaps in `shared_map` is exact because the entire map is in memory
/// and intermediate unchanged pages carry the exact bytes already on disk.
fn coalesce_usize_runs(
    sorted_unique: &[usize],
    max_run: usize,
    max_gap: usize,
) -> Vec<(usize, usize)> {
    let max_run = max_run.max(1);
    let mut runs = Vec::new();
    let mut i = 0usize;
    while i < sorted_unique.len() {
        let start = sorted_unique[i];
        let mut end = start;
        let mut j = i + 1;
        while j < sorted_unique.len() {
            let next = sorted_unique[j];
            let gap = next.saturating_sub(end + 1);
            let span = next - start + 1;
            if gap <= max_gap && span <= max_run {
                end = next;
                j += 1;
            } else {
                break;
            }
        }
        runs.push((start, end - start + 1));
        i = j;
    }
    runs
}

/// Write dirty page CRCs to `shared_io`, grouped per chunk, coalesced up to
/// `SYNC_IO_CHUNK_BYTES` (bridging gaps up to `SYNC_MAX_BRIDGE_BYTES` — 65,536
/// 4-byte CRC slots — via read-modify-write), and throttled through `limiter`.
/// Only the coalesced write is charged against `limiter`; the RMW `read_exact`
/// (when a run contains untouched gap slots) is unthrottled.
///
/// `dirty_crc_pages` must be strictly ascending in global page order.
#[allow(clippy::too_many_arguments)]
fn sync_dirty_crc_pages(
    local_fd: RawFd,
    local_path: &str,
    local_info: &CubestorHeader,
    shared_path: &str,
    shared_info: &CubestorHeader,
    shared_io: &dyn SharedSink,
    limiter: &DirectionLimit,
    local_map: &[u32],
    dirty_crc_pages: &[usize],
    precomputed_crcs: &std::collections::HashMap<(usize, u32), u32>,
) {
    if dirty_crc_pages.is_empty() {
        return;
    }
    let nentries = shared_info.nentries as usize;
    let block_bytes = local_info.block_size as usize;
    let zero_crc = crc32c_zero_page(shared_info.block_size);
    let max_run_entries = (SYNC_IO_CHUNK_BYTES / 4).max(1);
    let max_gap_entries = (SYNC_MAX_BRIDGE_BYTES / 4).max(1);

    let mut page_buf: Vec<u8> = Vec::new();
    let mut local_pages: Vec<usize> = Vec::new();
    let mut crc_buf: Vec<u8> = Vec::new();

    let mut pos = 0usize;
    while pos < dirty_crc_pages.len() {
        let chunk = dirty_crc_pages[pos] / nentries;
        let chunk_start = pos;
        local_pages.clear();
        while pos < dirty_crc_pages.len() && dirty_crc_pages[pos] / nentries == chunk {
            local_pages.push(dirty_crc_pages[pos] % nentries);
            pos += 1;
        }
        let chunk_pages = &dirty_crc_pages[chunk_start..pos];
        let runs = coalesce_usize_runs(&local_pages, max_run_entries, max_gap_entries);
        let meta = chunk_meta_begin(
            shared_info.chunk_meta_offset,
            shared_info.chunk_meta_bytes,
            shared_info.chunk_blocks,
            shared_info.block_size,
            chunk as u32,
        );
        let crc_begin = chunk_crc_begin(meta, shared_info.chunk_blocks, shared_info.block_size);

        let mut idx = 0usize;
        for (start_local, run_len) in runs {
            let run_end_local = start_local + run_len;
            let run_dirty_start = idx;
            while idx < local_pages.len() && local_pages[idx] < run_end_local {
                idx += 1;
            }
            let run_dirty_count = idx - run_dirty_start;
            let byte_len = run_len * 4;
            if crc_buf.len() < byte_len {
                crc_buf.resize(byte_len, 0);
            }
            let off = crc_begin + (start_local as u64) * 4;
            if run_dirty_count < run_len {
                shared_io
                    .read_exact(off, &mut crc_buf[..byte_len])
                    .unwrap_or_else(|e| die_io(format!("read CRC {shared_path}"), e));
            }
            for d in run_dirty_start..idx {
                let page = chunk_pages[d];
                let local_page = local_pages[d];
                let ent = local_map[page];
                let crc = if ent == CUBESTOR_ZERO {
                    zero_crc
                } else {
                    let local_chunk = page / local_info.nentries as usize;
                    let blk = block_index(ent);
                    if let Some(&cached_crc) = precomputed_crcs.get(&(local_chunk, blk)) {
                        cached_crc
                    } else {
                        if page_buf.is_empty() {
                            page_buf.resize(block_bytes, 0);
                        }
                        let data_off = chunk_data_begin(
                            local_info.chunk_meta_offset,
                            local_info.chunk_meta_bytes,
                            local_info.chunk_blocks,
                            local_info.block_size,
                            local_chunk as u32,
                        ) + u64::from(blk - 1) * u64::from(local_info.block_size);
                        pread_full(local_fd, &mut page_buf, data_off)
                            .unwrap_or_else(|e| die_io(format!("read {local_path}"), e));
                        crc32c(&page_buf)
                    }
                };
                let slot = (local_page - start_local) * 4;
                store_crc32c(&mut crc_buf[slot..slot + 4], crc);
            }
            limiter
                .reserve(1, byte_len as u64)
                .unwrap_or_else(|err| die_error(err));
            shared_io
                .write_exact(off, &crc_buf[..byte_len])
                .unwrap_or_else(|e| die_io(format!("write CRC {shared_path}"), e));
        }
    }
}

#[inline]
fn is_all_zero(buf: &[u8]) -> bool {
    let mut chunks = buf.chunks_exact(8);
    for c in &mut chunks {
        if u64::from_ne_bytes(c.try_into().unwrap()) != 0 {
            return false;
        }
    }
    chunks.remainder().iter().all(|&b| b == 0)
}

fn local_block_is_hole(local_fd: RawFd, off: u64, block_bytes: u64) -> bool {
    match next_file_extent(local_fd, off, off + block_bytes) {
        Ok(Some((FileExtentKind::Hole, n))) => n >= block_bytes,
        _ => false,
    }
}

/// Minimum contiguous `lblk` sub-run length (`16` blocks = `64 KiB` at 4 KiB
/// blocks) before `read_contiguous_local_lblk_run` probes extents up front via
/// `next_file_extent` (`SEEK_DATA`/`SEEK_HOLE`). Shorter dense runs read
/// directly with `pread_full` and only issue `lseek` for all-zero dirty blocks.
const REMAP_EXTENT_SEEK_MIN_BLOCKS: usize = 16;

/// Read a contiguous `lblk` run `[start_lblk, start_lblk + sub)` from `local_fd`.
///
/// For runs `>= REMAP_EXTENT_SEEK_MIN_BLOCKS`, probes extents up front via
/// `next_file_extent` so punched holes skip `pread` and non-hole data skips
/// per-block `lseek` checks. Shorter runs read directly via `pread_full` and
/// only probe holes on all-zero dirty blocks (zero `lseek` overhead on dense
/// non-zero data).
///
/// `items` maps each position `j in 0..sub` to `(lblk, dst_k, is_dirty)`. When
/// `dst_k` is contiguous (`direct_dst = Some(first_dst)`), data is read
/// straight into `io_buf` without touching `local_buf`.
#[allow(clippy::too_many_arguments)]
fn read_contiguous_local_lblk_run(
    local_fd: RawFd,
    local_path: &str,
    local_data_begin: u64,
    block_bytes: usize,
    start_lblk: u32,
    items: &[(u32, usize, bool)],
    direct_dst: Option<usize>,
    io_buf: &mut [u8],
    local_buf: &mut Vec<u8>,
    run_is_hole: &mut [bool],
    any_hole: &mut bool,
) {
    let sub = items.len();
    let run_bytes = sub * block_bytes;
    let run_off = local_data_begin + u64::from(start_lblk - 1) * (block_bytes as u64);
    let run_end = run_off + run_bytes as u64;

    let mut read_direct_span = |span_off: u64, span_len: usize, io_buf: &mut [u8]| {
        let rel = (span_off - run_off) as usize;
        if let Some(first_dst) = direct_dst {
            let dst_off = first_dst * block_bytes + rel;
            if let Err(e) = pread_full(local_fd, &mut io_buf[dst_off..dst_off + span_len], span_off)
            {
                die_io(format!("read {local_path}"), e);
            }
        } else {
            if local_buf.len() < span_len {
                local_buf.resize(span_len, 0);
            }
            if let Err(e) = pread_full(local_fd, &mut local_buf[..span_len], span_off) {
                die_io(format!("read {local_path}"), e);
            }
            let first_j = rel / block_bytes;
            let last_j = (rel + span_len - 1) / block_bytes;
            for (j, &(_, dst_k, _)) in items.iter().enumerate().take(last_j + 1).skip(first_j) {
                let blk_rel_start = j * block_bytes;
                let blk_rel_end = blk_rel_start + block_bytes;
                let copy_start = rel.max(blk_rel_start);
                let copy_end = (rel + span_len).min(blk_rel_end);
                let src_start = copy_start - rel;
                let dst_start = dst_k * block_bytes + (copy_start - blk_rel_start);
                let n = copy_end - copy_start;
                io_buf[dst_start..dst_start + n]
                    .copy_from_slice(&local_buf[src_start..src_start + n]);
            }
        }
    };

    if sub < REMAP_EXTENT_SEEK_MIN_BLOCKS {
        read_direct_span(run_off, run_bytes, io_buf);
        for &(lblk, dst_k, is_dirty) in items {
            if is_dirty
                && is_all_zero(&io_buf[dst_k * block_bytes..(dst_k + 1) * block_bytes])
                && local_block_is_hole(
                    local_fd,
                    local_data_begin + u64::from(lblk - 1) * (block_bytes as u64),
                    block_bytes as u64,
                )
            {
                run_is_hole[dst_k] = true;
                *any_hole = true;
            }
        }
        return;
    }

    let mut pos = run_off;
    while pos < run_end {
        match next_file_extent(local_fd, pos, run_end) {
            Ok(Some((FileExtentKind::Data, n))) => {
                debug_assert!(n > 0);
                read_direct_span(pos, n as usize, io_buf);
                pos += n;
            }
            Ok(Some((FileExtentKind::Hole, n))) => {
                debug_assert!(n > 0);
                let hole_start = (pos - run_off) as usize;
                let hole_end = hole_start + n as usize;
                let first_j = hole_start / block_bytes;
                let last_j = (hole_end - 1) / block_bytes;
                for (j, &(_, dst_k, is_dirty)) in
                    items.iter().enumerate().take(last_j + 1).skip(first_j)
                {
                    let blk_start = j * block_bytes;
                    let blk_end = blk_start + block_bytes;
                    if hole_start <= blk_start && hole_end >= blk_end {
                        if is_dirty {
                            run_is_hole[dst_k] = true;
                            *any_hole = true;
                        } else {
                            io_buf[dst_k * block_bytes..(dst_k + 1) * block_bytes].fill(0);
                        }
                    } else {
                        // Partial sub-block hole (rare): zero only the covered slice.
                        let zstart = hole_start.max(blk_start) - blk_start;
                        let zend = hole_end.min(blk_end) - blk_start;
                        io_buf[dst_k * block_bytes + zstart..dst_k * block_bytes + zend].fill(0);
                    }
                }
                pos += n;
            }
            Ok(None) => unreachable!("next_file_extent only returns Ok(None) when pos >= run_end"),
            Err(e) if extent_seek_unsupported(&e) => {
                read_direct_span(pos, (run_end - pos) as usize, io_buf);
                break;
            }
            Err(e) => die_io(format!("seek {local_path}"), e),
        }
    }
}

/// Publish a `CUBESTOR_L_INCOMPAT_BLOCK_REMAP` local image into `shared_io`.
///
/// Local and shared physical block numbers are independent:
/// - `CUBESTOR_FROM_SHARED` and unchanged `DELTA` pages are skipped (and may
///   bridge small gaps when their local copy matches `shared[sblk]`).
/// - Overwrites (`shared_map[page] == sblk`) copy `local[lblk]` directly into
///   `shared[sblk]` without touching `shared_map` or `shared_alloc`.
/// - Brand-new pages (`shared_map[page] == ABSENT | ZERO`) allocate sequential
///   `sblk`s starting after the chunk's highest live `sblk` (wrapping around to
///   earlier free slots only if the tail fills), sorted by `lblk` so both local
///   reads and shared writes coalesce into contiguous 4 MiB runs, and write
///   only the modified `shared_alloc` pages before `shared_map`.
/// - `CUBESTOR_ZERO` pages punch/zero `shared[sblk]` in place when `shared`
///   already owns a block, or set `shared_map[page] = CUBESTOR_ZERO` otherwise.
#[allow(clippy::too_many_arguments)]
fn sync_remap_data(
    local_fd: RawFd,
    local_path: &str,
    local_info: &CubestorHeader,
    shared_path: &str,
    shared_info: &CubestorHeader,
    shared_io: &dyn SharedSink,
    limiter: &DirectionLimit,
    local_map: &[u32],
    shared_map: &mut [u32],
    delta: bool,
    delta_bitmap: &[u8],
    dirty_crc_pages: &mut Vec<usize>,
    dirty_map_pages: &mut std::collections::BTreeSet<usize>,
    mut precomputed_crcs: Option<&mut std::collections::HashMap<(usize, u32), u32>>,
) -> Vec<(usize, Vec<u8>, std::collections::BTreeSet<usize>)> {
    let block_bytes = local_info.block_size as usize;
    let entries_per_page = block_bytes / 4;
    let nentries = local_info.nentries as usize;
    let chunk_count = shared_info.chunk_count.max(1) as usize;
    let total_pages = (shared_info.virtual_size / u64::from(shared_info.block_size)) as usize;
    let zero_crc = if precomputed_crcs.is_some() {
        crc32c_zero_page(shared_info.block_size)
    } else {
        0
    };

    // Per-chunk flat list of bridgeable `(sblk, lblk)` pairs where `local[lblk]`
    // holds the exact unchanged baseline bytes already stored in `shared[sblk]`.
    // Sorted lazily only for chunks whose dirty writes actually contain bridgeable gaps.
    let mut bridgeable: Vec<Vec<(u32, u32)>> = (0..chunk_count).map(|_| Vec::new()).collect();
    // Dirty overwrites and newly allocated writes: `(chunk, sblk, lblk)`.
    let mut dirty_writes: Vec<(usize, u32, u32)> = Vec::new();
    // Brand-new pages needing sequential `sblk` allocation per chunk: `(page, lblk)`.
    let mut new_pages_per_chunk: Vec<Vec<(usize, u32)>> =
        (0..chunk_count).map(|_| Vec::new()).collect();
    // Existing shared blocks to discard in place for `local_map[page] == CUBESTOR_ZERO`.
    let mut discard_shared: Vec<(usize, u32)> = Vec::new();

    for page in 0..total_pages {
        let chunk = page / nentries;
        let ent = local_map[page];
        let unchanged_delta = delta && !delta_bit(delta_bitmap, page, local_info.nentries);
        if unchanged_delta || is_cached(ent) {
            if is_block(ent) {
                let lblk = block_index(ent);
                let sent = shared_map[page];
                if lblk >= 1 && lblk <= local_info.block_count && is_block(sent) {
                    let sblk = block_index(sent);
                    if sblk >= 1 && sblk <= shared_info.block_count {
                        bridgeable[chunk].push((sblk, lblk));
                    }
                }
            }
            continue;
        }
        if ent == CUBESTOR_ABSENT {
            continue;
        }
        if ent == CUBESTOR_ZERO {
            if shared_info.data_verify() {
                dirty_crc_pages.push(page);
            }
            let sent = shared_map[page];
            if is_block(sent) {
                let sblk = block_index(sent);
                if sblk == 0 || sblk > shared_info.block_count {
                    die_errno(
                        libc::EIO,
                        format!("{shared_path}: block {sblk} is out of range"),
                    );
                }
                discard_shared.push((chunk, sblk));
            } else if sent != CUBESTOR_ZERO {
                shared_map[page] = CUBESTOR_ZERO;
                dirty_map_pages.insert(page / entries_per_page);
            }
            continue;
        }
        if !is_block(ent) {
            die_coded(
                ErrorCode::VolumeCorrupt,
                libc::EIO,
                format!("{local_path}: invalid map entry {ent}"),
            );
        }
        let lblk = block_index(ent);
        if lblk == 0 || lblk > local_info.block_count {
            die_coded(
                ErrorCode::VolumeCorrupt,
                libc::EIO,
                format!("{local_path}: block {lblk} is out of range"),
            );
        }
        if shared_info.data_verify() {
            dirty_crc_pages.push(page);
        }
        let sent = shared_map[page];
        if is_block(sent) {
            let sblk = block_index(sent);
            if sblk == 0 || sblk > shared_info.block_count {
                die_coded(
                    ErrorCode::VolumeCorrupt,
                    libc::EIO,
                    format!("{shared_path}: block {sblk} is out of range"),
                );
            }
            dirty_writes.push((chunk, sblk, lblk));
        } else {
            new_pages_per_chunk[chunk].push((page, lblk));
        }
    }

    // Allocate sequential `sblk`s for brand-new pages from `shared_map`'s live
    // set, preferring to append after `max_used_sblk` so sequential new writes
    // stay contiguous in shared storage (e.g. JuiceFS) instead of fragmenting
    // across small historical holes. Sorting `new_pages` by `lblk` keeps both
    // local reads and shared writes sequential.
    let mut dirty_alloc_chunks: Vec<(usize, Vec<u8>, std::collections::BTreeSet<usize>)> =
        Vec::new();
    let bitmap_len = bitmap_bytes(shared_info.nentries) as usize;
    for (chunk, mut new_pages) in new_pages_per_chunk.into_iter().enumerate() {
        if new_pages.is_empty() {
            continue;
        }
        let mut used_bitmap = vec![0u8; bitmap_len];
        let mut max_used_sblk = 0u32;
        let map_start = chunk * nentries;
        let map_end = (map_start + nentries).min(shared_map.len());
        for &sent in &shared_map[map_start..map_end] {
            if is_block(sent) {
                let sblk = block_index(sent);
                if sblk == 0 || sblk > shared_info.block_count {
                    die_errno(
                        libc::EIO,
                        format!("{shared_path}: block {sblk} is out of range"),
                    );
                }
                alloc_set(&mut used_bitmap, sblk);
                if sblk > max_used_sblk {
                    max_used_sblk = sblk;
                }
            }
        }
        new_pages.sort_unstable_by_key(|&(page, lblk)| (lblk, page));
        let mut cursor = if max_used_sblk < shared_info.block_count {
            max_used_sblk
        } else {
            0
        };
        let mut dirty_pages = std::collections::BTreeSet::new();
        for (page, lblk) in new_pages {
            let found = cubestor::backend::overlay::format::first_free_bit(
                &used_bitmap,
                cursor,
                shared_info.block_count,
            )
            .or_else(|| {
                cubestor::backend::overlay::format::first_free_bit(&used_bitmap, 0, cursor)
            });
            let Some(bit) = found else {
                die_errno(libc::ENOSPC, format!("{shared_path}: no free block"));
            };
            let sblk = bit + 1;
            alloc_set(&mut used_bitmap, sblk);
            cursor = sblk % shared_info.block_count;
            dirty_pages.insert(alloc_page_for_block(sblk, shared_info.block_size));
            shared_map[page] = sblk;
            dirty_map_pages.insert(page / entries_per_page);
            dirty_writes.push((chunk, sblk, lblk));
        }
        dirty_alloc_chunks.push((chunk, used_bitmap, dirty_pages));
    }

    let max_run_blocks = (SYNC_IO_CHUNK_BYTES / block_bytes).max(1);
    let max_gap_blocks = (SYNC_MAX_BRIDGE_BYTES / block_bytes).max(1);

    // Discard existing shared blocks for pages marked CUBESTOR_ZERO locally.
    if !discard_shared.is_empty() {
        discard_shared.sort_unstable();
        discard_shared.dedup();
        let mut discard_pos = 0usize;
        let mut blocks: Vec<u32> = Vec::new();
        for chunk in 0..chunk_count {
            blocks.clear();
            while discard_pos < discard_shared.len() && discard_shared[discard_pos].0 == chunk {
                blocks.push(discard_shared[discard_pos].1);
                discard_pos += 1;
            }
            if blocks.is_empty() {
                continue;
            }
            let runs = coalesce_u32_runs_bridged(&blocks, max_run_blocks, 0, |_| false);
            let data_begin = chunk_data_begin(
                shared_info.chunk_meta_offset,
                shared_info.chunk_meta_bytes,
                shared_info.chunk_blocks,
                shared_info.block_size,
                chunk as u32,
            );
            for (start_sblk, run_blocks) in runs {
                let byte_len = (run_blocks as u64) * (block_bytes as u64);
                limiter
                    .reserve(1, byte_len)
                    .unwrap_or_else(|err| die_error(err));
                let off = data_begin + u64::from(start_sblk - 1) * (block_bytes as u64);
                if let Err(e) = shared_io.discard(off, byte_len) {
                    die_io(format!("discard {shared_path}"), e);
                }
            }
        }
    }

    // Publish dirty data blocks sorted by target `sblk`, coalescing up to 4 MiB
    // (bridging small verified-identical gaps via sorted `bridgeable` vectors).
    if !dirty_writes.is_empty() {
        dirty_writes.sort_unstable_by_key(|&(chunk, sblk, _)| (chunk, sblk));
        for pair in dirty_writes.windows(2) {
            if pair[0].0 == pair[1].0 && pair[0].1 == pair[1].1 {
                die_errno(
                    libc::EIO,
                    format!(
                        "{shared_path}: duplicate target block {} in chunk {}",
                        pair[0].1, pair[0].0
                    ),
                );
            }
        }
        let mut io_buf = vec![0u8; max_run_blocks * block_bytes];
        let mut local_buf = Vec::new();
        let mut run_lblks = Vec::with_capacity(max_run_blocks);
        let mut run_is_dirty = Vec::with_capacity(max_run_blocks);
        let mut run_is_hole = Vec::with_capacity(max_run_blocks);
        let mut read_plan: Vec<(u32, usize, bool)> = Vec::with_capacity(max_run_blocks);

        let mut write_pos = 0usize;
        let mut sblks: Vec<u32> = Vec::new();
        for (chunk, chunk_bridge) in bridgeable.iter_mut().enumerate().take(chunk_count) {
            let start_pos = write_pos;
            while write_pos < dirty_writes.len() && dirty_writes[write_pos].0 == chunk {
                write_pos += 1;
            }
            let chunk_slice = &dirty_writes[start_pos..write_pos];
            if chunk_slice.is_empty() {
                continue;
            }
            sblks.clear();
            sblks.extend(chunk_slice.iter().map(|&(_, s, _)| s));
            let has_bridgeable_gap = !chunk_bridge.is_empty()
                && sblks
                    .windows(2)
                    .any(|w| w[1] > w[0] + 1 && (w[1] - w[0] - 1) as usize <= max_gap_blocks);
            if has_bridgeable_gap {
                chunk_bridge.sort_unstable_by_key(|&(s, _)| s);
                chunk_bridge.dedup_by_key(|entry| entry.0);
            }
            let runs = coalesce_u32_runs_bridged(&sblks, max_run_blocks, max_gap_blocks, |b| {
                has_bridgeable_gap && chunk_bridge.binary_search_by_key(&b, |&(s, _)| s).is_ok()
            });
            let local_data_begin = chunk_data_begin(
                local_info.chunk_meta_offset,
                local_info.chunk_meta_bytes,
                local_info.chunk_blocks,
                local_info.block_size,
                chunk as u32,
            );
            let shared_data_begin = chunk_data_begin(
                shared_info.chunk_meta_offset,
                shared_info.chunk_meta_bytes,
                shared_info.chunk_blocks,
                shared_info.block_size,
                chunk as u32,
            );

            let mut dirty_idx = 0usize;
            for (start_sblk, run_blocks) in runs {
                let byte_len = run_blocks * block_bytes;
                limiter
                    .reserve(1, byte_len as u64)
                    .unwrap_or_else(|err| die_error(err));

                run_lblks.clear();
                run_is_dirty.clear();
                for k in 0..run_blocks {
                    let sblk = start_sblk + k as u32;
                    debug_assert!(
                        dirty_idx >= chunk_slice.len() || chunk_slice[dirty_idx].1 >= sblk
                    );
                    if dirty_idx < chunk_slice.len() && chunk_slice[dirty_idx].1 == sblk {
                        run_lblks.push(chunk_slice[dirty_idx].2);
                        run_is_dirty.push(true);
                        dirty_idx += 1;
                    } else if has_bridgeable_gap {
                        if let Ok(idx) = chunk_bridge.binary_search_by_key(&sblk, |&(s, _)| s) {
                            run_lblks.push(chunk_bridge[idx].1);
                            run_is_dirty.push(false);
                        } else {
                            die_errno(
                                libc::EIO,
                                format!(
                                    "{shared_path}: missing local source for bridged block {sblk}"
                                ),
                            );
                        }
                    } else {
                        die_errno(
                            libc::EIO,
                            format!("{shared_path}: missing local source for bridged block {sblk}"),
                        );
                    }
                }

                // Read local blocks into `io_buf` in ascending `lblk` order so
                // contiguous `lblk` runs coalesce into large sequential `pread`s
                // and batch `next_file_extent` hole probing for runs >= 64 KiB.
                run_is_hole.clear();
                run_is_hole.resize(run_blocks, false);
                let mut any_hole = false;

                if run_blocks == 1 {
                    let item = [(run_lblks[0], 0usize, run_is_dirty[0])];
                    read_contiguous_local_lblk_run(
                        local_fd,
                        local_path,
                        local_data_begin,
                        block_bytes,
                        run_lblks[0],
                        &item,
                        Some(0),
                        &mut io_buf,
                        &mut local_buf,
                        &mut run_is_hole,
                        &mut any_hole,
                    );
                } else {
                    read_plan.clear();
                    let mut already_contiguous = true;
                    for k in 0..run_blocks {
                        let lblk = run_lblks[k];
                        if k > 0 && lblk != run_lblks[k - 1] + 1 {
                            already_contiguous = false;
                        }
                        read_plan.push((lblk, k, run_is_dirty[k]));
                    }
                    if !already_contiguous {
                        read_plan.sort_unstable_by_key(|&(lblk, _, _)| lblk);
                    }
                    let mut p = 0usize;
                    while p < run_blocks {
                        let start_lblk = read_plan[p].0;
                        let mut sub = 1usize;
                        while p + sub < run_blocks
                            && read_plan[p + sub].0 == start_lblk + sub as u32
                        {
                            sub += 1;
                        }
                        let slice = &read_plan[p..p + sub];
                        let first_dst = slice[0].1;
                        let dst_contiguous = slice
                            .iter()
                            .enumerate()
                            .all(|(j, &(_, dst_k, _))| dst_k == first_dst + j);
                        read_contiguous_local_lblk_run(
                            local_fd,
                            local_path,
                            local_data_begin,
                            block_bytes,
                            start_lblk,
                            slice,
                            dst_contiguous.then_some(first_dst),
                            &mut io_buf,
                            &mut local_buf,
                            &mut run_is_hole,
                            &mut any_hole,
                        );
                        p += sub;
                    }
                }

                if let Some(crcs) = precomputed_crcs.as_deref_mut() {
                    for k in 0..run_blocks {
                        if !run_is_dirty[k] {
                            continue;
                        }
                        let crc = if run_is_hole[k] {
                            zero_crc
                        } else {
                            crc32c(&io_buf[k * block_bytes..(k + 1) * block_bytes])
                        };
                        crcs.insert((chunk, run_lblks[k]), crc);
                    }
                }

                let run_shared_off =
                    shared_data_begin + u64::from(start_sblk - 1) * (block_bytes as u64);
                if !any_hole {
                    if let Err(e) = shared_io.write_exact(run_shared_off, &io_buf[..byte_len]) {
                        die_io(format!("write {shared_path}"), e);
                    }
                } else {
                    let mut k = 0usize;
                    while k < run_blocks {
                        let hole = run_is_hole[k];
                        let mut sub = 1usize;
                        while k + sub < run_blocks && run_is_hole[k + sub] == hole {
                            sub += 1;
                        }
                        let sub_off = run_shared_off + (k * block_bytes) as u64;
                        let sub_len = sub * block_bytes;
                        if hole {
                            if let Err(e) = shared_io.discard(sub_off, sub_len as u64) {
                                die_io(format!("discard {shared_path}"), e);
                            }
                        } else if let Err(e) = shared_io.write_exact(
                            sub_off,
                            &io_buf[k * block_bytes..k * block_bytes + sub_len],
                        ) {
                            die_io(format!("write {shared_path}"), e);
                        }
                        k += sub;
                    }
                }
            }
        }
    }

    dirty_alloc_chunks
}

fn publish_remap_shared_alloc(
    shared_io: &dyn SharedSink,
    shared_info: &CubestorHeader,
    shared_path: &str,
    dirty_alloc_chunks: Vec<(usize, Vec<u8>, std::collections::BTreeSet<usize>)>,
) {
    if dirty_alloc_chunks.is_empty() {
        return;
    }
    let block_bytes = shared_info.block_size as usize;
    let max_run_pages = (SYNC_IO_CHUNK_BYTES / block_bytes).max(1);
    let max_gap_pages = (256 * 1024 / block_bytes).max(1);
    for (chunk, used_bitmap, dirty_pages) in dirty_alloc_chunks {
        let sorted_pages: Vec<usize> = dirty_pages.into_iter().collect();
        let runs = coalesce_usize_runs(&sorted_pages, max_run_pages, max_gap_pages);
        let meta = chunk_meta_begin(
            shared_info.chunk_meta_offset,
            shared_info.chunk_meta_bytes,
            shared_info.chunk_blocks,
            shared_info.block_size,
            chunk as u32,
        );
        let alloc_begin =
            chunk_alloc_bitmap_begin(meta, shared_info.nentries, shared_info.block_size);
        for (start_page, run_pages) in runs {
            let start_byte = start_page * block_bytes;
            let end_byte = ((start_page + run_pages) * block_bytes).min(used_bitmap.len());
            if start_byte >= end_byte {
                continue;
            }
            if let Err(e) = shared_io.write_exact(
                alloc_begin + start_byte as u64,
                &used_bitmap[start_byte..end_byte],
            ) {
                die_io(format!("write allocation bitmap {shared_path}"), e);
            }
        }
    }
}

fn sync_one(local_dir: &str, shared_dir: &str, name: &str, limiter: &DirectionLimit) {
    check_valid_name(name);
    let local_path = path_join_str(local_dir, name);
    let shared_path = path_join_str(shared_dir, name);

    let local_fd = open_path(Path::new(&local_path), libc::O_RDWR | libc::O_CLOEXEC, 0)
        .unwrap_or_else(|e| die_io_volume(Path::new(local_dir), format!("open {local_path}"), e));
    let shared_fd = open_directory_volume_or_die(shared_dir, name, libc::O_RDWR | libc::O_CLOEXEC);
    let shared_io = FdSink(shared_fd.as_raw_fd());
    sync_images(
        local_dir,
        &local_fd,
        &local_path,
        &shared_path,
        limiter,
        &shared_io,
        &mut || fsync_dir_timed(shared_dir),
    );
}

fn sync_one_store(
    local_dir: &str,
    store: &Arc<dyn SharedStore>,
    label: &str,
    name: &str,
    limiter: &DirectionLimit,
) {
    check_valid_name(name);
    let local_path = path_join_str(local_dir, name);
    let shared_path = format!("{label}/{name}");
    let local_fd = open_path(Path::new(&local_path), libc::O_RDWR | libc::O_CLOEXEC, 0)
        .unwrap_or_else(|e| die_io_volume(Path::new(local_dir), format!("open {local_path}"), e));
    let volume = store
        .open_volume(name, true)
        .unwrap_or_else(|error| die_error(store_open_error(&format!("open {shared_path}"), error)));
    let shared_io = VolSink(volume.as_ref());
    sync_images(
        local_dir,
        &local_fd,
        &local_path,
        &shared_path,
        limiter,
        &shared_io,
        &mut || {
            store.sync_namespace().unwrap_or_else(|error| {
                die_error(context(error, format!("sync namespace {label}")))
            });
        },
    );
}

fn sync_images(
    local_dir: &str,
    local_fd: &OwnedFd,
    local_path: &str,
    shared_path: &str,
    limiter: &DirectionLimit,
    shared_io: &dyn SharedSink,
    finish_shared: &mut dyn FnMut(),
) {
    // cmd_sync holds the reclaim lock, so reclaim cannot be validating or
    // unlinking either file here. Offline, take the local lock too. A busy
    // local lock means a live daemon session is the holder; that session
    // itself excludes reclaim, and live sync is an established workflow.
    let local_locked = match lock_file_try(local_fd.as_raw_fd()) {
        Ok(locked) => locked,
        Err(e) => die_io(format!("flock {local_path}"), e),
    };
    if local_locked {
        match shared_io.try_lock() {
            Ok(true) => {}
            Ok(false) => die_coded(
                ErrorCode::VolumeBusy,
                libc::EBUSY,
                format!("{shared_path} is in use"),
            ),
            Err(error) => die_io(format!("flock {shared_path}"), error),
        }
    }
    let local_info = load_publishable_info(local_fd.as_raw_fd(), local_path);
    let shared_info = load_info_sink(shared_io, shared_path);

    check_overlay_pair_metadata(&local_info, &shared_info, local_path, shared_path);
    check_sync_file_length(local_fd.as_raw_fd(), shared_io, local_path, shared_path);
    if local_info.sync_state != CUBESTOR_SYNC_UNSYNCED {
        if local_info.sync_state == CUBESTOR_SYNC_SYNCED {
            if (shared_info.global_flags & CUBESTOR_G_F_FULL) == 0 {
                die_coded(
                    ErrorCode::MetadataMismatch,
                    libc::EIO,
                    format!("{local_path} is marked synced, but {shared_path} is not full"),
                );
            }
            if shared_info.local_header_present {
                die_coded(
                    ErrorCode::MetadataMismatch,
                    libc::EIO,
                    format!("{local_path} is marked synced, but {shared_path} has a local header"),
                );
            }
            die_coded(
                ErrorCode::VolumeAlreadySynced,
                libc::EALREADY,
                format!("{local_path} is already synced"),
            );
        }
        die_errno(
            libc::ENOTSUP,
            format!(
                "{local_path} sync state {} is not unpublished",
                local_info.sync_state
            ),
        );
    }

    // Persist local data and metadata before any byte is published to shared.
    sync_local_source(local_fd, local_path, &local_info, |begin| {
        persist_write_error(local_fd, begin)
    })
    .unwrap_or_else(|err| die_error(err));

    let local_map = load_map_or_die(local_fd.as_raw_fd(), &local_info, local_path);
    let mut shared_map = load_map_sink(shared_io, &shared_info, shared_path);
    let mut dirty_map_pages = std::collections::BTreeSet::new();
    let block_bytes = local_info.block_size as usize;
    let entries_per_page = block_bytes / 4;
    // A local cloned from a FULL shared baseline already holds that baseline.
    // Its delta bitmap was cleared at clone time, so only later changes need
    // to be published.
    let delta = (local_info.local_flags & CUBESTOR_L_F_DELTA) != 0;
    let delta_bitmap = if delta {
        load_delta_or_die(local_fd.as_raw_fd(), &local_info, local_path)
    } else {
        Vec::new()
    };

    let mut dirty_crc_pages: Vec<usize> = Vec::new();
    let mut precomputed_crcs: std::collections::HashMap<(usize, u32), u32> =
        std::collections::HashMap::new();
    let remap_alloc_chunks = if local_info.block_remap() {
        Some(sync_remap_data(
            local_fd.as_raw_fd(),
            local_path,
            &local_info,
            shared_path,
            &shared_info,
            shared_io,
            limiter,
            &local_map,
            &mut shared_map,
            delta,
            &delta_bitmap,
            &mut dirty_crc_pages,
            &mut dirty_map_pages,
            shared_info.data_verify().then_some(&mut precomputed_crcs),
        ))
    } else {
        let mut dirty_blocks: Vec<(usize, u32)> = Vec::new();
        // Bitvec of physical blocks (1-based) where local_fd is guaranteed to hold
        // the exact unchanged baseline bytes already stored in shared_fd. Used to
        // bridge small gaps between dirty blocks into large sequential writes.
        let mut bridgeable = vec![
            0u8;
            (local_info.block_count as usize).div_ceil(8)
                * local_info.chunk_count.max(1) as usize
        ];
        for page in 0..(shared_info.virtual_size / u64::from(shared_info.block_size)) as usize {
            let chunk = page / local_info.nentries as usize;
            let ent = local_map[page];
            let unchanged_delta = delta && !delta_bit(&delta_bitmap, page, local_info.nentries);
            if unchanged_delta || is_cached(ent) {
                if is_block(ent) {
                    let blk = block_index(ent);
                    if blk >= 1 && blk <= local_info.block_count && shared_map[page] == blk {
                        let bit = chunk * (local_info.block_count as usize).div_ceil(8)
                            + (blk - 1) as usize / 8;
                        bridgeable[bit] |= 1u8 << ((blk - 1) % 8);
                    }
                }
                continue;
            }
            if ent == CUBESTOR_ABSENT {
                continue;
            }
            if ent == CUBESTOR_ZERO {
                if shared_info.data_verify() {
                    dirty_crc_pages.push(page);
                }
                if shared_map[page] != CUBESTOR_ZERO {
                    shared_map[page] = CUBESTOR_ZERO;
                    dirty_map_pages.insert(page / entries_per_page);
                }
                continue;
            }
            if !is_block(ent) {
                die_coded(
                    ErrorCode::VolumeCorrupt,
                    libc::EIO,
                    format!("{local_path}: invalid map entry {ent}"),
                );
            }
            let blk = block_index(ent);
            if blk == 0 || blk > local_info.block_count {
                die_coded(
                    ErrorCode::VolumeCorrupt,
                    libc::EIO,
                    format!("{local_path}: block {blk} is out of range"),
                );
            }
            dirty_blocks.push((chunk, blk));
            if shared_info.data_verify() {
                dirty_crc_pages.push(page);
            }
            if shared_map[page] != blk {
                shared_map[page] = blk;
                dirty_map_pages.insert(page / entries_per_page);
            }
        }

        // Copy dirty data blocks in physical block order, coalescing contiguous
        // runs (and bridging small verified-identical gaps up to SYNC_MAX_BRIDGE_BYTES)
        // up to SYNC_IO_CHUNK_BYTES (4 MiB). Writing in logical page order or with
        // unbridged 4 KiB writes shatters shared object-store filesystems (such as
        // JuiceFS) into tiny 4-16 KiB slices and triggers compaction storms.
        if !dirty_blocks.is_empty() {
            dirty_blocks.sort_unstable();
            dirty_blocks.dedup();
            let max_run_blocks = (SYNC_IO_CHUNK_BYTES / block_bytes).max(1);
            let max_gap_blocks = (SYNC_MAX_BRIDGE_BYTES / block_bytes).max(1);
            let chunk_count = local_info.chunk_count.max(1) as usize;
            let mut dirty_by_chunk: Vec<Vec<u32>> = vec![Vec::new(); chunk_count];
            for &(c, b) in &dirty_blocks {
                dirty_by_chunk[c].push(b);
            }
            let mut runs = Vec::new();
            for (chunk, blocks) in dirty_by_chunk.iter().enumerate() {
                if blocks.is_empty() {
                    continue;
                }
                let base = chunk * (local_info.block_count as usize).div_ceil(8);
                let chunk_runs =
                    coalesce_u32_runs_bridged(blocks, max_run_blocks, max_gap_blocks, |b| {
                        let bit = base + (b - 1) as usize / 8;
                        bit < bridgeable.len() && (bridgeable[bit] & (1u8 << ((b - 1) % 8))) != 0
                    });
                runs.extend(
                    chunk_runs
                        .into_iter()
                        .map(|(start, len)| (chunk, start, len)),
                );
            }
            let max_len = runs.iter().map(|&(_, _, len)| len).max().unwrap_or(1) * block_bytes;
            let mut io_buf = vec![0u8; max_len];
            let zero_crc = if shared_info.data_verify() {
                crc32c_zero_page(shared_info.block_size)
            } else {
                0
            };
            for (chunk, start_blk, run_blocks) in runs {
                let byte_len = run_blocks * block_bytes;
                // One coalesced copy is one operation. Bandwidth still counts bytes.
                limiter
                    .reserve(1, byte_len as u64)
                    .unwrap_or_else(|err| die_error(err));
                let data = chunk_data_begin(
                    shared_info.chunk_meta_offset,
                    shared_info.chunk_meta_bytes,
                    shared_info.chunk_blocks,
                    shared_info.block_size,
                    chunk as u32,
                );
                let off = data + ((start_blk - 1) as u64) * (block_bytes as u64);
                let mut ctx = PublishCtx {
                    local_fd: local_fd.as_raw_fd(),
                    shared_fd: shared_io,
                    local_path,
                    shared_path,
                    block_bytes: block_bytes as u64,
                    chunk,
                    dirty_blocks: &dirty_by_chunk[chunk],
                    zero_crc,
                    precomputed_crcs: shared_info.data_verify().then_some(&mut precomputed_crcs),
                };
                publish_local_run(&mut ctx, off, byte_len, start_blk, &mut io_buf);
            }
        }
        None
    };

    crash_at("sync-after-data");

    if shared_info.data_verify() && !dirty_crc_pages.is_empty() {
        sync_dirty_crc_pages(
            local_fd.as_raw_fd(),
            local_path,
            &local_info,
            shared_path,
            &shared_info,
            shared_io,
            limiter,
            &local_map,
            &dirty_crc_pages,
            &precomputed_crcs,
        );
    }

    // Publish allocation bits before the map. A concurrent clone can then
    // observe either the old map/old allocation state or the new map/new
    // allocation state, never a map entry referencing an unallocated block.
    if let Some(dirty_alloc_chunks) = remap_alloc_chunks {
        publish_remap_shared_alloc(shared_io, &shared_info, shared_path, dirty_alloc_chunks);
    } else {
        // v1 non-remap local images only own the loaded prefix; the rest stays on shared.
        let pages = alloc_page_count(local_info.nentries, local_info.block_size);
        let chunk_count = shared_info.chunk_count.max(1) as usize;
        let loaded = local_info.alloc_loaded_pages as usize;
        if loaded > pages.saturating_mul(chunk_count) {
            die_errno(
                libc::EIO,
                format!("{local_path}: loaded allocation page count exceeds the bitmap"),
            );
        }
        for chunk in 0..chunk_count {
            let chunk_loaded =
                cubestor::backend::overlay::format::alloc_prefix_pages(loaded, chunk, pages);
            if chunk_loaded == 0 {
                continue;
            }
            let len = ((chunk_loaded as u64) * (local_info.block_size as u64))
                .min(bitmap_bytes(local_info.nentries));
            let meta = chunk_meta_begin(
                shared_info.chunk_meta_offset,
                shared_info.chunk_meta_bytes,
                shared_info.chunk_blocks,
                shared_info.block_size,
                chunk as u32,
            );
            merge_alloc_bitmap_prefix(
                local_fd.as_raw_fd(),
                shared_io,
                chunk_alloc_bitmap_begin(meta, shared_info.nentries, shared_info.block_size),
                len,
                local_path,
                shared_path,
            );
        }
    }
    crash_at("sync-after-alloc");
    if !dirty_map_pages.is_empty() {
        let sorted_pages: Vec<usize> = dirty_map_pages.into_iter().collect();
        let max_run_pages = (SYNC_IO_CHUNK_BYTES / block_bytes).max(1);
        // Bridge gaps up to 256 KiB (64 x 4 KiB pages) inside the in-memory
        // shared_map so scattered dirty map entries flush as a single large
        // sequential write instead of many 4 KiB slices.
        let max_gap_pages = (256 * 1024 / block_bytes).max(1);
        let runs = coalesce_usize_runs(&sorted_pages, max_run_pages, max_gap_pages);
        let max_len = runs.iter().map(|&(_, len)| len).max().unwrap_or(1) * block_bytes;
        let mut buf = vec![0u8; max_len];
        for (start_page, run_pages) in runs {
            for (first_entry, last_entry) in map_run_slices(
                start_page,
                run_pages,
                entries_per_page,
                shared_info.nentries as usize,
                shared_map.len(),
            ) {
                let byte_len = (last_entry - first_entry) * 4;
                encode_u32s(&mut buf[..byte_len], &shared_map[first_entry..last_entry]);
                let chunk = (first_entry / shared_info.nentries as usize) as u32;
                let local_entry = first_entry % shared_info.nentries as usize;
                let meta = chunk_meta_begin(
                    shared_info.chunk_meta_offset,
                    shared_info.chunk_meta_bytes,
                    shared_info.chunk_blocks,
                    shared_info.block_size,
                    chunk,
                );
                let off = chunk_map_begin(meta) + (local_entry as u64) * 4;
                if let Err(e) = shared_io.write_exact(off, &buf[..byte_len]) {
                    die_io(format!("write map {shared_path}"), e);
                }
            }
        }
    }
    crash_at("sync-after-map");
    let published_at = unix_time();
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    if let Err(e) = shared_io.read_exact(0, &mut raw) {
        die_io(format!("read header {shared_path}"), e);
    }
    set_global_flag(&mut raw, CUBESTOR_G_F_FULL, true);
    patch_u64(&mut raw, CUBESTOR_OFF_LAST_SYNC_TIME, published_at);
    patch_u32(&mut raw, CUBESTOR_OFF_PRIORITY, local_info.priority);
    // Live sync does not own the daemon's lock. Recheck after the potentially
    // long data copy, then again on the page used to mark the local synced.
    load_publishable_info(local_fd.as_raw_fd(), local_path);
    if let Err(e) = shared_io.write_exact(0, &raw) {
        die_io(format!("write header {shared_path}"), e);
    }
    if let Err(e) = shared_io.datasync() {
        die_io(format!("fdatasync {shared_path}"), e);
    }
    crash_at("sync-after-shared-header");
    let flags_lock = LocalFlagsLock::acquire(local_fd, local_info.local_header_begin)
        .unwrap_or_else(|e| die_io(format!("lock local flags {local_path}"), e));
    let mut local_raw = [0u8; CUBESTOR_HEADER_SIZE];
    if let Err(e) = pread_full(
        local_fd.as_raw_fd(),
        &mut local_raw,
        local_info.local_header_begin,
    ) {
        die_io(format!("read local header {local_path}"), e);
    }
    prepare_synced_header(&local_info, &mut local_raw, published_at, local_path)
        .unwrap_or_else(|e| die_error(e));
    if let Err(e) = pwrite_full(
        local_fd.as_raw_fd(),
        &local_raw,
        local_info.local_header_begin,
    ) {
        die_io(format!("write local header {local_path}"), e);
    }
    drop(flags_lock);
    fsync_fd_timed(local_fd.as_raw_fd(), local_path);
    // Clone leaves both files and their directory entries unsynced. Shared is
    // durable before the local image is marked synced, so a failed publish can
    // be retried. Directory fsync comes last.
    finish_shared();
    fsync_dir_timed(local_dir);

    say!(
        "synced {local_path} -> {shared_path} name {} blocks {}",
        local_info.name_str(),
        local_info.block_count
    );
}

fn prepare_synced_header(
    info: &CubestorHeader,
    raw: &mut [u8; CUBESTOR_HEADER_SIZE],
    published_at: u64,
    path: &str,
) -> cubestor::Result<()> {
    let mut current = info.clone();
    if local_header_written(raw) {
        apply_local_header(&mut current, raw).map_err(|e| context(e, path))?;
    }
    check_publishable(&current, path)?;
    current.sync_state = CUBESTOR_SYNC_SYNCED;
    current.local_flags &= !CUBESTOR_L_F_FALLBACK;
    current.local_flags |= CUBESTOR_L_F_RECLAIMABLE | CUBESTOR_L_F_READONLY;
    current.last_meta_write_time = published_at;
    local_header_update(raw, &current);
    Ok(())
}

fn parse_sync_iops(value: &str) -> u64 {
    if value.starts_with('-') || value.starts_with('+') {
        die("sync --iops must be >= 0");
    }
    let n: u64 = value
        .parse()
        .unwrap_or_else(|_| die(format!("invalid sync --iops '{value}'")));
    if n > u64::MAX / 1_000_000_000 {
        die("sync --iops is too large");
    }
    n
}

fn cmd_sync(args: &[String]) {
    let mut local_dir: Option<&str> = None;
    let mut shared_dir: Option<&str> = None;
    let mut names: Vec<&str> = Vec::new();
    let mut iops: Option<u64> = None;
    let mut bandwidth: Option<u64> = None;

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--local-dir" => local_dir = Some(need(args, &mut i)),
            "--shared-dir" => shared_dir = Some(need(args, &mut i)),
            "--name" => names.push(need(args, &mut i)),
            "--iops" => iops = Some(parse_sync_iops(need(args, &mut i))),
            "--bandwidth" => {
                let value = need(args, &mut i);
                bandwidth = Some(parse_size(value).unwrap_or_else(|err| die_error(err)));
            }
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }

    let local_dir = pick(local_dir, default_local());
    let shared = match resolve_shared(shared_dir) {
        Some(shared) => shared,
        None => die("sync needs --local-dir, --shared-dir, and --name"),
    };
    let Some(local_dir) = local_dir else {
        die("sync needs --local-dir, --shared-dir, and --name");
    };
    if names.is_empty() {
        die("sync needs --local-dir, --shared-dir, and --name");
    }
    let iops = iops
        .or_else(|| tool_config().map(|cfg| cfg.sync_iops))
        .unwrap_or(0);
    let bandwidth = bandwidth
        .or_else(|| tool_config().map(|cfg| cfg.sync_bandwidth))
        .unwrap_or(0);
    let limiter = DirectionLimit::new(iops, bandwidth);
    let _reclaim_guard = acquire_reclaim_lock_blocking(local_dir);
    for name in names {
        match &shared {
            SharedEnd::Directory(dir) => sync_one(local_dir, dir, name, &limiter),
            SharedEnd::Store(store, label) => {
                sync_one_store(local_dir, store, label, name, &limiter)
            }
        }
    }
}

// ============================================================================
// info
// ============================================================================

fn delta_count(fd: RawFd, info: &CubestorHeader) -> u32 {
    load_delta_or_die(fd, info, "image")
        .into_iter()
        .map(u8::count_ones)
        .sum()
}

struct InfoArgs<'a> {
    dir: Option<&'a str>,
    name: Option<&'a str>,
    size_only: bool,
}

fn parse_info_args(args: &[String]) -> InfoArgs<'_> {
    let mut dir = None;
    let mut name = None;
    let mut size_only = false;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--dir" => dir = Some(need(args, &mut i)),
            "--name" => name = Some(need(args, &mut i)),
            "--size" => size_only = true,
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    InfoArgs {
        dir,
        name,
        size_only,
    }
}

fn image_virtual_size(path: &str, fd: &OwnedFd) -> u64 {
    load_info(fd.as_raw_fd(), path).virtual_size
}

fn print_open_image(path: &str, fd: &OwnedFd) {
    let info = load_info(fd.as_raw_fd(), path);
    let map = load_map_or_die(fd.as_raw_fd(), &info, path);
    let delta_blocks = delta_count(fd.as_raw_fd(), &info);
    let (mut absent, mut zero, mut data, mut cached) = (0u32, 0u32, 0u32, 0u32);
    for &ent in &map {
        if ent == CUBESTOR_ABSENT {
            absent += 1;
        } else if ent == CUBESTOR_ZERO {
            zero += 1;
        } else if is_cached(ent) {
            cached += 1;
        } else if is_block(ent) {
            data += 1;
        }
    }

    println!("file {path}");
    for (key, value) in cubestor::backend::overlay::stored_info_lines(&info) {
        println!("{key} {value}");
    }
    println!("map_absent {absent}");
    println!("map_zero {zero}");
    println!("map_data {data}");
    println!("map_cached {cached}");
    println!("delta_blocks {delta_blocks}");
    if let Ok(meta) = fs::metadata(path) {
        println!("file_size {}", meta.len());
    }
}

fn open_image(path: &str) -> Option<OwnedFd> {
    match open_path(Path::new(path), libc::O_RDONLY | libc::O_CLOEXEC, 0) {
        Ok(fd) => Some(fd),
        Err(e) if e.kind() == io::ErrorKind::NotFound => None,
        Err(e) => die_io(format!("open {path}"), e),
    }
}

fn print_image_file(path: &str) {
    let fd = open_image(path).unwrap_or_else(|| {
        let code = if Path::new(path).parent().is_some_and(Path::is_dir) {
            ErrorCode::VolumeNotFound
        } else {
            ErrorCode::NotFound
        };
        die_coded(code, libc::ENOENT, format!("open {path}: not found"))
    });
    print_open_image(path, &fd);
}

fn print_info_layer(label: &str, path: &str, fd: Option<OwnedFd>) {
    println!("layer {label}");
    match fd {
        Some(fd) => {
            println!("state present");
            print_open_image(path, &fd);
        }
        None => println!("state absent"),
    }
}

fn cmd_info_one(args: &[String], family: DirFamily) {
    let parsed = parse_info_args(args);
    let dir = pick(
        parsed.dir,
        parsed.name.and_then(|n| default_named_dir(n, family)),
    );
    let (Some(dir), Some(name)) = (dir, parsed.name) else {
        die("info needs --dir and --name");
    };
    check_valid_name(name);
    let path = path_join_str(dir, name);
    if parsed.size_only {
        let fd = open_image(&path).unwrap_or_else(|| {
            let code = if Path::new(dir).is_dir() {
                ErrorCode::VolumeNotFound
            } else {
                ErrorCode::NotFound
            };
            die_coded(code, libc::ENOENT, format!("open {path}: not found"))
        });
        println!("{}", image_virtual_size(&path, &fd));
        return;
    }
    print_image_file(&path);
}

fn cmd_info_overlay(name: &str, local_dir: &str, shared_dir: &str, size_only: bool) {
    check_valid_name(name);
    let local_path = path_join_str(local_dir, name);
    let shared_path = path_join_str(shared_dir, name);
    let missing_code = || {
        if Path::new(local_dir).is_dir() && Path::new(shared_dir).is_dir() {
            ErrorCode::VolumeNotFound
        } else {
            ErrorCode::NotFound
        }
    };
    if size_only {
        // Prefer the local overlay header so size-only lookups (e.g. right
        // after clone) do not pay for a remote open+pread on shared-dir.
        if let Some(local) = open_image(&local_path) {
            println!("{}", image_virtual_size(&local_path, &local));
            return;
        }
        if let Some(shared) = open_image(&shared_path) {
            println!("{}", image_virtual_size(&shared_path, &shared));
            return;
        }
        die_coded(
            missing_code(),
            libc::ENOENT,
            format!("info: {name} not found"),
        );
    }
    let local = open_image(&local_path);
    let shared = open_image(&shared_path);
    if local.is_none() && shared.is_none() {
        die_coded(
            missing_code(),
            libc::ENOENT,
            format!("info: {name} not found"),
        );
    }
    print_info_layer("local", &local_path, local);
    print_info_layer("shared", &shared_path, shared);
}

fn dispatch_info(args: &[String]) {
    let parsed = parse_info_args(args);
    if parsed.dir.is_some() || configured_backend() != Some("overlay") {
        let family = if configured_backend() == Some("local") {
            DirFamily::Local
        } else {
            DirFamily::Image
        };
        cmd_info_one(args, family);
        return;
    }
    let Some(name) = parsed.name else {
        die("info needs --name");
    };
    let Some(local_dir) = default_local() else {
        die("info needs --dir and --name");
    };
    match resolve_shared(None) {
        Some(SharedEnd::Directory(shared_dir)) => {
            cmd_info_overlay(name, local_dir, &shared_dir, parsed.size_only)
        }
        Some(SharedEnd::Store(store, label)) => {
            cmd_info_store(name, local_dir, store.as_ref(), &label, parsed.size_only)
        }
        None => die("info needs --dir and --name"),
    }
}

fn cmd_info_store(
    name: &str,
    local_dir: &str,
    store: &dyn SharedStore,
    label: &str,
    size_only: bool,
) {
    check_valid_name(name);
    let local_path = path_join_str(local_dir, name);
    let shared_path = format!("{label}/{name}");
    if size_only {
        if let Some(local) = open_image(&local_path) {
            println!("{}", image_virtual_size(&local_path, &local));
            return;
        }
    }
    let local = open_image(&local_path);
    let shared = match store.open_volume(name, false) {
        Ok(volume) => Some(volume),
        Err(error) if error.errno == libc::ENOENT => None,
        Err(error) => die_error(store_open_error(&format!("open {shared_path}"), error)),
    };
    if local.is_none() && shared.is_none() {
        let code = if Path::new(local_dir).is_dir() {
            ErrorCode::VolumeNotFound
        } else {
            ErrorCode::NotFound
        };
        die_coded(code, libc::ENOENT, format!("info: {name} not found"));
    }
    if size_only {
        let local_size = local.as_ref().map(|fd| image_virtual_size(&local_path, fd));
        let shared_size = shared.as_ref().map(|volume| {
            read_volume_header(volume.as_ref())
                .unwrap_or_else(|error| die_error(context(error, &shared_path)))
                .virtual_size
        });
        let size = match (local_size, shared_size) {
            (Some(local_size), Some(shared_size)) if local_size != shared_size => die_coded(
                ErrorCode::MetadataMismatch,
                libc::EIO,
                format!("info: {name} local and shared virtual_size differ"),
            ),
            (Some(size), _) | (None, Some(size)) => size,
            (None, None) => unreachable!("missing image already rejected"),
        };
        println!("{size}");
        return;
    }
    print_info_layer("local", &local_path, local);
    println!("layer shared");
    match shared {
        Some(volume) => {
            println!("state present");
            print_volume_image(&shared_path, volume.as_ref());
        }
        None => println!("state absent"),
    }
}

fn print_volume_image(path: &str, volume: &dyn SharedVolume) {
    let sink = VolSink(volume);
    let info = load_info_sink(&sink, path);
    let map = load_map_sink(&sink, &info, path);
    let delta_blocks = delta_count_sink(&sink, &info);
    let (mut absent, mut zero, mut data, mut cached) = (0u32, 0u32, 0u32, 0u32);
    for &ent in &map {
        if ent == CUBESTOR_ABSENT {
            absent += 1;
        } else if ent == CUBESTOR_ZERO {
            zero += 1;
        } else if is_cached(ent) {
            cached += 1;
        } else if is_block(ent) {
            data += 1;
        }
    }
    println!("file {path}");
    for (key, value) in cubestor::backend::overlay::stored_info_lines(&info) {
        println!("{key} {value}");
    }
    println!("map_absent {absent}");
    println!("map_zero {zero}");
    println!("map_data {data}");
    println!("map_cached {cached}");
    println!("delta_blocks {delta_blocks}");
    if let Ok(len) = volume.get_size() {
        println!("file_size {len}");
    }
}

fn delta_count_sink(shared: &dyn SharedSink, info: &CubestorHeader) -> u32 {
    let bytes = bitmap_bytes(info.nentries);
    let mut buf = [0u8; 65536];
    let mut count = 0u32;
    for chunk_index in 0..info.chunk_count.max(1) {
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk_index,
        );
        let mut done = 0u64;
        while done < bytes {
            let read_len = ((bytes - done) as usize).min(buf.len());
            if shared
                .read_exact(
                    chunk_delta_bitmap_begin(meta, info.nentries, info.block_size) + done,
                    &mut buf[..read_len],
                )
                .is_err()
            {
                return 0;
            }
            let max_bits = (read_len * 8).min((info.nentries as u64 * 8 - done * 8) as usize);
            for bit in 0..max_bits {
                if (buf[bit / 8] & (1u8 << (bit % 8))) != 0 {
                    count += 1;
                }
            }
            done += read_len as u64;
        }
    }
    count
}

// ============================================================================
// mark-shared
// ============================================================================

/// Set `CUBESTOR_FROM_SHARED` on every data block of one image.
///
/// The flag turns a mapped block into a clean cache copy: reads still come from
/// the local file, but `sync` skips it because the shared layer already owns the
/// baseline. `ABSENT` and `ZERO` entries are not blocks and keep their meaning.
fn mark_shared_one(path: &str) -> (u32, u32) {
    let p = Path::new(path);
    if let Some(name) = p.file_name().and_then(|n| n.to_str()) {
        let dirs: Vec<&str> = p.parent().and_then(|d| d.to_str()).into_iter().collect();
        if export_name_mapped(name, &dirs) {
            die_coded(
                ErrorCode::VolumeMapped,
                libc::EBUSY,
                format!("{name} is mapped to a device"),
            );
        }
    }
    let fd = open_path(p, libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap_or_else(|e| {
        die_io_volume(
            p.parent().unwrap_or(Path::new("")),
            format!("open {path}"),
            e,
        )
    });
    lock_nb_or_die(fd.as_raw_fd(), path);

    let info = load_info(fd.as_raw_fd(), path);
    // Rejects out-of-range blocks, duplicate mappings, and blocks whose
    // allocation bit is clear inside the loaded prefix, before any entry
    // is rewritten.
    reject_bad_map(fd.as_raw_fd(), &info, path, None);
    let mut map = load_map_or_die(fd.as_raw_fd(), &info, path);

    let mut marked = 0u32;
    let mut already = 0u32;
    for ent in map.iter_mut() {
        if *ent == CUBESTOR_ABSENT || *ent == CUBESTOR_ZERO {
            continue;
        }
        if (*ent & CUBESTOR_FROM_SHARED) != 0 {
            already += 1;
        } else {
            *ent |= CUBESTOR_FROM_SHARED;
            marked += 1;
        }
    }
    if marked == 0 {
        say!("unchanged {path} blocks 0 cached {already}");
        return (0, already);
    }

    store_map_or_die(fd.as_raw_fd(), &info, &map, path);
    if info.local_header_present {
        let mut timed = info;
        timed.last_meta_write_time = unix_time();
        let mut local = [0u8; CUBESTOR_HEADER_SIZE];
        if let Err(e) = pread_full(fd.as_raw_fd(), &mut local, timed.local_header_begin) {
            die_io(format!("read local header {path}"), e);
        }
        local_header_update(&mut local, &timed);
        if let Err(e) = pwrite_full(fd.as_raw_fd(), &local, timed.local_header_begin) {
            die_io(format!("write local header {path}"), e);
        }
    }
    fsync_fd_timed(fd.as_raw_fd(), path);
    say!("marked {path} blocks {marked} cached {already}");
    (marked, already)
}

fn cmd_mark_shared(args: &[String], family: DirFamily) {
    let mut file: Option<&str> = None;
    let mut dir: Option<&str> = None;
    let mut names: Vec<&str> = Vec::new();
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--file" => file = Some(need(args, &mut i)),
            "--dir" => dir = Some(need(args, &mut i)),
            "--name" => names.push(need(args, &mut i)),
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }

    if let Some(file) = file {
        if dir.is_some() || !names.is_empty() {
            die("mark-shared takes either --file or --dir with --name");
        }
        if file.is_empty() {
            die("mark-shared needs --file or --dir with --name");
        }
        mark_shared_one(file);
        return;
    }

    if names.is_empty() {
        die("mark-shared needs --file or --dir with --name");
    }
    for &name in &names {
        check_valid_name(name);
    }
    let dir = match dir {
        Some(dir) => dir.to_string(),
        None => match default_named_dir(names[0], family) {
            Some(dir) => dir.to_string(),
            None => die("mark-shared needs --file or --dir with --name"),
        },
    };
    for name in names {
        let path = path_join_str(&dir, name);
        mark_shared_one(&path);
    }
}

// ============================================================================
// set-local-flags / clear-local-flags
// ============================================================================

fn set_local_flags_one(path: &str, mask: u64, clear: bool) {
    let p = Path::new(path);
    if let Some(name) = p.file_name().and_then(|n| n.to_str()) {
        let dirs: Vec<&str> = p.parent().and_then(|d| d.to_str()).into_iter().collect();
        if export_name_mapped(name, &dirs) {
            die_coded(
                ErrorCode::VolumeMapped,
                libc::EBUSY,
                format!("{name} is mapped to a device"),
            );
        }
    }
    let fd =
        open_path(p, libc::O_RDWR | libc::O_NOFOLLOW | libc::O_CLOEXEC, 0).unwrap_or_else(|e| {
            die_io_volume(
                p.parent().unwrap_or(Path::new("")),
                format!("open {path}"),
                e,
            )
        });
    let st = fstat_fd(fd.as_raw_fd()).unwrap_or_else(|e| die_io(format!("fstat {path}"), e));
    if (st.st_mode & libc::S_IFMT) != libc::S_IFREG {
        die(format!("{path} is not a regular file"));
    }
    lock_nb_or_die(fd.as_raw_fd(), path);

    let mut info = load_info(fd.as_raw_fd(), path);
    if !info.local_header_present {
        die(format!("{path} has no local header"));
    }
    let old_flags = info.local_flags;
    let new_flags = if clear {
        old_flags & !mask
    } else {
        old_flags | mask
    };
    if (new_flags & CUBESTOR_L_F_RECLAIMABLE) != 0 && (new_flags & CUBESTOR_L_F_READONLY) == 0 {
        if clear {
            die(format!(
                "{path}: cannot clear --readonly while RECLAIMABLE is set; pass --reclaimable as well"
            ));
        } else {
            die(format!(
                "{path}: --reclaimable requires READONLY; pass --readonly as well"
            ));
        }
    }
    if new_flags == old_flags {
        say!(
            "unchanged {path} local_flags {}",
            format_local_flags(new_flags)
        );
        return;
    }

    info.local_flags = new_flags;
    info.last_meta_write_time = unix_time();
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    if let Err(e) = pread_full(fd.as_raw_fd(), &mut local, info.local_header_begin) {
        die_io(format!("read local header {path}"), e);
    }
    local_header_update(&mut local, &info);
    if let Err(e) = pwrite_full(fd.as_raw_fd(), &local, info.local_header_begin) {
        die_io(format!("write local header {path}"), e);
    }
    fsync_fd_timed(fd.as_raw_fd(), path);
    say!(
        "updated {path} local_flags {}",
        format_local_flags(new_flags)
    );
}

fn cmd_update_local_flags(args: &[String], backend: Option<&str>, clear: bool) {
    let cmd = if clear {
        "clear-local-flags"
    } else {
        "set-local-flags"
    };
    let mut file: Option<&str> = None;
    let mut dir: Option<&str> = None;
    let mut overlay_dir = false;
    let mut names: Vec<&str> = Vec::new();
    let mut mask: u64 = 0;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--file" => file = Some(need(args, &mut i)),
            flag @ ("--local-dir" | "--dir") => {
                overlay_dir = flag == "--local-dir";
                dir = Some(need(args, &mut i));
            }
            "--name" => names.push(need(args, &mut i)),
            "--readonly" => mask |= CUBESTOR_L_F_READONLY,
            "--reclaimable" => mask |= CUBESTOR_L_F_RECLAIMABLE,
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }

    if mask == 0 {
        die(format!(
            "{cmd} needs at least one flag (--readonly or --reclaimable)"
        ));
    }
    if !clear && (mask & CUBESTOR_L_F_RECLAIMABLE) != 0 {
        if backend == Some("local") {
            die("reclaimable is only supported by the overlay backend");
        }
        if backend != Some("overlay") && !overlay_dir {
            die("set-local-flags: --reclaimable requires an explicit overlay backend; use 'overlay set-local-flags', an overlay config, or --local-dir with --name");
        }
    }

    if let Some(file) = file {
        if dir.is_some() || !names.is_empty() {
            die(format!(
                "{cmd} takes either --file or --local-dir/--dir with --name"
            ));
        }
        if file.is_empty() {
            die(format!(
                "{cmd} needs --file or --local-dir/--dir with --name"
            ));
        }
        set_local_flags_one(file, mask, clear);
        return;
    }

    if names.is_empty() {
        die(format!(
            "{cmd} needs --file or --local-dir/--dir with --name"
        ));
    }
    for &name in &names {
        check_valid_name(name);
    }
    let dir = match dir {
        Some(dir) => dir.to_string(),
        None => {
            let fallback = match backend {
                Some("local") => default_local_backend_dir(),
                _ => default_local(),
            };
            match fallback {
                Some(dir) => dir.to_string(),
                None => die(format!(
                    "{cmd} needs --file or --local-dir/--dir with --name"
                )),
            }
        }
    };
    for name in names {
        let path = path_join_str(&dir, name);
        set_local_flags_one(&path, mask, clear);
    }
}

// ============================================================================
// delete / diff / check
// ============================================================================

/// `Ok(true)` when the file was removed, `Ok(false)` when it was already absent.
fn delete_volume_file(dir: &str, name: &str) -> cubestor::Result<bool> {
    let path = path_join_str(dir, name);
    match fs::symlink_metadata(&path) {
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(false),
        Err(e) => return Err(context(e, format!("stat {path}"))),
        Ok(meta) if !meta.file_type().is_file() => {
            return Err(Error::einval(format!("{path} is not a regular file")));
        }
        Ok(_) => {}
    }
    match fs::remove_file(&path) {
        Ok(()) => Ok(true),
        Err(e) if e.kind() == io::ErrorKind::NotFound => Ok(false),
        Err(e) => Err(context(e, format!("unlink {path}"))),
    }
}

fn cmd_reclaim(args: &[String]) {
    if configured_backend() == Some("local") {
        die("reclaim is only supported by the overlay backend");
    }
    let mut level: Option<u8> = None;
    let mut local_dir: Option<&str> = None;
    let mut shared_dir: Option<&str> = None;
    let mut low_override: Option<u64> = None;
    let mut high_override: Option<u64> = None;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--level" => level = Some(parse_reclaim_level(need(args, &mut i))),
            "--local-dir" => local_dir = Some(need(args, &mut i)),
            "--shared-dir" => shared_dir = Some(need(args, &mut i)),
            "--reclaim-low" => {
                low_override = Some(parse_nonzero_mib("--reclaim-low", need(args, &mut i)))
            }
            "--reclaim-high" => {
                high_override = Some(parse_nonzero_mib("--reclaim-high", need(args, &mut i)))
            }
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    let level = level.unwrap_or(2);
    let local_dir = pick(local_dir, default_local());
    let shared_from_flag = shared_dir;
    let shared_dir = pick(shared_dir, default_shared());
    let Some(local_dir) = local_dir else {
        die("reclaim needs --local-dir");
    };
    let settings = tool_config()
        .map(|config| config.reclaim.clone())
        .unwrap_or_default();
    let total = cubestor::backend::overlay::reclaim::filesystem_total_bytes(Path::new(local_dir))
        .unwrap_or_else(|e| die_io(format!("statvfs {local_dir}"), e));
    let (low_bytes, high_bytes) = cubestor::backend::overlay::reclaim::resolve_watermarks(
        total,
        low_override.or(settings.low_bytes),
        high_override.or(settings.high_bytes),
    )
    .unwrap_or_else(|e| die(e));
    let plugin = if shared_from_flag.is_none() {
        configured_shared_plugin()
    } else {
        None
    };
    let grpc = if shared_from_flag.is_none() && plugin.is_none() {
        configured_shared_grpc()
    } else {
        None
    };
    if plugin.is_none() && grpc.is_none() && shared_dir.is_none() {
        die("reclaim needs --shared-dir, shared-plugin-so, or shared-plugin-grpc");
    }
    if let Some(shared_dir) = shared_dir {
        if plugin.is_none() && same_directory(local_dir, shared_dir) {
            die("local-dir and shared-dir must be different directories");
        }
    }
    let loaded_plugin = plugin.map(|(plugin, plugin_config)| {
        cubestor::plugins::shared_plugin::load_shared_plugin(Path::new(plugin), plugin_config)
            .unwrap_or_else(|error| die_error(context(error, "load shared plugin")))
    });
    let loaded_grpc = grpc.map(|endpoint| {
        cubestor::plugins::shared_grpc::connect_shared_grpc(endpoint)
            .unwrap_or_else(|error| die_error(context(error, "connect shared grpc")))
    });
    let shared_store = loaded_plugin
        .as_ref()
        .map(|store| store.as_ref())
        .or_else(|| loaded_grpc.as_ref().map(|store| store.as_ref()));
    let stop = AtomicBool::new(false);
    let shared_dir = shared_dir.unwrap_or("plugin");
    let plugin_reclaim = shared_store.is_some();
    let mapped = |name: &str| {
        if plugin_reclaim {
            export_name_mapped(name, &[local_dir])
        } else {
            export_name_mapped(name, &[local_dir, shared_dir])
        }
    };
    let request = cubestor::backend::overlay::reclaim::ReclaimRequest {
        local_dir: Path::new(local_dir),
        shared_dir: Path::new(shared_dir),
        shared_store,
        expected_mount: None,
        orphan_grace: std::time::Duration::ZERO,
        level,
        dry_run: level == 0,
        low_bytes,
        high_bytes,
        role: cubestor::backend::overlay::reclaim::ReclaimRole::Cli,
        stop: &stop,
        mapped: &mapped,
    };
    if let Err(error) = cubestor::backend::overlay::reclaim::run_reclaim(&request, &mut |line| {
        if !QUIET_ON.load(Ordering::Relaxed) || line.starts_with("reclaim summary") {
            println!("{line}");
        }
    }) {
        match error {
            cubestor::backend::overlay::reclaim::ReclaimError::Busy(_) => die_coded(
                ErrorCode::ReclaimBusy,
                libc::EBUSY,
                format!("{local_dir}: {error}"),
            ),
            other => die_errno(other.errno(), other.to_string()),
        }
    }
}

fn lock_volume_file_for_delete(dir: &str, name: &str) -> cubestor::Result<Option<OwnedFd>> {
    let path = path_join_str(dir, name);
    match fs::symlink_metadata(&path) {
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(None),
        Err(e) => return Err(context(e, format!("stat {path}"))),
        Ok(meta) if !meta.file_type().is_file() => {
            return Err(Error::einval(format!("{path} is not a regular file")));
        }
        Ok(_) => {}
    }
    let fd = open_path(
        Path::new(&path),
        libc::O_RDWR | libc::O_NOFOLLOW | libc::O_CLOEXEC,
        0,
    )
    .map_err(|e| context(e, format!("open {path}")))?;
    match lock_file_try(fd.as_raw_fd()) {
        Ok(true) => Ok(Some(fd)),
        Ok(false) => {
            Err(Error::ebusy(format!("{path} is in use")).with_code(ErrorCode::VolumeBusy))
        }
        Err(e) => Err(context(e, format!("flock {path}"))),
    }
}

fn delete_through_store(
    store: &Arc<dyn SharedStore>,
    label: &str,
    local_dir: Option<&str>,
    names: &[&str],
) {
    if let Some(local) = local_dir {
        if shared_same_as_local(
            local,
            &SharedEnd::Store(Arc::clone(store), label.to_string()),
        ) {
            die("local-dir and shared-dir must be different directories");
        }
    }
    let mapped_dirs = local_dir.into_iter().collect::<Vec<_>>();
    for &name in names {
        if export_name_mapped(name, &mapped_dirs) {
            die_coded(
                ErrorCode::VolumeMapped,
                libc::EBUSY,
                format!("{name} is mapped to a device"),
            );
        }
        let shared_path = format!("{label}/{name}");
        // Match the directory path: lock local first, and do not take a remote
        // exclusive lock on the shared volume when a local directory is set.
        let _local_guard = match local_dir {
            Some(local) => {
                lock_volume_file_for_delete(local, name).unwrap_or_else(|error| die_error(error))
            }
            None => None,
        };
        let shared_guard = if local_dir.is_none() {
            match store.open_volume(name, true) {
                Ok(volume) => {
                    match volume.lock_exclusive(true) {
                        Ok(true) => {}
                        Ok(false) => die_coded(
                            ErrorCode::VolumeBusy,
                            libc::EBUSY,
                            format!("{shared_path} is in use"),
                        ),
                        Err(error) => die_io(format!("flock {shared_path}"), error),
                    }
                    Some(volume)
                }
                Err(error) if error.errno == libc::ENOENT => None,
                Err(error) => die_error(store_open_error(&format!("open {shared_path}"), error)),
            }
        } else {
            None
        };
        let shared_gone = if local_dir.is_some() || shared_guard.is_some() {
            store.remove_volume(name).unwrap_or_else(|error| {
                die_error(store_error(&format!("unlink {shared_path}"), error))
            })
        } else {
            false
        };
        drop(shared_guard);
        if shared_gone {
            store.sync_namespace().unwrap_or_else(|error| {
                die_errno(error.errno, format!("sync namespace {label}: {error}"))
            });
        }
        let local_gone = match local_dir {
            Some(local) => delete_volume_file(local, name).unwrap_or_else(|error| die_error(error)),
            None => false,
        };
        if local_gone {
            fsync_dir_timed(local_dir.unwrap());
        }
        if !shared_gone && !local_gone {
            let code = if local_dir.is_none_or(|local| Path::new(local).is_dir()) {
                ErrorCode::VolumeNotFound
            } else {
                ErrorCode::NotFound
            };
            match local_dir {
                Some(local) => die_coded(
                    code,
                    libc::ENOENT,
                    format!("{shared_path} and {local}/{name} do not exist"),
                ),
                None => die_coded(code, libc::ENOENT, format!("{shared_path} does not exist")),
            }
        }
        if shared_gone {
            say!("deleted {shared_path}");
        }
        if local_gone {
            say!("deleted {}/{name}", local_dir.unwrap());
        }
    }
}

fn cmd_delete(args: &[String]) {
    let mut dir: Option<&str> = None;
    let mut local_dir: Option<&str> = None;
    let mut names: Vec<&str> = Vec::new();

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--dir" => dir = Some(need(args, &mut i)),
            "--local-dir" => local_dir = Some(need(args, &mut i)),
            "--name" => names.push(need(args, &mut i)),
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    if names.is_empty() {
        die("delete needs --dir and --name");
    }
    let shared = match resolve_shared(dir) {
        Some(shared) => shared,
        None => die("delete needs --dir and --name"),
    };
    let local_dir = pick(local_dir, default_local());
    for &n in &names {
        check_valid_name(n);
    }
    if let SharedEnd::Store(store, label) = &shared {
        delete_through_store(store, label, local_dir, &names);
        return;
    }
    let dir = match &shared {
        SharedEnd::Directory(dir) => dir.as_str(),
        SharedEnd::Store(_, _) => unreachable!("store delete returned above"),
    };
    if let Some(local) = local_dir {
        if same_directory(local, dir) {
            die("local-dir and shared-dir must be different directories");
        }
    }

    let mut mapped_dirs = vec![dir];
    if let Some(local) = local_dir {
        mapped_dirs.push(local);
    }
    for &n in &names {
        if export_name_mapped(n, &mapped_dirs) {
            die_coded(
                ErrorCode::VolumeMapped,
                libc::EBUSY,
                format!("{n} is mapped to a device"),
            );
        }
        // Lock the local image before deleting either side in overlay mode so a
        // busy local volume fails before its shared baseline is removed.
        // Overlay daemons, sync, and reclaim only flock local files, so skip
        // the remote flock on shared-dir when local-dir is configured; in
        // single-directory mode keep locking `dir`.
        let _local_guard = match local_dir {
            Some(local) => lock_volume_file_for_delete(local, n).unwrap_or_else(|e| die_error(e)),
            None => None,
        };
        let _shared_guard = if local_dir.is_none() {
            lock_volume_file_for_delete(dir, n).unwrap_or_else(|e| die_error(e))
        } else {
            None
        };
        let shared_gone = delete_volume_file(dir, n).unwrap_or_else(|e| die_error(e));
        if shared_gone {
            fsync_dir_timed(dir);
        }
        let local_gone = match local_dir {
            Some(local) => delete_volume_file(local, n).unwrap_or_else(|e| die_error(e)),
            None => false,
        };
        if local_gone {
            fsync_dir_timed(local_dir.unwrap());
        }
        if !shared_gone && !local_gone {
            let dirs_ok =
                Path::new(dir).is_dir() && local_dir.is_none_or(|local| Path::new(local).is_dir());
            let code = if dirs_ok {
                ErrorCode::VolumeNotFound
            } else {
                ErrorCode::NotFound
            };
            match local_dir {
                Some(local) => die_coded(
                    code,
                    libc::ENOENT,
                    format!("{dir}/{n} and {local}/{n} do not exist"),
                ),
                None => die_coded(code, libc::ENOENT, format!("{dir}/{n} does not exist")),
            }
        }
        if shared_gone {
            say!("deleted {dir}/{n}");
        }
        if local_gone {
            say!("deleted {}/{n}", local_dir.unwrap());
        }
    }
}

struct DiffSpan {
    offset: u64,
    length: u64,
    kind: Option<&'static str>,
}

// Only the first 32 spans are printed. Keep the last hidden span to merge
// adjacent changes across batches without retaining every differing byte.
#[derive(Default)]
struct DiffSpans {
    shown: Vec<DiffSpan>,
    last_hidden: Option<DiffSpan>,
    truncated: u64,
}

impl DiffSpans {
    fn push(&mut self, offset: u64, length: u64, kind: Option<&'static str>) {
        if length == 0 {
            return;
        }
        if let Some(last) = self.last_hidden.as_mut().or(self.shown.last_mut()) {
            if last.kind == kind && last.offset + last.length == offset {
                last.length += length;
                return;
            }
        }
        let span = DiffSpan {
            offset,
            length,
            kind,
        };
        if self.shown.len() < 32 {
            self.shown.push(span);
        } else {
            self.truncated += 1;
            self.last_hidden = Some(span);
        }
    }
}

fn diff_bytes(
    spans: &mut DiffSpans,
    base: u64,
    left: &[u8],
    right: &[u8],
    kind: Option<&'static str>,
) {
    // A single differing byte should not force a byte scan of a whole batch.
    const STEP: usize = 4096;
    for (page, (a, b)) in left.chunks(STEP).zip(right.chunks(STEP)).enumerate() {
        if a == b {
            continue;
        }
        let mut i = 0;
        while i < a.len() {
            if a[i] == b[i] {
                i += 1;
                continue;
            }
            let start = i;
            while i < a.len() && a[i] != b[i] {
                i += 1;
            }
            spans.push(
                base + (page * STEP + start) as u64,
                (i - start) as u64,
                kind,
            );
        }
    }
}

fn finish_diff(label: &str, spans: &DiffSpans) {
    if spans.shown.is_empty() {
        println!("same {label}");
        return;
    }
    println!("differ {label}");
    for span in &spans.shown {
        match span.kind {
            Some(kind) => println!("offset {} length {} {kind}", span.offset, span.length),
            None => println!("offset {} length {}", span.offset, span.length),
        }
    }
    if spans.truncated != 0 {
        println!("truncated {}", spans.truncated);
    }
    println!("different {}", spans.shown.len() as u64 + spans.truncated);
    debug_report();
    process::exit(1);
}

fn open_diff_side(path: &str) -> ImageSource {
    let fd = open_path(Path::new(path), libc::O_RDONLY | libc::O_CLOEXEC, 0)
        .unwrap_or_else(|e| die_io(format!("open {path}"), e));
    let meta = fs::metadata(path).unwrap_or_else(|e| die_io(format!("stat {path}"), e));
    if !meta.is_file() {
        die(format!("{path} is not a regular file"));
    }
    match read_header(fd.as_raw_fd()) {
        Ok(info) => ImageSource::Cubestor(Box::new(ExportImage::from_file(fd, info, path))),
        Err(e) if peek_cubestor_magic(fd.as_raw_fd()) => die_error(context(e, path)),
        Err(_) => ImageSource::Raw {
            fd,
            size: meta.len(),
        },
    }
}

fn resolve_diff_path(token: &str) -> String {
    let exists = |path: &str| {
        Path::new(path)
            .try_exists()
            .unwrap_or_else(|err| die_io(format!("diff: {path}"), err))
    };
    if exists(token) {
        return token.to_string();
    }
    if token.contains('/') {
        die_errno(libc::ENOENT, format!("diff: {token} not found"));
    }
    check_valid_name(token);
    let mut hits = Vec::new();
    for dir in [
        default_local_backend_dir(),
        default_local(),
        default_shared(),
    ]
    .into_iter()
    .flatten()
    {
        let path = path_join_str(dir, token);
        if exists(&path) {
            hits.push(path);
        }
    }
    match hits.len() {
        1 => hits.remove(0),
        0 => die_errno(libc::ENOENT, format!("diff: {token} not found")),
        _ => die(format!(
            "diff: {token} matches more than one file; pass a path"
        )),
    }
}

fn compare_diff_sides(label: &str, left: &ImageSource, right: &ImageSource) {
    let left_size = left.virtual_size();
    let right_size = right.virtual_size();
    let overlap = left_size.min(right_size);
    let mut spans = DiffSpans::default();
    let mut offset = 0u64;
    let batch = overlap.min(IMAGE_BATCH as u64) as usize;
    let mut left_buf = vec![0u8; batch];
    let mut right_buf = vec![0u8; batch];
    while offset < overlap {
        let n = ((overlap - offset) as usize).min(left_buf.len());
        left.read_at(offset, &mut left_buf[..n])
            .unwrap_or_else(|e| die_error(e));
        right
            .read_at(offset, &mut right_buf[..n])
            .unwrap_or_else(|e| die_error(e));
        if left_buf[..n] != right_buf[..n] {
            diff_bytes(&mut spans, offset, &left_buf[..n], &right_buf[..n], None);
        }
        offset += n as u64;
    }
    if left_size != right_size {
        spans.push(overlap, left_size.abs_diff(right_size), None);
    }
    finish_diff(label, &spans);
}

fn diff_two_files(left: &str, right: &str) {
    let left_path = resolve_diff_path(left);
    let right_path = resolve_diff_path(right);
    let left_side = open_diff_side(&left_path);
    let right_side = open_diff_side(&right_path);
    compare_diff_sides(
        &format!("{left_path} {right_path}"),
        &left_side,
        &right_side,
    );
}

fn diff_overlay_layer(name: &str, local_dir: &str, end: &SharedEnd) {
    check_valid_name(name);
    let local_path = path_join_str(local_dir, name);
    let local = open_export_image(&local_path, false);
    let shared = open_shared_image(end, name, false);
    let local_info = &local.info;
    let shared_info = &shared.info;
    let overlap = local_info.virtual_size.min(shared_info.virtual_size);
    let bs = local_info.block_size as usize;
    let mut spans = DiffSpans::default();
    let batch = overlap.min(IMAGE_BATCH as u64) as usize;
    let mut left = vec![0u8; batch];
    let mut right = vec![0u8; batch];
    let mut page = 0;
    let pages = overlap.div_ceil(bs as u64) as usize;
    while page < pages {
        if local.map[page] == CUBESTOR_ABSENT {
            page += 1;
            continue;
        }
        // Skip inherited pages entirely, including their remote reads.
        let first = page;
        while page < pages && page - first < IMAGE_BATCH / bs && local.map[page] != CUBESTOR_ABSENT
        {
            let ent = local.map[page];
            if ent != CUBESTOR_ZERO && !is_block(ent) {
                die_coded(
                    ErrorCode::VolumeCorrupt,
                    libc::EIO,
                    format!("{local_path}: invalid map entry {ent}"),
                );
            }
            page += 1;
        }
        let offset = (first * bs) as u64;
        let len = ((page - first) * bs).min((overlap - offset) as usize);
        ExportSources::single(&local)
            .read_at(offset, &mut left[..len])
            .unwrap_or_else(|e| die_error(e));
        ExportSources::single(&shared)
            .read_at(offset, &mut right[..len])
            .unwrap_or_else(|e| die_error(e));
        if left[..len] == right[..len] {
            continue;
        }
        for start in (0..len).step_by(bs) {
            let ent = local.map[first + start / bs];
            let kind = if ent == CUBESTOR_ZERO {
                "local-zero"
            } else if is_cached(ent) {
                "cache"
            } else {
                "local-data"
            };
            let end = len.min(start + bs);
            diff_bytes(
                &mut spans,
                offset + start as u64,
                &left[start..end],
                &right[start..end],
                Some(kind),
            );
        }
    }
    if local_info.virtual_size != shared_info.virtual_size {
        spans.push(
            overlap,
            local_info.virtual_size.abs_diff(shared_info.virtual_size),
            None,
        );
    }
    finish_diff(name, &spans);
}

fn cmd_diff(args: &[String]) {
    DIFF_MODE.store(true, Ordering::Relaxed);
    let mut local_dir: Option<&str> = None;
    let mut shared_dir: Option<&str> = None;
    let mut layer: Option<&str> = None;
    let mut files: Vec<&str> = Vec::new();

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--local-dir" => local_dir = Some(need(args, &mut i)),
            "--shared-dir" => shared_dir = Some(need(args, &mut i)),
            "--layer" | "--name" => {
                if layer.is_some() {
                    die("diff --layer takes one name");
                }
                layer = Some(need(args, &mut i));
            }
            s if !s.starts_with('-') => files.push(s),
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }

    if let Some(name) = layer {
        if !files.is_empty() {
            die("diff --layer takes one name and no file arguments");
        }
        require_backend("overlay");
        let local_dir = pick(local_dir, default_local());
        let Some(local_dir) = local_dir else {
            die("diff --layer needs --local-dir, --shared-dir, and one name");
        };
        match resolve_shared(shared_dir) {
            Some(end) => diff_overlay_layer(name, local_dir, &end),
            None => die("diff --layer needs --local-dir, --shared-dir, and one name"),
        }
        return;
    }
    if local_dir.is_some() || shared_dir.is_some() {
        die("diff compares two files; use --layer NAME to compare local and shared");
    }
    if files.len() != 2 {
        die("diff needs two files, or --layer NAME");
    }
    diff_two_files(files[0], files[1]);
}

fn reject_bad_map(fd: RawFd, info: &CubestorHeader, path: &str, shared_alloc: Option<&[u8]>) {
    let map = load_map_or_die(fd, info, path);
    let alloc = load_alloc_or_die(fd, info, path);
    let bitmap_len = bitmap_bytes(info.nentries) as usize;
    let per_chunk = info.nentries as usize;
    for chunk in 0..info.chunk_count.max(1) as usize {
        let mut seen = vec![false; info.block_count as usize + 1];
        let map_start = chunk * per_chunk;
        let alloc_start = chunk * bitmap_len;
        let shared_bits = shared_alloc.map(|bits| {
            let start = chunk * bitmap_len;
            &bits[start..start + bitmap_len]
        });
        for ent in &map[map_start..map_start + per_chunk] {
            let ent = *ent;
            if ent == CUBESTOR_ABSENT || ent == CUBESTOR_ZERO {
                continue;
            }
            if !is_block(ent) {
                die_coded(
                    ErrorCode::VolumeCorrupt,
                    libc::EIO,
                    format!("{path}: invalid map entry {ent}"),
                );
            }
            let blk = block_index(ent);
            if blk == 0 || blk > info.block_count || seen[blk as usize] {
                die_coded(
                    ErrorCode::VolumeCorrupt,
                    libc::EIO,
                    format!("{path}: block {blk} is out of range"),
                );
            }
            let alloc_pages = alloc_page_count(info.nentries, info.block_size);
            let loaded_here = cubestor::backend::overlay::format::alloc_prefix_pages(
                info.alloc_loaded_pages as usize,
                chunk,
                alloc_pages,
            );
            let outside = info.local_header_present
                && alloc_page_for_block(blk, info.block_size) >= loaded_here;
            if outside {
                match shared_bits {
                Some(bits) if alloc_test(bits, blk) => {}
                Some(_) => die_coded(ErrorCode::VolumeCorrupt, libc::EIO, format!(
                    "{path}: block {blk} is outside the loaded allocation prefix and missing from the shared allocation bitmap"
                )),
                None => die_coded(ErrorCode::VolumeCorrupt, libc::EIO, format!(
                    "{path}: block {blk} is outside the loaded allocation prefix"
                )),
            }
            } else if !alloc_test(&alloc[alloc_start..alloc_start + bitmap_len], blk) {
                die_coded(
                    ErrorCode::VolumeCorrupt,
                    libc::EIO,
                    format!("{path}: block {blk} is missing from the allocation bitmap"),
                );
            }
            seen[blk as usize] = true;
        }
    }
}

fn check_overlay_store(local_dir: &str, store: &dyn SharedStore, name: &str, fix: bool) -> ! {
    if fix && export_name_mapped(name, &[local_dir]) {
        die_coded(
            ErrorCode::VolumeMapped,
            libc::EBUSY,
            format!("{name} is mapped; detach it before check --fix"),
        );
    }
    let staged = match try_stage_shared_volume(store, name, None) {
        Ok(staged) => staged,
        Err(StageSharedError::Header(error)) => {
            let result = cubestor::check::CheckResult {
                issues: vec![cubestor::check::Issue {
                    path: format!("shared/{name}"),
                    detail: format!("header: {}", error.message),
                    fatal: true,
                    repair: false,
                    fixed: false,
                }],
            };
            print!("{}", result.render());
            debug_report();
            process::exit(result.status_code());
        }
        Err(StageSharedError::Fatal(error)) => die_error(error),
    };
    let shared = staged.dir.join(name);
    let local = PathBuf::from(path_join_str(local_dir, name));
    let result = match cubestor::check::check(
        cubestor::check::Target::Overlay {
            local: &local,
            shared: &shared,
        },
        fix,
    ) {
        Ok(result) => result,
        Err(error) => {
            drop(staged);
            die_error(error);
        }
    };
    if fix && result.status_code() == 0 {
        if let Err(error) = publish_staged_volume(store, name, &shared) {
            drop(staged);
            die_error(error);
        }
    }
    drop(staged);
    print!("{}", result.render());
    let code = result.status_code();
    if code != 0 {
        debug_report();
        process::exit(code);
    }
    process::exit(0);
}

fn cmd_check(args: &[String], backend: Option<&str>) {
    let mut fix = false;
    let mut file: Option<&str> = None;
    let mut dir: Option<&str> = None;
    let mut local_dir: Option<&str> = None;
    let mut shared_dir: Option<&str> = None;
    let mut name: Option<&str> = None;

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--fix" => fix = true,
            "--file" => file = Some(need(args, &mut i)),
            "--dir" => dir = Some(need(args, &mut i)),
            "--local-dir" => local_dir = Some(need(args, &mut i)),
            "--shared-dir" => shared_dir = Some(need(args, &mut i)),
            "--name" => name = Some(need(args, &mut i)),
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    if file.is_some()
        && (dir.is_some() || local_dir.is_some() || shared_dir.is_some() || name.is_some())
    {
        die("check --file reads one image and does not take --dir, --local-dir, --shared-dir, or --name");
    }
    if let Some(name) = name {
        check_valid_name(name);
    }

    enum Selected {
        Image {
            path: PathBuf,
            role: cubestor::check::Role,
        },
        Overlay {
            local: PathBuf,
            shared: PathBuf,
        },
    }
    let image = |path: &str| Selected::Image {
        path: PathBuf::from(path),
        role: detect_image_role(path, backend == Some("local")),
    };
    let selected = if let Some(file) = file {
        image(file)
    } else if local_dir.is_some() || shared_dir.is_some() {
        let local_dir = pick(local_dir, default_local());
        let Some(local_dir) = local_dir else {
            die("check needs --local-dir, --shared-dir, and --name");
        };
        let Some(name) = name else {
            die("check needs --local-dir, --shared-dir, and --name");
        };
        match resolve_shared(shared_dir) {
            Some(SharedEnd::Directory(shared_dir)) => Selected::Overlay {
                local: PathBuf::from(path_join_str(local_dir, name)),
                shared: PathBuf::from(path_join_str(&shared_dir, name)),
            },
            Some(SharedEnd::Store(store, _)) => {
                check_overlay_store(local_dir, store.as_ref(), name, fix)
            }
            None => die("check needs --local-dir, --shared-dir, and --name"),
        }
    } else if let Some(dir) = dir {
        let Some(name) = name else {
            die("check needs --name");
        };
        image(&path_join_str(dir, name))
    } else if let Some(name) = name {
        match backend {
            Some("local") => {
                let Some(dir) = default_local_backend_dir() else {
                    die("check needs --dir and --name");
                };
                image(&path_join_str(dir, name))
            }
            _ => {
                let Some(local_dir) = default_local() else {
                    die("check needs --local-dir, --shared-dir, and --name");
                };
                match resolve_shared(None) {
                    Some(SharedEnd::Directory(shared_dir)) => Selected::Overlay {
                        local: PathBuf::from(path_join_str(local_dir, name)),
                        shared: PathBuf::from(path_join_str(&shared_dir, name)),
                    },
                    Some(SharedEnd::Store(store, _)) => {
                        check_overlay_store(local_dir, store.as_ref(), name, fix)
                    }
                    None => die("check needs --local-dir, --shared-dir, and --name"),
                }
            }
        }
    } else {
        die("check needs --local-dir, --shared-dir, and --name");
    };
    if fix {
        let check_name = name.or_else(|| match &selected {
            Selected::Image { path, .. } => path.file_name().and_then(|n| n.to_str()),
            Selected::Overlay { .. } => None,
        });
        if let Some(name) = check_name {
            let dirs = match &selected {
                Selected::Image { path, .. } => path
                    .parent()
                    .and_then(|dir| dir.to_str())
                    .into_iter()
                    .collect::<Vec<_>>(),
                Selected::Overlay { local, shared } => [local.as_path(), shared.as_path()]
                    .into_iter()
                    .filter_map(|path| path.parent().and_then(|dir| dir.to_str()))
                    .collect::<Vec<_>>(),
            };
            if export_name_mapped(name, &dirs) {
                die_coded(
                    ErrorCode::VolumeMapped,
                    libc::EBUSY,
                    format!("{name} is mapped; detach it before check --fix"),
                );
            }
        }
    }
    let result = match &selected {
        Selected::Image { path, role } => {
            cubestor::check::check(cubestor::check::Target::Image { path, role: *role }, fix)
        }
        Selected::Overlay { local, shared } => {
            cubestor::check::check(cubestor::check::Target::Overlay { local, shared }, fix)
        }
    }
    .unwrap_or_else(|err| die_error(err));
    print!("{}", result.render());
    let code = result.status_code();
    if code != 0 {
        debug_report();
        process::exit(code);
    }
}

fn detect_image_role(path: &str, local_backend: bool) -> cubestor::check::Role {
    use cubestor::check::Role;
    let file_role = if local_backend {
        Role::File
    } else {
        Role::Standalone
    };
    let Ok(fd) = open_path(Path::new(path), libc::O_RDONLY | libc::O_CLOEXEC, 0) else {
        return file_role;
    };
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    if pread_full(fd.as_raw_fd(), &mut raw, 0).is_err() {
        return file_role;
    }
    let Ok(info) = header_load(&raw) else {
        return file_role;
    };
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    pread_full(fd.as_raw_fd(), &mut local, info.local_header_begin)
        .unwrap_or_else(|e| die_io(format!("read local header {path}"), e));
    if local_header_written(&local) {
        file_role
    } else {
        Role::Shared
    }
}

// ============================================================================
// NBD client helpers (list, export, flush, attach)
// ============================================================================

enum IoStream {
    Unix(UnixStream),
    Tcp(TcpStream),
}

impl Read for IoStream {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        match self {
            IoStream::Unix(stream) => stream.read(buf),
            IoStream::Tcp(stream) => stream.read(buf),
        }
    }
}

impl Write for IoStream {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        match self {
            IoStream::Unix(stream) => stream.write(buf),
            IoStream::Tcp(stream) => stream.write(buf),
        }
    }

    fn flush(&mut self) -> io::Result<()> {
        match self {
            IoStream::Unix(stream) => stream.flush(),
            IoStream::Tcp(stream) => stream.flush(),
        }
    }
}

impl AsRawFd for IoStream {
    fn as_raw_fd(&self) -> RawFd {
        match self {
            IoStream::Unix(stream) => stream.as_raw_fd(),
            IoStream::Tcp(stream) => stream.as_raw_fd(),
        }
    }
}

fn try_connect_endpoint(addr: &str) -> Result<IoStream, (ErrorCode, i32, String)> {
    match cubestor::control::parse_endpoint(addr) {
        Ok(cubestor::control::ListenAddr::Tcp(sa)) => {
            let stream = TcpStream::connect_timeout(&sa, Duration::from_secs(5)).map_err(|e| {
                let (errno, msg) = format_io_error(format!("connect {addr}"), &e);
                (ErrorCode::DaemonUnavailable, errno, msg)
            })?;
            let _ = stream.set_nodelay(true);
            Ok(IoStream::Tcp(stream))
        }
        Ok(cubestor::control::ListenAddr::Unix(path)) => {
            let stream = UnixStream::connect(&path).map_err(|e| {
                let (errno, msg) = format_io_error(format!("connect {}", path.display()), &e);
                (ErrorCode::DaemonUnavailable, errno, msg)
            })?;
            Ok(IoStream::Unix(stream))
        }
        Err(err) => Err((ErrorCode::InvalidArgument, libc::EINVAL, err)),
    }
}

fn connect_endpoint(addr: &str) -> IoStream {
    try_connect_endpoint(addr).unwrap_or_else(|(code, errno, msg)| die_coded(code, errno, msg))
}

fn recv_exact<R: Read>(r: &mut R, buf: &mut [u8]) {
    match read_msg_or_eof(r, buf) {
        Ok(true) => {}
        Ok(false) => die_errno(libc::EIO, "short read from NBD server"),
        Err(e) => die_io("read from NBD server", e),
    }
}

fn send_exact<W: Write>(w: &mut W, buf: &[u8]) {
    if let Err(e) = write_all_intr(w, buf) {
        die_io("write to NBD server", e);
    }
}

fn nbd_begin_newstyle(sock: &mut IoStream) {
    let mut hdr = [0u8; 18];
    recv_exact(sock, &mut hdr);
    let magic = u64::from_be_bytes(hdr[0..8].try_into().unwrap());
    let ver = u64::from_be_bytes(hdr[8..16].try_into().unwrap());
    if magic != NBD_MAGIC || ver != NBD_NEW_VERSION {
        die_errno(libc::EPROTO, "server is not a newstyle NBD server");
    }
    let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
    send_exact(sock, &cflags.to_be_bytes());
}

fn nbd_send_opt(sock: &mut IoStream, option: u32, payload: &[u8]) {
    let mut opt = [0u8; 16];
    opt[0..8].copy_from_slice(&NBD_NEW_VERSION.to_be_bytes());
    opt[8..12].copy_from_slice(&option.to_be_bytes());
    opt[12..16].copy_from_slice(&(payload.len() as u32).to_be_bytes());
    send_exact(sock, &opt);
    if !payload.is_empty() {
        send_exact(sock, payload);
    }
}

fn nbd_recv_opt_reply(sock: &mut IoStream, expected_opt: u32) -> (u32, Vec<u8>) {
    let mut oh = [0u8; 20];
    recv_exact(sock, &mut oh);
    let magic = u64::from_be_bytes(oh[0..8].try_into().unwrap());
    let got = u32::from_be_bytes(oh[8..12].try_into().unwrap());
    let reply = u32::from_be_bytes(oh[12..16].try_into().unwrap());
    let len = u32::from_be_bytes(oh[16..20].try_into().unwrap()) as usize;
    if magic != NBD_REP_MAGIC {
        die_errno(libc::EPROTO, "bad NBD option reply");
    }
    if got != expected_opt {
        die_errno(libc::EPROTO, "unexpected NBD option reply");
    }
    let mut body = vec![0u8; len];
    if len > 0 {
        recv_exact(sock, &mut body);
    }
    (reply, body)
}

fn nbd_reply_errno(reply: u32) -> i32 {
    match reply {
        NBD_REP_ERR_UNKNOWN => libc::ENOENT,
        NBD_REP_ERR_POLICY => libc::EACCES,
        NBD_REP_ERR_UNSUP => libc::ENOTSUP,
        NBD_REP_ERR_INVALID => libc::EINVAL,
        NBD_REP_ERR_PLATFORM => libc::EIO,
        _ => libc::EIO,
    }
}

type CliFailure = (Option<ErrorCode>, i32, String);

fn try_nbd_handshake_go(
    sock: &mut IoStream,
    export: &str,
) -> Result<(u64, u16, u32, Option<u32>), CliFailure> {
    nbd_begin_newstyle(sock);
    let nbytes = export.as_bytes();
    if nbytes.len() > 255 {
        return Err((
            Some(ErrorCode::InvalidArgument),
            libc::EINVAL,
            "export name is too long".to_string(),
        ));
    }
    let mut req = Vec::with_capacity(4 + nbytes.len() + 6);
    req.extend_from_slice(&(nbytes.len() as u32).to_be_bytes());
    req.extend_from_slice(nbytes);
    req.extend_from_slice(&2u16.to_be_bytes());
    req.extend_from_slice(&NBD_INFO_EXPORT.to_be_bytes());
    req.extend_from_slice(&NBD_INFO_BLOCK_SIZE.to_be_bytes());
    nbd_send_opt(sock, NBD_OPT_GO, &req);

    let mut size = 0u64;
    let mut eflags = 0u16;
    let mut blocksize = 512u32;
    let mut max_block: Option<u32> = None;

    loop {
        let (reply, body) = nbd_recv_opt_reply(sock, NBD_OPT_GO);
        if reply == NBD_REP_ACK {
            break;
        }
        if (reply & 0x8000_0000) != 0 {
            let detail = String::from_utf8_lossy(&body);
            let detail = detail.trim();
            let message = if detail.is_empty() {
                format!("server rejected export '{export}' ({reply:#x})")
            } else {
                format!("server rejected export '{export}' ({reply:#x}): {detail}")
            };
            let errno = nbd_reply_errno(reply);
            if reply == NBD_REP_ERR_UNKNOWN {
                return Err((Some(ErrorCode::VolumeNotFound), errno, message));
            }
            return Err((None, errno, message));
        }
        if reply == NBD_REP_INFO && body.len() >= 2 {
            let info = u16::from_be_bytes([body[0], body[1]]);
            if info == NBD_INFO_EXPORT && body.len() >= 12 {
                size = u64::from_be_bytes(body[2..10].try_into().unwrap());
                eflags = u16::from_be_bytes([body[10], body[11]]);
            } else if info == NBD_INFO_BLOCK_SIZE && body.len() >= 14 {
                let minimum = u32::from_be_bytes(body[2..6].try_into().unwrap());
                if matches!(minimum, 512 | 1024 | 2048 | 4096) {
                    blocksize = minimum;
                }
                let maximum = u32::from_be_bytes(body[10..14].try_into().unwrap());
                if maximum > 0 && maximum != u32::MAX {
                    max_block = Some(maximum);
                }
            }
        }
    }

    if size == 0 || size % (blocksize as u64) != 0 {
        return Err((
            Some(ErrorCode::InvalidArgument),
            libc::EINVAL,
            format!("export size {size} is not usable with block size {blocksize}"),
        ));
    }
    Ok((size, eflags, blocksize, max_block))
}

fn nbd_handshake_go(sock: &mut IoStream, export: &str) -> (u64, u16, u32) {
    let (size, eflags, blocksize, _) =
        try_nbd_handshake_go(sock, export).unwrap_or_else(|(code, errno, msg)| match code {
            Some(code) => die_coded(code, errno, msg),
            None => die_errno(errno, msg),
        });
    (size, eflags, blocksize)
}

// ============================================================================
// export
// ============================================================================

fn nbd_send_cmd(sock: &mut IoStream, cmd: u16, handle: u64, offset: u64, count: u32) {
    let mut req = [0u8; 28];
    req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
    req[4..6].copy_from_slice(&0u16.to_be_bytes());
    req[6..8].copy_from_slice(&cmd.to_be_bytes());
    req[8..16].copy_from_slice(&handle.to_be_bytes());
    req[16..24].copy_from_slice(&offset.to_be_bytes());
    req[24..28].copy_from_slice(&count.to_be_bytes());
    send_exact(sock, &req);
}

struct UnlinkOnDrop(Option<PathBuf>);

impl Drop for UnlinkOnDrop {
    fn drop(&mut self) {
        if let Some(ref p) = self.0 {
            let _ = fs::remove_file(p);
        }
    }
}

enum ImageData {
    File(OwnedFd),
    Volume(Box<dyn SharedVolume>),
}

struct ExportImage {
    data: ImageData,
    info: CubestorHeader,
    map: Vec<u32>,
    path: String,
}

impl ExportImage {
    fn from_file(fd: OwnedFd, info: CubestorHeader, path: &str) -> Self {
        Self::new(ImageData::File(fd), info, path)
    }

    fn new(data: ImageData, info: CubestorHeader, path: &str) -> Self {
        // A partial trailing page would exceed the map or the final batch.
        if !info.virtual_size.is_multiple_of(u64::from(info.block_size)) {
            // die_coded exits without running the plugin's close callback.
            drop(data);
            die_coded(
                ErrorCode::VolumeCorrupt,
                libc::EIO,
                format!("{path}: virtual size is not block aligned"),
            );
        }
        let map = match &data {
            ImageData::File(fd) => load_map_or_die(fd.as_raw_fd(), &info, path),
            ImageData::Volume(volume) => load_map_sink(&VolSink(volume.as_ref()), &info, path),
        };
        Self {
            data,
            info,
            map,
            path: path.to_string(),
        }
    }

    fn recheck_publishable(&self) -> cubestor::Result<()> {
        let current = match &self.data {
            ImageData::File(file) => {
                read_header(file.as_raw_fd()).map_err(|e| context(e, &self.path))?
            }
            ImageData::Volume(volume) => {
                try_decode_info_sink(&VolSink(volume.as_ref()), &self.path).map_err(
                    |err| match err {
                        StageSharedError::Header(e) => context(e, &self.path),
                        StageSharedError::Fatal(e) => e,
                    },
                )?
            }
        };
        check_publishable(&current, &self.path)
    }
}

fn open_export_image(path: &str, require_publishable: bool) -> ExportImage {
    let p = Path::new(path);
    let fd = open_path(p, libc::O_RDONLY | libc::O_CLOEXEC, 0).unwrap_or_else(|e| {
        die_io_volume(
            p.parent().unwrap_or(Path::new("")),
            format!("open {path}"),
            e,
        )
    });
    let info = if require_publishable {
        load_publishable_info(fd.as_raw_fd(), path)
    } else {
        load_info(fd.as_raw_fd(), path)
    };
    ExportImage::from_file(fd, info, path)
}

fn open_shared_image(end: &SharedEnd, name: &str, require_publishable: bool) -> ExportImage {
    let path = path_join_str(shared_label(end), name);
    match end {
        SharedEnd::Directory(_) => open_export_image(&path, require_publishable),
        SharedEnd::Store(store, _) => {
            // Read only selected ranges, without staging a full remote image.
            let volume = store
                .open_volume(name, false)
                .unwrap_or_else(|e| die_error(store_open_error(&format!("open shared {name}"), e)));
            let info = load_info_sink(&VolSink(volume.as_ref()), &path);
            if require_publishable {
                if let Err(err) = check_publishable(&info, &path) {
                    drop(volume);
                    die_error(err);
                }
            }
            ExportImage::new(ImageData::Volume(volume), info, &path)
        }
    }
}

fn open_follow_parent(dir: &str, child: &ExportImage, follow_enabled: bool) -> Option<ExportImage> {
    if !follow_enabled || (child.info.local_flags & CUBESTOR_L_F_FOLLOW) == 0 {
        return None;
    }
    let base_name = child.info.base_name_str();
    if base_name.is_empty() || base_name == child.info.name_str() || !valid_name(base_name) {
        return None;
    }
    let path = path_join_str(dir, base_name);
    let fd = match open_path(Path::new(&path), libc::O_RDONLY | libc::O_CLOEXEC, 0) {
        Ok(fd) => fd,
        Err(_) => return None,
    };
    let st = match fstat_fd(fd.as_raw_fd()) {
        Ok(st) => st,
        Err(_) => return None,
    };
    if (st.st_mode & libc::S_IFMT) != libc::S_IFREG || st.st_nlink == 0 {
        return None;
    }
    let info = match read_header(fd.as_raw_fd()) {
        Ok(info) => info,
        Err(_) => return None,
    };
    // FOLLOW is optional: use the child's own copy if the parent is suspect.
    if info.local_flags & CUBESTOR_L_F_WRITE_ERROR_SEEN != 0
        || info.name_str() != base_name
        || info.virtual_size < child.info.virtual_size
        || info.chunk_blocks != child.info.chunk_blocks
        || info.chunk_meta_offset != child.info.chunk_meta_offset
        || info.chunk_meta_bytes != child.info.chunk_meta_bytes
        || info.chunk_count < child.info.chunk_count
        || info.nentries != child.info.nentries
        || info.block_size != child.info.block_size
        || info.uuid != child.info.base_uuid
    {
        return None;
    }
    let mut map = Vec::new();
    for chunk in 0..info.chunk_count.max(1) {
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        );
        match load_map_at(fd.as_raw_fd(), info.nentries, info.block_size, meta) {
            Ok(entries) => map.extend(entries),
            Err(_) => return None,
        }
    }
    Some(ExportImage {
        data: ImageData::File(fd),
        info,
        map,
        path,
    })
}

struct ExportSources<'a> {
    local: &'a ExportImage,
    shared: Option<&'a ExportImage>,
    // Only set when follow is enabled and the parent passed identity checks.
    parent: Option<&'a ExportImage>,
    delta: &'a [u8],
}

impl<'a> ExportSources<'a> {
    fn single(local: &'a ExportImage) -> Self {
        Self {
            local,
            shared: None,
            parent: None,
            delta: &[],
        }
    }

    fn resolve(&self, page: usize) -> cubestor::Result<Option<(&'a ExportImage, u64)>> {
        let local = self.local;
        let ent = local.map.get(page).copied().unwrap_or(CUBESTOR_ABSENT);
        let (image, blk) = match ent {
            CUBESTOR_ZERO => return Ok(None),
            CUBESTOR_ABSENT => {
                if local.info.global_flags & CUBESTOR_G_F_FULL != 0 {
                    return Ok(None);
                }
                let Some(shared) = self.shared else {
                    return Ok(None);
                };
                let sent = shared.map.get(page).copied().unwrap_or(CUBESTOR_ABSENT);
                if !is_block(sent) {
                    return Ok(None);
                }
                (shared, block_index(sent))
            }
            ent if is_block(ent) => {
                let blk = block_index(ent);
                let parent = self.parent.filter(|parent| {
                    !delta_bit(self.delta, page, local.info.nentries)
                        && parent
                            .map
                            .get(page)
                            .is_some_and(|&p| is_block(p) && block_index(p) == blk)
                });
                (parent.unwrap_or(local), blk)
            }
            _ => {
                return Err(Error::eio(format!(
                    "{}: invalid map entry {ent}",
                    local.path
                )))
            }
        };
        let info = &image.info;
        if blk > info.block_count {
            return Err(Error::eio(format!(
                "{}: block {blk} is outside the file",
                image.path
            )));
        }
        let base = chunk_data_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            (page / info.chunk_blocks as usize) as u32,
        );
        Ok(Some((
            image,
            base + u64::from(blk - 1) * u64::from(info.block_size),
        )))
    }

    // Resolve each logical page before merging: adjacent pages can switch
    // layers, cross chunk metadata, or point to remapped physical blocks.
    fn read_at(&self, offset: u64, buf: &mut [u8]) -> cubestor::Result<()> {
        let bs = self.local.info.block_size as u64;
        let mut done = 0;
        while done < buf.len() {
            let at = offset + done as u64;
            let mut page = (at / bs) as usize;
            let within = at % bs;
            let mut len = (buf.len() - done).min((bs - within) as usize);
            if let Some((image, base)) = self.resolve(page)? {
                let off = base + within;
                while done + len < buf.len() {
                    page += 1;
                    let Some((next, addr)) = self.resolve(page)? else {
                        break;
                    };
                    if !std::ptr::eq(image, next) || addr != off + len as u64 {
                        break;
                    }
                    len += (buf.len() - done - len).min(bs as usize);
                }
                let bytes = &mut buf[done..done + len];
                match &image.data {
                    ImageData::File(fd) => pread_full(fd.as_raw_fd(), bytes, off),
                    ImageData::Volume(volume) => volume.read_at(off, bytes),
                }
                .map_err(|e| context(e, format!("read {}", image.path)))?;
            } else {
                buf[done..done + len].fill(0);
            }
            done += len;
        }
        Ok(())
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum ExportFormat {
    Raw,
    Cubestor,
}

fn parse_export_format(raw: &str) -> ExportFormat {
    match raw {
        "raw" => ExportFormat::Raw,
        "cubestor" => ExportFormat::Cubestor,
        other => die(format!(
            "export --format must be raw or cubestor, not '{other}'"
        )),
    }
}

fn write_exported_raw(src: &ExportSources<'_>, fd: RawFd, dest: &str) -> cubestor::Result<u64> {
    let size = src.local.info.virtual_size;
    ftruncate_fd(fd, size).map_err(|e| context(e, format!("ftruncate {dest}")))?;
    let bs = src.local.info.block_size as usize;
    let mut buf = vec![0u8; size.min(IMAGE_BATCH as u64) as usize];
    let mut written = 0u64;
    let mut offset = 0;
    while offset < size {
        let n = buf.len().min((size - offset) as usize);
        src.read_at(offset, &mut buf[..n])?;
        // RAW offsets are logical: never write across a zero page.
        let mut start = 0;
        for end in (0..=n).step_by(bs) {
            if end == n || is_all_zero(&buf[end..end + bs]) {
                if start < end {
                    pwrite_full(fd, &buf[start..end], offset + start as u64)
                        .map_err(|e| context(e, format!("write {dest}")))?;
                    written += (end - start) as u64;
                }
                start = end + bs;
            }
        }
        offset += n as u64;
    }
    Ok(written)
}

fn write_exported_cubestor(
    src: &ExportSources<'_>,
    fd: RawFd,
    name: &str,
    dest: &str,
) -> cubestor::Result<u64> {
    let local = src.local;
    let mut info = CubestorHeader::with_journal_verify(
        local.info.virtual_size,
        name,
        "",
        local.info.block_size,
        0,
        local.info.data_verify(),
    )
    .map_err(|e| context(e, "size"))?;
    info.uuid = new_volume_uuid().map_err(|e| context(e, "uuid"))?;
    info.priority = 0;
    info.block_count = info.nentries;
    info.global_flags |= CUBESTOR_G_F_FULL;
    info.sync_state = CUBESTOR_SYNC_SYNCED;
    let now = unix_time();
    info.last_sync_time = now;
    info.last_meta_write_time = now;

    lock_file_ex(fd).map_err(|e| context(e, format!("flock {dest}")))?;
    ftruncate_fd(fd, image_len(&info)).map_err(|e| context(e, format!("ftruncate {dest}")))?;
    let blocks = populate_cubestor_image(
        &info,
        |offset, buf| src.read_at(offset, buf),
        |offset, buf| pwrite_full(fd, buf, offset).map_err(|e| context(e, format!("write {dest}"))),
    )?;
    fdatasync_fd(fd).map_err(|e| context(e, format!("fdatasync {dest}")))?;
    // Catch delayed write errors before publishing a valid FULL header.
    // Finish any remote reads before the final local header check.
    if let Some(shared) = src.shared {
        shared.recheck_publishable()?;
    }
    if let Some(parent) = src.parent {
        parent.recheck_publishable()?;
    }
    src.local.recheck_publishable()?;
    mark_alloc_loaded(&mut info);
    write_headers(fd, &info, dest, true)?;
    Ok(blocks)
}

fn finish_export(format: ExportFormat, src: &ExportSources<'_>, name: &str, dest: &str) {
    let size = src.local.info.virtual_size;
    let out_fd = match open_path(
        Path::new(dest),
        libc::O_RDWR | libc::O_CREAT | libc::O_EXCL | libc::O_CLOEXEC,
        0o666,
    ) {
        Ok(fd) => fd,
        Err(e) if e.raw_os_error() == Some(libc::EEXIST) => {
            die_errno(libc::EEXIST, format!("{dest} already exists"))
        }
        Err(e) => die_io(format!("open {dest}"), e),
    };
    let mut unlink_guard = UnlinkOnDrop(Some(PathBuf::from(dest)));
    let fd = out_fd.as_raw_fd();
    let (unit, result) = match format {
        ExportFormat::Raw => ("data", write_exported_raw(src, fd, dest)),
        ExportFormat::Cubestor => ("blocks", write_exported_cubestor(src, fd, name, dest)),
    };
    let count = match result.and_then(|count| {
        let t = debug_start();
        fdatasync_fd(fd).map_err(|e| context(e, format!("fdatasync {dest}")))?;
        account(OP_FSYNC, t);
        if format == ExportFormat::Cubestor {
            // A delayed write error can surface during the copy. Recheck the
            // pinned local files while the destination is still guarded.
            for image in std::iter::once(src.local).chain(src.parent) {
                if let ImageData::File(file) = &image.data {
                    let info =
                        read_header(file.as_raw_fd()).map_err(|e| context(e, &image.path))?;
                    check_publishable(&info, &image.path)?;
                }
            }
        }
        Ok(count)
    }) {
        Ok(count) => count,
        Err(e) => {
            // die_error exits without running destructors.
            drop(out_fd);
            drop(unlink_guard);
            die_error(e);
        }
    };
    if format == ExportFormat::Cubestor {
        if let Some(parent) = Path::new(dest)
            .parent()
            .filter(|p| !p.as_os_str().is_empty())
        {
            let _ = fsync_dir(parent);
        }
    }
    unlink_guard.0 = None;
    say!("exported {name} -> {dest} size {size} {unit} {count}");
}

// Prefer the actual backing directory when available: two daemons can serve
// identically named volumes, and an explicit --dir can override the config.
fn export_owner_matches(local_dir: &str, endpoint: &str) -> bool {
    if let Some((_, argv)) = find_registered_server(endpoint) {
        let (_, _, _, dir) = parse_server_argv(&argv);
        if !dir.is_empty() {
            return same_directory(local_dir, &dir);
        }
    }
    default_frontend_listen().is_none_or(|owner| recorded_endpoint_matches(endpoint, owner))
}

// Point-in-time guard only. Do not open block devices or contact the daemon.
// A read-only mapping does not rule out a second writable mapping.
fn check_export_attachments(local_dir: &str, name: &str) -> cubestor::Result<()> {
    use cubestor::frontend::ublk;

    let busy = |dev: &str| {
        Error::ebusy(format!(
            "{name} is mapped to {dev}; detach writable devices before export --format cubestor"
        ))
        .with_code(ErrorCode::VolumeMapped)
    };
    for ns in cubestor_nvme_namespaces_for(None) {
        if ns.name != name || ns.readonly {
            continue;
        }
        let endpoint = fs::read_to_string(format!("/sys/class/nvme/{}/address", ns.controller))
            .ok()
            .and_then(|address| nvme_flush_endpoint(&address));
        if endpoint.is_none_or(|addr| export_owner_matches(local_dir, &addr.to_string())) {
            return Err(busy(&ns.device));
        }
    }
    for binding in ublk::list_bindings(Path::new(ublk::BIND_DIR)) {
        if binding.export == name
            && ublk_binding_matches_kernel(&binding)
            && export_owner_matches(local_dir, &binding.listen)
            && read_small_sysfs_u64(&format!("/sys/block/ublkb{}/ro", binding.dev_id)) != Some(1)
        {
            return Err(busy(&binding.device_path()));
        }
    }
    for (dev, _) in list_active_nbd_disks() {
        let Some(binding) = device_client_info(&dev) else {
            continue;
        };
        if binding.name != name {
            continue;
        }
        let matches = if binding.local_dir.is_empty() {
            export_owner_matches(local_dir, &binding.socket)
        } else {
            same_directory(local_dir, &binding.local_dir)
        };
        if matches && read_small_sysfs_u64(&format!("/sys/block/{dev}/ro")) != Some(1) {
            return Err(busy(&format!("/dev/{dev}")));
        }
    }
    Ok(())
}

fn cmd_export(args: &[String], overlay: bool) {
    let mut dir: Option<&str> = None;
    let mut local_dir: Option<&str> = None;
    let mut shared_dir: Option<&str> = None;
    let mut name: Option<&str> = None;
    let mut dest: Option<&str> = None;
    let mut follow: Option<bool> = None;
    let mut format = ExportFormat::Raw;

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--dir" => dir = Some(need(args, &mut i)),
            "--local-dir" => local_dir = Some(need(args, &mut i)),
            "--shared-dir" => shared_dir = Some(need(args, &mut i)),
            "--name" => name = Some(need(args, &mut i)),
            "--follow" => follow = Some(parse_follow(need(args, &mut i))),
            "--format" => format = parse_export_format(need(args, &mut i)),
            "--listen" => die("export reads image files and does not use --listen"),
            s if !s.starts_with('-') => {
                if name.is_none() {
                    name = Some(s);
                } else if dest.is_none() {
                    dest = Some(s);
                } else {
                    die("too many arguments for export");
                }
            }
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    let follow_enabled =
        follow.unwrap_or_else(|| tool_config().map(|cfg| cfg.follow_enabled).unwrap_or(true));
    let (Some(name), Some(dest)) = (name, dest) else {
        die("export needs a volume name and a destination file");
    };
    check_valid_name(name);

    let (local_dir, shared_end) = if overlay {
        if dir.is_some() && shared_dir.is_some() {
            die("export takes either --dir or --shared-dir");
        }
        let local_dir =
            pick(local_dir, default_local()).unwrap_or_else(|| die("export needs --local-dir"));
        let shared =
            resolve_shared(shared_dir.or(dir)).unwrap_or_else(|| die("export needs --shared-dir"));
        if shared_same_as_local(local_dir, &shared) {
            die("local-dir and shared-dir must be different directories");
        }
        (local_dir, Some(shared))
    } else {
        if local_dir.is_some() || shared_dir.is_some() {
            die("local export does not use --local-dir or --shared-dir");
        }
        let dir =
            pick(dir, default_local_backend_dir()).unwrap_or_else(|| die("export needs --dir"));
        (dir, None)
    };
    let require_publishable = format == ExportFormat::Cubestor;
    if require_publishable {
        check_export_attachments(local_dir, name).unwrap_or_else(|e| die_error(e));
    }
    let local_path = path_join_str(local_dir, name);
    let local = open_export_image(&local_path, require_publishable);
    let shared = shared_end.as_ref().map(|end| {
        let shared = open_shared_image(end, name, require_publishable);
        check_overlay_pair_metadata(&local.info, &shared.info, &local_path, &shared.path);
        shared
    });
    let parent = open_follow_parent(local_dir, &local, follow_enabled);
    let delta = match &local.data {
        ImageData::File(fd) if parent.is_some() => {
            load_delta_or_die(fd.as_raw_fd(), &local.info, &local_path)
        }
        _ => Vec::new(),
    };
    finish_export(
        format,
        &ExportSources {
            local: &local,
            shared: shared.as_ref(),
            parent: parent.as_ref(),
            delta: &delta,
        },
        name,
        dest,
    );
}

// ============================================================================
// Kernel /dev/nbdN + /proc helpers (flush, attach, detach, devices)
// ============================================================================

fn normalize_device_path(dev: &str) -> String {
    let out = if dev.starts_with("/dev/") {
        dev.to_string()
    } else if dev.starts_with("nbd") {
        format!("/dev/{dev}")
    } else {
        die("device must be /dev/nbdN");
    };
    if !out[5..].starts_with("nbd") {
        die("device must be /dev/nbdN");
    }
    out
}

fn normalize_block_device(dev: &str) -> String {
    let name = dev.strip_prefix("/dev/").unwrap_or(dev);
    let ok = !name.is_empty()
        && !name.starts_with('.')
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'-');
    if !ok {
        die("device must be a block device under /dev");
    }
    format!("/dev/{name}")
}

fn device_base(path: &str) -> &str {
    path.rsplit('/').next().unwrap_or(path)
}

fn is_nbd_disk_bytes(name: &[u8]) -> bool {
    name.len() > 3 && &name[..3] == b"nbd" && name[3..].iter().all(|b| b.is_ascii_digit())
}

fn read_small_sysfs_u64(path: &str) -> Option<u64> {
    let cpath = CString::new(path).ok()?;
    // SAFETY: `cpath` is a valid NUL-terminated path string.
    let fd = unsafe { libc::open(cpath.as_ptr(), libc::O_RDONLY | libc::O_CLOEXEC) };
    if fd < 0 {
        return None;
    }
    let mut buf = [0u8; 32];
    // SAFETY: `fd >= 0` is open and `buf` is a valid 32-byte mutable buffer.
    let n = unsafe { libc::read(fd, buf.as_mut_ptr() as *mut libc::c_void, buf.len()) };
    // SAFETY: Closing the descriptor opened above exactly once.
    unsafe { libc::close(fd) };
    if n <= 0 {
        return None;
    }
    let s = std::str::from_utf8(&buf[..n as usize]).ok()?.trim();
    s.parse::<u64>().ok()
}

fn nbd_size_sectors(nbd_name: &str) -> i64 {
    let path = format!("/sys/block/{nbd_name}/size");
    match read_small_sysfs_u64(&path) {
        Some(v) => v as i64,
        None => -1,
    }
}

/// Active NBD devices as `(name, 512-byte sectors)`.
///
/// `/proc/partitions` lists only devices the kernel has given a size, so an
/// idle `nbd0..nbd9999` range is one read. Sector counts still come from
/// sysfs, and only for those names. A missing partitions file falls back to
/// reading every node's `size`.
fn list_active_nbd_disks() -> Vec<(String, u64)> {
    if let Some(names) = nbd_names_from_partitions() {
        let mut found = Vec::with_capacity(names.len());
        for name in names {
            let sectors = nbd_size_sectors(&name);
            if sectors > 0 {
                found.push((name, sectors as u64));
            }
        }
        return found;
    }
    list_active_nbd_from_sysfs()
}

fn nbd_names_from_partitions() -> Option<Vec<String>> {
    let content = fs::read_to_string("/proc/partitions").ok()?;
    let mut names = Vec::new();
    for line in content.lines() {
        let mut cols = line.split_whitespace();
        if cols.next().is_none() || cols.next().is_none() {
            continue;
        }
        let Some(blocks) = cols.next() else {
            continue;
        };
        let Some(name) = cols.next() else {
            continue;
        };
        if !is_nbd_disk_bytes(name.as_bytes()) {
            continue;
        }
        let Ok(blocks) = blocks.parse::<u64>() else {
            continue;
        };
        if blocks == 0 {
            continue;
        }
        names.push(name.to_string());
    }
    Some(names)
}

fn list_active_nbd_from_sysfs() -> Vec<(String, u64)> {
    let cdir = CString::new("/sys/block").unwrap();
    // SAFETY: `cdir` is a valid NUL-terminated path string.
    let dirp = unsafe { libc::opendir(cdir.as_ptr()) };
    if dirp.is_null() {
        die_io("opendir /sys/block", io::Error::last_os_error());
    }
    // SAFETY: `dirp` is non-null and kept open until `closedir` below.
    let dfd = unsafe { libc::dirfd(dirp) };
    let mut active = Vec::new();
    let mut rel_buf = [0u8; 64];

    loop {
        // SAFETY: `dirp` is exclusively owned by this function until `closedir`.
        let ent = unsafe { libc::readdir(dirp) };
        if ent.is_null() {
            break;
        }
        // SAFETY: `ent` is non-null and `d_name` is NUL-terminated per POSIX.
        let d_name = unsafe { CStr::from_ptr((*ent).d_name.as_ptr()) };
        let bytes = d_name.to_bytes();
        if !is_nbd_disk_bytes(bytes) || bytes.len() + 6 > rel_buf.len() {
            continue;
        }
        rel_buf[..bytes.len()].copy_from_slice(bytes);
        rel_buf[bytes.len()..bytes.len() + 6].copy_from_slice(b"/size\0");
        // SAFETY: `dfd` is a valid directory fd and `rel_buf` holds a NUL-terminated relative path.
        let fd = unsafe {
            libc::openat(
                dfd,
                rel_buf.as_ptr() as *const libc::c_char,
                libc::O_RDONLY | libc::O_CLOEXEC,
            )
        };
        if fd < 0 {
            continue;
        }
        let mut sbuf = [0u8; 32];
        // SAFETY: `fd >= 0` is open and `sbuf` is a valid 32-byte mutable buffer.
        let n = unsafe { libc::read(fd, sbuf.as_mut_ptr() as *mut libc::c_void, sbuf.len()) };
        // SAFETY: Closing `fd` opened above exactly once.
        unsafe { libc::close(fd) };
        if n <= 0 {
            continue;
        }
        if let Ok(s) = std::str::from_utf8(&sbuf[..n as usize]) {
            if let Ok(sectors) = s.trim().parse::<u64>() {
                if sectors > 0 {
                    active.push((String::from_utf8_lossy(bytes).into_owned(), sectors));
                }
            }
        }
    }
    // SAFETY: `dirp` is non-null and closed exactly once here.
    unsafe { libc::closedir(dirp) };
    active
}

fn set_nbd_nomerges(nbd_name: &str) {
    let path = format!("/sys/block/{nbd_name}/queue/nomerges");
    fs::write(&path, "0\n").unwrap_or_else(|err| die_io(format!("write {path}"), err));
}

fn set_nbd_max_sectors_kb(nbd_name: &str, max_io_bytes: u32) -> Result<(), (String, io::Error)> {
    // SAFETY: `sysconf(_SC_PAGESIZE)` has no preconditions and is always safe.
    let page_kb = match unsafe { libc::sysconf(libc::_SC_PAGESIZE) } {
        n if n > 0 => ((n as u64) / 1024).max(4) as u32,
        _ => 4,
    };
    let mut kb = (max_io_bytes / 1024).max(page_kb);
    let hw_path = format!("/sys/block/{nbd_name}/queue/max_hw_sectors_kb");
    if let Ok(raw) = fs::read_to_string(&hw_path) {
        if let Ok(hw_kb) = raw.trim().parse::<u32>() {
            if hw_kb > 0 {
                kb = kb.min(hw_kb);
            }
        }
    }
    let path = format!("/sys/block/{nbd_name}/queue/max_sectors_kb");
    fs::write(&path, format!("{kb}\n")).map_err(|err| (path, err))
}

fn flush_device(path: &str) -> io::Result<()> {
    let fd = open_path(Path::new(path), libc::O_RDONLY | libc::O_CLOEXEC, 0)?;
    fsync_fd(fd.as_raw_fd())
}

// Detach drains the device page cache, not the backend's local image.
// Only a confirmed read-only mapping can skip writeback.
fn writeback_before_detach(path: &str) -> io::Result<()> {
    if read_small_sysfs_u64(&format!("/sys/class/block/{}/ro", device_base(path))) == Some(1) {
        return Ok(());
    }
    writeback_writable_device(path)
}

fn writeback_writable_device(path: &str) -> io::Result<()> {
    let fd = open_path(Path::new(path), libc::O_RDWR | libc::O_CLOEXEC, 0)?;
    writeback_device(&fd)
}

fn writeback_device(fd: &OwnedFd) -> io::Result<()> {
    let mode = libc::SYNC_FILE_RANGE_WAIT_BEFORE
        | libc::SYNC_FILE_RANGE_WRITE
        | libc::SYNC_FILE_RANGE_WAIT_AFTER;
    loop {
        // SAFETY: `fd` is open; zero length deliberately covers the whole device.
        if unsafe { libc::sync_file_range(fd.as_raw_fd(), 0, 0, mode) } == 0 {
            return Ok(());
        }
        let err = io::Error::last_os_error();
        if err.kind() != io::ErrorKind::Interrupted {
            return Err(err);
        }
    }
}

// Only a missing record permits fallback. An unreadable or damaged binding
// must not turn a managed device into an unchecked plain block device.
fn read_flush_binding<T>(
    path: impl AsRef<Path>,
    decode: impl FnOnce(&str) -> Option<T>,
) -> cubestor::Result<Option<T>> {
    let path = path.as_ref();
    match fs::read_to_string(path) {
        Ok(text) => decode(&text)
            .map(Some)
            .ok_or_else(|| Error::eio(format!("invalid binding {}", path.display()))),
        Err(e) if e.kind() == io::ErrorKind::NotFound => Ok(None),
        Err(e) => Err(io_error(format!("read {}", path.display()), e)),
    }
}

fn nvme_flush_endpoint(address: &str) -> Option<SocketAddr> {
    let field = |key: &str| {
        address
            .split(',')
            .find_map(|part| part.trim().strip_prefix(key))
    };
    let ip = field("traddr=")?.parse().ok()?;
    let port = field("trsvcid=")?.parse().ok()?;
    let addr = SocketAddr::new(ip, port);
    addr.ip().is_loopback().then_some(addr)
}

fn flush_binding(fd: &OwnedFd, path: &str) -> cubestor::Result<Option<DeviceBinding>> {
    use cubestor::frontend::ublk;

    let st = fstat_fd(fd.as_raw_fd())?;
    if st.st_mode & libc::S_IFMT != libc::S_IFBLK {
        return Ok(None);
    }
    let (major, minor) = (libc::major(st.st_rdev), libc::minor(st.st_rdev));
    let sys = fs::read_link(format!("/sys/dev/block/{major}:{minor}")).ok();
    let dev = sys
        .as_deref()
        .and_then(Path::file_name)
        .and_then(|n| n.to_str())
        .unwrap_or_else(|| device_base(path));
    let Some(kind) = kernel_device_kind(dev) else {
        return Ok(None);
    };
    let stale = || Error::new(libc::ESTALE, format!("{path}: stale device binding"));
    let unified = read_flush_binding(
        bindings::binding_path(Path::new(bindings::BINDINGS_DIR), major, minor),
        |text| DeviceBinding::decode(text, major, minor),
    )?;
    // Unified registration is best effort. Older attaches have only frontend
    // records (or the controller NQN and address for an NVMe namespace).
    let (frontend, owner) = match kind {
        KernelDevice::Nbd => {
            let b = read_flush_binding(binding_path(dev), parse_binding)?;
            ("nbd", b.map(|b| (b.socket, b.name, b.pid)))
        }
        KernelDevice::Ublk => {
            let id = ublk::parse_ublk_dev_id(dev).ok_or_else(stale)?;
            let b = read_flush_binding(
                ublk::binding_file_path(Path::new(ublk::BIND_DIR), id),
                ublk::UblkBinding::decode,
            )?;
            if let Some(b) = &b {
                if b.dev_id != id || !ublk_binding_matches_kernel(b) {
                    return Err(stale());
                }
                if b.sysfs_ino == 0 && unified.is_none() {
                    let live = ublk::rpc_lookup_dev(&b.listen, id).map_err(Error::eio)?;
                    if live.as_deref() != Some(&b.export) {
                        return Err(stale());
                    }
                }
            }
            ("ublk", b.map(|b| (b.listen, b.export, b.pid)))
        }
        KernelDevice::Nvme => {
            let Some(ns) = nvme_namespace_by_device(dev, None) else {
                return if unified.is_some() {
                    Err(stale())
                } else {
                    Ok(None)
                };
            };
            let address = fs::read_to_string(format!("/sys/class/nvme/{}/address", ns.controller))?;
            let listen = nvme_flush_endpoint(&address).ok_or_else(stale)?;
            ("nvme", Some((listen.to_string(), ns.name, 0)))
        }
    };
    let binding = if let Some(mut b) = unified {
        if b.dev != dev || b.frontend != frontend {
            return Err(stale());
        }
        if let Some((listen, export, pid)) = owner {
            if b.export != export
                || !recorded_endpoint_matches(&b.instance, &listen)
                || (pid != 0 && b.pid != 0 && pid != b.pid)
            {
                return Err(stale());
            }
            if b.pid == 0 {
                b.pid = pid;
            }
        }
        b
    } else if let Some((instance, export, pid)) = owner {
        DeviceBinding {
            major,
            minor,
            frontend: frontend.into(),
            dev: dev.into(),
            sysfs_ino: bindings::sysfs_block_ino(major, minor)?,
            export,
            instance,
            control: String::new(),
            pid,
            gen: 0,
        }
    } else {
        return Ok(None);
    };
    if binding.instance.is_empty() || !bindings::verify_binding(&binding) {
        return Err(stale());
    }
    Ok(Some(binding))
}

fn check_write_socket(path: &Path) -> io::Result<UnixStream> {
    use cubestor::control::CONTROL_IO_TIMEOUT;
    use socket2::{Domain, SockAddr, Socket, Type};

    let sock = Socket::new(Domain::UNIX, Type::STREAM, None)?;
    // On Linux SO_SNDTIMEO also bounds connect when the Unix backlog is full.
    sock.set_write_timeout(Some(CONTROL_IO_TIMEOUT))?;
    sock.set_read_timeout(Some(CONTROL_IO_TIMEOUT))?;
    sock.connect(&SockAddr::unix(path)?)?;
    Ok(sock.into())
}

fn try_check_write(control: &str, export: &str, pid: u32) -> Result<(WriteCheck, u32), CliFailure> {
    if !valid_name(export) || export.contains(['\r', '\n']) || export.trim() != export {
        return Err((None, libc::EINVAL, "invalid CHECK_WRITE export".into()));
    }
    let Ok(cubestor::control::ListenAddr::Unix(path)) = cubestor::control::parse_endpoint(control)
    else {
        return Err((
            None,
            libc::EACCES,
            "CHECK_WRITE requires a Unix control socket".into(),
        ));
    };
    let sock = check_write_socket(&path).map_err(|err| {
        let (errno, msg) = control_io_error(format!("connect {control}"), &err);
        (Some(ErrorCode::DaemonUnavailable), errno, msg)
    })?;
    // Pin the peer across both checks even for bindings without a recorded PID.
    let mut cred = libc::ucred {
        pid: 0,
        uid: 0,
        gid: 0,
    };
    let mut len = std::mem::size_of_val(&cred) as libc::socklen_t;
    // SAFETY: `cred` is writable for `len` bytes and `sock` is live.
    if unsafe {
        libc::getsockopt(
            sock.as_raw_fd(),
            libc::SOL_SOCKET,
            libc::SO_PEERCRED,
            (&mut cred as *mut libc::ucred).cast(),
            &mut len,
        )
    } < 0
    {
        let (errno, msg) = format_io_error("SO_PEERCRED", &io::Error::last_os_error());
        return Err((None, errno, msg));
    }
    if cred.pid <= 0 || (pid != 0 && cred.pid as u32 != pid) {
        return Err((None, libc::ESTALE, format!("{control}: daemon pid changed")));
    }
    let reply = exchange_control(
        IoStream::Unix(sock),
        control,
        &format!("CHECK_WRITE {export}\n"),
    )?;
    match reply.as_str() {
        "ok\nend\n" => Ok((WriteCheck::Ready, cred.pid as u32)),
        "ok\nneed_flush 1\nend\n" => Ok((WriteCheck::NeedFlush, cred.pid as u32)),
        _ => Err((
            None,
            libc::EPROTO,
            format!("{control}: unexpected CHECK_WRITE reply"),
        )),
    }
}

fn flush_light(path: &str) -> cubestor::Result<()> {
    let fd = open_path(Path::new(path), libc::O_RDWR | libc::O_CLOEXEC, 0)?;
    let before = flush_binding(&fd, path)?;
    writeback_device(&fd).map_err(|err| io_error("device writeback failed", err))?;
    finish_light_flush(
        before.as_ref(),
        || flush_binding(&fd, path),
        || fsync_fd(fd.as_raw_fd()),
    )
}

fn finish_light_flush(
    before: Option<&DeviceBinding>,
    mut current: impl FnMut() -> cubestor::Result<Option<DeviceBinding>>,
    sync: impl FnOnce() -> io::Result<()>,
) -> cubestor::Result<()> {
    // Compare the whole record, including gen: NBD can reuse the same
    // major:minor and sysfs inode across disconnect/reconnect.
    let mut verify_binding = || {
        if before != current()?.as_ref() {
            return Err(Error::new(
                libc::ESTALE,
                "device binding changed during flush",
            ));
        }
        Ok(())
    };
    verify_binding()?;
    let Some(binding) = before else { return Ok(()) };
    let control = resolve_attach_control(Some(&binding.control), &binding.instance)
        .ok_or_else(|| Error::eio("missing CHECK_WRITE control socket"))?;
    let pid = if binding.pid == 0 {
        find_registered_server(&binding.instance).map_or(0, |(pid, _)| pid as u32)
    } else {
        binding.pid
    };
    let check = |pid| {
        try_check_write(&control, &binding.export, pid).map_err(|(code, errno, message)| {
            let mut error = Error::new(errno, message);
            error.code = code;
            error
        })
    };
    let (status, owner) = check(pid)?;
    if status == WriteCheck::NeedFlush {
        sync().map_err(|err| io_error("device fsync failed", err))?;
        verify_binding()?;
        // Only check for delayed errors. Persistent Emergency is not a retry.
        check(owner)?;
    }
    Ok(())
}

fn cmd_flush(args: &[String]) {
    let mut listen: Option<&str> = None;
    let mut device: Option<&str> = None;
    let mut export = "";
    let mut light = false;

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--listen" => listen = Some(need(args, &mut i)),
            "--device" => device = Some(need(args, &mut i)),
            "--name" => export = need(args, &mut i),
            "--light" => light = true,
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }

    if light && device.is_none() {
        die("--light requires --device");
    }
    if device.is_none() {
        listen = pick(listen, default_socket());
    }
    if device.is_some() && listen.is_some() {
        die("flush takes either --device or --listen");
    }
    if device.is_none() && listen.is_none() {
        die("flush needs --device or --listen");
    }

    if let Some(dev) = device {
        let path = normalize_block_device(dev);
        if light {
            flush_light(&path).unwrap_or_else(|e| die_error(context(e, format!("flush {path}"))));
        } else {
            flush_device(&path).unwrap_or_else(|e| die_io(format!("flush {path}"), e));
        }
        say!("flushed {path}");
        return;
    }

    let mut sock = connect_endpoint(listen.unwrap());
    let (_size, eflags, _bs) = nbd_handshake_go(&mut sock, export);
    if (eflags & NBD_FLAG_SEND_FLUSH) == 0 {
        die_errno(libc::ENOTSUP, "server does not support flush");
    }
    nbd_send_cmd(&mut sock, NBD_CMD_FLUSH, 1, 0, 0);
    let mut rep = [0u8; 16];
    recv_exact(&mut sock, &mut rep);
    let magic = u32::from_be_bytes(rep[0..4].try_into().unwrap());
    let err = u32::from_be_bytes(rep[4..8].try_into().unwrap());
    let handle = u64::from_be_bytes(rep[8..16].try_into().unwrap());
    if magic != NBD_SIMPLE_REPLY_MAGIC || handle != 1 {
        die_errno(libc::EPROTO, "bad flush reply");
    }
    if err != 0 {
        die_errno(err as i32, format!("flush failed with NBD error {err}"));
    }
    nbd_send_cmd(&mut sock, NBD_CMD_DISC, 1, 0, 0);
    if !export.is_empty() {
        say!("flushed {export}");
    } else {
        say!("flushed");
    }
}

fn nbd_index(name: &str) -> u32 {
    name.strip_prefix("nbd")
        .and_then(|rest| rest.parse().ok())
        .unwrap_or_else(|| die(format!("device must be /dev/nbdN, not '{name}'")))
}

fn escape_field(value: &str) -> String {
    value.replace('\\', "\\\\").replace('|', "\\|")
}

fn encode_binding(binding: &ClientBinding) -> String {
    format!(
        "2|{}|{}|{}|{}|{}\n",
        escape_field(&binding.socket),
        escape_field(&binding.name),
        escape_field(&binding.plugin),
        escape_field(&binding.local_dir),
        binding.pid
    )
}

fn split_fields(text: &str) -> Option<Vec<String>> {
    let mut fields = Vec::new();
    let mut current = String::new();
    let mut chars = text.chars().peekable();
    while let Some(ch) = chars.next() {
        if ch == '\\' {
            current.push(chars.next()?);
        } else if ch == '|' {
            fields.push(std::mem::take(&mut current));
        } else {
            current.push(ch);
        }
    }
    fields.push(current);
    Some(fields)
}

fn parse_binding(text: &str) -> Option<ClientBinding> {
    let fields = split_fields(text.trim_end_matches(['\n', '\r']))?;
    let pid = match (fields.first().map(String::as_str), fields.len()) {
        (Some("1"), 5) => 0,
        (Some("2"), 6) => fields[5].parse().ok()?,
        _ => return None,
    };
    Some(ClientBinding {
        socket: fields[1].clone(),
        name: fields[2].clone(),
        plugin: fields[3].clone(),
        local_dir: fields[4].clone(),
        pid,
    })
}

fn binding_path(nbd_name: &str) -> String {
    format!("{NBD_BIND_DIR}/{nbd_name}")
}

fn write_binding(nbd_name: &str, binding: &ClientBinding) {
    fs::create_dir_all(NBD_BIND_DIR)
        .unwrap_or_else(|err| die_io(format!("create {NBD_BIND_DIR}"), err));
    let path = binding_path(nbd_name);
    fs::write(&path, encode_binding(binding))
        .unwrap_or_else(|err| die_io(format!("write {path}"), err));
}

fn remove_binding(nbd_name: &str) {
    let path = binding_path(nbd_name);
    if let Err(err) = fs::remove_file(&path) {
        if err.kind() != io::ErrorKind::NotFound {
            die_io(format!("remove {path}"), err);
        }
    }
}

fn attach_binding(socket: &str, name: &str) -> ClientBinding {
    let mut plugin = String::new();
    let mut local_dir = String::new();
    let mut pid = 0u32;
    // The daemon that owns this listen address is the source of the backend
    // name. A CLI config for a different daemon must not label the device.
    if let Some((server_pid, argv)) = find_server_endpoint(socket) {
        pid = u32::try_from(server_pid).unwrap_or(0);
        let (server_plugin, _, _, server_dir) = parse_server_argv(&argv);
        if !server_plugin.is_empty() {
            plugin = server_plugin;
        }
        if !server_dir.is_empty() {
            local_dir = server_dir;
        }
    }
    if plugin.is_empty() {
        plugin = default_plugin().unwrap_or("cubestor").to_string();
    }
    if local_dir.is_empty() {
        local_dir = daemon_volume_dirs(socket)
            .map(|(local, _)| local)
            .or_else(|| default_data_dir().map(str::to_string))
            .unwrap_or_default();
    }
    ClientBinding {
        socket: socket.to_string(),
        name: name.to_string(),
        plugin,
        local_dir,
        pid,
    }
}

const NBD_ATTR_INDEX: u16 = 1;
const NBD_ATTR_SIZE_BYTES: u16 = 2;
const NBD_ATTR_BLOCK_SIZE_BYTES: u16 = 3;
const NBD_ATTR_TIMEOUT: u16 = 4;
const NBD_ATTR_SERVER_FLAGS: u16 = 5;
// 6 is NBD_ATTR_CLIENT_FLAGS. Sockets is the next attribute.
const NBD_ATTR_SOCKETS: u16 = 7;
const NBD_SOCK_ITEM: u16 = 1;
const NBD_SOCK_FD: u16 = 1;
const NBD_CMD_CONNECT: u8 = 1;
const NBD_CMD_DISCONNECT: u8 = 2;
const CTRL_CMD_GETFAMILY: u8 = 3;
const CTRL_ATTR_FAMILY_ID: u16 = 1;
const CTRL_ATTR_FAMILY_NAME: u16 = 2;
const GENL_ID_CTRL: u16 = 0x10;
const NLA_F_NESTED: u16 = 1 << 15;

#[repr(C)]
struct SockaddrNl {
    family: u16,
    pad: u16,
    pid: u32,
    groups: u32,
}

fn nla_put(buf: &mut Vec<u8>, kind: u16, data: &[u8]) {
    let len = 4 + data.len();
    buf.extend_from_slice(&(len as u16).to_ne_bytes());
    buf.extend_from_slice(&kind.to_ne_bytes());
    buf.extend_from_slice(data);
    let pad = (4 - (data.len() % 4)) % 4;
    buf.resize(buf.len() + pad, 0);
}

fn nla_u32(buf: &mut Vec<u8>, kind: u16, value: u32) {
    nla_put(buf, kind, &value.to_ne_bytes());
}

fn nla_u64(buf: &mut Vec<u8>, kind: u16, value: u64) {
    nla_put(buf, kind, &value.to_ne_bytes());
}

fn nla_str(buf: &mut Vec<u8>, kind: u16, value: &str) {
    let mut bytes = value.as_bytes().to_vec();
    bytes.push(0);
    nla_put(buf, kind, &bytes);
}

fn nla_nest(buf: &mut Vec<u8>, kind: u16, body: impl FnOnce(&mut Vec<u8>)) {
    let start = buf.len();
    buf.extend_from_slice(&0u16.to_ne_bytes());
    buf.extend_from_slice(&(kind | NLA_F_NESTED).to_ne_bytes());
    body(buf);
    let len = (buf.len() - start) as u16;
    buf[start..start + 2].copy_from_slice(&len.to_ne_bytes());
}

fn nlmsg(kind: u16, flags: u16, seq: u32, port: u32, payload: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(16 + payload.len());
    out.extend_from_slice(&((16 + payload.len()) as u32).to_ne_bytes());
    out.extend_from_slice(&kind.to_ne_bytes());
    out.extend_from_slice(&flags.to_ne_bytes());
    out.extend_from_slice(&seq.to_ne_bytes());
    out.extend_from_slice(&port.to_ne_bytes());
    out.extend_from_slice(payload);
    out
}

fn genl_payload(cmd: u8, body: impl FnOnce(&mut Vec<u8>)) -> Vec<u8> {
    let mut payload = vec![cmd, 1, 0, 0];
    body(&mut payload);
    payload
}

fn netlink_socket() -> (OwnedFd, u32) {
    // SAFETY: `socket` takes only integer domain/type/protocol arguments.
    let fd = unsafe {
        libc::socket(
            libc::AF_NETLINK,
            libc::SOCK_RAW | libc::SOCK_CLOEXEC,
            libc::NETLINK_GENERIC,
        )
    };
    if fd < 0 {
        die_io("open nbd netlink", io::Error::last_os_error());
    }
    let mut addr = SockaddrNl {
        family: libc::AF_NETLINK as u16,
        pad: 0,
        pid: 0,
        groups: 0,
    };
    let mut len = std::mem::size_of::<SockaddrNl>() as libc::socklen_t;
    // SAFETY: `SockaddrNl` is `#[repr(C)]` matching `struct sockaddr_nl` with matching `len`.
    if unsafe { libc::bind(fd, &addr as *const SockaddrNl as *const libc::sockaddr, len) } < 0
        || unsafe {
            libc::getsockname(
                fd,
                &mut addr as *mut SockaddrNl as *mut libc::sockaddr,
                &mut len,
            )
        } < 0
    {
        let err = io::Error::last_os_error();
        // SAFETY: Closing `fd` on bind/getsockname failure.
        unsafe { libc::close(fd) };
        die_io("bind nbd netlink", err);
    }
    let timeout = libc::timeval {
        tv_sec: 5,
        tv_usec: 0,
    };
    // SAFETY: `&timeout` points to a valid `libc::timeval` with matching `socklen_t`.
    unsafe {
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_RCVTIMEO,
            &timeout as *const libc::timeval as *const libc::c_void,
            std::mem::size_of::<libc::timeval>() as libc::socklen_t,
        );
    }
    // SAFETY: `fd >= 0` is a freshly created netlink socket exclusively owned here.
    (unsafe { OwnedFd::from_raw_fd(fd) }, addr.pid)
}

fn netlink_send(fd: RawFd, message: &[u8]) -> io::Result<()> {
    let addr = SockaddrNl {
        family: libc::AF_NETLINK as u16,
        pad: 0,
        pid: 0,
        groups: 0,
    };
    // SAFETY: `message` is a valid byte slice and `&addr` matches `struct sockaddr_nl`.
    let sent = unsafe {
        libc::sendto(
            fd,
            message.as_ptr() as *const libc::c_void,
            message.len(),
            0,
            &addr as *const SockaddrNl as *const libc::sockaddr,
            std::mem::size_of::<SockaddrNl>() as libc::socklen_t,
        )
    };
    if sent < 0 {
        Err(io::Error::last_os_error())
    } else {
        Ok(())
    }
}

fn nla_u32_at(buf: &[u8], kind: u16) -> Option<u32> {
    let mut rest = buf;
    while rest.len() >= 4 {
        let len = u16::from_ne_bytes(rest[0..2].try_into().unwrap()) as usize;
        let typ = u16::from_ne_bytes(rest[2..4].try_into().unwrap()) & !NLA_F_NESTED;
        if len < 4 || len > rest.len() {
            return None;
        }
        if typ == kind {
            let payload = len - 4;
            if payload >= 4 {
                return Some(u32::from_ne_bytes(rest[4..8].try_into().unwrap()));
            }
            if payload >= 2 {
                return Some(u16::from_ne_bytes(rest[4..6].try_into().unwrap()) as u32);
            }
        }
        let aligned = (len + 3) & !3;
        if aligned > rest.len() {
            return None;
        }
        rest = &rest[aligned..];
    }
    None
}

fn read_netlink(fd: RawFd, want_index: bool) -> io::Result<u32> {
    let mut buf = vec![0u8; 8192];
    let mut index = None;
    let mut acked = false;
    while !acked || (want_index && index.is_none()) {
        // SAFETY: `buf` is a valid mutable 8192-byte buffer; `fd` is an open netlink socket.
        let n = unsafe { libc::recv(fd, buf.as_mut_ptr() as *mut libc::c_void, buf.len(), 0) };
        if n < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(err);
        }
        if n == 0 {
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "nbd netlink closed",
            ));
        }
        let mut offset = 0usize;
        let bytes = &buf[..n as usize];
        while offset + 16 <= bytes.len() {
            let len = u32::from_ne_bytes(bytes[offset..offset + 4].try_into().unwrap()) as usize;
            if len < 16 || offset + len > bytes.len() {
                break;
            }
            let kind = u16::from_ne_bytes(bytes[offset + 4..offset + 6].try_into().unwrap());
            let payload = &bytes[offset + 16..offset + len];
            if kind == libc::NLMSG_ERROR as u16 {
                if payload.len() < 4 {
                    return Err(io::Error::other("short nbd netlink error"));
                }
                let err = i32::from_ne_bytes(payload[0..4].try_into().unwrap());
                if err != 0 {
                    return Err(io::Error::from_raw_os_error(-err));
                }
                acked = true;
            } else if kind != libc::NLMSG_DONE as u16 && payload.len() >= 4 {
                if let Some(value) = nla_u32_at(&payload[4..], NBD_ATTR_INDEX)
                    .or_else(|| nla_u32_at(&payload[4..], CTRL_ATTR_FAMILY_ID))
                {
                    index = Some(value);
                }
            }
            offset += (len + 3) & !3;
        }
    }
    if want_index {
        index.ok_or_else(|| io::Error::other("nbd netlink reply had no index"))
    } else {
        Ok(0)
    }
}

fn nbd_family_id(fd: RawFd, port: u32) -> io::Result<u16> {
    let payload = genl_payload(CTRL_CMD_GETFAMILY, |buf| {
        nla_str(buf, CTRL_ATTR_FAMILY_NAME, "nbd");
    });
    let message = nlmsg(
        GENL_ID_CTRL,
        (libc::NLM_F_REQUEST | libc::NLM_F_ACK) as u16,
        1,
        port,
        &payload,
    );
    netlink_send(fd, &message)?;
    Ok(read_netlink(fd, true)? as u16)
}

fn nbd_netlink_connect_payload(
    index: Option<u32>,
    size: u64,
    blocksize: u32,
    flags: u64,
    timeout: Option<u64>,
    sock_fds: &[RawFd],
) -> Vec<u8> {
    genl_payload(NBD_CMD_CONNECT, |buf| {
        if let Some(index) = index {
            nla_u32(buf, NBD_ATTR_INDEX, index);
        }
        nla_u64(buf, NBD_ATTR_SIZE_BYTES, size);
        nla_u64(buf, NBD_ATTR_BLOCK_SIZE_BYTES, blocksize as u64);
        if let Some(timeout) = timeout.filter(|sec| *sec > 0) {
            nla_u64(buf, NBD_ATTR_TIMEOUT, timeout);
        }
        nla_u64(buf, NBD_ATTR_SERVER_FLAGS, flags);
        nla_nest(buf, NBD_ATTR_SOCKETS, |buf| {
            for &sock_fd in sock_fds {
                nla_nest(buf, NBD_SOCK_ITEM, |buf| {
                    nla_u32(buf, NBD_SOCK_FD, sock_fd as u32);
                });
            }
        });
    })
}

fn nbd_netlink_connect(
    index: Option<u32>,
    size: u64,
    blocksize: u32,
    flags: u64,
    timeout: Option<u64>,
    sock_fds: &[RawFd],
) -> u32 {
    if sock_fds.is_empty() {
        die("nbd attach requires at least one socket");
    }
    let (fd, port) = netlink_socket();
    let family = nbd_family_id(fd.as_raw_fd(), port)
        .unwrap_or_else(|err| die_io("nbd netlink is unavailable; load the nbd module", err));
    let payload = nbd_netlink_connect_payload(index, size, blocksize, flags, timeout, sock_fds);
    let message = nlmsg(
        family,
        (libc::NLM_F_REQUEST | libc::NLM_F_ACK) as u16,
        2,
        port,
        &payload,
    );
    netlink_send(fd.as_raw_fd(), &message).unwrap_or_else(|err| die_io("send nbd connect", err));
    read_netlink(fd.as_raw_fd(), true).unwrap_or_else(|err| die_io("nbd connect", err))
}

fn nbd_netlink_disconnect(index: u32) -> io::Result<()> {
    let (fd, port) = netlink_socket();
    let family = nbd_family_id(fd.as_raw_fd(), port)?;
    let payload = genl_payload(NBD_CMD_DISCONNECT, |buf| {
        nla_u32(buf, NBD_ATTR_INDEX, index);
    });
    let message = nlmsg(
        family,
        (libc::NLM_F_REQUEST | libc::NLM_F_ACK) as u16,
        2,
        port,
        &payload,
    );
    netlink_send(fd.as_raw_fd(), &message)?;
    read_netlink(fd.as_raw_fd(), false).map(|_| ())
}

/// Ask the kernel to pull the block map and allocation bitmap into the page
/// cache. `POSIX_FADV_WILLNEED` returns without waiting for the read.
fn advise_willneed(fd: RawFd, offset: u64, len: u64) {
    if len == 0 {
        return;
    }
    // SAFETY: Advisory page-cache hint taking only integer fd/offset/len arguments.
    let _ = unsafe {
        libc::posix_fadvise(
            fd,
            offset as libc::off_t,
            len as libc::off_t,
            libc::POSIX_FADV_WILLNEED,
        )
    };
}

fn advise_map_only(fd: RawFd, info: &CubestorHeader) {
    for chunk in 0..info.chunk_count.max(1) {
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        );
        advise_willneed(fd, meta, map_bytes(info.nentries));
    }
}

fn advise_map_and_alloc(fd: RawFd, info: &CubestorHeader) {
    for chunk in 0..info.chunk_count.max(1) {
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        );
        advise_willneed(fd, meta, map_bytes(info.nentries));
        advise_willneed(
            fd,
            chunk_alloc_bitmap_begin(meta, info.nentries, info.block_size),
            bitmap_bytes(info.nentries),
        );
    }
}

/// An interrupted prepare can leave an empty or unstamped file. A failed
/// read, however, must never authorize replacement of the local layer.
fn try_ready_local_info(
    fd: RawFd,
    path: &str,
    name: &str,
    stat: &libc::stat,
) -> cubestor::Result<Option<CubestorHeader>> {
    if (stat.st_mode & libc::S_IFMT) != libc::S_IFREG {
        return Err(
            Error::new(libc::EINVAL, format!("{path} is not a regular file"))
                .with_code(ErrorCode::InvalidArgument),
        );
    }
    if stat.st_size == 0 {
        return Ok(None);
    }
    let mut stamp = [0u8; CUBESTOR_OFF_MAGIC + 8];
    pread_full(fd, &mut stamp, 0).map_err(|e| io_error(format!("read header {path}"), e))?;
    if &stamp[CUBESTOR_OFF_MAGIC..] != CUBESTOR_MAGIC {
        return Ok(None);
    }
    let info = read_header(fd).map_err(|e| context(e, path))?;
    Ok((info.local_header_present && info.name_str() == name).then_some(info))
}

fn ready_local_info(
    fd: RawFd,
    path: &str,
    name: &str,
    stat: &libc::stat,
) -> Option<CubestorHeader> {
    try_ready_local_info(fd, path, name, stat).unwrap_or_else(|e| die_error(e))
}

fn try_check_prepared_options(
    path: &str,
    info: &CubestorHeader,
    cache: LocalCacheOptions,
    requested_flags: u64,
) -> cubestor::Result<()> {
    // Flags are positive requirements, not a replacement for the stored mask.
    for (option, bit) in [
        ("--readonly", CUBESTOR_L_F_READONLY),
        ("--reclaimable", CUBESTOR_L_F_RECLAIMABLE),
    ] {
        if requested_flags & bit != 0 && info.local_flags & bit == 0 {
            return Err(Error::new(
                libc::EINVAL,
                format!(
                    "prepare: {option} conflict on {path}: requested set, stored unset; use set-local-flags offline"
                ),
            )
            .with_code(ErrorCode::InvalidArgument));
        }
    }
    if let Some(policy) = cache.policy.filter(|&v| v != info.local_cache_policy) {
        return Err(Error::new(
            libc::EINVAL,
            format!(
                "prepare: --local-cache-policy conflict on {path}: requested {}, stored {}",
                cache_policy_name(policy),
                cache_policy_name(info.local_cache_policy)
            ),
        )
        .with_code(ErrorCode::InvalidArgument));
    }
    let stored = info.local_cache_writebehind_threshold;
    if let Some(bytes) = cache.writebehind_threshold.filter(|&v| v != stored) {
        return Err(Error::new(
            libc::EINVAL,
            format!(
                "prepare: --local-cache-writebehind-threshold conflict on {path}: requested {bytes}, stored {stored} (bytes)"
            ),
        )
        .with_code(ErrorCode::InvalidArgument));
    }
    cache
        .validate_block_size(info.block_size, info.local_cache_policy)
        .map_err(|e| Error::new(e.errno, format!("{path}: {e}")))?;
    Ok(())
}

fn check_prepared_options(
    path: &str,
    info: &CubestorHeader,
    cache: LocalCacheOptions,
    requested_flags: u64,
) {
    if let Err(e) = try_check_prepared_options(path, info, cache, requested_flags) {
        die_error(e);
    }
}

fn materialize_local(
    local_dir: &str,
    shared_dir: &str,
    name: &str,
    local_block_remap: bool,
    cache: LocalCacheOptions,
    extra_local_flags: u64,
) {
    if let Err(error) = try_materialize_local(
        local_dir,
        shared_dir,
        name,
        local_block_remap,
        cache,
        extra_local_flags,
    ) {
        die_error(error);
    }
}

fn try_materialize_local(
    local_dir: &str,
    shared_dir: &str,
    name: &str,
    local_block_remap: bool,
    cache: LocalCacheOptions,
    extra_local_flags: u64,
) -> cubestor::Result<()> {
    if !valid_name(name) {
        return Err(
            Error::new(libc::EINVAL, "invalid file name").with_code(ErrorCode::InvalidArgument)
        );
    }
    if same_directory(local_dir, shared_dir) {
        return Err(Error::new(
            libc::EINVAL,
            "local-dir and shared-dir must be different directories",
        )
        .with_code(ErrorCode::InvalidArgument));
    }
    let shared_path = path_join_str(shared_dir, name);
    let local_path = path_join_str(local_dir, name);

    // Fast path: when a valid local overlay is already present, verify shared
    // exists via metadata only, without opening or reading the shared header on
    // remote FUSE storage. Only the slow paths below need the shared image.
    let existing_local = match open_path(Path::new(&local_path), libc::O_RDWR | libc::O_CLOEXEC, 0)
    {
        Err(e) if e.kind() == io::ErrorKind::NotFound => None,
        Err(e) => return Err(io_error(format!("open {local_path}"), e)),
        Ok(local_fd) => {
            let local_stat = fstat_fd(local_fd.as_raw_fd())
                .map_err(|e| io_error(format!("fstat {local_path}"), e))?;
            if let Some(local_info) =
                try_ready_local_info(local_fd.as_raw_fd(), &local_path, name, &local_stat)?
            {
                try_check_prepared_options(&local_path, &local_info, cache, extra_local_flags)?;
                let shared_meta = fs::metadata(&shared_path).map_err(|e| {
                    io_volume_error(Path::new(shared_dir), format!("open {shared_path}"), e)
                })?;
                if local_stat.st_dev == shared_meta.dev() && local_stat.st_ino == shared_meta.ino()
                {
                    return Err(Error::new(
                        libc::EINVAL,
                        format!("{local_path} and {shared_path} are the same file"),
                    )
                    .with_code(ErrorCode::InvalidArgument));
                }
                // The local map and allocation bitmap are what the daemon
                // reads next. Shared still supplies cold pages and any
                // allocation pages the local has not loaded; the shared map
                // and bitmap are only needed again by a later sync, which
                // reopens the shared image anyway.
                advise_map_and_alloc(local_fd.as_raw_fd(), &local_info);
                return Ok(());
            }
            Some((local_fd, local_stat))
        }
    };

    let shared_fd = open_path(Path::new(&shared_path), libc::O_RDONLY | libc::O_CLOEXEC, 0)
        .map_err(|e| io_volume_error(Path::new(shared_dir), format!("open {shared_path}"), e))?;
    let shared_info = read_header(shared_fd.as_raw_fd()).map_err(|e| context(e, &shared_path))?;
    cache.validate_block_size(shared_info.block_size, shared_info.global_cache_policy)?;
    let shared_stat =
        fstat_fd(shared_fd.as_raw_fd()).map_err(|e| io_error(format!("fstat {shared_path}"), e))?;

    let needs_replace = match existing_local {
        None => false,
        Some((local_fd, local_stat)) => {
            if local_stat.st_dev == shared_stat.st_dev && local_stat.st_ino == shared_stat.st_ino {
                return Err(Error::new(
                    libc::EINVAL,
                    format!("{local_path} and {shared_path} are the same file"),
                )
                .with_code(ErrorCode::InvalidArgument));
            }
            if export_name_mapped(name, &[local_dir]) {
                return Err(
                    Error::new(libc::EBUSY, format!("{local_path} is mapped to a device"))
                        .with_code(ErrorCode::VolumeMapped),
                );
            }
            match lock_file_try(local_fd.as_raw_fd()) {
                Ok(true) => {}
                Ok(false) => {
                    return Err(Error::new(libc::EBUSY, format!("{local_path} is in use"))
                        .with_code(ErrorCode::VolumeBusy));
                }
                Err(e) => return Err(io_error(format!("flock {local_path}"), e)),
            }
            drop(local_fd);
            true
        }
    };
    if needs_replace {
        fs::remove_file(&local_path).map_err(|e| io_error(format!("unlink {local_path}"), e))?;
        fsync_dir(Path::new(local_dir)).map_err(|e| io_error(format!("fsync {local_dir}"), e))?;
    }

    // A cold template can be prepared by several CLI processes while other
    // sandboxes clone it. Publish only a complete inode: O_EXCL on the final
    // path would let a losing prepare or clone read a zero-filled header.
    let uuid = new_volume_uuid().map_err(|e| io_error("uuid", e))?;
    // Use the reserved staging namespace so a crash cannot leave a usable export.
    let staging = Path::new(local_dir).join(format!(
        "{PREPARE_PREFIX}{:032x}",
        u128::from_be_bytes(uuid)
    ));
    let local_fd = open_path(
        &staging,
        libc::O_RDWR | libc::O_CREAT | libc::O_EXCL | libc::O_CLOEXEC,
        0o644,
    )
    .map_err(|e| io_error(format!("create {}", staging.display()), e))?;
    let mut cleanup = UnlinkOnDrop(Some(staging.clone()));
    lock_file_ex(local_fd.as_raw_fd())
        .map_err(|e| io_error(format!("flock {}", staging.display()), e))?;
    let end = volume_image_len(
        shared_info.chunk_meta_offset,
        shared_info.chunk_meta_bytes,
        shared_info.chunk_blocks,
        shared_info.block_size,
        shared_info.chunk_count,
    );
    // SAFETY: `local_fd` is a valid open writable local image descriptor.
    if unsafe { libc::ftruncate(local_fd.as_raw_fd(), end as libc::off_t) } < 0 {
        return Err(context(
            io::Error::last_os_error(),
            format!("ftruncate {}", staging.display()),
        ));
    }
    // Allocation pages and the delta bitmap stay holes. alloc_loaded_pages
    // starts at 0; the daemon fills a prefix from shared the first time it
    // needs one of those pages. Skip the 64 KiB alignment hole on standard
    // images (`header_size == 4096, journal_size == 0`) so cross-filesystem
    // prepare does not copy 56 KiB of zeros from shared storage; only copy
    // extended header tails, global metadata, or reserved journal/extra ranges.
    let mut copied_prefix = false;
    let hdr_tail_from = CUBESTOR_HEADER_SIZE as u64;
    let hdr_tail_end = u64::from(shared_info.header_size).min(shared_info.local_header_begin);
    if hdr_tail_end > hdr_tail_from {
        if let Err(e) = copy_range_timed(
            shared_fd.as_raw_fd(),
            local_fd.as_raw_fd(),
            hdr_tail_from,
            hdr_tail_end - hdr_tail_from,
        ) {
            return Err(e);
        }
        copied_prefix = true;
    }
    let prefix_from = shared_info.local_header_begin + CUBESTOR_HEADER_SIZE as u64;
    let align = data_alignment(shared_info.block_size);
    let standard_meta_end = (prefix_from + shared_info.journal_size).div_ceil(align) * align;
    if shared_info.chunk_meta_offset > standard_meta_end {
        if let Err(e) = copy_range_timed(
            shared_fd.as_raw_fd(),
            local_fd.as_raw_fd(),
            prefix_from,
            shared_info.chunk_meta_offset - prefix_from,
        ) {
            return Err(e);
        }
        copied_prefix = true;
    } else {
        if shared_info.journal_size > 0 {
            if let Err(e) = copy_range_timed(
                shared_fd.as_raw_fd(),
                local_fd.as_raw_fd(),
                prefix_from,
                shared_info.journal_size,
            ) {
                return Err(e);
            }
            copied_prefix = true;
        }
        if shared_info.global_meta_bytes > 0 {
            if let Err(e) = copy_range_timed(
                shared_fd.as_raw_fd(),
                local_fd.as_raw_fd(),
                shared_info.global_meta_offset,
                shared_info.global_meta_bytes,
            ) {
                return Err(e);
            }
            copied_prefix = true;
        }
    }
    if shared_info.data_verify() {
        for chunk in 0..shared_info.chunk_count.max(1) {
            let meta = chunk_meta_begin(
                shared_info.chunk_meta_offset,
                shared_info.chunk_meta_bytes,
                shared_info.chunk_blocks,
                shared_info.block_size,
                chunk,
            );
            let crc_begin = chunk_crc_begin(meta, shared_info.chunk_blocks, shared_info.block_size);
            if let Err(e) = copy_range_timed(
                shared_fd.as_raw_fd(),
                local_fd.as_raw_fd(),
                crc_begin,
                crc_bytes(shared_info.chunk_blocks),
            ) {
                return Err(e);
            }
        }
        copied_prefix = true;
    }
    if copied_prefix {
        if let Err(e) = fdatasync_fd(local_fd.as_raw_fd()) {
            return Err(context(e, format!("fdatasync {}", staging.display())));
        }
    }
    // Tests stop here to prove a crash cannot publish the header first.
    crash_at("prepare-before-header");
    let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
    if let Err(e) = pread_full(shared_fd.as_raw_fd(), &mut raw, 0) {
        return Err(context(e, format!("read header {shared_path}")));
    }
    // Keep every byte this version does not define. A prepared local is not a
    // published baseline, and it has not itself been synced.
    set_global_flag(&mut raw, CUBESTOR_G_F_FULL, false);
    patch_u64(&mut raw, CUBESTOR_OFF_LAST_SYNC_TIME, 0);
    let mut local_info = shared_info.clone();
    cache
        .resolve(&shared_info)
        .initialize_local(&mut local_info);
    set_name(&mut local_info.name, name);
    local_info.uuid = uuid;
    local_info.base_uuid = [0u8; CUBESTOR_ID_HASH_LEN];
    local_info.base_name = [0u8; cubestor::backend::overlay::format::CUBESTOR_UUID_SIZE];
    local_info.alloc_loaded_pages = 0;
    local_info.sync_state = CUBESTOR_SYNC_UNSYNCED;
    local_info.global_flags &= !CUBESTOR_G_F_FULL;
    local_info.local_flags = if (local_info.local_flags & CUBESTOR_L_F_FOLLOW) != 0 {
        CUBESTOR_L_F_FOLLOW
    } else {
        0
    };
    // A FULL shared file is already a complete baseline. The new local has no
    // private data yet, so sync publishes only pages written after prepare.
    if (shared_info.global_flags & CUBESTOR_G_F_FULL) != 0 {
        local_info.local_flags |= CUBESTOR_L_F_DELTA;
    }
    local_info.local_flags |= extra_local_flags;
    if local_block_remap {
        local_info.local_incompat_features |= CUBESTOR_L_INCOMPAT_BLOCK_REMAP;
    }
    local_info.local_header_present = true;
    local_info.last_sync_time = 0;
    local_info.last_meta_write_time = unix_time();
    let mut local = [0u8; CUBESTOR_HEADER_SIZE];
    local_info.store_local(&mut local);
    // Write local header before publishing CUBESTOR_MAGIC at offset 0 so an
    // interrupted prepare never exposes a magic-stamped file missing local metadata.
    if let Err(e) = pwrite_full(local_fd.as_raw_fd(), &local, local_info.local_header_begin) {
        return Err(context(
            e,
            format!("write local header {}", staging.display()),
        ));
    }
    if let Err(e) = pwrite_full(local_fd.as_raw_fd(), &raw, 0) {
        return Err(context(e, format!("write header {}", staging.display())));
    }
    if let Err(e) = fdatasync_fd(local_fd.as_raw_fd()) {
        return Err(context(e, format!("fdatasync {}", staging.display())));
    }
    // RENAME_NOREPLACE preserves a concurrent winner. Reuse its local image
    // only if it has the identity and policy requested by this caller.
    match cubestor::io_util::rename_noreplace(&staging, Path::new(&local_path)) {
        Ok(()) => cleanup.0 = None,
        Err(e) if e.kind() == io::ErrorKind::AlreadyExists => {
            let winner = open_path(Path::new(&local_path), libc::O_RDONLY | libc::O_CLOEXEC, 0)
                .map_err(|e| io_error(format!("open {local_path}"), e))?;
            let info = read_header(winner.as_raw_fd()).map_err(|e| context(e, &local_path))?;
            if !info.local_header_present || info.name_str() != name {
                return Err(
                    Error::new(libc::EEXIST, format!("{local_path} already exists"))
                        .with_code(ErrorCode::VolumeAlreadyExists),
                );
            }
            try_check_prepared_options(&local_path, &info, cache, extra_local_flags)?;
            return Ok(());
        }
        Err(e) => return Err(io_error(format!("publish {local_path}"), e)),
    }
    drop(local_fd);
    fsync_dir(Path::new(local_dir)).map_err(|e| io_error(format!("fsync {local_dir}"), e))?;
    // A new local leaves both regions as holes. With block-remap, the daemon
    // never reads the shared allocation bitmap, only the shared block map.
    if local_info.block_remap() {
        advise_map_only(shared_fd.as_raw_fd(), &local_info);
    } else {
        advise_map_and_alloc(shared_fd.as_raw_fd(), &local_info);
    }
    say!("prepared {local_path} blocks {}", local_info.block_count);
    Ok(())
}

fn advise_ready_local(
    local_dir: &str,
    name: &str,
    cache: LocalCacheOptions,
    extra_local_flags: u64,
) -> bool {
    let local_path = path_join_str(local_dir, name);
    let local_fd = match open_path(Path::new(&local_path), libc::O_RDWR | libc::O_CLOEXEC, 0) {
        Err(error) if error.kind() == io::ErrorKind::NotFound => return false,
        Err(error) => die_io(format!("open {local_path}"), error),
        Ok(fd) => fd,
    };
    let local_stat = fstat_fd(local_fd.as_raw_fd())
        .unwrap_or_else(|error| die_io(format!("fstat {local_path}"), error));
    let Some(local_info) = ready_local_info(local_fd.as_raw_fd(), &local_path, name, &local_stat)
    else {
        return false;
    };
    check_prepared_options(&local_path, &local_info, cache, extra_local_flags);
    advise_map_and_alloc(local_fd.as_raw_fd(), &local_info);
    true
}

fn prepare_store_export(
    local_dir: &str,
    store: &dyn SharedStore,
    label: &str,
    name: &str,
    local_block_remap: bool,
    cache: LocalCacheOptions,
    extra_local_flags: u64,
) {
    // Attach also enters here without going through cmd_prepare.
    check_valid_name(name);
    if advise_ready_local(local_dir, name, cache, extra_local_flags) {
        match store.open_volume(name, false) {
            Ok(_) => {}
            Err(error) if error.errno == libc::ENOENT => {
                die_coded(
                    ErrorCode::VolumeNotFound,
                    libc::ENOENT,
                    format!("open {label}/{name}: not found"),
                );
            }
            Err(error) => die_error(store_open_error(&format!("open {label}/{name}"), error)),
        }
        return;
    }
    let staged = stage_shared_volume(store, name, Some(cache));
    let shared_dir = match staged.dir.to_str() {
        Some(dir) => dir,
        None => {
            drop(staged);
            die("temporary path is not utf-8");
        }
    };
    if let Err(error) = try_materialize_local(
        local_dir,
        shared_dir,
        name,
        local_block_remap,
        cache,
        extra_local_flags,
    ) {
        drop(staged);
        die_error(error);
    }
}

fn cmd_prepare(args: &[String], overlay: bool) {
    let mut local_dir: Option<&str> = None;
    let mut shared_dir: Option<&str> = None;
    let mut local_block_remap: Option<bool> = None;
    let mut cache = LocalCacheOptions::default();
    let mut extra_local_flags: u64 = 0;
    let mut names: Vec<&str> = Vec::new();
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--local-dir" => local_dir = Some(need(args, &mut i)),
            "--shared-dir" => shared_dir = Some(need(args, &mut i)),
            "--name" => names.push(need(args, &mut i)),
            "--dir" if !overlay => {
                need(args, &mut i);
            }
            flag if !overlay && flag.starts_with("--local-cache-") => {
                die("local prepare does not support local-cache options");
            }
            flag @ ("--readonly" | "--reclaimable") if !overlay => {
                die(format!("local prepare does not support {flag}"));
            }
            "--readonly" => extra_local_flags |= CUBESTOR_L_F_READONLY,
            "--reclaimable" => extra_local_flags |= CUBESTOR_L_F_RECLAIMABLE,
            "--local-block-remap" => {
                let value = if let Some(Ok(v)) = args
                    .get(i + 1)
                    .map(|next| cubestor::config::parse_bool(next))
                {
                    i += 1;
                    v
                } else {
                    true
                };
                local_block_remap = Some(value);
            }
            other if other.starts_with("--local-block-remap=") => {
                let raw = &other["--local-block-remap=".len()..];
                let value = cubestor::config::parse_bool(raw).unwrap_or_else(|e| die(e));
                local_block_remap = Some(value);
            }
            _ if parse_cache_option(args, &mut i, &mut cache) => {}
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    // Local prepare accepts the same remap syntax for compatibility but
    // never creates or changes a local image.
    if !overlay {
        return;
    }
    let local_dir = pick(local_dir, default_local());
    let Some(local_dir) = local_dir else {
        die("prepare needs --local-dir, --shared-dir, and --name");
    };
    if names.is_empty() {
        die("prepare needs --local-dir, --shared-dir, and --name");
    }
    for &name in &names {
        check_valid_name(name);
    }
    if (extra_local_flags & CUBESTOR_L_F_RECLAIMABLE) != 0
        && (extra_local_flags & CUBESTOR_L_F_READONLY) == 0
    {
        die("prepare: --reclaimable requires --readonly (writable volumes cannot be reclaimable)");
    }
    let local_block_remap = local_block_remap.unwrap_or_else(default_local_block_remap);
    match resolve_shared(shared_dir) {
        Some(SharedEnd::Directory(shared_dir)) => {
            for name in names {
                materialize_local(
                    local_dir,
                    &shared_dir,
                    name,
                    local_block_remap,
                    cache,
                    extra_local_flags,
                );
            }
        }
        Some(SharedEnd::Store(store, label)) => {
            for name in names {
                prepare_store_export(
                    local_dir,
                    store.as_ref(),
                    &label,
                    name,
                    local_block_remap,
                    cache,
                    extra_local_flags,
                );
            }
        }
        None => die("prepare needs --local-dir, --shared-dir, and --name"),
    }
}

fn prepare_attach_for_listen(listen: &str, name: &str) -> Option<PathBuf> {
    if name.is_empty() {
        return None;
    }
    let cache = LocalCacheOptions::default();
    if let Some((local_dir, shared_dir)) = daemon_volume_dirs(listen) {
        let remap = daemon_local_block_remap(listen);
        materialize_local(&local_dir, &shared_dir, name, remap, cache, 0);
        return Some(Path::new(&local_dir).join(name));
    }
    if default_frontend_listen().is_none_or(|s| s == listen) {
        if let (Some(local_dir), Some(SharedEnd::Store(store, label))) =
            (default_local(), resolve_shared(None))
        {
            let remap = default_local_block_remap();
            prepare_store_export(local_dir, store.as_ref(), &label, name, remap, cache, 0);
            return Some(Path::new(local_dir).join(name));
        }
    }
    None
}

fn resolve_attach_volume_dirs<F>(
    socket: &str,
    cfg_socket: Option<&str>,
    cfg_dirs: Option<(&str, &str)>,
    fallback: F,
) -> Option<(String, String)>
where
    F: FnOnce(&str) -> Option<(String, String)>,
{
    if let Some((local, shared)) = cfg_dirs {
        if !local.is_empty()
            && !shared.is_empty()
            && (cfg_socket.is_none() || cfg_socket == Some(socket))
        {
            return Some((local.to_string(), shared.to_string()));
        }
    }
    fallback(socket).filter(|(local, shared)| !local.is_empty() && !shared.is_empty())
}

fn find_server_volume_dirs(socket: &str) -> Option<(String, String)> {
    let (_pid, argv) = find_server_endpoint(socket)?;
    let (cfg, _) = cubestor::config::load(&argv).ok()?;
    match cfg.backend {
        cubestor::config::BackendConfig::Overlay {
            local_dir,
            shared_dir,
            ..
        } => {
            if local_dir.as_os_str().is_empty() || shared_dir.as_os_str().is_empty() {
                return None;
            }
            Some((
                local_dir.to_string_lossy().into_owned(),
                shared_dir.to_string_lossy().into_owned(),
            ))
        }
        cubestor::config::BackendConfig::Local { .. } => None,
    }
}

fn find_server_local_block_remap(socket: &str) -> bool {
    let Some((_pid, argv)) = find_server_endpoint(socket) else {
        return true;
    };
    let Ok((cfg, _)) = cubestor::config::load(&argv) else {
        return true;
    };
    match cfg.backend {
        cubestor::config::BackendConfig::Overlay {
            local_block_remap, ..
        } => local_block_remap,
        cubestor::config::BackendConfig::Local { .. } => false,
    }
}

fn daemon_volume_dirs(socket: &str) -> Option<(String, String)> {
    let cfg_dirs = default_local().zip(default_shared());
    resolve_attach_volume_dirs(
        socket,
        default_frontend_listen(),
        cfg_dirs,
        find_server_volume_dirs,
    )
}

fn daemon_local_block_remap(socket: &str) -> bool {
    if default_local().is_some()
        && default_shared().is_some()
        && default_frontend_listen().is_none_or(|s| s == socket)
    {
        return default_local_block_remap();
    }
    find_server_local_block_remap(socket)
}

struct NvmeNamespace {
    controller: String,
    device: String,
    name: String,
    nqn: String,
    size: u64,
    blocksize: u64,
    readonly: bool,
}

fn read_sysfs_u64(path: &Path) -> Option<u64> {
    fs::read_to_string(path).ok()?.trim().parse().ok()
}

fn is_nvme_namespace(name: &str) -> bool {
    let Some(rest) = name.strip_prefix("nvme") else {
        return false;
    };
    let Some((controller, ns)) = rest.split_once('n') else {
        return false;
    };
    !controller.is_empty()
        && controller.bytes().all(|b| b.is_ascii_digit())
        && !ns.is_empty()
        && ns.bytes().all(|b| b.is_ascii_digit())
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum KernelDevice {
    Nbd,
    Nvme,
    Ublk,
}

fn kernel_device_kind(dev: &str) -> Option<KernelDevice> {
    let name = device_base(dev);
    if is_nbd_disk_bytes(name.as_bytes()) {
        Some(KernelDevice::Nbd)
    } else if is_nvme_namespace(name) {
        Some(KernelDevice::Nvme)
    } else if cubestor::frontend::ublk::is_ublk_disk(name) {
        Some(KernelDevice::Ublk)
    } else {
        None
    }
}

fn nvme_device_matches(device: &str, ns: &NvmeNamespace) -> bool {
    device_base(device) == device_base(&ns.device)
}

fn nvme_address_matches(address: &str, listen: &str) -> bool {
    let Some((host, port)) = listen
        .strip_prefix('[')
        .and_then(|rest| rest.split_once("]:"))
        .or_else(|| listen.rsplit_once(':'))
    else {
        return false;
    };
    let mut host_ok = false;
    let mut port_ok = false;
    for part in address.split(',') {
        if let Some(value) = part.strip_prefix("traddr=") {
            host_ok = value == host;
        } else if let Some(value) = part.strip_prefix("trsvcid=") {
            port_ok = value == port;
        }
    }
    host_ok && port_ok
}

fn cubestor_nvme_namespaces() -> Vec<NvmeNamespace> {
    cubestor_nvme_namespaces_for(default_nvme_listen().as_deref())
}

fn cubestor_nvme_namespaces_for(listen: Option<&str>) -> Vec<NvmeNamespace> {
    scan_nvme_namespaces(Path::new("/sys/class"), listen, None)
}

fn scan_nvme_namespaces(
    sys_class: &Path,
    listen: Option<&str>,
    wanted: Option<&str>,
) -> Vec<NvmeNamespace> {
    let mut found = Vec::new();
    let Ok(controllers) = fs::read_dir(sys_class.join("nvme")) else {
        return found;
    };
    let blocks = sys_class.join("block");
    for controller in controllers.flatten() {
        let dir = controller.path();
        let Some(ctrl_name) = dir.file_name().and_then(|name| name.to_str()) else {
            continue;
        };
        if is_nvme_namespace(ctrl_name) {
            continue;
        }
        let Ok(raw) = fs::read_to_string(dir.join("subsysnqn")) else {
            continue;
        };
        let nqn = raw.trim();
        let Some(export) = cubestor::frontend::nvme::export_from_nqn(nqn) else {
            continue;
        };
        // Avoid reading address and namespace attributes of unrelated controllers.
        if wanted.is_some_and(|name| name != export) {
            continue;
        }
        if let Some(listen) = listen {
            let Ok(address) = fs::read_to_string(dir.join("address")) else {
                continue;
            };
            if !nvme_address_matches(address.trim(), listen) {
                continue;
            }
        }
        let Ok(children) = fs::read_dir(&dir) else {
            continue;
        };
        for child in children.flatten() {
            let devname = child.file_name();
            let Some(devname) = devname.to_str() else {
                continue;
            };
            if !is_nvme_namespace(devname) {
                continue;
            }
            let block = blocks.join(devname);
            let sectors = read_sysfs_u64(&block.join("size")).unwrap_or(0);
            let blocksize = read_sysfs_u64(&block.join("queue/logical_block_size")).unwrap_or(512);
            let readonly = read_sysfs_u64(&block.join("ro")).unwrap_or(0) != 0;
            found.push(NvmeNamespace {
                controller: ctrl_name.to_string(),
                device: format!("/dev/{devname}"),
                name: export.to_string(),
                nqn: nqn.to_string(),
                size: sectors.saturating_mul(512),
                blocksize,
                readonly,
            });
        }
    }
    found.sort_by(|left, right| left.device.cmp(&right.device));
    found.dedup_by(|left, right| left.device == right.device);
    found
}

const NVME_FABRICS_DEV: &str = "/dev/nvme-fabrics";
// Linux stops keep-alives before removing namespaces. Leave time for concurrent
// detaches to finish device removal and send the final shutdown command.
const DEFAULT_NVME_KEEP_ALIVE_TMO_SECS: u32 = 120;

struct NvmeConnectOpts<'a> {
    traddr: &'a str,
    trsvcid: u16,
    nqn: &'a str,
    hostnqn: Option<&'a str>,
    hostid: Option<&'a str>,
    reconnect_delay: Option<u32>,
    ctrl_loss_tmo: Option<i32>,
    keep_alive_tmo: Option<u32>,
    nr_io_queues: Option<u32>,
}

fn format_nvme_fabrics_connect(opts: &NvmeConnectOpts<'_>) -> String {
    let mut s = format!(
        "transport=tcp,traddr={},trsvcid={},nqn={}",
        opts.traddr, opts.trsvcid, opts.nqn
    );
    if let Some(hostnqn) = opts.hostnqn {
        s.push_str(",hostnqn=");
        s.push_str(hostnqn);
    }
    if let Some(hostid) = opts.hostid {
        s.push_str(",hostid=");
        s.push_str(hostid);
    }
    if let Some(delay) = opts.reconnect_delay {
        s.push_str(&format!(",reconnect_delay={delay}"));
    }
    if let Some(tmo) = opts.ctrl_loss_tmo {
        s.push_str(&format!(",ctrl_loss_tmo={tmo}"));
    }
    let kato = opts
        .keep_alive_tmo
        .unwrap_or(DEFAULT_NVME_KEEP_ALIVE_TMO_SECS);
    s.push_str(&format!(",keep_alive_tmo={kato}"));
    if let Some(queues) = opts.nr_io_queues {
        s.push_str(&format!(",nr_io_queues={queues}"));
    }
    s
}

fn parse_nvme_fabrics_instance(reply: &str) -> Option<u32> {
    for part in reply.trim().split(',') {
        if let Some(val) = part.trim().strip_prefix("instance=") {
            return val.trim().parse::<u32>().ok();
        }
    }
    None
}

fn read_nvme_host_file(path: &str) -> Option<String> {
    let raw = fs::read_to_string(path).ok()?;
    let val = raw.trim();
    if val.is_empty() || val.contains(',') || val.contains('\n') || val.contains('\0') {
        return None;
    }
    Some(val.to_string())
}

fn parse_nvme_u32_opt(flag: &str, raw: &str, min: u32) -> u32 {
    match raw.parse::<u32>() {
        Ok(v) if v >= min => v,
        _ => die(format!("invalid {flag} value '{raw}'")),
    }
}

fn parse_nvme_ctrl_loss_tmo(raw: &str) -> i32 {
    match raw.parse::<i32>() {
        Ok(v) if v >= -1 => v,
        _ => die(format!("invalid --ctrl-loss-tmo value '{raw}'")),
    }
}

fn try_nvme_fabrics_connect(opts: &NvmeConnectOpts<'_>) -> Result<Option<u32>, CliFailure> {
    let payload = format_nvme_fabrics_connect(opts);
    let fd = match open_path(
        Path::new(NVME_FABRICS_DEV),
        libc::O_RDWR | libc::O_CLOEXEC,
        0,
    ) {
        Ok(fd) => fd,
        Err(err) if err.kind() == io::ErrorKind::NotFound => {
            return Err((
                None,
                libc::ENOENT,
                format!(
                    "open {NVME_FABRICS_DEV}: not found (is the nvme_tcp / nvme_fabrics kernel module loaded?)"
                ),
            ));
        }
        Err(err) => {
            let (errno, msg) = format_io_error(format!("open {NVME_FABRICS_DEV}"), &err);
            return Err((None, errno, msg));
        }
    };
    let bytes = payload.as_bytes();
    loop {
        // SAFETY: `fd` is an open `/dev/nvme-fabrics` fd and `bytes` is a valid slice.
        let rc = unsafe {
            libc::write(
                fd.as_raw_fd(),
                bytes.as_ptr().cast::<libc::c_void>(),
                bytes.len(),
            )
        };
        if rc < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            let (errno, msg) = format_io_error(format!("nvme connect {}", opts.nqn), &err);
            return Err((None, errno, msg));
        }
        if rc as usize != bytes.len() {
            return Err((
                None,
                libc::EIO,
                format!(
                    "nvme connect {}: short write to {NVME_FABRICS_DEV} ({rc}/{})",
                    opts.nqn,
                    bytes.len()
                ),
            ));
        }
        break;
    }
    let mut reply = [0u8; 256];
    let n = loop {
        // SAFETY: `fd` is open and `reply` is a valid 256-byte mutable buffer.
        let rc = unsafe {
            libc::read(
                fd.as_raw_fd(),
                reply.as_mut_ptr().cast::<libc::c_void>(),
                reply.len(),
            )
        };
        if rc < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Ok(None);
        }
        break rc as usize;
    };
    let text = String::from_utf8_lossy(&reply[..n]);
    Ok(parse_nvme_fabrics_instance(&text))
}

fn nvme_delete_raced(err: &io::Error) -> bool {
    matches!(
        err.raw_os_error(),
        Some(libc::ENOENT | libc::ENODEV | libc::ESHUTDOWN)
    )
}

fn nvme_delete_controller(
    dir: &Path,
    nqn: &str,
    before_delete: impl FnOnce(),
) -> cubestor::Result<()> {
    let path = dir.join("delete_controller");
    let mut attr = match fs::OpenOptions::new().write(true).open(&path) {
        Ok(attr) => attr,
        Err(err) if nvme_delete_raced(&err) => return Ok(()),
        Err(err) => return Err(io_error(format!("open {}", path.display()), err)),
    };
    // Pin the delete attribute before a potentially slow writeback. Never reopen
    // it by controller number after the kernel may have reused that number.
    if !nvme_controller_present(dir, nqn)? {
        return Ok(());
    }
    before_delete();
    // Another detach can deactivate the pinned attribute during writeback.
    // The detach caller still verifies disappearance before removing bindings.
    match attr.write_all(b"1") {
        Ok(()) => Ok(()),
        Err(err) if nvme_delete_raced(&err) => Ok(()),
        Err(err) => Err(io_error(format!("write {}", path.display()), err)),
    }
}

/// Read the namespace that just appeared under one controller.
///
/// `/dev/nvme-fabrics` returns `instance=<N>` before `nvme<N>n1` is linked in
/// sysfs. Require `sectors > 0` (every valid Cubestor export is non-empty) and,
/// while `require_dev_node` is set, wait for `devtmpfs` to expose `/dev/<devname>`
/// so callers never see a transient `size=0` or `ENOENT`.
fn namespace_on_controller(
    ctrl_name: &str,
    nqn: &str,
    require_dev_node: bool,
) -> Option<NvmeNamespace> {
    let dir = Path::new("/sys/class/nvme").join(ctrl_name);
    let raw = fs::read_to_string(dir.join("subsysnqn")).ok()?;
    if raw.trim() != nqn {
        return None;
    }
    let export = cubestor::frontend::nvme::export_from_nqn(nqn)?;
    let children = fs::read_dir(&dir).ok()?;
    for child in children.flatten() {
        let devname = child.file_name();
        let Some(devname) = devname.to_str() else {
            continue;
        };
        if !is_nvme_namespace(devname) {
            continue;
        };
        let block = Path::new("/sys/class/block").join(devname);
        let sectors = read_sysfs_u64(&block.join("size")).unwrap_or(0);
        if sectors == 0 {
            continue;
        }
        let device = format!("/dev/{devname}");
        if require_dev_node && !Path::new(&device).exists() {
            continue;
        }
        let blocksize = read_sysfs_u64(&block.join("queue/logical_block_size")).unwrap_or(512);
        let readonly = read_sysfs_u64(&block.join("ro")).unwrap_or(0) != 0;
        return Some(NvmeNamespace {
            controller: ctrl_name.to_string(),
            device,
            name: export.to_string(),
            nqn: nqn.to_string(),
            size: sectors.saturating_mul(512),
            blocksize,
            readonly,
        });
    }
    None
}

/// Fast O(1) lookup of a single NVMe namespace device (`/dev/nvmeXnY`) via its
/// direct controller `/sys/class/nvme/nvmeX` before falling back to a full scan.
fn nvme_namespace_by_device(device: &str, listen: Option<&str>) -> Option<NvmeNamespace> {
    let devname = device_base(device);
    let rest = devname.strip_prefix("nvme")?;
    let (ctrl_idx, _) = rest.split_once('n')?;
    if ctrl_idx.is_empty() || !ctrl_idx.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    let ctrl_name = format!("nvme{ctrl_idx}");
    let dir = Path::new("/sys/class/nvme").join(&ctrl_name);
    if !dir.join(devname).exists() {
        return None;
    }
    let raw = fs::read_to_string(dir.join("subsysnqn")).ok()?;
    let nqn = raw.trim();
    let export = cubestor::frontend::nvme::export_from_nqn(nqn)?;
    if let Some(listen) = listen {
        let address = fs::read_to_string(dir.join("address")).ok()?;
        if !nvme_address_matches(address.trim(), listen) {
            return None;
        }
    }
    let block = Path::new("/sys/class/block").join(devname);
    let sectors = read_sysfs_u64(&block.join("size")).unwrap_or(0);
    let blocksize = read_sysfs_u64(&block.join("queue/logical_block_size")).unwrap_or(512);
    let readonly = read_sysfs_u64(&block.join("ro")).unwrap_or(0) != 0;
    Some(NvmeNamespace {
        controller: ctrl_name,
        device: format!("/dev/{devname}"),
        name: export.to_string(),
        nqn: nqn.to_string(),
        size: sectors.saturating_mul(512),
        blocksize,
        readonly,
    })
}

// Keep fast attach/detach responsive, then reduce concurrent sysfs traffic.
fn nvme_poll_delay(polls: u32) -> Duration {
    Duration::from_millis(if polls < 20 { 1 } else { 5 })
}

fn wait_nvme_namespace(nqn: &str, listen: &str, instance: Option<u32>) -> NvmeNamespace {
    let ctrl = instance.map(|n| format!("nvme{n}"));
    let started = mono_ns();
    let dev_node_grace = started + 500_000_000;
    let deadline = started + 5_000_000_000;
    let mut polls = 0;
    loop {
        let now = mono_ns();
        let require_dev = now < dev_node_grace;
        let found = if let Some(ctrl) = &ctrl {
            namespace_on_controller(ctrl, nqn, require_dev)
        } else {
            cubestor_nvme_namespaces_for(Some(listen))
                .into_iter()
                .find(|ns| {
                    ns.nqn == nqn && ns.size > 0 && (!require_dev || Path::new(&ns.device).exists())
                })
        };
        if let Some(ns) = found {
            return ns;
        }
        if now >= deadline {
            die_errno(
                libc::ETIMEDOUT,
                format!("nvme namespace for {nqn} did not appear"),
            );
        }
        thread::sleep(nvme_poll_delay(polls));
        polls += 1;
    }
}

/// Reports whether the specific NVMe controller is still present for `nqn`.
///
/// The kernel names NVMe controllers/namespaces from a global counter that is
/// recycled as soon as a controller is removed. Checking both controller name
/// and `subsysnqn` prevents a concurrent attach reusing `nvme<N>` for another
/// export from making a detach hang until timeout.
fn nvme_controller_present(dir: &Path, nqn: &str) -> cubestor::Result<bool> {
    let path = dir.join("subsysnqn");
    match fs::read_to_string(&path) {
        Ok(raw) => Ok(raw.trim() == nqn),
        Err(err) if nvme_delete_raced(&err) => Ok(false),
        Err(err) => Err(io_error(format!("read {}", path.display()), err)),
    }
}

/// Waits until `controller` for `nqn` is gone.
///
/// Teardown order is namespace (gendisk) first, controller last, so the
/// controller disappearing implies both are gone. Poll tightly at 1ms first so
/// fast teardowns do not pay a 20ms tail sleep.
fn wait_nvme_gone(dir: &Path, nqn: &str, device: &str) -> cubestor::Result<()> {
    let deadline = mono_ns() + NVME_DISCONNECT_TIMEOUT_NS;
    let mut polls = 0u32;
    while nvme_controller_present(dir, nqn)? {
        if mono_ns() >= deadline {
            return Err(Error::new(
                libc::ETIMEDOUT,
                format!("{device} ({nqn}) did not disconnect"),
            ));
        }
        thread::sleep(nvme_poll_delay(polls));
        polls += 1;
    }
    Ok(())
}
fn set_block_readonly(path: &str) {
    let fd = open_path(Path::new(path), libc::O_RDWR | libc::O_CLOEXEC, 0)
        .unwrap_or_else(|err| die_io(format!("open {path}"), err));
    let ro: libc::c_int = 1;
    // SAFETY: `BLKROSET` expects a pointer to `libc::c_int` and `fd` is an open block device.
    if unsafe { libc::ioctl(fd.as_raw_fd(), BLKROSET, &ro) } == -1 {
        die_io("BLKROSET", io::Error::last_os_error());
    }
}

fn fence_volume(dir: Option<&str>, name: &str) {
    try_fence_volume(dir, name).unwrap_or_else(|e| die_error(e));
}

fn try_fence_volume(dir: Option<&str>, name: &str) -> cubestor::Result<()> {
    let Some(dir) = (match dir {
        Some(dir) => Some(dir),
        None => default_data_dir(),
    }) else {
        return Ok(());
    };
    let path = path_join_str(dir, name);
    let Ok(fd) = open_path(Path::new(&path), libc::O_RDONLY | libc::O_CLOEXEC, 0) else {
        return Ok(());
    };
    lock_file_ex(fd.as_raw_fd()).map_err(|err| io_error(format!("detach {name}"), err))
}

fn nvme_listen_addr(given: Option<&str>) -> String {
    let owned = match given {
        Some(value) => value.to_string(),
        None => default_nvme_listen().unwrap_or_else(|| die("attach needs --listen")),
    };
    match cubestor::control::parse_endpoint(&owned) {
        Ok(cubestor::control::ListenAddr::Tcp(addr)) => addr.to_string(),
        Ok(cubestor::control::ListenAddr::Unix(_)) => die(format!(
            "nvme listen '{owned}' must be a tcp loopback address"
        )),
        Err(err) => die(err),
    }
}

fn find_server_control_socket(listen: &str) -> Option<String> {
    let (_pid, argv) = find_server_endpoint(listen)?;
    let (cfg, _) = cubestor::config::load(&argv).ok()?;
    cfg.common.control_socket.map(|addr| addr.to_string_lossy())
}

fn resolve_attach_control_with<F>(
    explicit: Option<&str>,
    listen: &str,
    cfg_listen: Option<&str>,
    cfg_control: Option<&str>,
    discover_server_control: F,
) -> Option<String>
where
    F: FnOnce(&str) -> Option<String>,
{
    if let Some(ep) = explicit.filter(|s| !s.is_empty()) {
        return Some(ep.to_string());
    }
    if let Some(ctl) = cfg_control.filter(|s| !s.is_empty()) {
        if cfg_listen.is_none_or(|configured| configured == listen) {
            return Some(ctl.to_string());
        }
    }
    if let Some(ctl) = discover_server_control(listen).filter(|s| !s.is_empty()) {
        return Some(ctl);
    }
    cubestor::control::default_control_for_endpoint(listen).map(|addr| addr.to_string_lossy())
}

fn resolve_attach_control(explicit: Option<&str>, listen: &str) -> Option<String> {
    resolve_attach_control_with(
        explicit,
        listen,
        default_frontend_listen(),
        default_control(),
        find_server_control_socket,
    )
}

fn validate_attach_reclaimable(
    readonly: bool,
    reclaimable: bool,
    control: Option<&str>,
    listen: &str,
) -> Option<String> {
    if !reclaimable {
        return None;
    }
    if !readonly {
        die("attach: --reclaimable requires --readonly (writable volumes cannot be reclaimable)");
    }
    if configured_backend() == Some("local") {
        die("reclaimable is only supported by the overlay backend");
    }
    let ep = resolve_attach_control(control, listen).unwrap_or_else(|| {
        die(
            "attach --reclaimable requires a daemon control socket (configure [common] control-socket or pass --control)",
        )
    });
    if matches!(
        cubestor::control::parse_endpoint(&ep),
        Ok(cubestor::control::ListenAddr::Tcp(_))
    ) {
        die_errno(
            libc::EACCES,
            "attach --reclaimable requires a Unix control socket (loopback TCP control sockets do not allow SET_LOCAL_FLAGS)",
        );
    }
    Some(ep)
}

fn try_set_attached_reclaimable(control: &str, export: &str) -> Result<(), CliFailure> {
    let cmd = format!("SET_LOCAL_FLAGS {export} readonly reclaimable\n");
    try_fetch_control(control, &cmd).map(|_| ())
}

fn cmd_nvme_attach(args: &[String]) {
    let mut listen = None;
    let mut control_arg: Option<&str> = None;
    let mut name = None;
    let mut readonly = false;
    let mut reclaimable = false;
    let mut reconnect_delay = None;
    let mut ctrl_loss_tmo = None;
    let mut keep_alive_tmo = None;
    let mut io_queues = None;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--listen" => listen = Some(need(args, &mut i)),
            "--control" => control_arg = Some(need(args, &mut i)),
            "--name" => name = Some(need(args, &mut i)),
            "--readonly" => readonly = true,
            "--reclaimable" => reclaimable = true,
            "--reconnect-delay" => reconnect_delay = Some(need(args, &mut i)),
            "--ctrl-loss-tmo" => ctrl_loss_tmo = Some(need(args, &mut i)),
            "--keep-alive-tmo" => keep_alive_tmo = Some(need(args, &mut i)),
            "--io-queues" | "--nr-io-queues" => io_queues = Some(need(args, &mut i)),
            "--unix" | "--device" | "--timeout" | "--blocksize" => {
                die(format!("{} is an nbd attach option", args[i]))
            }
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    let Some(name) = name.filter(|value| !value.is_empty()) else {
        die("attach needs --name");
    };
    let listen = nvme_listen_addr(listen);
    let reclaim_control = validate_attach_reclaimable(readonly, reclaimable, control_arg, &listen);
    let nqn = cubestor::frontend::nvme::nqn_for_export(name)
        .unwrap_or_else(|| die(format!("export name '{name}' cannot be an nvme nqn")));
    let endpoint = cubestor::control::parse_endpoint(&listen).unwrap_or_else(|err| die(err));
    let cubestor::control::ListenAddr::Tcp(addr) = endpoint else {
        die(format!(
            "nvme listen '{listen}' must be a tcp loopback address"
        ));
    };
    let ip = addr.ip().to_string();
    let hostnqn = read_nvme_host_file("/etc/nvme/hostnqn");
    let hostid = read_nvme_host_file("/etc/nvme/hostid");
    let requested_queues = io_queues.map(|v| parse_io_queues_opt("--io-queues", v));
    let effective_queues = resolve_effective_io_queues(
        requested_queues,
        default_io_queues(FrontendKind::Nvme),
        online_cpus(),
        effective_worker_threads(),
    );
    let opts = NvmeConnectOpts {
        traddr: &ip,
        trsvcid: addr.port(),
        nqn: &nqn,
        hostnqn: hostnqn.as_deref(),
        hostid: hostid.as_deref(),
        reconnect_delay: reconnect_delay.map(|v| parse_nvme_u32_opt("--reconnect-delay", v, 1)),
        ctrl_loss_tmo: ctrl_loss_tmo.map(parse_nvme_ctrl_loss_tmo),
        keep_alive_tmo: keep_alive_tmo.map(|v| parse_nvme_u32_opt("--keep-alive-tmo", v, 0)),
        nr_io_queues: Some(u32::from(effective_queues)),
    };
    let mut attempt = 0u8;
    let instance = loop {
        let local_path = prepare_attach_for_listen(&listen, name);
        match try_nvme_fabrics_connect(&opts) {
            Ok(instance) => break instance,
            Err(_) if attempt < 2 && local_path.as_ref().is_some_and(|p| !p.exists()) => {
                attempt += 1;
                continue;
            }
            Err((Some(code), errno, msg)) => die_coded(code, errno, msg),
            Err((None, errno, msg)) => die_errno(errno, msg),
        }
    };
    let ns = wait_nvme_namespace(&nqn, &listen, instance);
    if let Some(ref ctl) = reclaim_control {
        if let Err((code, errno, msg)) = try_set_attached_reclaimable(ctl, name) {
            let dir = Path::new("/sys/class/nvme").join(&ns.controller);
            nvme_delete_controller(&dir, &ns.nqn, || {}).unwrap_or_else(|e| die_error(e));
            match code {
                Some(code) => die_coded(code, errno, msg),
                None => die_errno(errno, msg),
            }
        }
    }
    if readonly {
        set_block_readonly(&ns.device);
    }
    let daemon_pid = find_registered_server(&listen)
        .map(|(pid, _)| pid as u32)
        .unwrap_or(0);
    let control = reclaim_control
        .clone()
        .or_else(|| resolve_attach_control(control_arg, &listen))
        .unwrap_or_default();
    let _ = cubestor::bindings::record_device(
        Path::new(cubestor::bindings::BINDINGS_DIR),
        Path::new(&ns.device),
        "nvme",
        name,
        &listen,
        &control,
        daemon_pid,
    );
    println!("name {name}");
    println!("device {}", ns.device);
    println!("size {}", ns.size);
    println!("blocksize {}", ns.blocksize);
    println!("pid -");
    println!(
        "readonly {}",
        if readonly || ns.readonly { "yes" } else { "no" }
    );
}

fn cmd_nvme_devices(args: &[String]) {
    if !args.is_empty() {
        die("devices takes no options");
    }
    let plugin = default_plugin().unwrap_or("cubestor");
    for ns in cubestor_nvme_namespaces() {
        println!(
            "{} size {} plugin {plugin} name {}",
            device_base(&ns.device),
            ns.size,
            ns.name
        );
    }
}

struct UnifiedBindingSnap {
    major: u32,
    minor: u32,
    ino: u64,
    gen: Option<u64>,
}

fn writeback_nvme_before_detach(ns: &NvmeNamespace, dir: &Path) -> io::Result<()> {
    // Namespace discovery already read the kernel's block device ro attribute.
    if ns.readonly {
        return Ok(());
    }
    // I/O can queue indefinitely while an NVMe/TCP controller reconnects.
    if fs::read_to_string(dir.join("state"))?.trim() != "live" {
        return Err(io::Error::from_raw_os_error(libc::ENOTCONN));
    }
    writeback_writable_device(&ns.device)
}

fn disconnect_nvme_namespaces(
    selected: &[&NvmeNamespace],
    local_dir: Option<&str>,
) -> cubestor::Result<()> {
    disconnect_nvme_namespaces_at(
        selected,
        local_dir,
        Path::new("/sys/class/nvme"),
        Path::new(cubestor::bindings::BINDINGS_DIR),
    )
}

fn disconnect_nvme_namespaces_at(
    selected: &[&NvmeNamespace],
    local_dir: Option<&str>,
    controllers: &Path,
    bindings_dir: &Path,
) -> cubestor::Result<()> {
    let mut first_error = None;
    let mut failed_exports = std::collections::HashSet::new();
    let mut seen = std::collections::HashSet::with_capacity(selected.len());
    let mut unique: Vec<(&NvmeNamespace, Option<UnifiedBindingSnap>)> =
        Vec::with_capacity(selected.len());
    for &ns in selected {
        if seen.insert(ns.controller.as_str()) {
            let snap = cubestor::bindings::device_major_minor(Path::new(&ns.device))
                .ok()
                .map(|(major, minor)| {
                    let ino = cubestor::bindings::sysfs_block_ino(major, minor).unwrap_or(0);
                    let gen = cubestor::bindings::read_binding(bindings_dir, major, minor)
                        .filter(|b| b.frontend == "nvme" && (ino == 0 || b.sysfs_ino == ino))
                        .map(|b| b.gen);
                    UnifiedBindingSnap {
                        major,
                        minor,
                        ino,
                        gen,
                    }
                });
            let dir = controllers.join(&ns.controller);
            let result = nvme_delete_controller(&dir, &ns.nqn, || {
                // Finish the entire batch and release bindings even on writeback failure.
                if let Err(err) = writeback_nvme_before_detach(ns, &dir) {
                    first_error
                        .get_or_insert_with(|| io_error(format!("detach {}", ns.device), err));
                }
            });
            if let Err(err) = result {
                first_error.get_or_insert(err);
                failed_exports.insert(ns.name.as_str());
                continue;
            }
            unique.push((ns, snap));
        }
    }
    for (ns, snap) in unique {
        if let Err(err) = wait_nvme_gone(&controllers.join(&ns.controller), &ns.nqn, &ns.device) {
            first_error.get_or_insert(err);
            failed_exports.insert(ns.name.as_str());
            continue;
        }
        if let Some(s) = snap {
            if s.ino != 0 || s.gen.is_some() {
                cubestor::bindings::remove_if_matches(bindings_dir, s.major, s.minor, s.ino, s.gen);
            }
        } else {
            let dev_name = device_base(&ns.device);
            for b in cubestor::bindings::list_bindings(bindings_dir) {
                if b.frontend == "nvme"
                    && b.dev == dev_name
                    && b.export == ns.name
                    && !cubestor::bindings::verify_binding(&b)
                {
                    cubestor::bindings::remove_if_matches(
                        bindings_dir,
                        b.major,
                        b.minor,
                        b.sysfs_ino,
                        Some(b.gen),
                    );
                }
            }
        }
        // A failed sibling controller may still hold this export's flock.
        if !failed_exports.contains(ns.name.as_str()) {
            if let Err(err) = try_fence_volume(local_dir, &ns.name) {
                first_error.get_or_insert(err);
                continue;
            }
        }
        say!("detached {}", ns.device);
    }
    first_error.map_or(Ok(()), Err)
}

fn ublk_listen_addr(given: Option<&str>) -> String {
    let owned = match given {
        Some(value) => value.to_string(),
        None => default_ublk_listen()
            .unwrap_or_else(|| cubestor::frontend::ublk::DEFAULT_UBLK_LISTEN.to_string()),
    };
    match cubestor::control::parse_endpoint(&owned) {
        Ok(cubestor::control::ListenAddr::Tcp(addr)) => addr.to_string(),
        Ok(cubestor::control::ListenAddr::Unix(_)) => die(format!(
            "ublk listen '{owned}' must be a tcp loopback address"
        )),
        Err(err) => die(err),
    }
}

fn parse_ublk_u16_opt(flag: &str, raw: &str, min: u16, max: u16) -> u16 {
    let value: u16 = raw
        .parse()
        .unwrap_or_else(|_| die(format!("invalid {flag} '{raw}'")));
    if value < min || value > max {
        die(format!("{flag} must be in {min}..={max}"));
    }
    value
}

fn cmd_ublk_attach(args: &[String]) {
    let mut listen = None;
    let mut control_arg: Option<&str> = None;
    let mut name = None;
    let mut device: Option<&str> = None;
    let mut readonly = false;
    let mut reclaimable = false;
    let mut io_queues = None;
    let mut queue_depth = None;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--listen" => listen = Some(need(args, &mut i)),
            "--control" => control_arg = Some(need(args, &mut i)),
            "--name" => name = Some(need(args, &mut i)),
            "--device" => device = Some(need(args, &mut i)),
            "--readonly" => readonly = true,
            "--reclaimable" => reclaimable = true,
            "--io-queues" | "--nr-io-queues" => io_queues = Some(need(args, &mut i)),
            "--queue-depth" => queue_depth = Some(need(args, &mut i)),
            "--unix" | "--timeout" | "--blocksize" => {
                die(format!("{} is an nbd attach option", args[i]))
            }
            "--reconnect-delay" | "--ctrl-loss-tmo" | "--keep-alive-tmo" => {
                die(format!("{} is an nvme attach option", args[i]))
            }
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    let Some(name) = name.filter(|value| !value.is_empty()) else {
        die("attach needs --name");
    };
    let listen = ublk_listen_addr(listen);
    let reclaim_control = validate_attach_reclaimable(readonly, reclaimable, control_arg, &listen);
    let dev_id = device.map(|dev| {
        cubestor::frontend::ublk::parse_ublk_dev_id(dev)
            .unwrap_or_else(|| die(format!("device must be /dev/ublkbN, not '{dev}'")))
    });
    let req = cubestor::frontend::ublk::AttachRequest {
        export: name,
        dev_id,
        readonly,
        io_queues: io_queues.map(|v| parse_io_queues_opt("--io-queues", v)),
        queue_depth: queue_depth.map(|v| parse_ublk_u16_opt("--queue-depth", v, 1, 1024)),
    };
    let mut attempt = 0u8;
    let reply = loop {
        let local_path = prepare_attach_for_listen(&listen, name);
        match cubestor::frontend::ublk::rpc_attach(&listen, &req) {
            Ok(reply) => break reply,
            Err(err)
                if local_path.is_some()
                    && attempt < 2
                    && (err.contains("No such file or directory") || err.contains("removed")) =>
            {
                attempt += 1;
                continue;
            }
            Err(err) => die_errno(libc::EIO, format!("ublk attach {name}: {err}")),
        }
    };
    if let Some(ref ctl) = reclaim_control {
        if let Err((code, errno, msg)) = try_set_attached_reclaimable(ctl, name) {
            let _ = cubestor::frontend::ublk::rpc_detach_dev(&listen, reply.dev_id);
            match code {
                Some(code) => die_coded(code, errno, msg),
                None => die_errno(errno, msg),
            }
        }
    }
    println!("name {}", reply.name);
    println!("device {}", reply.device);
    println!("size {}", reply.size);
    println!("blocksize {}", reply.blocksize);
    println!("pid {}", reply.pid);
    println!("readonly {}", if reply.readonly { "yes" } else { "no" });
}

fn list_ublk_devices_for(listen: Option<&str>) -> Vec<(u32, u64, String)> {
    let target = listen.map(str::to_string).or_else(default_ublk_listen);
    let mut out = Vec::new();
    let mut seen = std::collections::HashSet::new();
    if let Some(ref endpoint) = target {
        if let Ok(items) = cubestor::frontend::ublk::rpc_list(endpoint) {
            for d in items {
                seen.insert(d.dev_id);
                out.push((d.dev_id, d.size, d.name));
            }
        }
    }
    for binding in
        cubestor::frontend::ublk::list_bindings(Path::new(cubestor::frontend::ublk::BIND_DIR))
    {
        if seen.contains(&binding.dev_id) {
            continue;
        }
        if let Some(ref endpoint) = target {
            if !endpoints_match(&binding.listen, endpoint) {
                continue;
            }
        }
        if ublk_binding_matches_kernel(&binding) {
            seen.insert(binding.dev_id);
            out.push((binding.dev_id, binding.size, binding.export));
        }
    }
    out
}

fn cmd_ublk_devices(args: &[String]) {
    if !args.is_empty() {
        die("devices takes no options");
    }
    let plugin = default_plugin().unwrap_or("cubestor");
    for (dev_id, size, name) in list_ublk_devices_for(None) {
        println!("ublkb{dev_id} size {size} plugin {plugin} name {name}");
    }
}

fn ini_frontend_type(path: &Path) -> Option<String> {
    let text = fs::read_to_string(path).ok()?;
    let mut section = "common".to_string();
    let mut frontend_type = None;
    for raw in text.lines() {
        let mut quote = false;
        let mut end = raw.len();
        for (i, c) in raw.char_indices() {
            if c == '"' {
                quote = !quote;
            } else if c == '#' && !quote {
                end = i;
                break;
            }
        }
        let line = raw[..end].trim();
        if line.is_empty() {
            continue;
        }
        if line.starts_with('[') && line.ends_with(']') {
            section = line[1..line.len() - 1].trim().to_ascii_lowercase();
            continue;
        }
        if section != "frontend" {
            continue;
        }
        let Some((k, v)) = line.split_once('=') else {
            continue;
        };
        if k.trim().replace('_', "-").eq_ignore_ascii_case("type") {
            let v = v.trim();
            let unquoted = if v.len() >= 2 && v.starts_with('"') && v.ends_with('"') {
                &v[1..v.len() - 1]
            } else {
                v
            };
            frontend_type = Some(unquoted.to_ascii_lowercase());
        }
    }
    frontend_type
}

fn daemon_argv_is_ublk(pid: i32, argv: &[String]) -> bool {
    let mut cli_frontend: Option<String> = None;
    let mut config_path: Option<String> = None;
    let mut i = 1;
    while i < argv.len() {
        let arg = &argv[i];
        if arg == "--" {
            break;
        }
        if arg == "--frontend" {
            if let Some(val) = argv.get(i + 1) {
                cli_frontend = Some(val.to_ascii_lowercase());
                i += 2;
                continue;
            }
        } else if let Some(val) = arg.strip_prefix("--frontend=") {
            cli_frontend = Some(val.to_ascii_lowercase());
        } else if arg == "--config" || arg == "-c" {
            if let Some(val) = argv.get(i + 1) {
                config_path = Some(val.clone());
                i += 2;
                continue;
            }
        } else if let Some(val) = arg.strip_prefix("--config=") {
            config_path = Some(val.to_string());
        }
        i += 1;
    }
    if let Some(fe) = cli_frontend {
        return fe == "ublk";
    }
    if let Some(cfg) = config_path {
        let p = Path::new(&cfg);
        let resolved = if p.is_absolute() {
            p.to_path_buf()
        } else {
            PathBuf::from(format!("/proc/{pid}/cwd")).join(p)
        };
        return ini_frontend_type(&resolved).as_deref() == Some("ublk");
    }
    false
}

fn should_handle_ublk_listen(listen: Option<&str>) -> bool {
    if resolve_frontend() == FrontendKind::Ublk || listen.is_none() {
        return true;
    }
    let endpoint = listen.unwrap();
    if cubestor::frontend::ublk::list_bindings(Path::new(cubestor::frontend::ublk::BIND_DIR))
        .iter()
        .any(|b| endpoints_match(&b.listen, endpoint))
    {
        return true;
    }
    if cubestor::bindings::list_bindings(Path::new(cubestor::bindings::BINDINGS_DIR))
        .iter()
        .any(|b| b.frontend == "ublk" && endpoints_match(&b.instance, endpoint))
    {
        return true;
    }
    find_registered_server(endpoint).is_some_and(|(pid, argv)| daemon_argv_is_ublk(pid, &argv))
}

fn detach_ublk_dev(dev: &str, listen: Option<&str>, local_dir: Option<&str>) {
    let dev_id = cubestor::frontend::ublk::parse_ublk_dev_id(dev)
        .unwrap_or_else(|| die(format!("device must be /dev/ublkbN, not '{dev}'")));
    let bind_dir = Path::new(cubestor::frontend::ublk::BIND_DIR);
    let binding = cubestor::frontend::ublk::read_binding(bind_dir, dev_id);
    let endpoint = listen
        .map(str::to_string)
        .or_else(|| binding.as_ref().map(|b| b.listen.clone()))
        .or_else(default_ublk_listen)
        .unwrap_or_else(|| cubestor::frontend::ublk::DEFAULT_UBLK_LISTEN.to_string());
    let path = format!("/dev/ublkb{dev_id}");

    // Only write back and send RPC detach if the live daemon actually owns `dev_id`.
    // Waiting for writeback on a QUIESCED orphan while the daemon is live (e.g. after
    // recovery failed for that single volume) would block indefinitely in D state.
    let (daemon_live, owned_by_daemon) =
        match cubestor::frontend::ublk::rpc_lookup_dev(&endpoint, dev_id) {
            Ok(Some(_)) => (true, true),
            Ok(None) => (true, false),
            Err(ref e) if e.contains("unknown command") => {
                // Backwards-compatibility fallback when talking to an older cubestord.
                match cubestor::frontend::ublk::rpc_list(&endpoint) {
                    Ok(items) => (true, items.iter().any(|item| item.dev_id == dev_id)),
                    Err(_) => (false, false),
                }
            }
            Err(_) => (false, false),
        };
    if owned_by_daemon {
        let mut flush_err: Option<io::Error> = None;
        if Path::new(&path).exists() {
            if let Err(err) = writeback_before_detach(&path) {
                flush_err = Some(err);
            }
        }
        match cubestor::frontend::ublk::rpc_detach_dev(&endpoint, dev_id) {
            Ok(items) => {
                for item in items {
                    fence_volume(local_dir, &item.name);
                    say!("detached {}", item.device);
                }
                if let Some(err) = flush_err {
                    die_io(format!("detach {path}"), err);
                }
                return;
            }
            Err(err) => die_errno(libc::EIO, format!("detach {path}: {err}")),
        }
    }

    // Offline / orphan escape hatch when `cubestord` is not running or does not
    // manage `dev_id`: verify ownership and kernel state before force-stopping
    // so we never destroy a live or non-cubestor ublk device without flushing.
    let Some(b) = binding else {
        if daemon_live {
            die_coded(
                ErrorCode::DeviceNotAttached,
                libc::ENOENT,
                format!(
                    "detach {path}: ublkb{dev_id} is not attached on daemon {endpoint} and no cubestor ublk binding exists"
                ),
            );
        }
        die_errno(libc::ECONNREFUSED, format!(
            "detach {path}: daemon at {endpoint} is unreachable and no cubestor ublk binding exists for ublkb{dev_id}"
        ));
    };
    let live_ino = cubestor::frontend::ublk::ublk_block_sysfs_ino(dev_id).unwrap_or(0);
    if b.sysfs_ino != 0 && live_ino != 0 && live_ino != b.sysfs_ino {
        cubestor::frontend::ublk::remove_binding_if_matches(bind_dir, dev_id, b.sysfs_ino);
        die_errno(libc::ESTALE, format!(
            "detach {path}: kernel device identity does not match cubestor binding (stale ublkb{dev_id})"
        ));
    }
    let unified_dir = Path::new(cubestor::bindings::BINDINGS_DIR);
    let dev_info = match cubestor::frontend::ublk::probe_kernel_device(dev_id) {
        Ok(Some(info)) => info,
        Ok(None) => {
            cubestor::frontend::ublk::remove_binding_if_matches(bind_dir, dev_id, b.sysfs_ino);
            for ub in cubestor::bindings::list_bindings(unified_dir) {
                if ub.frontend == "ublk"
                    && ub.dev == format!("ublkb{dev_id}")
                    && endpoints_match(&ub.instance, &b.listen)
                    && !cubestor::bindings::verify_binding(&ub)
                {
                    cubestor::bindings::remove_if_matches(
                        unified_dir,
                        ub.major,
                        ub.minor,
                        ub.sysfs_ino,
                        Some(ub.gen),
                    );
                }
            }
            say!("detached {path}");
            return;
        }
        Err(err) => die_io(format!("detach {path}"), err),
    };
    if dev_info.state == cubestor::frontend::ublk::uapi::UBLK_S_DEV_LIVE
        && dev_info.ublksrv_pid > 0
        && Path::new(&format!("/proc/{}", dev_info.ublksrv_pid)).exists()
    {
        die_errno(libc::EBUSY, format!(
            "detach {path}: device is still LIVE under pid {} and not managed by control endpoint {endpoint}; pass the owning daemon's --listen address",
            dev_info.ublksrv_pid
        ));
    }

    let ino = if b.sysfs_ino != 0 {
        b.sysfs_ino
    } else {
        live_ino
    };
    let unified_snap = cubestor::bindings::device_major_minor(Path::new(&path))
        .ok()
        .map(|(major, minor)| {
            let gen = cubestor::bindings::read_binding(unified_dir, major, minor)
                .filter(|ub| ub.frontend == "ublk" && (ino == 0 || ub.sysfs_ino == ino))
                .map(|ub| ub.gen);
            (major, minor, gen)
        });
    if let Err(err) = cubestor::frontend::ublk::force_detach_kernel_device(dev_id) {
        die_io(format!("detach {path}"), err);
    }
    cubestor::frontend::ublk::remove_binding_if_matches(bind_dir, dev_id, ino);
    if let Some((major, minor, gen)) = unified_snap {
        if ino != 0 || gen.is_some() {
            cubestor::bindings::remove_if_matches(unified_dir, major, minor, ino, gen);
        }
    } else {
        for ub in cubestor::bindings::list_bindings(unified_dir) {
            if ub.frontend == "ublk"
                && ub.dev == format!("ublkb{dev_id}")
                && endpoints_match(&ub.instance, &b.listen)
                && !cubestor::bindings::verify_binding(&ub)
            {
                cubestor::bindings::remove_if_matches(
                    unified_dir,
                    ub.major,
                    ub.minor,
                    ub.sysfs_ino,
                    Some(ub.gen),
                );
            }
        }
    }
    fence_volume(local_dir, &b.export);
    say!("detached {path}");
}

fn detach_ublk_all(listen: Option<&str>, local_dir: Option<&str>) {
    let target = listen.map(str::to_string).or_else(default_ublk_listen);
    let mut flush_err: Option<(String, io::Error)> = None;
    let mut detached_ids = std::collections::HashSet::new();
    if let Some(ref endpoint) = target {
        if let Ok(items) = cubestor::frontend::ublk::rpc_list(endpoint) {
            if !items.is_empty() {
                for item in &items {
                    let path = format!("/dev/ublkb{}", item.dev_id);
                    if Path::new(&path).exists() {
                        if let Err(err) = writeback_before_detach(&path) {
                            if flush_err.is_none() {
                                flush_err = Some((path, err));
                            }
                        }
                    }
                }
                match cubestor::frontend::ublk::rpc_detach_all(endpoint) {
                    Ok(detached) => {
                        for item in detached {
                            detached_ids.insert(item.dev_id);
                            fence_volume(local_dir, &item.name);
                            say!("detached {}", item.device);
                        }
                    }
                    Err(err) => die_errno(libc::EIO, format!("detach ublk all: {err}")),
                }
            }
        }
    }
    let bind_dir = Path::new(cubestor::frontend::ublk::BIND_DIR);
    for binding in cubestor::frontend::ublk::list_bindings(bind_dir) {
        if let Some(ref endpoint) = target {
            if !endpoints_match(&binding.listen, endpoint) {
                continue;
            }
        }
        if detached_ids.contains(&binding.dev_id) {
            continue;
        }
        if !ublk_binding_matches_kernel(&binding) {
            cubestor::frontend::ublk::remove_binding_if_matches(
                bind_dir,
                binding.dev_id,
                binding.sysfs_ino,
            );
            continue;
        }
        detach_ublk_dev(
            &format!("/dev/ublkb{}", binding.dev_id),
            Some(&binding.listen),
            local_dir,
        );
    }
    if let Some((path, err)) = flush_err {
        die_io(format!("detach {path}"), err);
    }
}

fn detach_ublk_by_name(want: &str, listen: Option<&str>, local_dir: Option<&str>) -> bool {
    let target = listen.map(str::to_string).or_else(default_ublk_listen);
    if let Some(ref endpoint) = target {
        if let Ok(Some(dev_id)) = cubestor::frontend::ublk::rpc_lookup(endpoint, want) {
            let path = format!("/dev/ublkb{dev_id}");
            let mut flush_err: Option<io::Error> = None;
            if Path::new(&path).exists() {
                if let Err(err) = writeback_before_detach(&path) {
                    flush_err = Some(err);
                }
            }
            match cubestor::frontend::ublk::rpc_detach_name(endpoint, want) {
                Ok(items) => {
                    for item in items {
                        fence_volume(local_dir, &item.name);
                        say!("detached {}", item.device);
                    }
                    if let Some(err) = flush_err {
                        die_io(format!("detach {path}"), err);
                    }
                    return true;
                }
                Err(err) => die_errno(libc::EIO, format!("detach {want}: {err}")),
            }
        }
    }
    let bind_dir = Path::new(cubestor::frontend::ublk::BIND_DIR);
    let mut matched = false;
    for binding in cubestor::frontend::ublk::list_bindings(bind_dir) {
        if binding.export != want {
            continue;
        }
        if let Some(ref endpoint) = target {
            if !endpoints_match(&binding.listen, endpoint) {
                continue;
            }
        }
        if !ublk_binding_matches_kernel(&binding) {
            continue;
        }
        detach_ublk_dev(
            &format!("/dev/ublkb{}", binding.dev_id),
            Some(&binding.listen),
            local_dir,
        );
        matched = true;
    }
    matched
}

fn cmd_attach(args: &[String]) {
    let mut listen: Option<&str> = None;
    let mut control_arg: Option<&str> = None;
    let mut device: Option<&str> = None;
    let mut export = "";
    let mut timeout_arg: Option<&str> = None;
    let mut block_arg: Option<&str> = None;
    let mut io_queues_arg: Option<&str> = None;
    let mut readonly = false;
    let mut reclaimable = false;

    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--listen" => listen = Some(need(args, &mut i)),
            "--control" => control_arg = Some(need(args, &mut i)),
            "--device" => device = Some(need(args, &mut i)),
            "--name" => export = need(args, &mut i),
            "--timeout" => timeout_arg = Some(need(args, &mut i)),
            "--blocksize" => block_arg = Some(need(args, &mut i)),
            "--io-queues" | "--nr-io-queues" => io_queues_arg = Some(need(args, &mut i)),
            "--readonly" => readonly = true,
            "--reclaimable" => reclaimable = true,
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    let listen = pick(listen, default_socket());
    let Some(listen) = listen else {
        die("attach needs --listen");
    };
    if reclaimable && export.is_empty() {
        die("attach --reclaimable needs --name");
    }
    let reclaim_control = validate_attach_reclaimable(readonly, reclaimable, control_arg, listen);
    let requested_queues = io_queues_arg.map(|v| parse_io_queues_opt("--io-queues", v));
    let explicit_queues = requested_queues.is_some();
    let want_queues = resolve_effective_io_queues(
        requested_queues,
        default_io_queues(FrontendKind::Nbd),
        online_cpus(),
        effective_worker_threads(),
    );

    let mut attempt = 0u8;
    let (sock0, size, eflags, negotiated_blocksize, max_block) = loop {
        let materialized = prepare_attach_for_listen(listen, export).is_some();
        let mut sock = connect_endpoint(listen);
        match try_nbd_handshake_go(&mut sock, export) {
            Ok((size, eflags, blocksize, max_block)) => {
                break (sock, size, eflags, blocksize, max_block)
            }
            Err((_, libc::ENOENT, _)) if materialized && attempt < 2 => {
                attempt += 1;
                continue;
            }
            Err((Some(code), errno, msg)) => die_coded(code, errno, msg),
            Err((None, errno, msg)) => die_errno(errno, msg),
        }
    };
    let mut blocksize = negotiated_blocksize;
    if let Some(barg) = block_arg {
        let b = match parse_size(barg) {
            Ok(v) if matches!(v, 512 | 1024 | 2048 | 4096) => v as u32,
            _ => {
                drop(sock0);
                die("blocksize must be 512, 1024, 2048, or 4096");
            }
        };
        blocksize = b;
        if size % (blocksize as u64) != 0 {
            drop(sock0);
            die("export size is not a multiple of the block size");
        }
    }
    let effective_queues = match resolve_nbd_multi_conn_queues(want_queues, explicit_queues, eflags)
    {
        Ok(n) => n,
        Err(msg) => {
            drop(sock0);
            die(msg);
        }
    };
    let mut socks = Vec::with_capacity(usize::from(effective_queues));
    socks.push(sock0);
    let first_meta = (size, eflags, negotiated_blocksize, max_block);
    for _ in 1..effective_queues {
        let mut extra = connect_endpoint(listen);
        match try_nbd_handshake_go(&mut extra, export) {
            Ok(extra_meta) => {
                if !nbd_multi_conn_metadata_matches(first_meta, extra_meta) {
                    drop(socks);
                    drop(extra);
                    die("nbd multi-connection handshake returned inconsistent export metadata");
                }
                socks.push(extra);
            }
            Err((Some(code), errno, msg)) => {
                drop(socks);
                drop(extra);
                die_coded(code, errno, msg);
            }
            Err((None, errno, msg)) => {
                drop(socks);
                drop(extra);
                die_errno(errno, msg);
            }
        }
    }
    // The NBD sessions are now open and cubestord holds the exclusive flock on
    // the local image; persist READONLY | RECLAIMABLE before exposing /dev/nbdN.
    if let Some(ref ctl) = reclaim_control {
        if let Err((code, errno, msg)) = try_set_attached_reclaimable(ctl, export) {
            drop(socks);
            match code {
                Some(code) => die_coded(code, errno, msg),
                None => die_errno(errno, msg),
            }
        }
    }

    let requested = device.map(|dev| nbd_index(device_base(&normalize_device_path(dev))));
    let mut flags = (eflags as u64) | (NBD_FLAG_HAS_FLAGS as u64);
    // The NBD driver applies this flag on each connection. An extra BLKROSET
    // can leave the block device read-only across disconnect and reuse.
    if readonly {
        flags |= NBD_FLAG_READ_ONLY as u64;
    }
    let timeout = timeout_arg.and_then(|value| value.parse::<u64>().ok());
    let sock_fds: Vec<RawFd> = socks.iter().map(AsRawFd::as_raw_fd).collect();
    let index = nbd_netlink_connect(requested, size, blocksize, flags, timeout, &sock_fds);
    drop(socks);
    let nbd_name = format!("nbd{index}");
    let path = format!("/dev/{nbd_name}");

    let started = mono_ns();
    let deadline = started + 5_000_000_000;
    loop {
        if nbd_size_sectors(&nbd_name) > 0 {
            set_nbd_nomerges(&nbd_name);
            if let Some(max_io) = max_block {
                if let Err((sys_path, err)) = set_nbd_max_sectors_kb(&nbd_name, max_io) {
                    let _ = nbd_netlink_disconnect(index);
                    remove_binding(&nbd_name);
                    die_io(format!("write {sys_path}"), err);
                }
            }
            break;
        }
        if mono_ns() >= deadline {
            let _ = nbd_netlink_disconnect(index);
            remove_binding(&nbd_name);
            die_errno(libc::ETIMEDOUT, format!("{path} did not become ready"));
        }
        thread::sleep(Duration::from_millis(1));
    }
    let binding = attach_binding(listen, export);
    write_binding(&nbd_name, &binding);
    let control = reclaim_control
        .clone()
        .or_else(|| resolve_attach_control(control_arg, listen))
        .unwrap_or_default();
    let _ = cubestor::bindings::record_device(
        Path::new(cubestor::bindings::BINDINGS_DIR),
        Path::new(&path),
        "nbd",
        export,
        listen,
        &control,
        binding.pid,
    );

    println!("name {}", if !export.is_empty() { export } else { "-" });
    println!("device {path}");
    println!("size {size}");
    println!("blocksize {blocksize}");
    println!("pid -");
    println!(
        "readonly {}",
        if (flags & (NBD_FLAG_READ_ONLY as u64)) != 0 {
            "yes"
        } else {
            "no"
        }
    );
}

// ============================================================================
// Process & socket inspection (supports both `cubenbd` and `nbdkit`)
// ============================================================================

fn read_cmdline(pid: i32) -> Option<Vec<String>> {
    let raw = fs::read(format!("/proc/{pid}/cmdline")).ok()?;
    if raw.is_empty() {
        return None;
    }
    let mut out = Vec::new();
    for part in raw.split(|&b| b == 0) {
        if !part.is_empty() {
            out.push(String::from_utf8_lossy(part).into_owned());
        } else if out.is_empty() {
            return None;
        }
    }
    // Note: an empty "" argument (e.g. `--name ""`) produces an empty slice in middle!
    // Re-parse preserving interior empty args while dropping only the trailing NUL:
    let trimmed = raw.strip_suffix(&[0]).unwrap_or(&raw);
    let args: Vec<String> = trimmed
        .split(|&b| b == 0)
        .map(|s| String::from_utf8_lossy(s).into_owned())
        .collect();
    if args.is_empty() {
        None
    } else {
        Some(args)
    }
}

fn path_base_str(p: &str) -> &str {
    let b = p.rsplit('/').next().unwrap_or(p);
    if b.is_empty() {
        p
    } else {
        b
    }
}

/// Loads `(socket, plugin, data_dir)` from a cubestor config file.
/// Reuses the already-loaded `TOOL_CONFIG` when `path` matches, avoiding disk I/O.
#[cfg(test)]
fn config_info(path: &str) -> Option<(String, String, String)> {
    if path.is_empty() {
        return None;
    }
    if let Some(cfg) = tool_config() {
        if cfg.config_path == path {
            let socket = if cfg.socket == "-" {
                String::new()
            } else {
                cfg.socket.clone()
            };
            let (plugin, data_dir) = match &cfg.backend {
                StoredBackend::Overlay { local, .. } => ("cubestor".to_string(), local.clone()),
                StoredBackend::Local { dir } => ("local".to_string(), dir.clone()),
            };
            return Some((socket, plugin, data_dir));
        }
    }
    let argv = vec![
        "cubestorcli".to_string(),
        "--config".to_string(),
        path.to_string(),
    ];
    let (cfg, _) = cubestor::config::load(&argv).ok()?;
    let socket = match cfg.frontend {
        cubestor::config::FrontendConfig::Nbd(nbd) => nbd_config_endpoint(&nbd),
        cubestor::config::FrontendConfig::Nvme(_) | cubestor::config::FrontendConfig::Ublk(_) => {
            String::new()
        }
    };
    let (plugin, data_dir) = match cfg.backend {
        cubestor::config::BackendConfig::Overlay { local_dir, .. } => (
            "cubestor".to_string(),
            local_dir.to_string_lossy().into_owned(),
        ),
        cubestor::config::BackendConfig::Local { dir, .. } => {
            ("local".to_string(), dir.to_string_lossy().into_owned())
        }
    };
    Some((socket, plugin, data_dir))
}

struct ClientBinding {
    socket: String,
    name: String,
    plugin: String,
    local_dir: String,
    pid: u32,
}

#[cfg(test)]
fn parse_client_cmdline(argv: &[String]) -> ClientBinding {
    let mut socket = String::new();
    let mut name = String::new();
    let mut config_path = String::new();
    if argv.is_empty() {
        return ClientBinding {
            socket,
            name,
            plugin: String::new(),
            local_dir: String::new(),
            pid: 0,
        };
    }
    let cmd = path_base_str(&argv[0]);
    if cmd == "cubestorcli" {
        let mut i = 1;
        while i < argv.len() {
            if (argv[i] == "-c" || argv[i] == "--config") && i + 1 < argv.len() {
                i += 1;
                config_path = argv[i].clone();
            } else if let Some(v) = argv[i].strip_prefix("--config=") {
                config_path = v.to_string();
            } else if argv[i] == "--unix" && i + 1 < argv.len() {
                i += 1;
                socket = argv[i].clone();
            } else if let Some(v) = argv[i].strip_prefix("--unix=") {
                socket = v.to_string();
            } else if argv[i] == "--listen" && i + 1 < argv.len() {
                i += 1;
                if socket.is_empty() {
                    socket = argv[i].clone();
                }
            } else if let Some(v) = argv[i].strip_prefix("--listen=") {
                if socket.is_empty() {
                    socket = v.to_string();
                }
            } else if argv[i] == "--name" && i + 1 < argv.len() {
                i += 1;
                name = argv[i].clone();
            } else if let Some(v) = argv[i].strip_prefix("--name=") {
                name = v.to_string();
            }
            i += 1;
        }
    } else if cmd == "nbd-client" {
        let mut i = 1;
        while i < argv.len() {
            if (argv[i] == "-unix" || argv[i] == "--unix") && i + 1 < argv.len() {
                i += 1;
                socket = argv[i].clone();
            } else if (argv[i] == "-name" || argv[i] == "--name" || argv[i] == "-N")
                && i + 1 < argv.len()
            {
                i += 1;
                name = argv[i].clone();
            }
            i += 1;
        }
    }
    let mut plugin = String::new();
    let mut local_dir = String::new();
    if !config_path.is_empty() {
        if let Some((cfg_sock, cfg_plugin, cfg_dir)) = config_info(&config_path) {
            if socket.is_empty() {
                socket = cfg_sock;
            }
            plugin = cfg_plugin;
            local_dir = cfg_dir;
        }
    }
    if (plugin.is_empty() || local_dir.is_empty())
        && !socket.is_empty()
        && default_socket() == Some(socket.as_str())
    {
        if plugin.is_empty() {
            if let Some(p) = default_plugin() {
                plugin = p.to_string();
            }
        }
        if local_dir.is_empty() {
            if let Some(d) = default_data_dir() {
                local_dir = d.to_string();
            }
        }
    }
    ClientBinding {
        socket,
        name,
        plugin,
        local_dir,
        pid: 0,
    }
}

fn collect_unix_inodes(want_path: &str) -> Vec<u64> {
    let Ok(content) = fs::read_to_string("/proc/net/unix") else {
        return Vec::new();
    };
    let want_canon = fs::canonicalize(want_path)
        .ok()
        .map(|p| p.to_string_lossy().into_owned());
    let mut inos = Vec::new();
    for line in content.lines().skip(1) {
        // Num RefCount Protocol Flags Type St Inode Path
        let mut cols = line.split_whitespace();
        let _num = cols.next();
        let _refc = cols.next();
        let _proto = cols.next();
        let _flags = cols.next();
        let _type = cols.next();
        let _st = cols.next();
        let Some(ino_s) = cols.next() else {
            continue;
        };
        let Some(path_s) = cols.next() else {
            continue;
        };
        if path_s == want_path || want_canon.as_deref() == Some(path_s) {
            if let Ok(ino) = ino_s.parse::<u64>() {
                inos.push(ino);
            }
        }
    }
    inos
}

fn process_has_socket(pid: i32, inos: &[u64]) -> bool {
    let Ok(entries) = fs::read_dir(format!("/proc/{pid}/fd")) else {
        return false;
    };
    for ent in entries.flatten() {
        let Ok(link) = fs::read_link(ent.path()) else {
            continue;
        };
        let s = link.to_string_lossy();
        if let Some(inner) = s.strip_prefix("socket:[").and_then(|x| x.strip_suffix(']')) {
            if let Ok(ino) = inner.parse::<u64>() {
                if inos.contains(&ino) {
                    return true;
                }
            }
        }
    }
    false
}

fn read_comm(pid: i32) -> Option<String> {
    let raw = fs::read(format!("/proc/{pid}/comm")).ok()?;
    let comm = String::from_utf8_lossy(&raw);
    let comm = comm.trim();
    if comm.is_empty() {
        None
    } else {
        Some(comm.to_string())
    }
}

fn is_server_comm(comm: &str) -> bool {
    matches!(comm, "cubestord" | "cubenbd" | "nbdkit")
}

fn is_server_argv(argv: &[String]) -> bool {
    !argv.is_empty() && is_server_comm(path_base_str(&argv[0]))
}

/// `true` when some other process holds the instance record's exclusive lock.
///
/// `cubestord` keeps that lock for its lifetime. Acquiring it means the record
/// is stale; `EWOULDBLOCK` means the daemon that wrote it is still alive.
fn instance_record_live(path: &Path) -> bool {
    let Ok(fd) = open_path(path, libc::O_RDONLY | libc::O_CLOEXEC, 0) else {
        return false;
    };
    matches!(lock_file_try(fd.as_raw_fd()), Ok(false))
}

fn recorded_endpoint_matches(recorded: &str, want: &str) -> bool {
    if endpoints_match(recorded, want) {
        return true;
    }
    match (
        cubestor::control::parse_endpoint(recorded),
        cubestor::control::parse_endpoint(want),
    ) {
        (
            Ok(cubestor::control::ListenAddr::Tcp(left)),
            Ok(cubestor::control::ListenAddr::Tcp(right)),
        ) => left == right,
        _ => false,
    }
}

fn collect_tcp_inodes(addr: SocketAddr) -> Vec<u64> {
    let (path, local) = match addr {
        SocketAddr::V4(v4) => (
            "/proc/net/tcp",
            format!(
                "{:08X}:{:04X}",
                u32::from_ne_bytes(v4.ip().octets()),
                v4.port()
            ),
        ),
        SocketAddr::V6(v6) => {
            let mut hex = String::new();
            for chunk in v6.ip().octets().chunks(4) {
                let word = u32::from_ne_bytes([chunk[0], chunk[1], chunk[2], chunk[3]]);
                hex.push_str(&format!("{word:08X}"));
            }
            ("/proc/net/tcp6", format!("{hex}:{:04X}", v6.port()))
        }
    };
    let Ok(content) = fs::read_to_string(path) else {
        return Vec::new();
    };
    let mut inos = Vec::new();
    for line in content.lines().skip(1) {
        let mut cols = line.split_whitespace();
        let _sl = cols.next();
        let Some(found) = cols.next() else {
            continue;
        };
        let _remote = cols.next();
        let state = cols.next();
        if !found.eq_ignore_ascii_case(&local) || state != Some("0A") {
            continue;
        }
        // tx, rx, tr, uid, timeout, inode
        let Some(ino_s) = cols.nth(5) else {
            continue;
        };
        if let Ok(ino) = ino_s.parse::<u64>() {
            inos.push(ino);
        }
    }
    inos
}

const INSTANCE_DIR: &str = "/run/cubestor/instances";

/// Resolve a `cubestord` listen address from the instance record it writes at
/// startup. The filename is the daemon pid, the body is the bound address, and
/// the daemon holds an exclusive `flock` on the record for its lifetime — so
/// matching endpoint + live flock + `cubestord` cmdline identifies the owner
/// without parsing `/proc/net/tcp` or walking `/proc/<pid>/fd`.
fn find_registered_server(endpoint: &str) -> Option<(i32, Vec<String>)> {
    let entries = fs::read_dir(INSTANCE_DIR).ok()?;
    for ent in entries.flatten() {
        let name = ent.file_name();
        let Some(text) = name.to_str() else {
            continue;
        };
        let Ok(pid) = text.parse::<i32>() else {
            continue;
        };
        if pid <= 0 {
            continue;
        }
        let Ok(body) = fs::read_to_string(ent.path()) else {
            continue;
        };
        let recorded = body.trim();
        if recorded.is_empty() || !recorded_endpoint_matches(recorded, endpoint) {
            continue;
        }
        if !instance_record_live(&ent.path()) {
            continue;
        }
        let Some(argv) = read_cmdline(pid) else {
            continue;
        };
        if path_base_str(&argv[0]) != "cubestord" {
            continue;
        }
        return Some((pid, argv));
    }
    None
}

fn find_server_by_inodes(inos: &[u64]) -> Option<(i32, Vec<String>)> {
    if inos.is_empty() {
        return None;
    }
    let Ok(entries) = fs::read_dir("/proc") else {
        return None;
    };
    for ent in entries.flatten() {
        let name = ent.file_name();
        let Some(s) = name.to_str() else {
            continue;
        };
        let Ok(pid) = s.parse::<i32>() else {
            continue;
        };
        if pid <= 0 {
            continue;
        }
        // One short read per process. Only a daemon's fd table is walked.
        let Some(comm) = read_comm(pid) else {
            continue;
        };
        if !is_server_comm(&comm) || !process_has_socket(pid, inos) {
            continue;
        }
        if let Some(argv) = read_cmdline(pid) {
            if is_server_argv(&argv) {
                return Some((pid, argv));
            }
        }
    }
    None
}

/// Finds the daemon listening on a Unix path or a loopback TCP address.
fn find_server_endpoint(endpoint: &str) -> Option<(i32, Vec<String>)> {
    if let Some(found) = find_registered_server(endpoint) {
        return Some(found);
    }
    if let Ok(cubestor::control::ListenAddr::Tcp(addr)) =
        cubestor::control::parse_endpoint(endpoint)
    {
        if let Some(found) = find_server_by_inodes(&collect_tcp_inodes(addr)) {
            return Some(found);
        }
    }
    find_server_by_inodes(&collect_unix_inodes(endpoint))
}

fn plugin_short_name(raw: &str) -> String {
    let base = path_base_str(raw);
    if let Some(mid) = base
        .strip_prefix("nbdkit-")
        .and_then(|s| s.strip_suffix("-plugin.so"))
    {
        if !mid.is_empty() {
            return mid.to_string();
        }
    }
    base.to_string()
}

fn nbdkit_long_takes_arg(name: &str) -> bool {
    matches!(
        name,
        "debug"
            | "export"
            | "export-name"
            | "exportname"
            | "filter"
            | "group"
            | "ip-addr"
            | "ipaddr"
            | "local-dir"
            | "log"
            | "mask-handshake"
            | "name"
            | "pid-file"
            | "pidfile"
            | "port"
            | "run"
            | "selinux-label"
            | "shared-dir"
            | "threads"
            | "timeout"
            | "time-out"
            | "tls"
            | "tls-certificates"
            | "tls-priority"
            | "tls-psk"
            | "unix"
            | "user"
            | "backend"
            | "frontend"
            | "socket"
            | "config"
            | "dir"
            | "file"
    )
}

fn short_takes_arg(ch: char) -> bool {
    matches!(ch, 'D' | 'e' | 'g' | 'i' | 'p' | 'P' | 't' | 'u' | 'U')
}

/// Parses server argv (`cubestord`, `cubenbd`, or `nbdkit`) into `(plugin, file, server_export, local_dir)`.
fn parse_server_argv(argv: &[String]) -> (String, String, String, String) {
    let mut plugin = String::new();
    let mut file = String::new();
    let mut export = String::new();
    let mut local_dir = String::new();

    if argv.is_empty() {
        return (plugin, file, export, local_dir);
    }
    let base = path_base_str(&argv[0]);
    if base == "cubestord" {
        if let Ok((cfg, _)) = cubestor::config::load(argv) {
            match cfg.backend {
                cubestor::config::BackendConfig::Overlay { local_dir: ld, .. } => {
                    return (
                        "cubestor".to_string(),
                        String::new(),
                        String::new(),
                        ld.to_string_lossy().into_owned(),
                    );
                }
                cubestor::config::BackendConfig::Local { dir, .. } => {
                    return (
                        "local".to_string(),
                        String::new(),
                        String::new(),
                        dir.to_string_lossy().into_owned(),
                    );
                }
            }
        }
    }
    let is_cubestor = base == "cubestord" || base == "cubenbd";
    if is_cubestor {
        plugin = "cubestor".to_string();
    }

    let mut seen_plugin = is_cubestor;
    let mut i = 1;
    while i < argv.len() {
        let a = &argv[i];
        if a == "--" {
            i += 1;
            continue;
        }
        if let Some(rest) = a.strip_prefix("--") {
            let (name, val_opt) = match rest.split_once('=') {
                Some((n, v)) => (n, Some(v.to_string())),
                None => {
                    if nbdkit_long_takes_arg(rest) && i + 1 < argv.len() {
                        i += 1;
                        (rest, Some(argv[i].clone()))
                    } else {
                        (rest, None)
                    }
                }
            };
            if let Some(val) = val_opt {
                if matches!(name, "export" | "export-name" | "exportname") {
                    export = val.clone();
                } else if name == "local-dir" {
                    local_dir = val.clone();
                } else if name == "backend" {
                    plugin = if val == "local" {
                        "local".to_string()
                    } else {
                        "cubestor".to_string()
                    };
                } else if name == "dir" && local_dir.is_empty() {
                    plugin = "local".to_string();
                } else if name == "file" && local_dir.is_empty() {
                    plugin = "file".to_string();
                }
            }
            i += 1;
            continue;
        }
        if a.starts_with('-') && a.len() > 1 {
            let chars: Vec<char> = a[1..].chars().collect();
            let mut idx = 0;
            while idx < chars.len() {
                let c = chars[idx];
                if short_takes_arg(c) {
                    let val = if idx + 1 < chars.len() {
                        Some(chars[idx + 1..].iter().collect::<String>())
                    } else if i + 1 < argv.len() {
                        i += 1;
                        Some(argv[i].clone())
                    } else {
                        None
                    };
                    if c == 'e' {
                        if let Some(v) = val {
                            export = v;
                        }
                    }
                    break;
                }
                idx += 1;
            }
            i += 1;
            continue;
        }

        if let Some(v) = a.strip_prefix("local-dir=") {
            local_dir = v.to_string();
            i += 1;
            continue;
        }
        if let Some(v) = a.strip_prefix("backend=") {
            plugin = if v == "local" {
                "local".to_string()
            } else {
                "cubestor".to_string()
            };
            i += 1;
            continue;
        }
        if a.starts_with("dir=") && local_dir.is_empty() {
            plugin = "local".to_string();
        } else if a.starts_with("file=") && local_dir.is_empty() {
            plugin = "file".to_string();
        }
        if !seen_plugin && !a.contains('=') {
            plugin = plugin_short_name(a);
            seen_plugin = true;
            i += 1;
            continue;
        }
        if let Some(v) = a.strip_prefix("file=") {
            file = v.to_string();
        } else if !a.contains('=') && file.is_empty() && !is_plugin_like(a) {
            file = a.clone();
        }
        i += 1;
    }

    (plugin, file, export, local_dir)
}

fn is_plugin_like(s: &str) -> bool {
    let b = path_base_str(s);
    b == "cubestor" || (b.starts_with("nbdkit-") && b.ends_with("-plugin.so"))
}

fn device_client_info(nbd_name: &str) -> Option<ClientBinding> {
    let text = fs::read_to_string(binding_path(nbd_name)).ok()?;
    parse_binding(&text)
}

fn device_client(nbd_name: &str) -> Option<(String, String)> {
    let b = device_client_info(nbd_name)?;
    if !b.socket.is_empty() && !b.name.is_empty() {
        Some((b.socket, b.name))
    } else {
        None
    }
}

fn describe_device(nbd_name: &str) -> (String, String) {
    let Some(b) = device_client_info(nbd_name) else {
        return (String::new(), String::new());
    };

    let mut plugin = b.plugin;
    let mut file = String::new();
    let mut server_export = String::new();
    if (plugin.is_empty() || b.name.is_empty()) && !b.socket.is_empty() {
        if let Some((_spid, sargv)) = find_server_endpoint(&b.socket) {
            let (p, f, e, _ld) = parse_server_argv(&sargv);
            if plugin.is_empty() {
                plugin = p;
            }
            file = f;
            server_export = e;
        }
    }

    let name = if !b.name.is_empty() {
        b.name
    } else if !server_export.is_empty() {
        server_export
    } else {
        file
    };
    (plugin, name)
}

fn cmd_devices(args: &[String]) {
    if !args.is_empty() {
        die("devices takes no options");
    }
    let owner = default_socket();
    for (nbd_name, sectors) in list_active_nbd_disks() {
        if let Some(owner) = owner {
            let Some(binding) = device_client_info(&nbd_name) else {
                continue;
            };
            if !endpoints_match(&binding.socket, owner) {
                continue;
            }
        }
        let (plugin, name) = describe_device(&nbd_name);
        println!(
            "{nbd_name} size {} plugin {} name {}",
            sectors * 512,
            if plugin.is_empty() { "-" } else { &plugin },
            if name.is_empty() { "-" } else { &name },
        );
    }
}

// ============================================================================
// detach + detach_fence
// ============================================================================

#[derive(Default)]
struct DetachHints<'a> {
    local_dir: Option<&'a str>,
    unix: Option<&'a str>,
    export: Option<&'a str>,
}

fn find_server_local_dir(socket: &str) -> String {
    let Some((_spid, sargv)) = find_server_endpoint(socket) else {
        return String::new();
    };
    let (_p, _f, _e, local_dir) = parse_server_argv(&sargv);
    local_dir
}

fn resolve_detach_local_dir<F>(
    socket: &str,
    hint_local_dir: Option<&str>,
    worker_local_dir: Option<&str>,
    fallback: F,
) -> String
where
    F: FnOnce(&str) -> String,
{
    if let Some(dir) = hint_local_dir.filter(|d| !d.is_empty()) {
        return dir.to_string();
    }
    if let Some(dir) = default_data_dir().filter(|d| !d.is_empty()) {
        if default_socket().is_none() || default_socket() == Some(socket) {
            return dir.to_string();
        }
    }
    if let Some(dir) = worker_local_dir.filter(|d| !d.is_empty()) {
        return dir.to_string();
    }
    fallback(socket)
}

struct DetachFence {
    fd: Option<OwnedFd>,
    socket: String,
    name: String,
    local_dir: String,
}

impl DetachFence {
    fn open(device_path: &str, hints: &DetachHints<'_>) -> Self {
        let mut empty = Self {
            fd: None,
            socket: String::new(),
            name: String::new(),
            local_dir: String::new(),
        };
        let nbd = device_base(device_path);
        let (socket, name, worker_local_dir) = match (hints.unix, hints.export) {
            (Some(sock), Some(exp)) => (sock.to_string(), exp.to_string(), None),
            _ => {
                let binding = device_client_info(nbd);
                let sock = hints
                    .unix
                    .map(str::to_string)
                    .or_else(|| binding.as_ref().map(|b| b.socket.clone()))
                    .filter(|s| !s.is_empty())
                    .or_else(|| default_socket().map(str::to_string))
                    .unwrap_or_default();
                let exp = hints
                    .export
                    .map(str::to_string)
                    .or_else(|| binding.as_ref().map(|b| b.name.clone()))
                    .unwrap_or_default();
                let wdir = binding.and_then(|b| {
                    if b.local_dir.is_empty() {
                        None
                    } else {
                        Some(b.local_dir)
                    }
                });
                (sock, exp, wdir)
            }
        };
        if socket.is_empty() || name.is_empty() {
            return empty;
        }
        let local_dir = resolve_detach_local_dir(
            &socket,
            hints.local_dir,
            worker_local_dir.as_deref(),
            find_server_local_dir,
        );
        if local_dir.is_empty() {
            return empty;
        }
        let obj = path_join_str(&local_dir, &name);
        let Ok(fd) = open_path(Path::new(&obj), libc::O_RDONLY | libc::O_CLOEXEC, 0) else {
            return empty;
        };
        // SAFETY: `libc::stat` is a plain C struct initialized by `fstat` below.
        let mut st: libc::stat = unsafe { std::mem::zeroed() };
        // SAFETY: `fd` is a valid open descriptor and `&mut st` is valid for writes.
        if unsafe { libc::fstat(fd.as_raw_fd(), &mut st) } < 0
            || (st.st_mode & libc::S_IFMT) != libc::S_IFREG
        {
            return empty;
        }
        empty.fd = Some(fd);
        empty.socket = socket;
        empty.name = name;
        empty.local_dir = local_dir;
        empty
    }
}

fn wait_device_free(nbd_name: &str, timeout_ms: u64) -> bool {
    let mut waited = 0u64;
    while waited <= timeout_ms {
        if nbd_size_sectors(nbd_name) <= 0 {
            return true;
        }
        thread::sleep(Duration::from_millis(10));
        waited += 10;
    }
    nbd_size_sectors(nbd_name) <= 0
}

fn export_attached_elsewhere(want_socket: &str, want_name: &str) -> bool {
    for (nbd_name, _sectors) in list_active_nbd_disks() {
        if let Some((sock, name)) = device_client(&nbd_name) {
            if sock == want_socket && name == want_name {
                return true;
            }
        }
    }
    false
}

fn detach_path(path: &str, hints: &DetachHints<'_>) {
    let nbd = device_base(path);
    let fence = DetachFence::open(path, hints);

    if fence.fd.is_some() {
        if let Some((sock, name)) = device_client(nbd) {
            if sock != fence.socket || name != fence.name {
                die_errno(
                    libc::ESTALE,
                    format!("device {path} no longer exports the expected socket and name"),
                );
            }
        }
    }

    let mut flush_err: Option<io::Error> = None;
    if nbd_size_sectors(nbd) > 0 {
        if let Err(e) = writeback_before_detach(path) {
            flush_err = Some(e);
        }
    }

    let bindings_dir = Path::new(cubestor::bindings::BINDINGS_DIR);
    let unified_snap = cubestor::bindings::device_major_minor(Path::new(path))
        .ok()
        .and_then(|(major, minor)| {
            cubestor::bindings::read_binding(bindings_dir, major, minor)
                .filter(|b| b.frontend == "nbd")
                .map(|b| (major, minor, b.sysfs_ino, b.gen))
        });

    match nbd_netlink_disconnect(nbd_index(nbd)) {
        Ok(()) => {}
        Err(err) if matches!(err.raw_os_error(), Some(libc::EINVAL) | Some(libc::ENODEV)) => {}
        Err(err) => die_io(format!("detach {path}"), err),
    }
    if !wait_device_free(nbd, 30000) {
        die_io(
            format!("detach {path}"),
            io::Error::from_raw_os_error(libc::EBUSY),
        );
    }
    remove_binding(nbd);
    if let Some((major, minor, ino, gen)) = unified_snap {
        cubestor::bindings::remove_if_matches(bindings_dir, major, minor, ino, Some(gen));
    }

    let mut fence_err: Option<io::Error> = None;
    if let Some(ref ffd) = fence.fd {
        if !export_attached_elsewhere(&fence.socket, &fence.name) {
            if let Err(e) = lock_file_ex(ffd.as_raw_fd()) {
                fence_err = Some(e);
            }
        }
    }
    drop(fence);

    if let Some(e) = fence_err {
        die_io(format!("detach {path}"), e);
    }
    if let Some(e) = flush_err {
        die_io(format!("detach {path}"), e);
    }
    say!("detached {path}");
}

fn cmd_detach(args: &[String]) -> cubestor::Result<()> {
    let mut devices: Vec<&str> = Vec::new();
    let mut name: Option<&str> = None;
    let mut all = false;
    let mut local_dir: Option<&str> = None;
    let mut unix: Option<&str> = None;
    let mut export: Option<&str> = None;

    if args.len() == 1 && !args[0].starts_with('-') {
        let a = args[0].as_str();
        if a.starts_with("/dev/") || kernel_device_kind(a).is_some() {
            devices.push(a);
        } else {
            name = Some(a);
        }
    } else {
        let mut i = 0;
        while i < args.len() {
            match args[i].as_str() {
                "--all" => all = true,
                "--device" => devices.push(need(args, &mut i)),
                "--name" => name = Some(need(args, &mut i)),
                "--local-dir" => local_dir = Some(need(args, &mut i)),
                "--listen" => unix = Some(need(args, &mut i)),
                "--export" => export = Some(need(args, &mut i)),
                other => die(format!("unknown option '{other}'")),
            }
            i += 1;
        }
    }

    let modes = (all as u8) + ((!devices.is_empty()) as u8) + (name.is_some() as u8);
    if modes != 1 {
        die("detach needs exactly one of --all, --device, or --name");
    }
    if export.is_some() && (all || name.is_some() || devices.len() != 1) {
        die("--export can only be used with a single --device");
    }

    let hints = DetachHints {
        local_dir,
        unix,
        export,
    };

    let mut nvme_result = Ok(());
    if all {
        if unix.is_none() {
            let namespaces = cubestor_nvme_namespaces();
            let selected: Vec<&NvmeNamespace> = namespaces.iter().collect();
            nvme_result = disconnect_nvme_namespaces(&selected, local_dir);
        }
        if should_handle_ublk_listen(unix) {
            detach_ublk_all(unix, local_dir);
        }
        if include_nbd_kernel_devices(unix) && resolve_frontend() != FrontendKind::Ublk {
            let owner = match hints.unix {
                Some(unix) => Some(unix),
                None => default_socket(),
            };
            for (nbd_name, _sectors) in list_active_nbd_disks() {
                if let Some(owner) = owner {
                    let Some(binding) = device_client_info(&nbd_name) else {
                        continue;
                    };
                    if !endpoints_match(&binding.socket, owner) {
                        continue;
                    }
                }
                detach_path(&format!("/dev/{nbd_name}"), &hints);
            }
        }
        return nvme_result;
    }

    if !devices.is_empty() {
        let mut nbd_devs = Vec::new();
        let mut nvme_devs = Vec::new();
        let mut ublk_devs = Vec::new();
        for dev in devices {
            match kernel_device_kind(dev) {
                Some(KernelDevice::Nbd) => nbd_devs.push(dev),
                Some(KernelDevice::Nvme) => nvme_devs.push(dev),
                Some(KernelDevice::Ublk) => ublk_devs.push(dev),
                None => die(format!(
                    "detach device must be /dev/nbdN, /dev/nvmeXnY, or /dev/ublkbN, not '{dev}'"
                )),
            }
        }
        if unix.is_some() && !nvme_devs.is_empty() {
            die("--listen is not an nvme detach option");
        }
        if export.is_some() && (!nvme_devs.is_empty() || !ublk_devs.is_empty()) {
            die("--export is an nbd detach option");
        }
        if !nvme_devs.is_empty() {
            let listen = default_nvme_listen();
            let mut direct: Vec<NvmeNamespace> = Vec::with_capacity(nvme_devs.len());
            let mut need_full_scan = false;
            for dev in &nvme_devs {
                match nvme_namespace_by_device(dev, listen.as_deref()) {
                    Some(ns) => direct.push(ns),
                    None => {
                        need_full_scan = true;
                        break;
                    }
                }
            }
            if !need_full_scan {
                let selected: Vec<&NvmeNamespace> = direct.iter().collect();
                nvme_result = disconnect_nvme_namespaces(&selected, local_dir);
            } else {
                let namespaces = cubestor_nvme_namespaces();
                let selected: Vec<&NvmeNamespace> = namespaces
                    .iter()
                    .filter(|ns| {
                        nvme_devs
                            .iter()
                            .any(|device| nvme_device_matches(device, ns))
                    })
                    .collect();
                if selected.is_empty() {
                    die_coded(
                        ErrorCode::DeviceNotAttached,
                        libc::ENOENT,
                        "no attached nvme device matched",
                    );
                }
                nvme_result = disconnect_nvme_namespaces(&selected, local_dir);
            }
        }
        for dev in ublk_devs {
            detach_ublk_dev(dev, unix, local_dir);
        }
        for dev in nbd_devs {
            detach_path(&normalize_device_path(dev), &hints);
        }
        return nvme_result;
    }

    let want = name.unwrap();
    let mut paths = Vec::new();
    if include_nbd_kernel_devices(unix) && resolve_frontend() != FrontendKind::Ublk {
        let owner = match hints.unix {
            Some(unix) => Some(unix),
            None => default_socket(),
        };
        for (nbd_name, _sectors) in list_active_nbd_disks() {
            let (dev_sock, exp_name) = match device_client_info(&nbd_name) {
                Some(b) if !b.name.is_empty() => (b.socket, b.name),
                _ => {
                    let (_plugin, exp) = describe_device(&nbd_name);
                    (String::new(), exp)
                }
            };
            if exp_name == want && owner.is_none_or(|owner| endpoints_match(&dev_sock, owner)) {
                paths.push(format!("/dev/{nbd_name}"));
            }
        }
    }
    let namespaces = if unix.is_none() {
        scan_nvme_namespaces(
            Path::new("/sys/class"),
            default_nvme_listen().as_deref(),
            Some(want),
        )
    } else {
        Vec::new()
    };
    let selected: Vec<_> = namespaces.iter().collect();
    let ublk_detached = if should_handle_ublk_listen(unix) {
        detach_ublk_by_name(want, unix, local_dir)
    } else {
        false
    };
    if paths.is_empty() && selected.is_empty() && !ublk_detached {
        die_coded(
            ErrorCode::DeviceNotAttached,
            libc::ENOENT,
            format!("no attached device for export '{want}'"),
        );
    }
    let nvme_result = disconnect_nvme_namespaces(&selected, local_dir);
    for p in paths {
        detach_path(&p, &hints);
    }
    nvme_result
}

fn usage() {
    eprint!("{}", overview_text());
}

fn overview_text() -> &'static str {
    "\
Usage: cubestorcli [global] COMMAND
       cubestorcli COMMAND --help

Global: --debug  --quiet  --config FILE  --error-format text|json  --version

Exit: 0 on success, errno (1..=125) on failure (diff: 1 differs, >1 error; check: 1 issues, 2 unrecoverable).

  cubestorcli --config FILE create
  cubestorcli --config FILE resize
  cubestorcli --config FILE import
  cubestorcli --config FILE clone
  cubestorcli --config FILE sync
  cubestorcli --config FILE delete
  cubestorcli --config FILE reclaim
  cubestorcli --config FILE mark-shared
  cubestorcli --config FILE set-local-flags
  cubestorcli --config FILE clear-local-flags
  cubestorcli --config FILE prepare
  cubestorcli --config FILE info
  cubestorcli --config FILE diff
  cubestorcli --config FILE check
  cubestorcli --config FILE list
  cubestorcli --config FILE attach
  cubestorcli --config FILE detach
  cubestorcli --config FILE devices
  cubestorcli --config FILE flush
  cubestorcli --config FILE stats
  cubestorcli --config FILE export
"
}

fn help_requested(argv: &[String]) -> bool {
    argv.first().is_some_and(|arg| arg == "help")
        || argv.iter().any(|arg| arg == "--help" || arg == "-h")
}

fn version_requested(argv: &[String]) -> bool {
    argv.len() == 1 && matches!(argv[0].as_str(), "-V" | "--version" | "version")
}

fn version_text() -> String {
    format!("cubestorcli {}", env!("CUBE_VERSION_FULL"))
}

fn help_text(argv: &[String]) -> &'static str {
    let mut words = Vec::new();
    for arg in argv.iter().map(|arg| arg.as_str()) {
        if matches!(arg, "help" | "--help" | "-h") {
            continue;
        }
        if arg.starts_with('-') {
            break;
        }
        words.push(arg);
    }
    match words.as_slice() {
        [] | ["overlay"] | ["local"] => overview_text(),
        ["create"] | ["overlay", "create"] | ["local", "create"] => CREATE_HELP,
        ["resize"] | ["overlay", "resize"] | ["local", "resize"] => RESIZE_HELP,
        ["import"] | ["overlay", "import"] | ["local", "import"] => IMPORT_HELP,
        ["clone"] | ["overlay", "clone"] | ["local", "clone"] => CLONE_HELP,
        ["sync"] | ["overlay", "sync"] | ["local", "sync"] => SYNC_HELP,
        ["delete"] | ["overlay", "delete"] | ["local", "delete"] => DELETE_HELP,
        ["reclaim"] | ["overlay", "reclaim"] => RECLAIM_HELP,
        ["mark-shared"] | ["overlay", "mark-shared"] | ["local", "mark-shared"] => MARK_SHARED_HELP,
        ["set-local-flags"] | ["overlay", "set-local-flags"] | ["local", "set-local-flags"] => {
            SET_LOCAL_FLAGS_HELP
        }
        ["clear-local-flags"]
        | ["overlay", "clear-local-flags"]
        | ["local", "clear-local-flags"] => CLEAR_LOCAL_FLAGS_HELP,
        ["prepare"] | ["overlay", "prepare"] | ["local", "prepare"] => PREPARE_HELP,
        ["info"] | ["overlay", "info"] | ["local", "info"] => INFO_HELP,
        ["diff"] | ["overlay", "diff"] | ["local", "diff"] => DIFF_HELP,
        ["check"] | ["overlay", "check"] | ["local", "check"] => CHECK_HELP,
        ["list"] | ["overlay", "list"] | ["local", "list"] => LIST_HELP,
        ["list", "volume"] | ["overlay", "list", "volume"] | ["local", "list", "volume"] => {
            LIST_VOLUME_HELP
        }
        ["attach"] => ATTACH_HELP,
        ["detach"] => DETACH_HELP,
        ["devices"] => DEVICES_HELP,
        ["flush"] => FLUSH_HELP,
        ["stats"] => STATS_HELP,
        ["export"] | ["overlay", "export"] | ["local", "export"] => NBD_EXPORT_HELP,
        [name, ..] => die(format!("unknown command '{name}'")),
    }
}

const CREATE_HELP: &str = "\
Usage: cubestorcli create --size SIZE --name NAME

Create a volume. With an overlay config this writes a shared image and a local image.
With a local config this writes one image in --dir.
Cache options initialize the global template and the local header.

  --size SIZE           Volume size. Accepts K/M/G/T.
  --name NAME           Volume name.
  --dir DIR             Shared directory, or the local-backend directory.
  --local-dir DIR       Overlay local directory.
  --priority N          Priority stored in the image. Default 0.
  --type TYPE           temporary (0), snapshot (10), checkpoint (20),
                        template (30), or image (40). Cannot be combined with --priority.
  --block-size BYTES    Power of two, at least 512. Default 4096.
  --journal-size BYTES  Overlay only. Reserves space and sets the journal flag.
  --verify              Store per-page CRC32C checksums (overlay and local).
  --local-cache-policy inherit|writeback|writebehind|writearound
  --local-cache-writebehind-threshold 0|SIZE    Use 0 to inherit.
";

const RESIZE_HELP: &str = "\
Usage: cubestorcli resize --name NAME --size SIZE [--dir DIR]

Grow a volume. Shrinking is not supported. Existing chunk geometry and data
positions remain unchanged; growth beyond the current capacity appends chunks.
";

const IMPORT_HELP: &str = "\
Usage: cubestorcli import --file FILE --name NAME [--node-id ID]

Import a raw file or a complete Cubestor volume as a new volume. Cubestor
sources are detected by magic and must have the FULL flag set. Cache options
set a new global template, never copied from the source. Overlay import also
creates a local image if a local directory is supplied or configured.

  --file FILE           Source raw file or Cubestor volume.
  --name NAME           Volume name.
  --node-id ID          Temporary file suffix only (default unknown; 1-214 bytes,
                        ASCII letters, digits, dots, underscores and hyphens).
  --dir DIR             Shared directory, or the local-backend directory.
  --local-dir DIR       Overlay local directory.
  --priority N          Priority stored in the image. Default 0.
  --type TYPE           temporary (0), snapshot (10), checkpoint (20),
                        template (30), or image (40). Cannot be combined with --priority.
  --block-size BYTES    Power of two, at least 512. Default 4096 for raw
                        sources, or the Cubestor source block size.
  --journal-size BYTES  Overlay only. Reserves space and sets the journal flag.
  --verify              Store per-page CRC32C checksums (overlay and local).
  --local-cache-policy inherit|writeback|writebehind|writearound
  --local-cache-writebehind-threshold 0|SIZE    Use 0 to inherit.
";

const CLONE_HELP: &str = "\
Usage: cubestorcli clone SRC DST

Clone a volume. Overlay clones local and shared. Local clones one image.
Names may be flags or the two trailing arguments.
Omitted cache options copy the parent's global template, not local overrides.
Explicit options set the child's template, including on shared-only clones.

  SRC DST               Source and destination names.
  --src SRC             Source name.
  --dst DST             Destination name.
  --dir DIR             Local-backend directory.
  --local-dir DIR       Overlay local directory.
  --shared-dir DIR      Overlay shared directory.
  --priority N          Priority stored in the clone. Default 0.
  --type TYPE           temporary (0), snapshot (10), checkpoint (20),
                        template (30), or image (40). Cannot be combined with --priority.
  --follow true|false   Let the clone read unmodified pages from its parent.
  --local-cache-policy inherit|writeback|writebehind|writearound
  --local-cache-writebehind-threshold 0|SIZE    Use 0 to inherit.
  --readonly            Mark the cloned local image read-only (rejects device writes,
                        keeps shared-cache read copy-up active).
";

const RECLAIM_HELP: &str = "Usage: cubestorcli reclaim [--level 0|1|2]

Reclaim overlay local images. Level 0 is a dry run and lists candidates from
levels 1 and 2 without deleting. Level 1 deletes local images whose shared
namesake is absent. Level 2 first deletes those orphans, then deletes synced
local images until the high free-space watermark is reached. Local-backend
volumes cannot be reclaimed.

  --level N             0, 1, or 2. Default 2.
  --local-dir DIR       Overlay local directory.
  --shared-dir DIR      Overlay shared directory.
  --reclaim-low MIB     Start level-2 reclaim below this much free space.
  --reclaim-high MIB    Stop level-2 reclaim at this much free space.
";

const SYNC_HELP: &str = "\
Usage: cubestorcli sync --name NAME [--iops N] [--bandwidth RATE]

Publish overlay local changes into the shared image. Repeat --name for more
than one volume. A local volume has no second layer; the command accepts the
rate flags and does not copy data.

  --name NAME           Volume name. May be repeated.
  --local-dir DIR       Overlay local directory.
  --shared-dir DIR      Overlay shared directory.
  --dir DIR             Local-backend directory.
  --iops N              Copy operations per second. Each coalesced range counts
                        as one operation. 0, the default, is unlimited.
                        [cli] sync-iops is the config value. This flag wins.
  --bandwidth RATE      Bytes per second. Accepts K/M/G/T. 0 is unlimited.
                        [cli] sync-bandwidth is the config value. This flag wins.
";

const DELETE_HELP: &str = "\
Usage: cubestorcli delete --name NAME

Delete a volume. Overlay removes the local and shared files. Repeat --name
to delete more than one volume.

  --name NAME           Volume name. May be repeated.
  --dir DIR             Shared directory, or the local-backend directory.
  --local-dir DIR       Overlay local directory.
";

const MARK_SHARED_HELP: &str = "\
Usage: cubestorcli mark-shared {--name NAME | --file FILE}

Turn published local blocks into clean cache copies.

  --name NAME           Volume name. May be repeated with --dir.
  --dir DIR             Directory that holds the image.
  --file FILE           One image path.
";

const SET_LOCAL_FLAGS_HELP: &str = "\
Usage: cubestorcli set-local-flags {--name NAME | --file FILE} [--readonly] [--reclaimable]

Set user local policy flags on an offline local image header.
Only policy flags (--readonly, --reclaimable) are exposed; internal flags
(follow, delta, fallback) cannot be modified manually.
To set --reclaimable, use --local-dir with --name, the overlay prefix
(cubestorcli overlay set-local-flags), or an overlay config.

  --name NAME           Volume name. May be repeated with --local-dir/--dir.
  --local-dir DIR       Overlay local directory (--dir is accepted as an alias).
  --file FILE           One local image path.
  --readonly            Set the READONLY local flag.
  --reclaimable         Set the RECLAIMABLE local flag (requires READONLY; overlay only).
";

const CLEAR_LOCAL_FLAGS_HELP: &str = "\
Usage: cubestorcli clear-local-flags {--name NAME | --file FILE} [--readonly] [--reclaimable]

Clear user local policy flags on an offline local image header.
At least one flag (--readonly or --reclaimable) must be specified.
Clearing --readonly while RECLAIMABLE is set requires also passing --reclaimable.
Clearing both flags does not change SYNCED: device writes remain blocked
and the overlay remains eligible for level-2 reclaim. Clearing READONLY
removes the policy restriction on offline resize.

  --name NAME           Volume name. May be repeated with --local-dir/--dir.
  --local-dir DIR       Overlay local directory (--dir is accepted as an alias).
  --file FILE           One local image path.
  --readonly            Clear the READONLY local flag.
  --reclaimable         Clear the RECLAIMABLE local flag.
";

const PREPARE_HELP: &str = "\
Usage: cubestorcli prepare --name NAME

Materialize an overlay local image from shared. Omitted cache options copy
the global template. Explicit inherit or 0 uses the daemon for that field.
On an existing local image, supplied cache options must match and requested
flags must already be set. A mismatch fails without changing the header.
Local backend prepare accepts --local-block-remap for compatibility but
rejects cache options, --readonly and --reclaimable.

  --name NAME                   Volume name. May be repeated.
  --local-dir DIR               Overlay local directory.
  --shared-dir DIR              Overlay shared directory.
  --readonly                    Set READONLY on creation or require it on reuse.
  --reclaimable                 Set or require RECLAIMABLE (requires --readonly).
  --local-block-remap[=BOOL]    Enable/disable local-block-remap on new local images (default true).
  --local-cache-policy inherit|writeback|writebehind|writearound
  --local-cache-writebehind-threshold 0|SIZE    Use 0 to inherit.
";

const INFO_HELP: &str = "\
Usage: cubestorcli info --name NAME [--size]

Print image headers and block-map counts. Overlay prints local and shared.
--dir selects one file. --size prints only the virtual size.

  --name NAME           Volume name.
  --dir DIR             One image directory.
  --size                Print one virtual_size and nothing else.
";

const DIFF_HELP: &str = "\
Usage: cubestorcli diff LEFT RIGHT
       cubestorcli diff --name NAME

Compare two files, or one overlay volume's local and shared images.
Exit 0 means the same logical data. Exit 1 means they differ. Exit >1 (errno) on error.

  LEFT RIGHT            Two paths or volume names.
  --name NAME           Compare this overlay volume. --layer is the same flag.
  --local-dir DIR       Overlay local directory.
  --shared-dir DIR      Overlay shared directory.
";

const CHECK_HELP: &str = "\
Usage: cubestorcli check [--fix] {--name NAME | --file FILE}

Check image metadata. Exit 0 is clean or fully repaired, 1 is a report, and
2 is unrecoverable. Command errors print a diagnostic to stderr with no stdout
report and exit with a Linux errno; because EPERM (1) and ENOENT (2) overlap
check result codes, inspect stdout/stderr rather than the exit code alone to
distinguish command failures from check findings. --fix rewrites only
repairable damage and refuses a volume that is mapped or locked.
Single-file checks preserve READONLY + RECLAIMABLE unless the local backend
is explicit (local check or local config). RECLAIMABLE alone is invalid.

  --name NAME           Volume selected by the config or by the directory flags.
  --file FILE           One image path.
  --dir DIR             One image directory.
  --local-dir DIR       Overlay local directory.
  --shared-dir DIR      Overlay shared directory.
  --fix                 Repair what can be repaired.
";

const LIST_HELP: &str = "\
Usage: cubestorcli list COMMAND

  volume                List volume names in the configured directories.

cubestorcli list COMMAND --help prints that command's options.
";

const LIST_VOLUME_HELP: &str = "\
Usage: cubestorcli list volume

List volume names in the configured directories. A local backend lists its
directory. Overlay combines local and shared, and the local size wins when
both contain the same name. Directories come from --config. This command
does not talk to the daemon.

  --dir DIR             List one directory.
  --local-dir DIR       Overlay local directory.
  --shared-dir DIR      Overlay shared directory.
";

const ATTACH_HELP: &str = "\
Usage: cubestorcli attach --name NAME

Connect a volume through the frontend selected by --config or --frontend.

NBD:
  --name NAME           Export name.
  --listen ADDR:PORT    Daemon TCP address. Default is the NBD listen address in --config.
  --control ENDPOINT    Daemon Unix control socket for --reclaimable. Defaults to config or <control-dir>/<ip>-<port>.ctl.
  --device PATH         /dev/nbdN. Omitted picks a free device.
  --timeout SEC         Kernel timeout.
  --blocksize BYTES     Kernel logical block size.
  --readonly            Attach read-only.
  --reclaimable         Mark the attached overlay volume READONLY | RECLAIMABLE via the daemon control socket (requires --readonly).
  --io-queues N         Number of NBD connections per device (1..=128; default from config, else 4; capped at runtime to min(online CPUs, threads)). --nr-io-queues is the same flag.

NVMe:
  --name NAME           Namespace name.
  --listen ADDR:PORT    Discovery address. Default comes from the config.
  --control ENDPOINT    Daemon Unix control socket for --reclaimable. Defaults to config or <control-dir>/<ip>-<port>.ctl.
  --readonly            Connect read-only.
  --reclaimable         Mark the attached overlay volume READONLY | RECLAIMABLE via the daemon control socket (requires --readonly).
  --reconnect-delay SEC
  --ctrl-loss-tmo SEC
  --keep-alive-tmo SEC  NVMe keep-alive timeout in seconds (default 120).
  --io-queues N         Number of I/O queues (1..=128; default from config, else 4; capped at runtime to min(online CPUs, threads)). --nr-io-queues is the same flag.

ublk:
  --name NAME           Export name.
  --listen ADDR:PORT    Daemon ublk control address (default 127.0.0.1:10810).
  --control ENDPOINT    Daemon Unix control socket for --reclaimable. Defaults to config or <control-dir>/<ip>-<port>.ctl.
  --device PATH         /dev/ublkbN. Omitted lets the kernel pick a free device id.
  --readonly            Attach read-only.
  --reclaimable         Mark the attached overlay volume READONLY | RECLAIMABLE via the daemon control socket (requires --readonly).
  --io-queues N         Number of hardware queues (1..=128; default from config, else 4; capped at runtime to min(online CPUs, threads)). --nr-io-queues is the same flag.
  --queue-depth N       Queue depth per hardware queue (default 16).
";

const DETACH_HELP: &str = "\
Usage: cubestorcli detach {--all | --device PATH | --name NAME}

Disconnect a kernel device and wait until the daemon releases it.
A device path selects the handler: /dev/nbdN uses NBD, /dev/nvmeXnY uses
NVMe, and /dev/ublkbN uses ublk. --name and --all cover all active frontends
unless --listen pins a specific daemon.
Detach waits for dirty device pages to be written back via sync_file_range.
It skips read-only devices during writeback and does not call device fsync.
For local durability, stop writers and run flush --device PATH first.

  --all                 Detach matching NBD, NVMe, and ublk devices.
  --device PATH         One NBD, NVMe, or ublk device. May be repeated.
  --name NAME           Export or namespace name.
  --local-dir DIR       Hint used while finding the daemon.
  --listen ADDR:PORT    Daemon address. Default is the listen address in --config.
  --export NAME         NBD only, with one --device.
";

const DEVICES_HELP: &str = "\
Usage: cubestorcli devices

List cubestor kernel devices. NBD lines are devices bound to the daemon
socket from --config. NVMe lines are connected cubestor namespaces.
When the configured frontend is NVMe and there is no NBD socket, only
NVMe is listed. The command takes no options.
";

const FLUSH_HELP: &str = "\
Usage: cubestorcli flush --device PATH [--light]

Flush a kernel block device.
Without --device, NBD flushes one export through the listen address in --config.

  --device PATH         Block device.
  --light               Wait for device writeback. On Cubestor devices, check
                        write errors over Unix control. In Emergency, fsync
                        the device once and check for write errors again.
  --listen ADDR:PORT    NBD TCP address, with --name. Default is the listen address in --config.
  --name NAME           NBD export name for a socket flush.
";

const STATS_HELP: &str = "\
Usage: cubestorcli stats {--unix PATH | --listen ADDR:PORT} [options]

Read live counters from the daemon control socket. Without --unix or
--listen, the address is the control socket from --config. One run prints
cumulative tables. An interval prints that table once, then one rate table
per sample. Counters stay at zero unless cubestord was started with metrics.

With --perf, prints a per-worker I/O stage latency breakdown (p50/p90/p99
in microseconds). Stage profiling is off by default and can be toggled at
runtime via --perf-on / --perf-off or started with cubestord --perf.

  --unix PATH, -U PATH  Control socket.
  --listen ADDR:PORT    Control TCP address.
  --export NAME         One volume (volume stats view only).
  --interval SEC        Sample period. --watch is the same flag.
  --count N             Stop after N tables. Greater than 1 needs --interval.
  --source NAME         all, frontend, backend, or nbd. Default all.
  --timestamp           Print the local time on a one-shot table too.
  --perf                Show per-worker I/O stage p50/p90/p99 latency table.
  --perf-on             Enable daemon stage-level perf collection at runtime.
  --perf-off            Disable daemon stage-level perf collection at runtime.
  --perf-reset          Reset daemon stage-level perf histograms.
  --op NAME             Filter --perf by op: all, read, write, flush, or other.
  --all-stages          Always show all stage columns (including throttle).
";

const NBD_EXPORT_HELP: &str = "\
Usage: cubestorcli export NAME DEST

Copy a volume by reading the image files. The command does not use NBD or
NVMe. Overlay reads local, then shared, then a follow parent.
Stop writers for the entire export. The cubestor format rejects writable
device mappings and sources marked WRITE_ERROR_SEEN. Raw remains available
for recovery.

  NAME                  Volume name. --name NAME is the same.
  DEST                  Destination file. It must not already exist.
  --format raw|cubestor Destination format. Default raw. raw keeps zero pages
                        as holes; cubestor writes a complete standalone volume.
  --name NAME           Volume name.
  --dir DIR             Shared directory, or the local-backend directory.
  --local-dir DIR       Overlay local directory.
  --shared-dir DIR      Overlay shared directory.
  --follow true|false   Read unmodified follow pages from the parent.
                        Default is the config value, or true.
";

fn local_usage() {
    usage();
}

fn cmd_local(args: &[String]) {
    require_backend("local");
    if args.is_empty() {
        if ERROR_FORMAT_JSON.load(Ordering::Relaxed) {
            die_coded(
                ErrorCode::InvalidArgument,
                libc::EINVAL,
                "local requires a subcommand",
            );
        }
        local_usage();
        process::exit(libc::EINVAL);
    }
    match args[0].as_str() {
        "create" => cmd_local_create(&args[1..]),
        "resize" => cmd_local_resize(&args[1..]),
        "import" => cmd_import(&args[1..], false),
        "clone" => cmd_local_clone(&args[1..]),
        "sync" => cmd_local_sync(&args[1..]),
        "prepare" => cmd_prepare(&args[1..], false),
        "info" => cmd_info_one(&args[1..], DirFamily::Local),
        "check" => cmd_check(&args[1..], Some("local")),
        "mark-shared" => cmd_mark_shared(&args[1..], DirFamily::Local),
        "set-local-flags" => cmd_update_local_flags(&args[1..], Some("local"), false),
        "clear-local-flags" => cmd_update_local_flags(&args[1..], Some("local"), true),
        "delete" => cmd_local_delete(&args[1..]),
        "export" => cmd_export(&args[1..], false),
        "list" => dispatch_list(&args[1..]),
        "reclaim" => die("reclaim is only supported by the overlay backend"),
        other => die(format!("unknown local command '{other}'")),
    }
}

fn need_flag<'a>(args: &'a [String], i: &mut usize) -> &'a str {
    need(args, i)
}

fn cmd_local_create(args: &[String]) {
    let mut dir = None;
    let mut name = None;
    let mut size = None;
    let mut priority_arg: Option<u32> = None;
    let mut type_arg: Option<&str> = None;
    let mut block_size = CUBESTOR_BLOCK_SIZE;
    let mut verify = false;
    let mut cache = LocalCacheOptions::default();
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--dir" => dir = Some(need_flag(args, &mut i)),
            "--name" => name = Some(need_flag(args, &mut i)),
            "--size" => size = Some(need_flag(args, &mut i)),
            "--priority" => priority_arg = Some(parse_priority(need_flag(args, &mut i))),
            "--type" => type_arg = Some(need_flag(args, &mut i)),
            "--block-size" => block_size = parse_block_size(need_flag(args, &mut i)),
            "--verify" => verify = true,
            _ if parse_cache_option(args, &mut i, &mut cache) => {}
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    let priority = resolve_volume_priority(priority_arg, type_arg);
    let dir = pick(dir, default_create_dir(DirFamily::Local));
    let (Some(dir), Some(name), Some(size)) = (dir, name, size) else {
        die("local create needs --dir, --name, and --size");
    };
    let bytes = parse_size(size).unwrap_or_else(|e| die_error(e));
    cubestor::backend::local::create_with_cache(
        Path::new(dir),
        name,
        bytes,
        priority,
        block_size,
        verify,
        cache,
    )
    .unwrap_or_else(|e| die_error(e));
}

fn cmd_local_resize(args: &[String]) {
    let mut dir = None;
    let mut name = None;
    let mut size = None;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--dir" => dir = Some(need_flag(args, &mut i)),
            "--name" => name = Some(need_flag(args, &mut i)),
            "--size" => size = Some(need_flag(args, &mut i)),
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    let dir = pick(dir, default_local_backend_dir());
    let (Some(dir), Some(name), Some(size)) = (dir, name, size) else {
        die("local resize needs --dir, --name, and --size");
    };
    check_valid_name(name);
    let bytes = parse_size(size).unwrap_or_else(|e| die_error(e));
    if export_name_mapped(name, &[dir]) {
        die_coded(
            ErrorCode::VolumeMapped,
            libc::EBUSY,
            format!("{name} is mapped to a device"),
        );
    }
    cubestor::backend::local::resize(Path::new(dir), name, bytes).unwrap_or_else(|e| die_error(e));
}

fn cmd_local_clone(args: &[String]) {
    let mut dir = None;
    let mut src = None;
    let mut dst = None;
    let mut priority_arg: Option<u32> = None;
    let mut type_arg: Option<&str> = None;
    let mut follow = false;
    let mut cache = LocalCacheOptions::default();
    let mut readonly = false;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--dir" => dir = Some(need_flag(args, &mut i)),
            "--priority" => priority_arg = Some(parse_priority(need_flag(args, &mut i))),
            "--type" => type_arg = Some(need_flag(args, &mut i)),
            "--follow" => follow = parse_follow(need_flag(args, &mut i)),
            "--readonly" => readonly = true,
            _ if parse_cache_option(args, &mut i, &mut cache) => {}
            s if !s.starts_with('-') => {
                if src.is_none() {
                    src = Some(s);
                } else if dst.is_none() {
                    dst = Some(s);
                } else {
                    die("too many file names for clone");
                }
            }
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    let priority = resolve_volume_priority(priority_arg, type_arg);
    let dir = pick(dir, default_local_backend_dir());
    let (Some(dir), Some(src), Some(dst)) = (dir, src, dst) else {
        die("local clone needs --dir SRC DST");
    };
    cubestor::backend::local::clone_with_cache(
        Path::new(dir),
        src,
        dst,
        priority,
        follow,
        cache,
        readonly,
    )
    .unwrap_or_else(|e| die_error(e));
}

fn cmd_local_sync(args: &[String]) {
    let mut dir = None;
    let mut name = None;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--dir" => dir = Some(need_flag(args, &mut i)),
            "--name" => name = Some(need_flag(args, &mut i)),
            // Local images have no second layer to publish. Accept the overlay
            // rate flags so one command line works for either backend.
            "--iops" => {
                let _ = parse_sync_iops(need_flag(args, &mut i));
            }
            "--bandwidth" => {
                let _ = need_flag(args, &mut i);
            }
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    let dir = pick(
        dir,
        name.and_then(|n| default_named_dir(n, DirFamily::Local)),
    );
    let (Some(dir), Some(name)) = (dir, name) else {
        die("local sync needs --dir and --name");
    };
    check_valid_name(name);
    let path = path_join_str(dir, name);
    let fd = open_path(Path::new(&path), libc::O_RDONLY | libc::O_CLOEXEC, 0)
        .unwrap_or_else(|e| die_io_volume(Path::new(dir), format!("open {path}"), e));
    load_publishable_info(fd.as_raw_fd(), &path);
    drop(fd);
    say!("synced {name}");
}

fn cmd_local_delete(args: &[String]) {
    let mut dir = None;
    let mut name = None;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--dir" => dir = Some(need_flag(args, &mut i)),
            "--name" => name = Some(need_flag(args, &mut i)),
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    let dir = pick(
        dir,
        name.and_then(|n| default_named_dir(n, DirFamily::Local)),
    );
    let (Some(dir), Some(name)) = (dir, name) else {
        die("local delete needs --dir and --name");
    };
    check_valid_name(name);
    if export_name_mapped(name, &[dir]) {
        die_coded(
            ErrorCode::VolumeMapped,
            libc::EBUSY,
            format!("{name} is mapped to a device"),
        );
    }
    cubestor::backend::local::delete(Path::new(dir), name).unwrap_or_else(|e| die_error(e));
}

fn dispatch_list(args: &[String]) {
    let args = match args.first().map(String::as_str) {
        Some("volume") => &args[1..],
        Some(name) => die(format!("unknown list command '{name}'")),
        None => die("list needs a subcommand; see `cubestorcli list --help`"),
    };
    cmd_volume_list(args);
}

fn cmd_volume_list(args: &[String]) {
    let mut dir: Option<&str> = None;
    let mut local_dir: Option<&str> = None;
    let mut shared_dir: Option<&str> = None;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--dir" => dir = Some(need(args, &mut i)),
            "--local-dir" => local_dir = Some(need(args, &mut i)),
            "--shared-dir" => shared_dir = Some(need(args, &mut i)),
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    if dir.is_some() && (local_dir.is_some() || shared_dir.is_some()) {
        die("list --dir reads one directory");
    }
    if let Some(dir) = dir {
        print_volume_list(&[dir.to_string()]);
        return;
    }
    match configured_backend() {
        Some("local") => {
            let Some(dir) = default_local_backend_dir() else {
                die("list needs --dir");
            };
            print_volume_list(&[dir.to_string()]);
        }
        Some("overlay") => {
            let local_dir = pick(local_dir, default_local());
            let Some(local_dir) = local_dir else {
                die("list needs --local-dir and --shared-dir");
            };
            match resolve_shared(shared_dir) {
                Some(SharedEnd::Directory(shared_dir)) => {
                    print_volume_list(&[shared_dir, local_dir.to_string()]);
                }
                Some(SharedEnd::Store(store, _)) => {
                    print_store_list(store.as_ref(), local_dir);
                }
                None => die("list needs --local-dir and --shared-dir"),
            }
        }
        _ => {
            if local_dir.is_some() || shared_dir.is_some() {
                let mut dirs = Vec::new();
                if let Some(dir) = shared_dir {
                    dirs.push(dir.to_string());
                }
                if let Some(dir) = local_dir {
                    dirs.push(dir.to_string());
                }
                print_volume_list(&dirs);
            } else {
                die("list needs --dir");
            }
        }
    }
}

fn print_store_list(store: &dyn SharedStore, local_dir: &str) {
    let mut rows = BTreeMap::<String, u64>::new();
    let names = store
        .list_volumes()
        .unwrap_or_else(|error| die_errno(error.errno, format!("list shared: {error}")));
    for name in names {
        let size = match store.open_volume(&name, false) {
            Ok(volume) => read_volume_header(volume.as_ref())
                .map(|info| info.virtual_size)
                .unwrap_or(0),
            Err(_) => 0,
        };
        rows.insert(name, size);
    }
    let listed = cubestor::backend::local::list(Path::new(local_dir))
        .unwrap_or_else(|error| die_error(error));
    for (name, size) in listed {
        rows.insert(name, size);
    }
    for (name, size) in rows {
        println!("{name} size {size}");
    }
}

fn print_volume_list(dirs: &[String]) {
    let mut rows = BTreeMap::<String, u64>::new();
    for dir in dirs {
        let listed =
            cubestor::backend::local::list(Path::new(dir)).unwrap_or_else(|err| die_error(err));
        for (name, size) in listed {
            rows.insert(name, size);
        }
    }
    for (name, size) in rows {
        println!("{name} size {size}");
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum StatsSource {
    All,
    Frontend,
    Backend,
    Nbd,
}

fn cmd_stats(args: &[String]) {
    let mut unix = None;
    let mut listen = None;
    let mut export = None;
    let mut interval = None;
    let mut count = None;
    let mut source = None;
    let mut timestamp = false;
    let mut perf_view = false;
    let mut perf_on = false;
    let mut perf_off = false;
    let mut perf_reset = false;
    let mut op_filter: Option<&str> = None;
    let mut all_stages = false;
    let mut i = 0;
    while i < args.len() {
        match args[i].as_str() {
            "--unix" | "-U" => unix = Some(need(args, &mut i)),
            "--listen" => listen = Some(need(args, &mut i)),
            "--export" => export = Some(need(args, &mut i)),
            "--watch" | "--interval" => {
                if interval.is_some() {
                    die("stats interval was given twice");
                }
                interval = Some(need(args, &mut i));
            }
            "--count" => count = Some(need(args, &mut i)),
            "--source" => source = Some(parse_stats_source(need(args, &mut i))),
            "--timestamp" => timestamp = true,
            "--perf" => perf_view = true,
            "--perf-on" => perf_on = true,
            "--perf-off" => perf_off = true,
            "--perf-reset" => perf_reset = true,
            "--op" => op_filter = Some(need(args, &mut i)),
            "--all-stages" => all_stages = true,
            other => die(format!("unknown option '{other}'")),
        }
        i += 1;
    }
    if unix.is_some() && listen.is_some() {
        die("--unix and --listen are mutually exclusive");
    }
    if perf_on && perf_off {
        die("--perf-on and --perf-off are mutually exclusive");
    }
    if let Some(op) = op_filter {
        if !perf_view {
            die("stats --op requires --perf");
        }
        if op != "all" && cubestor::perf::OpKind::parse(op).is_none() {
            die(format!(
                "stats --op must be all, read, write, flush, or other, not '{op}'"
            ));
        }
    }
    if all_stages && !perf_view {
        die("stats --all-stages requires --perf");
    }
    if perf_view && export.is_some() {
        die("stats --perf cannot be combined with --export");
    }
    if perf_view && source.is_some() {
        die("stats --perf cannot be combined with --source");
    }
    let perf_control_only = !perf_view && (perf_on || perf_off || perf_reset);
    if perf_control_only
        && (interval.is_some()
            || count.is_some()
            || timestamp
            || export.is_some()
            || source.is_some())
    {
        die(
            "stats --perf-on/--perf-off/--perf-reset without --perf cannot be combined with --interval, --count, --timestamp, --export, or --source",
        );
    }
    let unix = pick(unix.or(listen), default_control())
        .unwrap_or_else(|| die("stats needs --unix or --listen"));

    if perf_on {
        let _ = fetch_control(unix, "PERF ON\n");
        if !perf_view {
            say!("perf enabled");
        }
    }
    if perf_off {
        let _ = fetch_control(unix, "PERF OFF\n");
        if !perf_view {
            say!("perf disabled");
        }
    }
    if perf_reset {
        let _ = fetch_control(unix, "PERF RESET\n");
        if !perf_view {
            say!("perf reset");
        }
    }
    if !perf_view && (perf_on || perf_off || perf_reset) {
        return;
    }

    let interval = match interval {
        None => None,
        Some(raw) => {
            let secs: f64 = raw
                .parse()
                .unwrap_or_else(|_| die("stats interval must be a positive number of seconds"));
            if !secs.is_finite() || secs <= 0.0 {
                die("stats interval must be a positive number of seconds");
            }
            Some(secs)
        }
    };
    let count = match count {
        None => None,
        Some(raw) => {
            let n: u64 = raw
                .parse()
                .unwrap_or_else(|_| die("stats count must be a positive integer"));
            if n == 0 {
                die("stats count must be a positive integer");
            }
            if n > 1 && interval.is_none() {
                die("stats --count greater than 1 needs --interval");
            }
            Some(n)
        }
    };

    if perf_view {
        let op_name = op_filter.unwrap_or("all");
        let cmd = if op_name == "all" {
            "PERF\n".to_string()
        } else {
            format!("PERF {op_name}\n")
        };
        let mut previous: Option<(PerfSample, std::time::Instant)> = None;
        let mut reports = 0u64;
        loop {
            let text = fetch_control(unix, &cmd);
            let sample = parse_perf_sample(&text);
            let (prev, elapsed) = match &previous {
                None => (None, 0.0),
                Some((prev, at)) => (Some(prev), at.elapsed().as_secs_f64().max(0.001)),
            };
            let stamp = if timestamp || interval.is_some() {
                Some(local_hms())
            } else {
                None
            };
            print!(
                "{}",
                render_perf_table(
                    &sample,
                    prev,
                    elapsed,
                    op_name,
                    all_stages,
                    reports == 0,
                    stamp.as_deref(),
                )
            );
            let _ = std::io::Write::flush(&mut std::io::stdout());
            reports += 1;
            if count == Some(reports) || interval.is_none() {
                return;
            }
            previous = Some((sample, std::time::Instant::now()));
            thread::sleep(Duration::from_secs_f64(interval.unwrap()));
        }
    }

    let source = source.unwrap_or(StatsSource::All);
    let mut previous: Option<(Sample, std::time::Instant)> = None;
    let mut reports = 0u64;
    loop {
        let text = fetch_stats(unix, export);
        let sample = parse_sample(&text);
        let (prev, elapsed) = match &previous {
            None => (None, 0.0),
            Some((prev, at)) => (Some(prev), at.elapsed().as_secs_f64().max(0.001)),
        };
        let stamp = if timestamp || interval.is_some() {
            Some(local_hms())
        } else {
            None
        };
        print!(
            "{}",
            render_stats(&sample, prev, elapsed, source, stamp.as_deref())
        );
        let _ = std::io::Write::flush(&mut std::io::stdout());
        reports += 1;
        if count == Some(reports) || interval.is_none() {
            return;
        }
        previous = Some((sample, std::time::Instant::now()));
        thread::sleep(Duration::from_secs_f64(interval.unwrap()));
    }
}

// Parse only the leading fields. A message or volume name may itself contain
// "code=" or "errno=". Unknown wire names still carry a useful errno.
fn parse_control_error(line: &str) -> Option<CliFailure> {
    let (code, rest) = if let Some(fields) = line.strip_prefix("code=") {
        let (name, rest) = fields.split_once(' ')?;
        if name.is_empty()
            || !name
                .bytes()
                .all(|b| b.is_ascii_uppercase() || b.is_ascii_digit() || b == b'_')
        {
            return None;
        }
        (ErrorCode::from_wire_name(name), rest)
    } else {
        (None, line)
    };
    let (number, message) = rest.strip_prefix("errno=")?.split_once(' ')?;
    let errno = number.parse::<i32>().ok()?;
    (errno > 0).then(|| (code, errno, message.trim().to_string()))
}

fn validate_control_response(unix: &str, text: &str) -> Result<(), CliFailure> {
    if let Some(rest) = text.strip_prefix("error ") {
        let line = rest.trim();
        return Err(
            parse_control_error(line).unwrap_or_else(|| (None, libc::EIO, line.to_string()))
        );
    }
    if !text.starts_with("ok\n") {
        return Err((
            None,
            libc::EPROTO,
            format!("{unix}: not a cubestor control socket"),
        ));
    }
    if !text.ends_with("\nend\n") {
        return Err((
            None,
            libc::EPROTO,
            format!("{unix}: truncated control response"),
        ));
    }
    Ok(())
}

fn try_fetch_control(unix: &str, cmd: &str) -> Result<String, CliFailure> {
    let sock = try_connect_endpoint(unix).map_err(|(c, e, m)| (Some(c), e, m))?;
    exchange_control(sock, unix, cmd)
}

fn control_io_error(ctx: String, err: &io::Error) -> (i32, String) {
    // Blocking Linux sockets report SO_RCVTIMEO/SO_SNDTIMEO as EAGAIN.
    if err.kind() == io::ErrorKind::WouldBlock {
        return (libc::ETIMEDOUT, format!("{ctx}: timed out"));
    }
    format_io_error(ctx, err)
}

fn exchange_control(mut sock: IoStream, unix: &str, cmd: &str) -> Result<String, CliFailure> {
    let write_err = sock.write_all(cmd.as_bytes()).err();
    if let Some(ref e) = write_err {
        if !matches!(
            e.kind(),
            io::ErrorKind::BrokenPipe | io::ErrorKind::ConnectionReset
        ) {
            let (errno, msg) = control_io_error(format!("write {unix}"), e);
            return Err((None, errno, msg));
        }
    }
    let mut text = String::new();
    if let Err(e) = sock.read_to_string(&mut text) {
        // If the server sent an explicit `error ...` reply (e.g. `reject_busy`)
        // and closed the socket before the client finished writing, a late TCP
        // RST can surface as ECONNRESET after the error line was buffered.
        if !text.starts_with("error ") || !text.contains('\n') {
            let (ctx, err) = match write_err.as_ref() {
                Some(we) => (format!("write {unix}"), we),
                None => (format!("read {unix}"), &e),
            };
            let (errno, msg) = control_io_error(ctx, err);
            return Err((None, errno, msg));
        }
    } else if text.is_empty() {
        if let Some(ref e) = write_err {
            let (errno, msg) = control_io_error(format!("write {unix}"), e);
            return Err((None, errno, msg));
        }
    }
    validate_control_response(unix, &text)?;
    Ok(text)
}

fn fetch_control(unix: &str, cmd: &str) -> String {
    try_fetch_control(unix, cmd).unwrap_or_else(|(code, errno, msg)| match code {
        Some(code) => die_coded(code, errno, msg),
        None => die_errno(errno, msg),
    })
}

struct PerfStageSample {
    count: u64,
    buckets: [u64; cubestor::perf::HIST_BUCKETS],
}

impl Default for PerfStageSample {
    fn default() -> Self {
        Self {
            count: 0,
            buckets: [0u64; cubestor::perf::HIST_BUCKETS],
        }
    }
}

impl PerfStageSample {
    fn add_assign(&mut self, other: &Self) {
        self.count = self.count.saturating_add(other.count);
        for (dst, &src) in self.buckets.iter_mut().zip(other.buckets.iter()) {
            *dst = dst.saturating_add(src);
        }
    }

    fn delta_from(&self, prev: Option<&Self>) -> Self {
        let Some(prev) = prev else {
            return Self {
                count: self.count,
                buckets: self.buckets,
            };
        };
        let mut out = Self {
            count: self.count.saturating_sub(prev.count),
            buckets: [0u64; cubestor::perf::HIST_BUCKETS],
        };
        for (i, dst) in out.buckets.iter_mut().enumerate() {
            *dst = self.buckets[i].saturating_sub(prev.buckets[i]);
        }
        out
    }
}

struct PerfWorkerSample {
    name: String,
    stages: [PerfStageSample; cubestor::perf::STAGE_COUNT],
}

struct PerfSample {
    enabled: bool,
    workers: Vec<PerfWorkerSample>,
}

fn stage_index_by_name(name: &str) -> Option<usize> {
    cubestor::perf::STAGE_NAMES.iter().position(|&s| s == name)
}

fn parse_perf_sample(text: &str) -> PerfSample {
    let mut enabled = false;
    let mut workers: Vec<PerfWorkerSample> = Vec::new();
    for line in text.lines() {
        if line == "ok" || line == "end" || line.is_empty() {
            continue;
        }
        if let Some(val) = line.strip_prefix("enabled ") {
            enabled = val.trim() == "1";
            continue;
        }
        if let Some(name) = line.strip_prefix("worker ") {
            workers.push(PerfWorkerSample {
                name: name.trim().to_string(),
                stages: std::array::from_fn(|_| PerfStageSample::default()),
            });
            continue;
        }
        if let Some(rest) = line.strip_prefix("stage ") {
            let Some(worker) = workers.last_mut() else {
                continue;
            };
            let mut parts = rest.split_whitespace();
            let Some(stage_name) = parts.next() else {
                continue;
            };
            let Some(stage_idx) = stage_index_by_name(stage_name) else {
                continue;
            };
            let stage = &mut worker.stages[stage_idx];
            for field in parts {
                if let Some(c) = field.strip_prefix("count=") {
                    if let Ok(n) = c.parse::<u64>() {
                        stage.count = stage.count.saturating_add(n);
                    }
                } else if let Some(bins) = field.strip_prefix("bins=") {
                    for pair in bins.split(',') {
                        if let Some((idx_s, cnt_s)) = pair.split_once(':') {
                            if let (Ok(idx), Ok(cnt)) =
                                (idx_s.parse::<usize>(), cnt_s.parse::<u64>())
                            {
                                if idx < cubestor::perf::HIST_BUCKETS {
                                    stage.buckets[idx] = stage.buckets[idx].saturating_add(cnt);
                                }
                            }
                        }
                    }
                }
            }
        }
    }
    PerfSample { enabled, workers }
}

fn format_latency_compact(ns: u64) -> String {
    let us = ns as f64 / 1_000.0;
    if us < 10.0 {
        format!("{us:.1}")
    } else if us < 1_000.0 {
        format!("{us:.0}")
    } else {
        let ms = us / 1_000.0;
        if ms < 10.0 {
            format!("{ms:.1}m")
        } else if ms < 1_000.0 {
            format!("{ms:.0}m")
        } else {
            let s = ms / 1_000.0;
            if s < 10.0 {
                format!("{s:.1}s")
            } else {
                format!("{s:.0}s")
            }
        }
    }
}

fn format_stage_percentiles(stage: &PerfStageSample) -> String {
    let Some(p50) = cubestor::perf::percentile_ns(&stage.buckets, 50.0) else {
        return "-".to_string();
    };
    let p90 = cubestor::perf::percentile_ns(&stage.buckets, 90.0).unwrap_or(p50);
    let p99 = cubestor::perf::percentile_ns(&stage.buckets, 99.0).unwrap_or(p90);
    format!(
        "{}/{}/{}",
        format_latency_compact(p50),
        format_latency_compact(p90),
        format_latency_compact(p99)
    )
}

fn stage_legend_line(stage: cubestor::perf::Stage) -> &'static str {
    use cubestor::perf::Stage;
    match stage {
        Stage::Proto => {
            "  proto    frontend recv/send & user_copy (NBD/NVMe socket I/O, ublk copy)\n"
        }
        Stage::Lock => "  lock     waiting for page_locks / volume RwLock\n",
        Stage::Meta => "  meta     local map/alloc/delta lookup, block allocation, CRC\n",
        Stage::Local => "  local    local image data pread/pwrite/fallocate\n",
        Stage::Shared => "  shared   shared store/plugin read, shared meta load\n",
        Stage::Copyup => "  copyup   shared-cache write-back into local image on read miss\n",
        Stage::Flush => "  flush    metadata persist + local fdatasync (FLUSH / FUA)\n",
        Stage::Throttle => {
            "  throttle rate-limit defer wait (shown when triggered or with --all-stages)\n"
        }
        Stage::Total => "  total    end-to-end request latency on worker\n",
    }
}

fn render_perf_table(
    sample: &PerfSample,
    prev: Option<&PerfSample>,
    elapsed: f64,
    op_name: &str,
    all_stages: bool,
    show_legend: bool,
    timestamp: Option<&str>,
) -> String {
    use cubestor::perf::{Stage, ALL_STAGES, STAGE_COUNT};

    let mut worker_deltas: Vec<(String, [PerfStageSample; STAGE_COUNT])> =
        Vec::with_capacity(sample.workers.len());
    let mut totals: [PerfStageSample; STAGE_COUNT] =
        std::array::from_fn(|_| PerfStageSample::default());

    for w in &sample.workers {
        let old_w = prev.and_then(|p| p.workers.iter().find(|pw| pw.name == w.name));
        let stages: [PerfStageSample; STAGE_COUNT] = std::array::from_fn(|idx| {
            let d = w.stages[idx].delta_from(old_w.map(|ow| &ow.stages[idx]));
            totals[idx].add_assign(&d);
            d
        });
        worker_deltas.push((w.name.clone(), stages));
    }

    let show_throttle = all_stages || totals[Stage::Throttle.index()].count > 0;
    let stages: Vec<Stage> = ALL_STAGES
        .iter()
        .copied()
        .filter(|&s| s != Stage::Throttle || show_throttle)
        .collect();

    let mut out = String::new();
    if show_legend {
        out.push_str(
            "Perf latency (us): p50/p90/p99 per stage ('-' = not triggered; 'm' = ms, 's' = s)\n",
        );
        for &s in &ALL_STAGES {
            out.push_str(stage_legend_line(s));
        }
        if !sample.enabled {
            out.push_str(
                "Note: perf collection is OFF (enable with: cubestorcli stats --perf-on)\n",
            );
        }
        out.push('\n');
    }

    if let Some(stamp) = timestamp {
        out.push_str(stamp);
        out.push_str("  ");
    }
    out.push_str("perf  op=");
    out.push_str(op_name);
    if prev.is_some() {
        out.push_str(&format!("  interval {elapsed:.3}s\n"));
    } else {
        out.push_str("  cumulative\n");
    }

    if worker_deltas.is_empty() {
        out.push_str("(no worker threads registered)\n\n");
        return out;
    }

    let rate = prev.is_some();
    let secs = elapsed.max(0.001);
    let mut headers: Vec<String> = Vec::with_capacity(2 + stages.len());
    headers.push("WORKER".to_string());
    headers.push(if rate { "iops" } else { "ops" }.to_string());
    for &s in &stages {
        headers.push(s.name().to_string());
    }

    let mut rows: Vec<Vec<String>> = Vec::with_capacity(worker_deltas.len() + 1);
    for (name, st) in &worker_deltas {
        let mut cells = Vec::with_capacity(headers.len());
        cells.push(name.clone());
        let ops = st[Stage::Total.index()].count;
        cells.push(if rate {
            format!("{:.1}", ops as f64 / secs)
        } else {
            ops.to_string()
        });
        for &s in &stages {
            cells.push(format_stage_percentiles(&st[s.index()]));
        }
        rows.push(cells);
    }

    let mut all_cells = Vec::with_capacity(headers.len());
    all_cells.push("ALL".to_string());
    let total_ops = totals[Stage::Total.index()].count;
    all_cells.push(if rate {
        format!("{:.1}", total_ops as f64 / secs)
    } else {
        total_ops.to_string()
    });
    for &s in &stages {
        all_cells.push(format_stage_percentiles(&totals[s.index()]));
    }
    rows.push(all_cells);

    let mut widths: Vec<usize> = headers.iter().map(String::len).collect();
    for row in &rows {
        for (i, cell) in row.iter().enumerate() {
            widths[i] = widths[i].max(cell.len());
        }
    }

    let write_row = |out: &mut String, cells: &[String]| {
        for (i, cell) in cells.iter().enumerate() {
            if i > 0 {
                out.push_str("  ");
            }
            if i == 0 {
                out.push_str(&format!("{:<width$}", cell, width = widths[i]));
            } else {
                out.push_str(&format!("{:>width$}", cell, width = widths[i]));
            }
        }
        out.push('\n');
    };

    write_row(&mut out, &headers);
    for row in &rows {
        write_row(&mut out, row);
    }
    out.push('\n');
    out
}

fn parse_stats_source(raw: &str) -> StatsSource {
    match raw {
        "all" => StatsSource::All,
        "frontend" => StatsSource::Frontend,
        "backend" => StatsSource::Backend,
        "nbd" => StatsSource::Nbd,
        other => die(format!(
            "stats --source must be all, frontend, backend, or nbd, not '{other}'"
        )),
    }
}

struct Sample {
    scopes: Vec<(String, BTreeMap<String, u64>)>,
}

fn fetch_stats(unix: &str, export: Option<&str>) -> String {
    let line = match export {
        Some(name) => format!("STATS {name}\n"),
        None => "STATS\n".to_string(),
    };
    fetch_control(unix, &line)
}

fn parse_sample(text: &str) -> Sample {
    let mut scopes = Vec::new();
    let mut current: Option<(String, BTreeMap<String, u64>)> = None;
    for line in text.lines() {
        if line == "ok" || line == "end" || line.is_empty() {
            continue;
        }
        if let Some(name) = line.strip_prefix("scope ") {
            if let Some(done) = current.take() {
                scopes.push(done);
            }
            current = Some((name.to_string(), BTreeMap::new()));
            continue;
        }
        let Some((key, value)) = line.split_once(' ') else {
            continue;
        };
        let Ok(n) = value.parse::<u64>() else {
            continue;
        };
        if let Some((_, map)) = current.as_mut() {
            map.insert(key.to_string(), n);
        }
    }
    if let Some(done) = current {
        scopes.push(done);
    }
    Sample { scopes }
}

fn render_stats(
    sample: &Sample,
    prev: Option<&Sample>,
    elapsed: f64,
    source: StatsSource,
    timestamp: Option<&str>,
) -> String {
    let mut out = String::new();
    for prefix in stats_prefixes(source) {
        let rows = stats_rows(sample, prev, prefix);
        if rows.is_empty() {
            continue;
        }
        if let Some(stamp) = timestamp {
            out.push_str(stamp);
            out.push_str("  ");
        }
        out.push_str(prefix);
        if prev.is_some() {
            out.push_str(&format!("  interval {elapsed:.3}s\n"));
        } else {
            out.push_str("  cumulative\n");
        }
        if prev.is_some() {
            out.push_str(
                "NAME                  r/s        w/s     rKiB/s     wKiB/s     err    <1ms\n",
            );
        } else {
            out.push_str(
                "NAME                r_ops      w_ops       rKiB       wKiB     err    <1ms\n",
            );
        }
        for row in rows {
            out.push_str(&format_stats_row(&row, prev.is_some(), elapsed));
            out.push('\n');
        }
        if *prefix == "backend" {
            if let Some((_, global)) = sample.scopes.iter().find(|(scope, _)| scope == "global") {
                for (key, value) in global.iter().filter(|(key, _)| key.starts_with("local_")) {
                    out.push_str(&format!("{key} {value}\n"));
                }
            }
        }
        out.push('\n');
    }
    out
}

fn stats_prefixes(source: StatsSource) -> &'static [&'static str] {
    match source {
        StatsSource::All => &["frontend", "backend", "nbd"],
        StatsSource::Frontend => &["frontend"],
        StatsSource::Backend => &["backend"],
        StatsSource::Nbd => &["nbd"],
    }
}

struct StatsRow {
    name: String,
    read_ops: u64,
    write_ops: u64,
    read_bytes: u64,
    write_bytes: u64,
    errors: u64,
    fast: u64,
    latency: u64,
}

fn stats_rows(sample: &Sample, prev: Option<&Sample>, prefix: &str) -> Vec<StatsRow> {
    let mut rows = Vec::new();
    for (name, values) in &sample.scopes {
        if !values.contains_key(&format!("{prefix}.read.ops"))
            && !values.contains_key(&format!("{prefix}.write.ops"))
        {
            continue;
        }
        let old = prev.and_then(|sample| {
            sample
                .scopes
                .iter()
                .find(|(n, _)| n == name)
                .map(|(_, map)| map)
        });
        let show = |key: &str| {
            let now = values.get(key).copied().unwrap_or(0);
            match old {
                Some(map) => now.saturating_sub(map.get(key).copied().unwrap_or(0)),
                None => now,
            }
        };
        let fast =
            show(&format!("{prefix}.latency.lt_100us")) + show(&format!("{prefix}.latency.lt_1ms"));
        let latency = fast
            + show(&format!("{prefix}.latency.lt_10ms"))
            + show(&format!("{prefix}.latency.lt_100ms"))
            + show(&format!("{prefix}.latency.ge_100ms"));
        rows.push(StatsRow {
            name: name.strip_prefix("export ").unwrap_or(name).to_string(),
            read_ops: show(&format!("{prefix}.read.ops")),
            write_ops: show(&format!("{prefix}.write.ops")),
            read_bytes: show(&format!("{prefix}.read.bytes")),
            write_bytes: show(&format!("{prefix}.write.bytes")),
            errors: show(&format!("{prefix}.errors")),
            fast,
            latency,
        });
    }
    rows
}

fn format_stats_row(row: &StatsRow, rate: bool, elapsed: f64) -> String {
    let lat = if row.latency == 0 {
        "      -".to_string()
    } else {
        format!("{:6.1}%", row.fast as f64 * 100.0 / row.latency as f64)
    };
    if rate {
        let secs = elapsed.max(0.001);
        format!(
            "{:<16} {:>10.1} {:>10.1} {:>10.1} {:>10.1} {:>7} {:>7}",
            row.name,
            row.read_ops as f64 / secs,
            row.write_ops as f64 / secs,
            kib(row.read_bytes) / secs,
            kib(row.write_bytes) / secs,
            row.errors,
            lat
        )
    } else {
        format!(
            "{:<16} {:>10} {:>10} {:>10.1} {:>10.1} {:>7} {:>7}",
            row.name,
            row.read_ops,
            row.write_ops,
            kib(row.read_bytes),
            kib(row.write_bytes),
            row.errors,
            lat
        )
    }
}

fn kib(bytes: u64) -> f64 {
    bytes as f64 / 1024.0
}

fn local_hms() -> String {
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_secs() as libc::time_t)
        .unwrap_or(0);
    // SAFETY: `libc::tm` is a plain C struct initialized by thread-safe `localtime_r` below.
    let mut tm = unsafe { std::mem::zeroed::<libc::tm>() };
    // SAFETY: `&now` and `&mut tm` are valid pointers.
    unsafe {
        libc::localtime_r(&now, &mut tm);
    }
    format!("{:02}:{:02}:{:02}", tm.tm_hour, tm.tm_min, tm.tm_sec)
}

fn configured_backend() -> Option<&'static str> {
    match tool_config().map(|cfg| &cfg.backend) {
        Some(StoredBackend::Overlay { .. }) => Some("overlay"),
        Some(StoredBackend::Local { .. }) => Some("local"),
        None => None,
    }
}

/// Top-level volume commands follow `[backend] type`. Without a config file
/// they stay on the overlay path. `overlay` and `local` prefixes are unchanged.
fn dispatch_volume(cmd: &str, args: &[String]) {
    if configured_backend() == Some("local") {
        match cmd {
            "create" => cmd_local_create(args),
            "resize" => cmd_local_resize(args),
            "import" => cmd_import(args, false),
            "clone" => cmd_local_clone(args),
            "sync" => cmd_local_sync(args),
            "delete" => cmd_local_delete(args),
            "mark-shared" => cmd_mark_shared(args, DirFamily::Local),
            other => die(format!("unknown command '{other}'")),
        }
        return;
    }
    require_backend("overlay");
    dispatch(cmd, args);
}

fn cmd_devices_unified(args: &[String]) {
    if !args.is_empty() {
        die("devices takes no options");
    }
    if include_nbd_kernel_devices(None) {
        cmd_devices(&[]);
    }
    cmd_nvme_devices(&[]);
    cmd_ublk_devices(&[]);
}

fn dispatch_unified(cmd: &str, args: &[String]) {
    match cmd {
        "attach" => match resolve_frontend() {
            FrontendKind::Nbd => cmd_attach(args),
            FrontendKind::Nvme => cmd_nvme_attach(args),
            FrontendKind::Ublk => cmd_ublk_attach(args),
        },
        "detach" => cmd_detach(args).unwrap_or_else(|err| die_error(err)),
        "devices" => cmd_devices_unified(args),
        "flush" => {
            let protocol = args.iter().any(|arg| arg == "--listen");
            if protocol && resolve_frontend() != FrontendKind::Nbd {
                die("flush uses --device; socket flush is only available with the nbd frontend");
            }
            cmd_flush(args);
        }
        "stats" => cmd_stats(args),
        other => die(format!("unknown command '{other}'")),
    }
}

fn dispatch(cmd: &str, args: &[String]) {
    match cmd {
        "create" => cmd_create(args),
        "resize" => cmd_resize(args),
        "import" => cmd_import(args, true),
        "clone" => cmd_clone(args),
        "sync" => cmd_sync(args),
        "info" => dispatch_info(args),
        "mark-shared" => cmd_mark_shared(args, DirFamily::Image),
        "set-local-flags" => cmd_update_local_flags(args, Some("overlay"), false),
        "clear-local-flags" => cmd_update_local_flags(args, Some("overlay"), true),
        "delete" => cmd_delete(args),
        "reclaim" => cmd_reclaim(args),
        "diff" => cmd_diff(args),
        "check" => cmd_check(args, Some("overlay")),
        "prepare" => cmd_prepare(args, true),
        "list" => dispatch_list(args),
        "export" => cmd_export(args, true),
        other => die(format!("unknown command '{other}'")),
    }
}

fn is_diff_command(args: &[String]) -> bool {
    match args.first().map(String::as_str) {
        Some("diff") => true,
        Some("local" | "overlay") => args.get(1).map(String::as_str) == Some("diff"),
        _ => false,
    }
}

fn main() {
    // SAFETY: Ignoring SIGPIPE prevents abrupt process termination on broken pipes/sockets.
    unsafe {
        libc::signal(libc::SIGPIPE, libc::SIG_IGN);
    }

    let raw_args: Vec<String> = env::args().skip(1).collect();
    let mut env_error_format_err: Option<String> = None;
    if let Ok(raw) = env::var("CUBESTORCLI_ERROR_FORMAT") {
        if !raw.is_empty() {
            match parse_error_format(&raw) {
                Some(json) => ERROR_FORMAT_JSON.store(json, Ordering::Relaxed),
                None => {
                    env_error_format_err = Some(format!(
                        "CUBESTORCLI_ERROR_FORMAT must be text or json, not '{raw}'"
                    ));
                }
            }
        }
    }
    // Pre-scan --error-format so errors in earlier global options also honor JSON mode.
    // Any explicit CLI --error-format overrides CUBESTORCLI_ERROR_FORMAT, even when invalid.
    // Skip values of value-taking global options so both passes tokenize identically.
    let mut cli_error_format_set = false;
    {
        let mut i = 0;
        while i < raw_args.len() {
            match raw_args[i].as_str() {
                "--config" | "-c" | "--frontend" => {
                    i += 2;
                    continue;
                }
                "--error-format" => {
                    cli_error_format_set = true;
                    if let Some(val) = raw_args.get(i + 1) {
                        if let Some(json) = parse_error_format(val) {
                            ERROR_FORMAT_JSON.store(json, Ordering::Relaxed);
                        }
                        i += 2;
                        continue;
                    }
                }
                arg => {
                    if let Some(val) = arg.strip_prefix("--error-format=") {
                        cli_error_format_set = true;
                        if let Some(json) = parse_error_format(val) {
                            ERROR_FORMAT_JSON.store(json, Ordering::Relaxed);
                        }
                    }
                }
            }
            i += 1;
        }
    }

    let mut filtered = Vec::new();
    let mut config_path: Option<String> = None;
    let mut frontend_arg: Option<String> = None;
    let mut args = raw_args.into_iter();
    while let Some(arg) = args.next() {
        if arg == "--debug" {
            DEBUG_ON.store(true, Ordering::Relaxed);
        } else if arg == "--quiet" {
            QUIET_ON.store(true, Ordering::Relaxed);
        } else if arg == "--error-format" {
            let value = match args.next() {
                Some(value) if !value.is_empty() => value,
                _ => die("--error-format requires text or json"),
            };
            match parse_error_format(&value) {
                Some(json) => ERROR_FORMAT_JSON.store(json, Ordering::Relaxed),
                None => die(format!(
                    "--error-format must be text or json, not '{value}'"
                )),
            }
        } else if let Some(value) = arg.strip_prefix("--error-format=") {
            if value.is_empty() {
                die("--error-format requires text or json");
            }
            match parse_error_format(value) {
                Some(json) => ERROR_FORMAT_JSON.store(json, Ordering::Relaxed),
                None => die(format!(
                    "--error-format must be text or json, not '{value}'"
                )),
            }
        } else if arg == "--frontend" {
            let value = match args.next() {
                Some(value) if !value.is_empty() => value,
                _ => die("--frontend requires nbd, nvme, or ublk"),
            };
            if frontend_arg.is_some() {
                die("--frontend was given twice");
            }
            frontend_arg = Some(value);
        } else if let Some(value) = arg.strip_prefix("--frontend=") {
            if value.is_empty() {
                die("--frontend requires nbd, nvme, or ublk");
            }
            if frontend_arg.is_some() {
                die("--frontend was given twice");
            }
            frontend_arg = Some(value.to_string());
        } else if arg == "--config" || arg == "-c" {
            let path = match args.next() {
                Some(path) if !path.is_empty() => path,
                _ => die("--config requires a path"),
            };
            config_path = Some(path);
        } else if let Some(v) = arg.strip_prefix("--config=") {
            if v.is_empty() {
                die("--config requires a path");
            }
            config_path = Some(v.to_string());
        } else {
            filtered.push(arg);
        }
    }

    if let Some(cmd) = detect_command_name(&filtered) {
        let _ = CLI_COMMAND.set(cmd);
    }

    if is_diff_command(&filtered) {
        DIFF_MODE.store(true, Ordering::Relaxed);
    }

    if !cli_error_format_set && !help_requested(&filtered) && !version_requested(&filtered) {
        if let Some(err) = env_error_format_err {
            die(err);
        }
    }

    if let Some(path) = config_path {
        let argv = vec![
            "cubestorcli".to_string(),
            "--config".to_string(),
            path.clone(),
        ];
        let (cfg, _) = cubestor::config::load_with_errno(&argv).unwrap_or_else(|e| {
            let code = if e.errno == libc::ENOENT {
                ErrorCode::ConfigNotFound
            } else {
                ErrorCode::ConfigInvalid
            };
            die_coded(code, e.errno, e.message)
        });
        let (socket, frontend) = match cfg.frontend {
            cubestor::config::FrontendConfig::Nbd(nbd) => (
                nbd_config_endpoint(&nbd),
                ConfiguredFrontend::Nbd {
                    io_queues: nbd.io_queues,
                },
            ),
            cubestor::config::FrontendConfig::Nvme(nvme) => (
                String::new(),
                ConfiguredFrontend::Nvme {
                    listen: nvme.listen,
                    io_queues: nvme.io_queues,
                },
            ),
            cubestor::config::FrontendConfig::Ublk(ublk) => (
                String::new(),
                ConfiguredFrontend::Ublk {
                    listen: ublk.listen.to_string(),
                    io_queues: ublk.io_queues,
                },
            ),
        };
        let (backend, reclaim, follow_enabled, local_block_remap) = match cfg.backend {
            cubestor::config::BackendConfig::Overlay {
                local_dir,
                shared_dir,
                shared_plugin_so,
                shared_plugin_so_config,
                shared_plugin_grpc,
                reclaim,
                follow_enabled,
                local_block_remap,
                ..
            } => (
                StoredBackend::Overlay {
                    local: local_dir.to_string_lossy().into_owned(),
                    shared: shared_dir.to_string_lossy().into_owned(),
                    plugin: shared_plugin_so
                        .as_ref()
                        .map(|path| path.to_string_lossy().into_owned())
                        .unwrap_or_default(),
                    plugin_config: shared_plugin_so_config.clone(),
                    grpc: shared_plugin_grpc.clone(),
                },
                reclaim,
                follow_enabled,
                local_block_remap,
            ),
            cubestor::config::BackendConfig::Local {
                dir,
                follow_enabled,
                ..
            } => (
                StoredBackend::Local {
                    dir: dir.to_string_lossy().into_owned(),
                },
                cubestor::backend::overlay::reclaim::ReclaimSettings::disabled(),
                follow_enabled,
                false,
            ),
        };
        let frontend_listen = match &frontend {
            ConfiguredFrontend::Nbd { .. } => socket.as_str(),
            ConfiguredFrontend::Nvme { listen, .. } => listen.as_str(),
            ConfiguredFrontend::Ublk { listen, .. } => listen.as_str(),
        };
        let control = control_config_endpoint(&cfg.common.control_socket, frontend_listen);
        let threads = cfg
            .common
            .threads
            .unwrap_or_else(default_worker_threads)
            .max(1);
        let _ = TOOL_CONFIG.set(ToolConfig {
            config_path: path,
            backend,
            socket,
            control,
            frontend,
            threads,
            sync_iops: cfg.sync_iops,
            sync_bandwidth: cfg.sync_bandwidth,
            reclaim,
            follow_enabled,
            local_block_remap,
        });
    }

    if let Some(value) = frontend_arg {
        let _ = CLI_FRONTEND.set(value);
    }

    if DEBUG_ON.load(Ordering::Relaxed) {
        DEBUG_T0.store(mono_ns(), Ordering::Relaxed);
    }

    if filtered.is_empty() {
        if ERROR_FORMAT_JSON.load(Ordering::Relaxed) {
            die_coded(ErrorCode::InvalidArgument, libc::EINVAL, "command required");
        }
        usage();
        process::exit(libc::EINVAL);
    }
    if help_requested(&filtered) {
        eprint!("{}", help_text(&filtered));
        process::exit(0);
    }
    if version_requested(&filtered) {
        println!("{}", version_text());
        process::exit(0);
    }
    cubestor::frontend::nbd::cleanup_stale_bindings(default_socket());

    let cmd = filtered[0].as_str();
    let sub_args = &filtered[1..];
    match cmd {
        "overlay" => {
            if sub_args.is_empty() {
                if ERROR_FORMAT_JSON.load(Ordering::Relaxed) {
                    die_coded(
                        ErrorCode::InvalidArgument,
                        libc::EINVAL,
                        "overlay requires a subcommand",
                    );
                }
                usage();
                process::exit(libc::EINVAL);
            }
            require_backend("overlay");
            dispatch(&sub_args[0], &sub_args[1..]);
        }
        "local" => cmd_local(sub_args),
        "create" | "import" | "clone" | "sync" | "delete" | "mark-shared" | "resize" => {
            dispatch_volume(cmd, sub_args);
        }
        "set-local-flags" => cmd_update_local_flags(sub_args, configured_backend(), false),
        "clear-local-flags" => cmd_update_local_flags(sub_args, configured_backend(), true),
        "reclaim" => cmd_reclaim(sub_args),
        "info" => dispatch_info(sub_args),
        "diff" => dispatch(cmd, sub_args),
        "check" => cmd_check(sub_args, configured_backend()),
        "prepare" => cmd_prepare(sub_args, configured_backend() != Some("local")),
        "list" => dispatch_list(sub_args),
        "export" => {
            if configured_backend() == Some("local") {
                cmd_export(sub_args, false);
            } else {
                cmd_export(sub_args, true);
            }
        }
        "attach" | "detach" | "flush" | "devices" | "stats" => dispatch_unified(cmd, sub_args),
        other => die(format!("unknown command '{other}'")),
    }

    debug_report();
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::fd::AsRawFd;
    use std::sync::atomic::{AtomicUsize, Ordering as AtomicOrdering};

    fn write_temp_conf(tag: &str, body: &str) -> std::path::PathBuf {
        let dir =
            std::env::temp_dir().join(format!("cubestorcli-test-{}-{tag}", std::process::id()));
        let _ = fs::create_dir_all(&dir);
        let path = dir.join("cubestor.conf");
        fs::write(&path, body).expect("write temp config");
        path
    }

    #[test]
    fn errno_status_never_aliases_success_or_reserved_results() {
        for errno in 1..=125 {
            assert_eq!(errno_status_for(errno, false), errno);
        }
        for invalid in [i32::MIN, -1, 0, 126, 127, 128, 254, 255, 256, i32::MAX] {
            assert_eq!(errno_status_for(invalid, false), libc::EIO);
        }
        assert_eq!(errno_status_for(libc::EPERM, true), libc::EACCES);
        for errno in 2..=125 {
            assert_eq!(errno_status_for(errno, true), errno);
        }
    }

    #[test]
    fn load_map_sink_batches_reads_without_crossing_chunk_boundaries() {
        #[derive(Default)]
        struct MapSource(std::cell::RefCell<Vec<(u64, usize)>>);

        impl SharedSink for MapSource {
            fn read_exact(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
                self.0.borrow_mut().push((offset, buf.len()));
                for (i, entry) in buf.chunks_exact_mut(4).enumerate() {
                    entry.copy_from_slice(&((offset / 4) as u32 + i as u32).to_ne_bytes());
                }
                Ok(())
            }
            fn write_exact(&self, _: u64, _: &[u8]) -> io::Result<()> {
                unreachable!()
            }
            fn file_len(&self) -> io::Result<u64> {
                unreachable!()
            }
            fn datasync(&self) -> io::Result<()> {
                unreachable!()
            }
            fn discard(&self, _: u64, _: u64) -> io::Result<()> {
                unreachable!()
            }
            fn try_lock(&self) -> io::Result<bool> {
                unreachable!()
            }
        }

        let batch = 1024 * 1024;
        for (size, bytes) in [(32 << 20, 32 * 1024), (1 << 30, batch)] {
            let source = MapSource::default();
            let info = CubestorHeader::new_empty(size, "vol", "").unwrap();
            let map = load_map_sink(&source, &info, "shared");
            assert_eq!(source.0.into_inner(), [(info.chunk_meta_offset, bytes)]);
            let first = (info.chunk_meta_offset / 4) as u32;
            assert!(map.into_iter().eq(first..first + info.nentries));
        }

        // Use a synthetic layout to exercise a short tail in each chunk.
        let source = MapSource::default();
        let mut info = CubestorHeader::new_empty(2 << 30, "vol", "").unwrap();
        info.nentries = (batch / 4 + 3) as u32;
        info.chunk_count = 2;
        let map = load_map_sink(&source, &info, "shared");
        assert_eq!(map.len(), 2 * info.nentries as usize);
        let mut expected = Vec::new();
        for chunk in 0..2 {
            let base = chunk_meta_begin(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                chunk,
            );
            expected.extend([(base, batch), (base + batch as u64, 12)]);
            let start = chunk as usize * info.nentries as usize;
            for i in 0..info.nentries as usize {
                assert_eq!(map[start + i], (base / 4) as u32 + i as u32);
            }
        }
        assert_eq!(source.0.into_inner(), expected);
    }

    #[test]
    fn map_run_slices_split_a_page_that_covers_several_chunks() {
        let slices = map_run_slices(0, 1, 1024, 256, 1024);
        assert_eq!(slices, vec![(0, 256), (256, 512), (512, 768), (768, 1024)]);
        let later = map_run_slices(4, 1, 256, 256, 2048);
        assert_eq!(later, vec![(1024, 1280)]);
        assert!(map_run_slices(0, 0, 1024, 256, 1024).is_empty());
    }

    #[test]
    fn delta_bit_uses_the_padded_per_chunk_stride() {
        let nentries = 12u32;
        let stride = bitmap_bytes(nentries) as usize;
        assert_eq!(stride, 2);
        let mut bitmap = vec![0u8; stride * 2];
        bitmap[stride] = 1;
        assert!(!delta_bit(&bitmap, 0, nentries));
        assert!(delta_bit(&bitmap, nentries as usize, nentries));
        assert!(!delta_bit(&bitmap, 8, nentries));
    }

    #[test]
    fn nbd_binding_round_trips_special_characters() {
        let binding = ClientBinding {
            socket: "unix|/tmp/sock".to_string(),
            name: "vol".to_string(),
            plugin: "cubestor".to_string(),
            local_dir: "C:\\data\\|local".to_string(),
            pid: 42,
        };
        let parsed = parse_binding(&encode_binding(&binding)).unwrap();
        assert_eq!(parsed.socket, binding.socket);
        assert_eq!(parsed.name, binding.name);
        assert_eq!(parsed.plugin, binding.plugin);
        assert_eq!(parsed.local_dir, binding.local_dir);
        assert_eq!(parsed.pid, 42);
        let old = parse_binding("1|sock|vol|cubestor|/data\n").unwrap();
        assert_eq!(old.pid, 0);
    }

    #[test]
    fn recorded_listen_accepts_the_tcp_prefix() {
        assert!(recorded_endpoint_matches(
            "127.0.0.1:10809",
            "127.0.0.1:10809"
        ));
        assert!(recorded_endpoint_matches(
            "127.0.0.1:10809",
            "tcp:127.0.0.1:10809"
        ));
        assert!(!recorded_endpoint_matches(
            "127.0.0.1:10809",
            "127.0.0.1:10810"
        ));
    }

    #[test]
    fn instance_record_is_live_only_while_its_lock_is_held() {
        let dir =
            std::env::temp_dir().join(format!("cubestor-instance-{}-lock", std::process::id()));
        fs::create_dir_all(&dir).unwrap();
        let path = dir.join("record");
        fs::write(&path, "127.0.0.1:1\n").unwrap();
        assert!(!instance_record_live(&path));
        let fd = open_path(&path, libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap();
        lock_file_ex(fd.as_raw_fd()).unwrap();
        assert!(instance_record_live(&path));
        drop(fd);
        assert!(!instance_record_live(&path));
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn another_daemon_does_not_claim_the_same_volume_name() {
        let ours = ClientBinding {
            socket: "/run/a.sock".to_string(),
            name: "vol".to_string(),
            plugin: "cubestor".to_string(),
            local_dir: "/data/a".to_string(),
            pid: 1,
        };
        let theirs = ClientBinding {
            socket: "/run/b.sock".to_string(),
            name: "vol".to_string(),
            plugin: "cubestor".to_string(),
            local_dir: "/data/b".to_string(),
            pid: 2,
        };
        assert!(binding_claims_volume(
            &ours,
            "vol",
            &["/data/shared"],
            Some("/run/a.sock")
        ));
        assert!(!binding_claims_volume(
            &theirs,
            "vol",
            &["/data/shared"],
            Some("/run/a.sock")
        ));
        assert!(binding_claims_volume(
            &theirs,
            "vol",
            &["/data/b"],
            Some("/run/a.sock")
        ));
        assert!(nvme_address_matches(
            "traddr=127.0.0.1,trsvcid=4421",
            "127.0.0.1:4421"
        ));
        assert!(!nvme_address_matches(
            "traddr=127.0.0.1,trsvcid=4420",
            "127.0.0.1:4421"
        ));
    }

    #[test]
    fn parse_client_cmdline_resolves_socket_from_config() {
        let conf = write_temp_conf(
            "overlay",
            "[frontend]\ntype = nbd\nlisten = 127.0.0.1:10809\n\n\
             [backend]\ntype = overlay\nlocal-dir = /tmp/test-local\nshared-dir = /tmp/test-shared\n",
        );
        let conf_str = conf.to_string_lossy().into_owned();

        let argv_short = vec![
            "/usr/local/bin/cubestorcli".to_string(),
            "-c".to_string(),
            conf_str.clone(),
            "nbd".to_string(),
            "attach".to_string(),
            "--name".to_string(),
            "vol-1".to_string(),
        ];
        let b1 = parse_client_cmdline(&argv_short);
        assert_eq!(b1.socket, "127.0.0.1:10809");
        assert_eq!(b1.name, "vol-1");
        assert_eq!(b1.plugin, "cubestor");
        assert_eq!(b1.local_dir, "/tmp/test-local");

        let argv_long = vec![
            "cubestorcli".to_string(),
            format!("--config={conf_str}"),
            "attach".to_string(),
            "--name=vol-2".to_string(),
        ];
        let b2 = parse_client_cmdline(&argv_long);
        assert_eq!(b2.socket, "127.0.0.1:10809");
        assert_eq!(b2.name, "vol-2");

        // Explicit --listen takes precedence over the address in -c.
        let argv_override = vec![
            "cubestorcli".to_string(),
            "-c".to_string(),
            conf_str.clone(),
            "attach".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10909".to_string(),
            "--name".to_string(),
            "vol-3".to_string(),
        ];
        let b3 = parse_client_cmdline(&argv_override);
        assert_eq!(b3.socket, "127.0.0.1:10909");
        assert_eq!(b3.name, "vol-3");

        let (cfg_sock, plugin, data_dir) = config_info(&conf_str).expect("config_info");
        assert_eq!(cfg_sock, "127.0.0.1:10809");
        assert_eq!(plugin, "cubestor");
        assert_eq!(data_dir, "/tmp/test-local");

        let _ = fs::remove_dir_all(conf.parent().unwrap());
    }

    #[test]
    fn resolve_detach_local_dir_skips_proc_scan_when_known() {
        let calls = AtomicUsize::new(0);
        let dir = resolve_detach_local_dir(
            "/run/cubestor.sock",
            Some("/data/hint-local"),
            Some("/data/worker-local"),
            |_| {
                calls.fetch_add(1, AtomicOrdering::SeqCst);
                "/data/fallback".to_string()
            },
        );
        assert_eq!(dir, "/data/hint-local");
        assert_eq!(calls.load(AtomicOrdering::SeqCst), 0);

        let dir2 = resolve_detach_local_dir(
            "/run/cubestor.sock",
            None,
            Some("/data/worker-local"),
            |_| {
                calls.fetch_add(1, AtomicOrdering::SeqCst);
                "/data/fallback".to_string()
            },
        );
        assert_eq!(dir2, "/data/worker-local");
        assert_eq!(calls.load(AtomicOrdering::SeqCst), 0);

        let dir3 = resolve_detach_local_dir("/run/cubestor.sock", None, None, |_| {
            calls.fetch_add(1, AtomicOrdering::SeqCst);
            "/data/fallback".to_string()
        });
        assert_eq!(dir3, "/data/fallback");
        assert_eq!(calls.load(AtomicOrdering::SeqCst), 1);
    }

    #[test]
    fn resolve_attach_volume_dirs_skips_proc_scan_when_config_matches() {
        let calls = AtomicUsize::new(0);
        let dirs = resolve_attach_volume_dirs(
            "/run/cubestor.sock",
            Some("/run/cubestor.sock"),
            Some(("/data/local", "/data/shared")),
            |_| {
                calls.fetch_add(1, AtomicOrdering::SeqCst);
                Some(("/fb/local".to_string(), "/fb/shared".to_string()))
            },
        );
        assert_eq!(
            dirs,
            Some(("/data/local".to_string(), "/data/shared".to_string()))
        );
        assert_eq!(calls.load(AtomicOrdering::SeqCst), 0);

        // Different socket falls back to server discovery.
        let dirs2 = resolve_attach_volume_dirs(
            "/run/other.sock",
            Some("/run/cubestor.sock"),
            Some(("/data/local", "/data/shared")),
            |_| {
                calls.fetch_add(1, AtomicOrdering::SeqCst);
                Some(("/fb/local".to_string(), "/fb/shared".to_string()))
            },
        );
        assert_eq!(
            dirs2,
            Some(("/fb/local".to_string(), "/fb/shared".to_string()))
        );
        assert_eq!(calls.load(AtomicOrdering::SeqCst), 1);

        // Plugin/gRPC overlay has an empty shared_dir; never return ("", ...) or (local, "").
        let dirs3 = resolve_attach_volume_dirs("/run/other.sock", None, None, |_| {
            Some(("/fb/local".to_string(), String::new()))
        });
        assert_eq!(dirs3, None);
    }

    #[test]
    fn coalesce_u32_runs_merges_contiguous_and_caps_run_len() {
        assert!(coalesce_u32_runs_bridged(&[], 4, 0, |_| false).is_empty());
        assert_eq!(
            coalesce_u32_runs_bridged(&[1, 2, 3, 4, 5, 10, 11, 20], 3, 0, |_| false),
            vec![(1, 3), (4, 2), (10, 2), (20, 1)]
        );
        assert_eq!(
            coalesce_u32_runs_bridged(&[5, 6, 7, 8], 1024, 0, |_| false),
            vec![(5, 4)]
        );
        // Bridges gaps only when every intervening block is bridgeable and <= max_gap.
        assert_eq!(
            coalesce_u32_runs_bridged(&[1, 3, 5, 8], 16, 2, |b| b != 4),
            vec![(1, 3), (5, 4)]
        );
    }

    #[test]
    fn coalesce_usize_runs_merges_contiguous_map_pages() {
        assert!(coalesce_usize_runs(&[], 4, 0).is_empty());
        assert_eq!(
            coalesce_usize_runs(&[0, 1, 2, 3, 7, 8, 9, 10, 11], 4, 0),
            vec![(0, 4), (7, 4), (11, 1)]
        );
        // With gap bridging <= 2 pages and max_run = 8, [0, 2, 5] bridges into one run (0..=5).
        assert_eq!(
            coalesce_usize_runs(&[0, 2, 5, 20], 8, 2),
            vec![(0, 6), (20, 1)]
        );
    }

    #[test]
    fn sync_dirty_crc_pages_coalesces_contiguous_and_splits_across_chunks() {
        let block_size = 4096u32;
        let mut info = CubestorHeader::with_journal_verify(
            32 * u64::from(block_size),
            "vol",
            "",
            block_size,
            0,
            true,
        )
        .expect("header");
        info.nentries = 16;
        info.chunk_blocks = 16;
        info.block_count = 16;
        info.chunk_count = 2;

        let total_len = volume_image_len(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            info.chunk_count,
        ) as usize;
        let sink = RecordingSink::new(total_len);

        let mut local_map = vec![CUBESTOR_ABSENT; 32];
        // Chunk 0 tail pages 13, 14, 15 (page 15 is CUBESTOR_ZERO) and
        // chunk 1 head pages 16, 17, 18 (adjacent across chunk boundary).
        local_map[13] = 1;
        local_map[14] = 2;
        local_map[15] = CUBESTOR_ZERO;
        local_map[16] = 1;
        local_map[17] = 2;
        local_map[18] = 3;

        let mut precomputed = std::collections::HashMap::new();
        precomputed.insert((0usize, 1u32), 0x1111_0001u32);
        precomputed.insert((0usize, 2u32), 0x1111_0002u32);
        precomputed.insert((1usize, 1u32), 0x2222_0001u32);
        precomputed.insert((1usize, 2u32), 0x2222_0002u32);
        precomputed.insert((1usize, 3u32), 0x2222_0003u32);

        let dirty_crc_pages = vec![13, 14, 15, 16, 17, 18];
        // Exact budget for 2 coalesced writes totaling 24 bytes.
        let limiter = DirectionLimit::new(2, 24);
        // Pass invalid fd (-1) to prove precomputed hits and CUBESTOR_ZERO never call pread_full.
        sync_dirty_crc_pages(
            -1,
            "local.img",
            &info,
            "shared.img",
            &info,
            &sink,
            &limiter,
            &local_map,
            &dirty_crc_pages,
            &precomputed,
        );

        assert!(
            sink.reads.lock().unwrap().is_empty(),
            "contiguous CRC runs should not issue read-modify-write reads"
        );
        let meta0 = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            0,
        );
        let meta1 = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            1,
        );
        let crc0 = chunk_crc_begin(meta0, info.chunk_blocks, info.block_size);
        let crc1 = chunk_crc_begin(meta1, info.chunk_blocks, info.block_size);
        assert_eq!(
            *sink.writes.lock().unwrap(),
            vec![(crc0 + 13 * 4, 12), (crc1, 12)],
            "adjacent pages across chunk boundary must split into separate chunk writes"
        );
        assert!(
            limiter.try_reserve(1, 0).is_err(),
            "limiter IOPS tokens should be charged once per coalesced CRC write"
        );
        assert!(
            limiter.try_reserve(0, 12).is_err(),
            "limiter bandwidth tokens should be charged for coalesced CRC bytes"
        );

        let data = sink.data.lock().unwrap();
        let read_crc = |off: u64| -> u32 {
            let s = off as usize;
            u32::from_le_bytes(data[s..s + 4].try_into().unwrap())
        };
        let zero_crc = crc32c_zero_page(block_size);
        assert_eq!(read_crc(crc0 + 13 * 4), 0x1111_0001);
        assert_eq!(read_crc(crc0 + 14 * 4), 0x1111_0002);
        assert_eq!(read_crc(crc0 + 15 * 4), zero_crc);
        assert_eq!(read_crc(crc1), 0x2222_0001);
        assert_eq!(read_crc(crc1 + 4), 0x2222_0002);
        assert_eq!(read_crc(crc1 + 8), 0x2222_0003);
    }

    #[test]
    fn sync_dirty_crc_pages_bridges_small_gaps_with_rmw_and_falls_back_on_miss() {
        let block_size = 4096u32;
        let total_pages = 16usize;
        let virtual_size = (total_pages as u64) * u64::from(block_size);
        let info =
            CubestorHeader::with_journal_verify(virtual_size, "vol", "", block_size, 0, true)
                .expect("header");

        let dir = std::env::temp_dir().join(format!("cubestorcli-crc-rmw-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let local_path = dir.join("local.img");
        let local_file = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&local_path)
            .unwrap();
        let data_begin = chunk_data_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            0,
        );
        let total_len = (data_begin + virtual_size) as usize;
        local_file.set_len(total_len as u64).unwrap();

        // Populate block 7 on disk for the fallback miss path.
        let fallback_payload = vec![0x5au8; block_size as usize];
        let fallback_crc = crc32c(&fallback_payload);
        pwrite_full(
            local_file.as_raw_fd(),
            &fallback_payload,
            data_begin + 6 * u64::from(block_size),
        )
        .unwrap();

        let sink = RecordingSink::new(total_len);
        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            0,
        );
        let crc_begin = chunk_crc_begin(meta, info.chunk_blocks, info.block_size);
        // Pre-fill all 16 CRC slots with distinct sentinel values.
        {
            let mut buf = sink.data.lock().unwrap();
            for p in 0..total_pages {
                let s = crc_begin as usize + p * 4;
                store_crc32c(&mut buf[s..s + 4], 0xdead_0000 + p as u32);
            }
        }

        let mut local_map = vec![CUBESTOR_ABSENT; total_pages];
        local_map[1] = 1;
        local_map[2] = 2;
        local_map[6] = CUBESTOR_ZERO;
        local_map[7] = 7; // intentionally absent from precomputed_crcs

        let mut precomputed = std::collections::HashMap::new();
        precomputed.insert((0usize, 1u32), 0xaaaa_0001u32);
        precomputed.insert((0usize, 2u32), 0xaaaa_0002u32);

        let dirty_crc_pages = vec![1, 2, 6, 7];
        let limiter = DirectionLimit::off();
        sync_dirty_crc_pages(
            local_file.as_raw_fd(),
            local_path.to_str().unwrap(),
            &info,
            "shared.img",
            &info,
            &sink,
            &limiter,
            &local_map,
            &dirty_crc_pages,
            &precomputed,
        );

        assert_eq!(
            *sink.reads.lock().unwrap(),
            vec![(crc_begin + 4, 7 * 4)],
            "gap bridging must perform one RMW read over pages 1..=7"
        );
        assert_eq!(
            *sink.writes.lock().unwrap(),
            vec![(crc_begin + 4, 7 * 4)],
            "gap bridging must perform one coalesced write over pages 1..=7"
        );

        let data = sink.data.lock().unwrap();
        let read_crc = |p: usize| -> u32 {
            let s = crc_begin as usize + p * 4;
            u32::from_le_bytes(data[s..s + 4].try_into().unwrap())
        };
        let zero_crc = crc32c_zero_page(block_size);
        assert_eq!(read_crc(0), 0xdead_0000);
        assert_eq!(read_crc(1), 0xaaaa_0001);
        assert_eq!(read_crc(2), 0xaaaa_0002);
        // Untouched gap slots 3, 4, 5 must retain their original CRCs.
        assert_eq!(read_crc(3), 0xdead_0003);
        assert_eq!(read_crc(4), 0xdead_0004);
        assert_eq!(read_crc(5), 0xdead_0005);
        assert_eq!(read_crc(6), zero_crc);
        assert_eq!(read_crc(7), fallback_crc);
        assert_eq!(read_crc(8), 0xdead_0008);

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn publish_local_run_and_sync_remap_precompute_data_and_hole_crcs() {
        let block_size = 4096u32;
        let total_pages = 16usize;
        let virtual_size = (total_pages as u64) * u64::from(block_size);
        let dir =
            std::env::temp_dir().join(format!("cubestorcli-precompute-crc-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let local_path = dir.join("local.img");
        let local_file = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&local_path)
            .unwrap();

        let shared_info =
            CubestorHeader::with_journal_verify(virtual_size, "vol", "", block_size, 0, true)
                .expect("header");
        let mut local_info = shared_info.clone();
        local_info.local_header_present = true;

        let data_begin = chunk_data_begin(
            local_info.chunk_meta_offset,
            local_info.chunk_meta_bytes,
            local_info.chunk_blocks,
            local_info.block_size,
            0,
        );
        let full_len = (data_begin + virtual_size) as usize;
        local_file.set_len(full_len as u64).unwrap();

        let blk1_data = vec![0x33u8; block_size as usize];
        let blk2_bridge = vec![0x44u8; block_size as usize];
        let blk4_data = vec![0x77u8; block_size as usize];
        pwrite_full(local_file.as_raw_fd(), &blk1_data, data_begin).unwrap();
        pwrite_full(
            local_file.as_raw_fd(),
            &blk2_bridge,
            data_begin + u64::from(block_size),
        )
        .unwrap();
        // Block 3 left as sparse hole.
        pwrite_full(
            local_file.as_raw_fd(),
            &blk4_data,
            data_begin + 3 * u64::from(block_size),
        )
        .unwrap();

        let zero_crc = crc32c_zero_page(block_size);

        // 1) Non-remap path via publish_local_run: blocks 1 (data), 2 (bridged non-dirty),
        // 3 (dirty hole), 4 (data).
        let sink = RecordingSink::new(full_len);
        let mut precomputed = std::collections::HashMap::new();
        let dirty_blocks = [1u32, 3u32, 4u32];
        let mut io_buf = vec![0u8; 4 * block_size as usize];
        let mut ctx = PublishCtx {
            local_fd: local_file.as_raw_fd(),
            shared_fd: &sink,
            local_path: local_path.to_str().unwrap(),
            shared_path: "shared.img",
            block_bytes: u64::from(block_size),
            chunk: 0,
            dirty_blocks: &dirty_blocks,
            zero_crc,
            precomputed_crcs: Some(&mut precomputed),
        };
        publish_local_run(
            &mut ctx,
            data_begin,
            4 * block_size as usize,
            1,
            &mut io_buf,
        );

        assert_eq!(precomputed.get(&(0, 1)), Some(&crc32c(&blk1_data)));
        assert_eq!(
            precomputed.get(&(0, 2)),
            None,
            "bridged non-dirty block must not be inserted into precomputed_crcs"
        );
        assert_eq!(precomputed.get(&(0, 3)), Some(&zero_crc));
        assert_eq!(precomputed.get(&(0, 4)), Some(&crc32c(&blk4_data)));

        // 2) Remap path via sync_remap_data with data + bridged + dirty hole + CUBESTOR_ZERO.
        local_info.local_incompat_features = CUBESTOR_L_INCOMPAT_BLOCK_REMAP;
        let mut shared_map = vec![CUBESTOR_ABSENT; total_pages];
        let mut local_map = vec![CUBESTOR_ABSENT; total_pages];
        shared_map[0] = 10;
        local_map[0] = 1; // dirty data
        shared_map[1] = 11;
        local_map[1] = 2 | CUBESTOR_FROM_SHARED; // bridged unchanged
        shared_map[2] = 12;
        local_map[2] = 3; // dirty hole
        shared_map[3] = 13;
        local_map[3] = CUBESTOR_ZERO; // explicit zero page

        let sink_remap = RecordingSink::new(full_len);
        let limiter = DirectionLimit::off();
        let mut dirty_crc_pages = Vec::new();
        let mut dirty_map_pages = std::collections::BTreeSet::new();
        let mut remap_crcs = std::collections::HashMap::new();
        sync_remap_data(
            local_file.as_raw_fd(),
            local_path.to_str().unwrap(),
            &local_info,
            "shared.img",
            &shared_info,
            &sink_remap,
            &limiter,
            &local_map,
            &mut shared_map,
            false,
            &[],
            &mut dirty_crc_pages,
            &mut dirty_map_pages,
            Some(&mut remap_crcs),
        );

        assert_eq!(dirty_crc_pages, vec![0, 2, 3]);
        assert_eq!(remap_crcs.get(&(0, 1)), Some(&crc32c(&blk1_data)));
        assert_eq!(remap_crcs.get(&(0, 2)), None);
        assert_eq!(remap_crcs.get(&(0, 3)), Some(&zero_crc));

        // Feed remap_crcs into sync_dirty_crc_pages with fd = -1 to prove zero local re-reads.
        sync_dirty_crc_pages(
            -1,
            local_path.to_str().unwrap(),
            &local_info,
            "shared.img",
            &shared_info,
            &sink_remap,
            &limiter,
            &local_map,
            &dirty_crc_pages,
            &remap_crcs,
        );
        let meta = chunk_meta_begin(
            shared_info.chunk_meta_offset,
            shared_info.chunk_meta_bytes,
            shared_info.chunk_blocks,
            shared_info.block_size,
            0,
        );
        let crc_begin = chunk_crc_begin(meta, shared_info.chunk_blocks, shared_info.block_size);
        let data = sink_remap.data.lock().unwrap();
        let read_crc = |p: usize| -> u32 {
            let s = crc_begin as usize + p * 4;
            u32::from_le_bytes(data[s..s + 4].try_into().unwrap())
        };
        assert_eq!(read_crc(0), crc32c(&blk1_data));
        assert_eq!(read_crc(2), zero_crc);
        assert_eq!(read_crc(3), zero_crc);

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn copy_file_range_bytes_skips_partial_blocks_on_small_buffer_and_falls_back() {
        let block_size = 4096u32;
        let total_pages = 4usize;
        let virtual_size = (total_pages as u64) * u64::from(block_size);
        let dir = std::env::temp_dir().join(format!(
            "cubestorcli-partial-buf-crc-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let local_path = dir.join("local.img");
        let local_file = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&local_path)
            .unwrap();

        let info =
            CubestorHeader::with_journal_verify(virtual_size, "vol", "", block_size, 0, true)
                .expect("header");
        let data_begin = chunk_data_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            0,
        );
        let full_len = (data_begin + virtual_size) as usize;
        local_file.set_len(full_len as u64).unwrap();

        let blk1 = vec![0x11u8; block_size as usize];
        let blk2 = vec![0x22u8; block_size as usize];
        let blk3 = vec![0x33u8; block_size as usize];
        pwrite_full(local_file.as_raw_fd(), &blk1, data_begin).unwrap();
        pwrite_full(
            local_file.as_raw_fd(),
            &blk2,
            data_begin + u64::from(block_size),
        )
        .unwrap();
        pwrite_full(
            local_file.as_raw_fd(),
            &blk3,
            data_begin + 2 * u64::from(block_size),
        )
        .unwrap();

        let sink = RecordingSink::new(full_len);
        let mut precomputed = std::collections::HashMap::new();
        let dirty_blocks = [1u32, 2u32, 3u32];
        // 6144 bytes = 1.5 blocks: read 1 covers full blk1 + first half of blk2;
        // read 2 covers second half of blk2 + full blk3.
        let mut small_buf = vec![0u8; (block_size as usize) + (block_size as usize) / 2];
        let mut ctx = PublishCtx {
            local_fd: local_file.as_raw_fd(),
            shared_fd: &sink,
            local_path: local_path.to_str().unwrap(),
            shared_path: "shared.img",
            block_bytes: u64::from(block_size),
            chunk: 0,
            dirty_blocks: &dirty_blocks,
            zero_crc: crc32c_zero_page(block_size),
            precomputed_crcs: Some(&mut precomputed),
        };
        copy_file_range_bytes(
            &mut ctx,
            data_begin,
            1,
            data_begin,
            3 * u64::from(block_size),
            &mut small_buf,
            true,
        );

        assert_eq!(precomputed.get(&(0, 1)), Some(&crc32c(&blk1)));
        assert_eq!(
            precomputed.get(&(0, 2)),
            None,
            "block split across buffer chunks should be skipped and fall back to pread_full"
        );
        assert_eq!(precomputed.get(&(0, 3)), Some(&crc32c(&blk3)));

        let mut local_map = vec![CUBESTOR_ABSENT; total_pages];
        local_map[0] = 1;
        local_map[1] = 2;
        local_map[2] = 3;
        let limiter = DirectionLimit::off();
        sync_dirty_crc_pages(
            local_file.as_raw_fd(),
            local_path.to_str().unwrap(),
            &info,
            "shared.img",
            &info,
            &sink,
            &limiter,
            &local_map,
            &[0, 1, 2],
            &precomputed,
        );

        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            0,
        );
        let crc_begin = chunk_crc_begin(meta, info.chunk_blocks, info.block_size);
        let data = sink.data.lock().unwrap();
        let read_crc = |p: usize| -> u32 {
            let s = crc_begin as usize + p * 4;
            u32::from_le_bytes(data[s..s + 4].try_into().unwrap())
        };
        assert_eq!(read_crc(0), crc32c(&blk1));
        assert_eq!(read_crc(1), crc32c(&blk2));
        assert_eq!(read_crc(2), crc32c(&blk3));

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn sync_dirty_crc_pages_splits_writes_when_gap_exceeds_bridge_limit() {
        struct SparseRecordingSink {
            reads: std::sync::Mutex<Vec<(u64, usize)>>,
            writes: std::sync::Mutex<Vec<(u64, usize)>>,
        }
        impl SharedSink for SparseRecordingSink {
            fn read_exact(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
                self.reads.lock().unwrap().push((offset, buf.len()));
                buf.fill(0);
                Ok(())
            }
            fn write_exact(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
                self.writes.lock().unwrap().push((offset, buf.len()));
                Ok(())
            }
            fn file_len(&self) -> io::Result<u64> {
                Ok(0)
            }
            fn datasync(&self) -> io::Result<()> {
                Ok(())
            }
            fn discard(&self, _offset: u64, _len: u64) -> io::Result<()> {
                Ok(())
            }
            fn try_lock(&self) -> io::Result<bool> {
                Ok(true)
            }
        }

        let block_size = 4096u32;
        let max_gap_entries = (SYNC_MAX_BRIDGE_BYTES / 4).max(1);
        let nentries = max_gap_entries + 4;
        let mut info = CubestorHeader::with_journal_verify(
            (nentries as u64) * u64::from(block_size),
            "vol",
            "",
            block_size,
            0,
            true,
        )
        .expect("header");
        info.nentries = nentries as u32;
        info.chunk_blocks = nentries as u32;
        info.block_count = nentries as u32;
        info.chunk_count = 1;

        let far_page = max_gap_entries + 2; // gap = max_gap_entries + 1 > max_gap_entries
        let mut local_map = vec![CUBESTOR_ABSENT; nentries];
        local_map[0] = 1;
        local_map[far_page] = 2;

        let mut precomputed = std::collections::HashMap::new();
        precomputed.insert((0usize, 1u32), 0x1111_2222u32);
        precomputed.insert((0usize, 2u32), 0x3333_4444u32);

        let sink = SparseRecordingSink {
            reads: std::sync::Mutex::new(Vec::new()),
            writes: std::sync::Mutex::new(Vec::new()),
        };
        let limiter = DirectionLimit::off();
        sync_dirty_crc_pages(
            -1,
            "local.img",
            &info,
            "shared.img",
            &info,
            &sink,
            &limiter,
            &local_map,
            &[0, far_page],
            &precomputed,
        );

        let meta = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            0,
        );
        let crc_begin = chunk_crc_begin(meta, info.chunk_blocks, info.block_size);
        assert!(
            sink.reads.lock().unwrap().is_empty(),
            "gaps exceeding SYNC_MAX_BRIDGE_BYTES / 4 must split without RMW reads"
        );
        assert_eq!(
            *sink.writes.lock().unwrap(),
            vec![(crc_begin, 4), (crc_begin + (far_page as u64) * 4, 4)],
            "gaps exceeding bridge limit must emit two separate CRC writes"
        );
    }

    #[test]
    fn format_local_flags_renders_all_bits() {
        assert_eq!(format_local_flags(0), "0");
        assert_eq!(
            format_local_flags(CUBESTOR_L_F_RECLAIMABLE | CUBESTOR_L_F_READONLY),
            "reclaimable readonly"
        );
        assert_eq!(
            format_local_flags(
                CUBESTOR_L_F_FOLLOW
                    | CUBESTOR_L_F_DELTA
                    | CUBESTOR_L_F_FALLBACK
                    | CUBESTOR_L_F_RECLAIMABLE
                    | CUBESTOR_L_F_READONLY
            ),
            "follow delta fallback reclaimable readonly"
        );
        assert_eq!(format_local_flags(1u64 << 40), "0x10000000000");
        assert_eq!(
            format_local_flags(CUBESTOR_L_F_READONLY | (1u64 << 40)),
            "readonly 0x10000000000"
        );
    }

    #[test]
    fn space_stats_are_global_backend_gauges() {
        let sample = parse_sample("ok\nscope global\nbackend.read.ops 0\nlocal_space_emergency_active 1\nscope export vol\nbackend.read.ops 0\nend\n");
        let gauge = "local_space_emergency_active 1";
        let table = render_stats(&sample, None, 0.0, StatsSource::All, None);
        assert_eq!(table.matches(gauge).count(), 1);
        assert!(!render_stats(&sample, None, 0.0, StatsSource::Frontend, None).contains(gauge));
    }

    #[test]
    fn stats_table_prints_cumulative_and_interval_columns() {
        let text = "\
ok
scope global
nbd.read.ops 10
nbd.read.bytes 4096
nbd.write.ops 2
nbd.write.bytes 8192
nbd.errors 1
nbd.latency.lt_100us 8
nbd.latency.lt_1ms 2
nbd.latency.lt_10ms 2
nbd.latency.lt_100ms 0
nbd.latency.ge_100ms 0
scope export vol
frontend.read.ops 4
frontend.read.bytes 16384
frontend.write.ops 0
frontend.write.bytes 0
frontend.errors 0
frontend.latency.lt_100us 4
frontend.latency.lt_1ms 0
frontend.latency.lt_10ms 0
frontend.latency.lt_100ms 0
frontend.latency.ge_100ms 0
end
";
        let sample = parse_sample(text);
        let table = render_stats(&sample, None, 0.0, StatsSource::All, None);
        assert!(table.contains("frontend  cumulative"));
        assert!(table.contains("NAME                r_ops"));
        assert!(table.contains("vol"));
        assert!(table.contains("16.0"));
        assert!(table.contains("100.0%"));
        assert!(table.contains("nbd  cumulative"));
        assert!(!table.contains("backend  cumulative"));

        let mut later = text.replace("frontend.read.ops 4", "frontend.read.ops 8");
        later = later.replace("frontend.read.bytes 16384", "frontend.read.bytes 32768");
        let next = parse_sample(&later);
        let interval = render_stats(
            &next,
            Some(&sample),
            2.0,
            StatsSource::Frontend,
            Some("21:08:02"),
        );
        assert!(interval.contains("21:08:02  frontend  interval 2.000s"));
        assert!(interval.contains("r/s"));
        assert!(interval.contains("2.0"));
        assert!(interval.contains("8.0"));
        assert!(!interval.contains("nbd"));
    }

    #[test]
    fn perf_table_prints_legend_percentiles_and_interval_deltas() {
        let b10 = cubestor::perf::bucket_index(10_000);
        let b30 = cubestor::perf::bucket_index(30_000);
        let b100 = cubestor::perf::bucket_index(100_000);
        let text = format!(
            "ok\nenabled 1\nworker nbd-w0\nop read\n\
             stage proto count=10 total_ns=100000 bins={b10}:10\n\
             stage local count=10 total_ns=300000 bins={b30}:10\n\
             stage total count=10 total_ns=1000000 bins={b100}:10\n\
             worker nbd-w1\nend\n"
        );
        let sample = parse_perf_sample(&text);
        let table = render_perf_table(&sample, None, 0.0, "all", false, true, None);
        assert!(
            table.contains("Perf latency (us): p50/p90/p99 per stage"),
            "{table}"
        );
        assert!(table.contains("proto    frontend recv/send"), "{table}");
        // Legend always documents throttle so later interval tables stay self-explanatory,
        // while the table header omits the throttle column until triggered or --all-stages.
        assert!(table.contains("throttle rate-limit defer wait"), "{table}");
        let header_line = table
            .lines()
            .find(|l| l.starts_with("WORKER"))
            .expect("table header");
        assert!(!header_line.contains("throttle"), "{header_line}");
        assert!(table.contains("nbd-w0"), "{table}");
        assert!(table.contains("nbd-w1"), "{table}");
        assert!(table.contains("ALL"), "{table}");

        let text2 = format!(
            "ok\nenabled 1\nworker nbd-w0\nop read\n\
             stage proto count=20 total_ns=200000 bins={b10}:20\n\
             stage local count=20 total_ns=600000 bins={b30}:20\n\
             stage throttle count=2 total_ns=200000 bins={b100}:2\n\
             stage total count=20 total_ns=2000000 bins={b100}:20\n\
             worker nbd-w1\nend\n"
        );
        let next = parse_perf_sample(&text2);
        let interval = render_perf_table(
            &next,
            Some(&sample),
            2.0,
            "all",
            false,
            false,
            Some("12:00:00"),
        );
        assert!(
            interval.contains("12:00:00  perf  op=all  interval 2.000s"),
            "{interval}"
        );
        assert!(interval.contains("iops"), "{interval}");
        assert!(interval.contains("throttle"), "{interval}");
        assert!(interval.contains("5.0"), "{interval}");
    }

    #[test]
    fn clone_source_sync_failure_marks_only_the_original_device_written_inode() {
        let dir = env::temp_dir().join(format!("cubestor-clone-sync-{}", process::id()));
        fs::create_dir(&dir).unwrap();
        let path = dir.join("parent");
        let original = dir.join("original");
        for written in [false, true] {
            cubestor::backend::local::create(&dir, "parent", 1 << 20, 0, 4096).unwrap();
            let src = fs::File::open(&path).unwrap();
            let mut info = read_header(src.as_raw_fd()).unwrap();
            if written {
                info.last_dev_write_time = 123;
                let mut raw = [0; CUBESTOR_HEADER_SIZE];
                info.store_local(&mut raw);
                let fd = fs::OpenOptions::new().write(true).open(&path).unwrap();
                pwrite_full(fd.as_raw_fd(), &raw, info.local_header_begin).unwrap();
            }
            let mut side = CloneSide::prepare(
                dir.to_str().unwrap(),
                "parent",
                "child",
                src.into(),
                0,
                "child",
                "parent",
                new_volume_uuid().unwrap(),
                info.uuid,
                0,
                Some(&info),
                false,
                false,
                0,
                None,
            );
            let reopen =
                |path: &Path| read_header(fs::File::open(path).unwrap().as_raw_fd()).unwrap();
            if written {
                // A destination failure alone must not poison the parent.
                let full = fs::OpenOptions::new()
                    .write(true)
                    .open("/dev/full")
                    .unwrap();
                let dst = side.dst_fd.replace(full.into());
                assert!(side.copy_in_place(None).is_err());
                assert!(check_publishable(&reopen(&path), "parent").is_ok());
                side.dst_fd = dst;
            }
            // A replacement at the old path must never receive the marker.
            fs::rename(&path, &original).unwrap();
            cubestor::backend::local::create(&dir, "parent", 1 << 20, 0, 4096).unwrap();
            FAIL_FDATASYNC.set(Some(libc::ENOSPC));
            let err = side.copy_in_place(None).unwrap_err();
            assert_eq!(err.errno, libc::ENOSPC);
            assert!(!err.message.contains("cannot persist"), "{err}");
            assert!(check_publishable(&reopen(&path), "parent").is_ok());
            assert_eq!(
                check_publishable(&reopen(&original), "original").is_err(),
                written
            );
            side.cleanup();
            fs::remove_file(&original).unwrap();

            fs::remove_file(&path).unwrap();
        }
        fs::remove_dir(&dir).unwrap();
    }

    #[test]
    fn export_rechecks_write_error_before_publishing_header() {
        let dir = env::temp_dir().join(format!("cubestor-export-recheck-{}", process::id()));
        fs::create_dir(&dir).unwrap();
        let root = StagedShared { dir };
        cubestor::backend::local::create(&root.dir, "vol", 1 << 20, 0, 4096).unwrap();
        let path = root.dir.join("vol");
        let src = open_export_image(path.to_str().unwrap(), true);
        let writer = open_path(&path, libc::O_RDWR | libc::O_CLOEXEC, 0).unwrap();
        persist_write_error(&writer, src.info.local_header_begin).unwrap();
        let out = fs::File::create_new(root.dir.join("dest")).unwrap();
        let err =
            write_exported_cubestor(&ExportSources::single(&src), out.as_raw_fd(), "vol", "dest")
                .unwrap_err();
        assert_eq!(err.errno, libc::EIO);
        assert_eq!(err.code, Some(ErrorCode::VolumeWriteErrorSeen));
        assert!(!peek_cubestor_magic(out.as_raw_fd()));
    }

    #[test]
    fn write_error_rejects_synced_sources_and_late_publication() {
        let initial = CubestorHeader::new_empty(1 << 20, "vol", "").unwrap();
        let mut current = initial.clone();
        current.local_flags |= CUBESTOR_L_F_WRITE_ERROR_SEEN;
        for state in [CUBESTOR_SYNC_UNSYNCED, CUBESTOR_SYNC_SYNCED] {
            current.sync_state = state;
            let err = check_publishable(&current, "vol").unwrap_err();
            assert_eq!(err.errno, libc::EIO);
            assert_eq!(err.code, Some(ErrorCode::VolumeWriteErrorSeen));
            assert!(err.message.contains("WRITE_ERROR_SEEN"));
            let mut raw = [0; CUBESTOR_HEADER_SIZE];
            current.store_local(&mut raw);
            let before = raw;
            let err = prepare_synced_header(&initial, &mut raw, 123, "vol").unwrap_err();
            assert_eq!(err.errno, libc::EIO);
            assert_eq!(err.code, Some(ErrorCode::VolumeWriteErrorSeen));
            assert_eq!(raw, before);
        }
    }

    fn light_flush_binding(control: &str) -> DeviceBinding {
        DeviceBinding {
            major: 43,
            minor: 0,
            frontend: "nbd".into(),
            dev: "nbd0".into(),
            sysfs_ino: 10,
            export: "vol".into(),
            instance: "127.0.0.1:10809".into(),
            control: control.into(),
            pid: process::id(),
            gen: 1,
        }
    }

    #[test]
    fn light_flush_checks_only_the_original_attachment() {
        let binding = light_flush_binding("127.0.0.1:10810");
        let mut reused = binding.clone();
        reused.gen += 1;
        let no_sync = || panic!("unexpected device fsync");
        finish_light_flush(None, || Ok(None), no_sync).unwrap();
        for after in [None, Some(&reused)] {
            assert_eq!(
                finish_light_flush(Some(&binding), || Ok(after.cloned()), no_sync)
                    .unwrap_err()
                    .errno,
                libc::ESTALE
            );
        }
        assert_eq!(
            finish_light_flush(Some(&binding), || Ok(Some(binding.clone())), no_sync)
                .unwrap_err()
                .errno,
            libc::EACCES
        );
        assert_eq!(
            try_check_write("/tmp/unused", "vol\nSTATS", 0)
                .unwrap_err()
                .1,
            libc::EINVAL
        );
        assert_eq!(
            nvme_flush_endpoint("traddr=::1,trsvcid=4420,src_addr=::1\n"),
            Some("[::1]:4420".parse().unwrap()),
        );
    }

    #[test]
    fn light_flush_syncs_once_then_rechecks_binding_and_write_errors() {
        let path = env::temp_dir().join(format!("lf-{}-{}.ctl", process::id(), mono_ns()));
        let listener = std::os::unix::net::UnixListener::bind(&path).unwrap();
        let binding = light_flush_binding(path.to_str().unwrap());
        let server = thread::spawn(move || {
            let ready = "ok\nend\n";
            let emergency = "ok\nneed_flush 1\nend\n";
            let failed = "error code=VOLUME_WRITE_ERROR_SEEN errno=5 vol: previous write failure recorded (WRITE_ERROR_SEEN)\n";
            for reply in [
                ready, failed, // no device fsync
                emergency, emergency, // still in Emergency after fsync
                emergency, failed,    // delayed error during fsync
                emergency, // fsync fails
                emergency, // device reused during fsync
                emergency, // daemon disappears before recheck
            ] {
                let (mut sock, _) = listener.accept().unwrap();
                let mut command = [0; b"CHECK_WRITE vol\n".len()];
                sock.read_exact(&mut command).unwrap();
                assert_eq!(&command, b"CHECK_WRITE vol\n");
                sock.write_all(reply.as_bytes()).unwrap();
            }
        });
        let current = || Ok(Some(binding.clone()));
        let no_sync = || panic!("unexpected device fsync");
        finish_light_flush(Some(&binding), current, no_sync).unwrap();
        let marked = finish_light_flush(Some(&binding), current, no_sync).unwrap_err();
        assert_eq!(marked.errno, libc::EIO);
        assert_eq!(marked.code, Some(ErrorCode::VolumeWriteErrorSeen));

        let mut syncs = 0;
        finish_light_flush(Some(&binding), current, || {
            syncs += 1;
            Ok(())
        })
        .unwrap();
        assert_eq!(syncs, 1);
        let err = finish_light_flush(Some(&binding), current, || Ok(())).unwrap_err();
        assert_eq!(err.code, Some(ErrorCode::VolumeWriteErrorSeen));
        assert_eq!(
            err.message,
            "vol: previous write failure recorded (WRITE_ERROR_SEEN)"
        );
        let err = finish_light_flush(Some(&binding), current, || {
            Err(io::Error::from_raw_os_error(libc::ENOSPC))
        })
        .unwrap_err();
        assert_eq!(err.errno, libc::ENOSPC);
        assert_eq!(err.code, None);
        assert!(err.message.starts_with("device fsync failed:"));

        let mut after = binding.clone();
        let err = finish_light_flush(
            Some(&binding),
            || {
                let snapshot = after.clone();
                after.gen += 1;
                Ok(Some(snapshot))
            },
            || Ok(()),
        )
        .unwrap_err();
        assert_eq!(err.errno, libc::ESTALE);
        let err = finish_light_flush(Some(&binding), current, || {
            fs::remove_file(path).unwrap();
            Ok(())
        })
        .unwrap_err();
        assert_eq!(err.code, Some(ErrorCode::DaemonUnavailable));
        server.join().unwrap();
    }

    #[test]
    fn light_flush_times_out_on_unresponsive_daemon() {
        let path = env::temp_dir().join(format!("lf-stall-{}-{}.ctl", process::id(), mono_ns()));
        let listener = std::os::unix::net::UnixListener::bind(&path).unwrap();
        let (done, wait) = std::sync::mpsc::channel::<()>();
        let server = thread::spawn(move || {
            let (_sock, _) = listener.accept().unwrap();
            let _ = wait.recv_timeout(cubestor::control::CONTROL_IO_TIMEOUT * 3);
        });
        let err = try_check_write(path.to_str().unwrap(), "vol", process::id()).unwrap_err();
        drop(done);
        server.join().unwrap();
        fs::remove_file(path).unwrap();
        assert_eq!(err.1, libc::ETIMEDOUT);
    }

    #[test]
    fn light_flush_unix_control_checks_owner_and_propagates_errors() {
        let path = env::temp_dir().join(format!(
            "cubestor-check-{}-{}.ctl",
            process::id(),
            mono_ns()
        ));
        let listener = std::os::unix::net::UnixListener::bind(&path).unwrap();
        let control = path.to_str().unwrap();
        let server = thread::spawn(move || {
            let (mut wrong, _) = listener.accept().unwrap();
            assert_eq!(wrong.read(&mut [0]).unwrap(), 0);
            for reply in [
                "ok\nend\n",
                "error errno=28 write failed\n",
                "error code=VOLUME_NOT_FOUND errno=2 vol: not attached\n",
                "error code=FUTURE_CODE_2 errno=28 vol: disk full\n",
                "ok\n",
            ] {
                let (mut sock, _) = listener.accept().unwrap();
                let mut command = [0; b"CHECK_WRITE vol\n".len()];
                sock.read_exact(&mut command).unwrap();
                assert_eq!(&command, b"CHECK_WRITE vol\n");
                sock.write_all(reply.as_bytes()).unwrap();
            }
        });
        assert_eq!(
            try_check_write(control, "vol", process::id() + 1)
                .unwrap_err()
                .1,
            libc::ESTALE
        );
        try_check_write(control, "vol", process::id()).unwrap();
        assert_eq!(
            try_check_write(control, "vol", process::id())
                .unwrap_err()
                .1,
            libc::ENOSPC
        );
        assert_eq!(
            try_check_write(control, "vol", process::id()).unwrap_err(),
            (
                Some(ErrorCode::VolumeNotFound),
                libc::ENOENT,
                "vol: not attached".into()
            )
        );
        assert_eq!(
            try_check_write(control, "vol", process::id()).unwrap_err(),
            (None, libc::ENOSPC, "vol: disk full".into())
        );
        assert_eq!(
            try_check_write(control, "vol", process::id())
                .unwrap_err()
                .1,
            libc::EPROTO
        );
        server.join().unwrap();
        fs::remove_file(path).unwrap();
    }

    #[test]
    fn control_response_recognizes_only_structured_error_fields() {
        let parse = |line: &str| {
            validate_control_response("/run/test.sock", &format!("error {line}\n")).unwrap_err()
        };
        for line in [
            "code= errno=2 empty code",
            "code=bad-name errno=2 invalid code",
            "code=VOLUME_WRITE_ERROR_SEEN missing errno",
            "code=VOLUME_WRITE_ERROR_SEEN errno=0 invalid errno",
            "code=VOLUME_WRITE_ERROR_SEEN errno=-1 invalid errno",
            "code=VOLUME_WRITE_ERROR_SEEN errno=2147483648 overflow",
            "code=UNKNOWN code=VOLUME_WRITE_ERROR_SEEN errno=5 duplicate code",
        ] {
            assert_eq!(parse(line), (None, libc::EIO, line.to_string()));
        }
        let message = "code=VOLUME_WRITE_ERROR_SEEN errno=5 in message";
        assert_eq!(
            parse(&format!("errno=2 {message}")),
            (None, libc::ENOENT, message.to_string())
        );
    }

    #[test]
    fn control_response_rejects_truncated_and_invalid_replies() {
        assert!(validate_control_response("/run/test.sock", "ok\nenabled 1\nend\n").is_ok());
        assert_eq!(
            validate_control_response("/run/test.sock", "ok\nenabled 1\nworker nbd-w0\n")
                .unwrap_err()
                .1,
            libc::EPROTO
        );
        assert_eq!(
            validate_control_response("/run/test.sock", "error bad op\n")
                .unwrap_err()
                .1,
            libc::EIO
        );
        assert_eq!(
            validate_control_response(
                "/run/test.sock",
                &format!("error errno={} vol: unpublished writes\n", libc::EINVAL),
            )
            .unwrap_err(),
            (None, libc::EINVAL, "vol: unpublished writes".to_string())
        );
        assert_eq!(
            validate_control_response(
                "/run/test.sock",
                "error errno=5 WRITE_ERROR_SEEN: read failed\n"
            )
            .unwrap_err(),
            (None, libc::EIO, "WRITE_ERROR_SEEN: read failed".to_string())
        );
        assert_eq!(
            validate_control_response("/run/test.sock", "garbage\n")
                .unwrap_err()
                .1,
            libc::EPROTO
        );
    }

    #[test]
    fn control_endpoint_defaults_for_all_frontend_protocols() {
        let base = cubestor::control::default_control_dir();
        assert_eq!(
            control_config_endpoint(&None, "127.0.0.1:10809"),
            base.join("127.0.0.1-10809.ctl").to_string_lossy()
        );
        assert_eq!(
            control_config_endpoint(&None, "127.0.0.1:4420"),
            base.join("127.0.0.1-4420.ctl").to_string_lossy()
        );
        assert_eq!(
            control_config_endpoint(&None, "127.0.0.1:10810"),
            base.join("127.0.0.1-10810.ctl").to_string_lossy()
        );
        assert_eq!(
            resolve_attach_control(None, "127.0.0.1:4420").as_deref(),
            Some(base.join("127.0.0.1-4420.ctl").to_string_lossy().as_ref())
        );
        assert_eq!(
            resolve_attach_control(Some("/tmp/custom.ctl"), "127.0.0.1:4420").as_deref(),
            Some("/tmp/custom.ctl")
        );
        // Matching --config listen uses the configured control socket directly.
        assert_eq!(
            resolve_attach_control_with(
                None,
                "127.0.0.1:4420",
                Some("127.0.0.1:4420"),
                Some("/run/cfg.ctl"),
                |_| Some("/run/proc.ctl".to_string()),
            )
            .as_deref(),
            Some("/run/cfg.ctl")
        );
        // Overriding --listen to a different multi-instance daemon must NOT reuse
        // the unrelated config control socket.
        assert_eq!(
            resolve_attach_control_with(
                None,
                "127.0.0.1:19999",
                Some("127.0.0.1:4420"),
                Some("/run/cfg.ctl"),
                |_| Some("/run/other.ctl".to_string()),
            )
            .as_deref(),
            Some("/run/other.ctl")
        );
        assert_eq!(
            resolve_attach_control_with(
                None,
                "127.0.0.1:19999",
                Some("127.0.0.1:4420"),
                Some("/run/cfg.ctl"),
                |_| None,
            )
            .as_deref(),
            Some(base.join("127.0.0.1-19999.ctl").to_string_lossy().as_ref())
        );
    }

    #[test]
    fn volume_types_map_to_priority_values() {
        assert_eq!(parse_volume_type("temporary"), 0);
        assert_eq!(parse_volume_type("snapshot"), 10);
        assert_eq!(parse_volume_type("checkpoint"), 20);
        assert_eq!(parse_volume_type("template"), 30);
        assert_eq!(parse_volume_type("image"), 40);
        assert_eq!(resolve_volume_priority(None, None), 0);
        assert_eq!(resolve_volume_priority(Some(9), None), 9);
        assert_eq!(resolve_volume_priority(None, Some("template")), 30);
        assert_eq!(resolve_volume_priority(None, Some("image")), 40);
    }

    #[test]
    fn command_help_is_detailed_and_the_overview_is_not() {
        let overview = overview_text();
        assert!(overview.contains("cubestorcli --config FILE create"));
        assert!(overview.contains("cubestorcli --config FILE attach"));
        assert!(overview.contains("cubestorcli --config FILE stats"));
        assert!(overview.contains("COMMAND --help"));
        assert!(!overview.contains("--iops"));
        assert!(!overview.contains("--interval"));

        let sync = help_text(&["sync".to_string(), "--help".to_string()]);
        assert!(sync.contains("--iops"));
        assert!(sync.contains("sync-iops"));
        assert!(sync.contains("--bandwidth"));

        let nested = help_text(&[
            "overlay".to_string(),
            "sync".to_string(),
            "--name".to_string(),
            "vol".to_string(),
            "--help".to_string(),
        ]);
        assert!(nested.contains("--iops"));

        assert!(overview.contains("--quiet"));

        let info = help_text(&["info".to_string(), "--help".to_string()]);
        assert!(info.contains("--size"));

        let create = help_text(&["create".to_string(), "--help".to_string()]);
        assert!(create.contains("--type TYPE"));
        assert!(create.contains("mutually exclusive") || create.contains("Cannot be combined"));
        let detach = help_text(&["detach".to_string(), "--help".to_string()]);
        assert!(!detach.contains("--light"));
        assert!(detach.contains("sync_file_range"));
        assert!(detach.contains("flush --device PATH"));
        assert!(detach.contains("/dev/nvmeXnY"));

        assert_eq!(kernel_device_kind("/dev/nbd0"), Some(KernelDevice::Nbd));
        assert_eq!(kernel_device_kind("nbd12"), Some(KernelDevice::Nbd));
        assert_eq!(kernel_device_kind("/dev/nvme0n1"), Some(KernelDevice::Nvme));
        assert_eq!(kernel_device_kind("nvme1n2"), Some(KernelDevice::Nvme));
        assert_eq!(kernel_device_kind("/dev/sda"), None);
        assert_eq!(kernel_device_kind("nvme0"), None);

        let reclaim = help_text(&["reclaim".to_string(), "--help".to_string()]);
        assert!(reclaim.contains("--level 0|1|2") || reclaim.contains("--level N"));
        assert!(reclaim.contains("dry run"));

        let stats = help_text(&["--help".to_string(), "stats".to_string()]);
        assert!(stats.contains("--interval"));
        assert!(stats.contains("--source"));

        let list = help_text(&["list".to_string(), "-h".to_string()]);
        assert!(list.contains("list COMMAND"));
        assert!(list.contains("volume"));
        assert!(!list.contains("--local-dir"));
        let volume = help_text(&["list".to_string(), "volume".to_string(), "-h".to_string()]);
        assert!(volume.contains("list volume"));
        assert!(volume.contains("--local-dir"));
        assert!(overview_text().contains("cubestorcli --config FILE export"));
        assert!(overview_text().contains("cubestorcli --config FILE list\n"));
        assert!(!overview_text().contains("nbd list"));
        assert!(!overview_text().contains("--listen ADDR"));
        assert!(!overview_text().contains("--frontend"));
        assert!(!overview_text().contains("following [backend]"));
        assert!(!overview_text().contains("following [frontend]"));
    }

    #[test]
    fn nvme_detach_checks_state_and_propagates_device_errors() {
        let dir = env::temp_dir().join(format!("nvme-detach-{}-{}", process::id(), mono_ns()));
        fs::create_dir(&dir).unwrap();
        let mut ns = NvmeNamespace {
            controller: "nvme0".into(),
            device: dir.join("missing").to_string_lossy().into_owned(),
            name: "disk".into(),
            nqn: cubestor::frontend::nvme::nqn_for_export("disk").unwrap(),
            size: 4096,
            blocksize: 512,
            readonly: false,
        };
        for (state, errno) in [("connecting\n", libc::ENOTCONN), ("live\n", libc::ENOENT)] {
            fs::write(dir.join("state"), state).unwrap();
            let err = writeback_nvme_before_detach(&ns, &dir).unwrap_err();
            assert_eq!(err.raw_os_error(), Some(errno));
        }
        ns.readonly = true;
        writeback_nvme_before_detach(&ns, &dir).unwrap();
        fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn nvme_delete_keeps_the_original_attribute_across_writeback() {
        let dir = env::temp_dir().join(format!("nvme-delete-{}-{}", process::id(), mono_ns()));
        fs::create_dir(&dir).unwrap();
        let attr = dir.join("delete_controller");
        let old = dir.join("original");
        fs::write(&attr, b"").unwrap();
        fs::write(dir.join("subsysnqn"), "original\n").unwrap();
        nvme_delete_controller(&dir, "original", || {
            fs::rename(&attr, &old).unwrap();
            fs::write(&attr, b"").unwrap();
            fs::write(dir.join("subsysnqn"), "replacement\n").unwrap();
        })
        .unwrap();
        assert_eq!(fs::read(old).unwrap(), b"1");
        assert!(fs::read(&attr).unwrap().is_empty());
        wait_nvme_gone(&dir, "original", "disk").unwrap();
        nvme_delete_controller(&dir, "original", || panic!("wrong controller")).unwrap();
        assert!(fs::read(&attr).unwrap().is_empty());
        fs::remove_dir_all(dir).unwrap();

        for errno in [libc::ENOENT, libc::ENODEV, libc::ESHUTDOWN] {
            assert!(nvme_delete_raced(&io::Error::from_raw_os_error(errno)));
        }
        assert!(!nvme_delete_raced(&io::Error::from_raw_os_error(libc::EIO)));
    }

    #[test]
    fn nvme_detach_continues_after_delete_and_poll_errors() {
        use cubestor::bindings::{read_binding, write_binding, DeviceBinding};

        let root = env::temp_dir().join(format!("nvme-batch-{}-{}", process::id(), mono_ns()));
        let bindings = root.join("bindings");
        let mut namespaces = Vec::new();
        for id in 0..3 {
            let controller = format!("nvme{id}");
            let dev = format!("{controller}n1");
            let dir = root.join(&controller);
            fs::create_dir_all(&dir).unwrap();
            // First delete fails, second has vanished but cannot be verified,
            // and the third is already gone and must still be cleaned up.
            match id {
                0 => fs::create_dir(dir.join("delete_controller")).unwrap(),
                1 => fs::create_dir(dir.join("subsysnqn")).unwrap(),
                _ => {}
            }
            let name = format!("disk{id}");
            write_binding(
                &bindings,
                &DeviceBinding {
                    major: 0,
                    minor: id,
                    frontend: "nvme".into(),
                    dev: dev.clone(),
                    sysfs_ino: 0,
                    export: name.clone(),
                    instance: "test".into(),
                    control: String::new(),
                    pid: 0,
                    gen: 1,
                },
            )
            .unwrap();
            namespaces.push(NvmeNamespace {
                controller,
                device: root.join(dev).to_string_lossy().into_owned(),
                nqn: cubestor::frontend::nvme::nqn_for_export(&name).unwrap(),
                name,
                size: 4096,
                blocksize: 512,
                readonly: false,
            });
        }
        let selected: Vec<_> = namespaces.iter().collect();
        let err =
            disconnect_nvme_namespaces_at(&selected, root.to_str(), &root, &bindings).unwrap_err();
        assert_eq!(err.errno, libc::EISDIR);
        assert!(err.message.contains("nvme0/delete_controller"));
        assert!(read_binding(&bindings, 0, 0).is_some());
        assert!(read_binding(&bindings, 0, 1).is_some());
        assert!(read_binding(&bindings, 0, 2).is_none());
        fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn nvme_sysfs_polling_backs_off_after_twenty_misses() {
        assert_eq!(nvme_poll_delay(0), Duration::from_millis(1));
        assert_eq!(nvme_poll_delay(19), Duration::from_millis(1));
        assert_eq!(nvme_poll_delay(20), Duration::from_millis(5));
        assert_eq!(nvme_poll_delay(1000), Duration::from_millis(5));
    }

    #[test]
    fn nvme_named_scan_keeps_all_exact_matches_at_the_requested_endpoint() {
        let root = env::temp_dir().join(format!("nvme-scan-{}-{}", process::id(), mono_ns()));
        for (id, name, port) in [
            (0, "disk", 4420),
            (1, "disk-old", 4420),
            (2, "disk", 4421),
            (3, "disk", 4420),
        ] {
            let dir = root.join(format!("nvme/nvme{id}"));
            fs::create_dir_all(dir.join(format!("nvme{id}n1"))).unwrap();
            let nqn = cubestor::frontend::nvme::nqn_for_export(name).unwrap();
            fs::write(dir.join("subsysnqn"), format!("{nqn}\n")).unwrap();
            fs::write(
                dir.join("address"),
                format!("traddr=127.0.0.1,trsvcid={port}\n"),
            )
            .unwrap();
        }
        let listen = Some("127.0.0.1:4420");
        let matches = scan_nvme_namespaces(&root, listen, Some("disk"));
        let devices: Vec<_> = matches.iter().map(|ns| ns.device.as_str()).collect();
        assert_eq!(devices, ["/dev/nvme0n1", "/dev/nvme3n1"]);
        assert!(scan_nvme_namespaces(&root, listen, Some("missing")).is_empty());
        assert_eq!(scan_nvme_namespaces(&root, listen, None).len(), 3);
        assert_eq!(scan_nvme_namespaces(&root, None, Some("disk")).len(), 3);
        fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn nvme_fabrics_connect_format_and_reply_parsing() {
        let minimal = NvmeConnectOpts {
            traddr: "127.0.0.1",
            trsvcid: 4420,
            nqn: "nqn.2026-11.io.cubestor:disk",
            hostnqn: None,
            hostid: None,
            reconnect_delay: None,
            ctrl_loss_tmo: None,
            keep_alive_tmo: None,
            nr_io_queues: None,
        };
        assert_eq!(
            format_nvme_fabrics_connect(&minimal),
            "transport=tcp,traddr=127.0.0.1,trsvcid=4420,nqn=nqn.2026-11.io.cubestor:disk,keep_alive_tmo=120"
        );
        assert!(format_nvme_fabrics_connect(&NvmeConnectOpts {
            keep_alive_tmo: Some(0),
            ..minimal
        })
        .ends_with(",keep_alive_tmo=0"));

        let full = format_nvme_fabrics_connect(&NvmeConnectOpts {
            traddr: "::1",
            trsvcid: 14420,
            nqn: "nqn.2026-11.io.cubestor:vol1",
            hostnqn: Some("nqn.2014-08.org.nvmexpress:uuid:1111"),
            hostid: Some("2222"),
            reconnect_delay: Some(2),
            ctrl_loss_tmo: Some(-1),
            keep_alive_tmo: Some(15),
            nr_io_queues: Some(4),
        });
        assert_eq!(
            full,
            "transport=tcp,traddr=::1,trsvcid=14420,nqn=nqn.2026-11.io.cubestor:vol1,\
             hostnqn=nqn.2014-08.org.nvmexpress:uuid:1111,hostid=2222,\
             reconnect_delay=2,ctrl_loss_tmo=-1,keep_alive_tmo=15,nr_io_queues=4"
        );

        assert_eq!(
            parse_nvme_fabrics_instance("instance=3,cntlid=1\n"),
            Some(3)
        );
        assert_eq!(parse_nvme_fabrics_instance("instance=0\n"), Some(0));
        assert_eq!(parse_nvme_fabrics_instance("cntlid=1\n"), None);
    }

    #[test]
    fn resolve_io_queues_honors_default_override_and_thread_cpu_caps() {
        // Default 4 when neither CLI nor config overrides.
        assert_eq!(resolve_effective_io_queues(None, 4, 16, 64), 4);
        // CLI override can scale both down and up (A2 semantics).
        assert_eq!(resolve_effective_io_queues(Some(2), 4, 16, 64), 2);
        assert_eq!(resolve_effective_io_queues(Some(8), 4, 16, 64), 8);
        // Runtime upper bound cannot exceed worker threads or online CPUs.
        assert_eq!(resolve_effective_io_queues(Some(8), 4, 16, 3), 3);
        assert_eq!(resolve_effective_io_queues(None, 4, 16, 2), 2);
        assert_eq!(resolve_effective_io_queues(Some(8), 4, 2, 16), 2);
        assert_eq!(resolve_effective_io_queues(Some(200), 4, 256, 256), 128);

        // NBD multi-conn negotiation helper.
        assert_eq!(
            resolve_nbd_multi_conn_queues(4, false, NBD_FLAG_HAS_FLAGS | NBD_FLAG_CAN_MULTI_CONN),
            Ok(4)
        );
        assert_eq!(
            resolve_nbd_multi_conn_queues(4, false, NBD_FLAG_HAS_FLAGS),
            Ok(1)
        );
        assert!(resolve_nbd_multi_conn_queues(4, true, NBD_FLAG_HAS_FLAGS).is_err());
        assert_eq!(
            resolve_nbd_multi_conn_queues(1, true, NBD_FLAG_HAS_FLAGS),
            Ok(1)
        );
    }

    #[test]
    fn nbd_multi_conn_metadata_matches_validates_all_export_capabilities() {
        let base_flags = NBD_FLAG_HAS_FLAGS | NBD_FLAG_CAN_MULTI_CONN | NBD_FLAG_SEND_FLUSH;
        let first = (4 * 1024 * 1024, base_flags, 4096, Some(1024 * 1024));
        assert!(nbd_multi_conn_metadata_matches(first, first));
        // Size mismatch
        assert!(!nbd_multi_conn_metadata_matches(
            first,
            (8 * 1024 * 1024, base_flags, 4096, Some(1024 * 1024))
        ));
        // Block size mismatch
        assert!(!nbd_multi_conn_metadata_matches(
            first,
            (4 * 1024 * 1024, base_flags, 512, Some(1024 * 1024))
        ));
        // Second connection drops CAN_MULTI_CONN
        assert!(!nbd_multi_conn_metadata_matches(
            first,
            (
                4 * 1024 * 1024,
                NBD_FLAG_HAS_FLAGS | NBD_FLAG_SEND_FLUSH,
                4096,
                Some(1024 * 1024),
            )
        ));
        // Second connection drops SEND_FLUSH
        assert!(!nbd_multi_conn_metadata_matches(
            first,
            (
                4 * 1024 * 1024,
                NBD_FLAG_HAS_FLAGS | NBD_FLAG_CAN_MULTI_CONN,
                4096,
                Some(1024 * 1024),
            )
        ));
        // Second connection advertises a smaller max_block (128 KiB vs 1 MiB)
        assert!(!nbd_multi_conn_metadata_matches(
            first,
            (4 * 1024 * 1024, base_flags, 4096, Some(128 * 1024))
        ));
        // Second connection omits max_block
        assert!(!nbd_multi_conn_metadata_matches(
            first,
            (4 * 1024 * 1024, base_flags, 4096, None)
        ));
    }

    #[test]
    fn nbd_netlink_connect_payload_encodes_multiple_sockets() {
        let payload = nbd_netlink_connect_payload(
            Some(7),
            1024 * 1024,
            4096,
            (NBD_FLAG_HAS_FLAGS | NBD_FLAG_CAN_MULTI_CONN) as u64,
            Some(30),
            &[11, 12, 13, 14],
        );
        // Skip 4-byte genlmsghdr header.
        let mut rest = &payload[4..];
        let mut sockets_payload = None;
        while rest.len() >= 4 {
            let len = u16::from_ne_bytes(rest[0..2].try_into().unwrap()) as usize;
            let typ = u16::from_ne_bytes(rest[2..4].try_into().unwrap()) & !NLA_F_NESTED;
            assert!(len >= 4 && len <= rest.len());
            if typ == NBD_ATTR_SOCKETS {
                sockets_payload = Some(&rest[4..len]);
                break;
            }
            let aligned = (len + 3) & !3;
            rest = &rest[aligned..];
        }
        let mut items = sockets_payload.expect("NBD_ATTR_SOCKETS must be present");
        let mut fds = Vec::new();
        while items.len() >= 4 {
            let len = u16::from_ne_bytes(items[0..2].try_into().unwrap()) as usize;
            let typ = u16::from_ne_bytes(items[2..4].try_into().unwrap()) & !NLA_F_NESTED;
            assert_eq!(typ, NBD_SOCK_ITEM);
            let fd = nla_u32_at(&items[4..len], NBD_SOCK_FD).expect("NBD_SOCK_FD");
            fds.push(fd as RawFd);
            let aligned = (len + 3) & !3;
            items = &items[aligned..];
        }
        assert_eq!(fds, vec![11, 12, 13, 14]);
    }

    #[test]
    fn version_flag_and_subcommand_report_build_version() {
        assert!(version_requested(&["-V".to_string()]));
        assert!(version_requested(&["--version".to_string()]));
        assert!(version_requested(&["version".to_string()]));
        assert!(!version_requested(&[
            "version".to_string(),
            "extra".to_string()
        ]));
        assert!(!version_requested(&["info".to_string()]));
        assert_eq!(
            version_text(),
            format!("cubestorcli {}", env!("CUBE_VERSION_FULL"))
        );
    }

    #[test]
    fn diff_command_detection_covers_top_level_and_prefixed_forms() {
        let s = |parts: &[&str]| parts.iter().map(|p| (*p).to_string()).collect::<Vec<_>>();
        assert!(is_diff_command(&s(&["diff", "a", "b"])));
        assert!(is_diff_command(&s(&["local", "diff", "a", "b"])));
        assert!(is_diff_command(&s(&["overlay", "diff", "--name", "v"])));
        assert!(!is_diff_command(&s(&["info", "--name", "diff"])));
        assert!(!is_diff_command(&s(&[])));
    }

    #[test]
    fn nbd_reply_error_mapping_preserves_distinct_errnos() {
        assert_eq!(nbd_reply_errno(NBD_REP_ERR_UNKNOWN), libc::ENOENT);
        assert_eq!(nbd_reply_errno(NBD_REP_ERR_POLICY), libc::EACCES);
        assert_eq!(nbd_reply_errno(NBD_REP_ERR_UNSUP), libc::ENOTSUP);
        assert_eq!(nbd_reply_errno(NBD_REP_ERR_INVALID), libc::EINVAL);
        assert_eq!(nbd_reply_errno(NBD_REP_ERR_PLATFORM), libc::EIO);
    }

    #[test]
    fn error_format_json_escapes_and_encodes_fields() {
        assert_eq!(parse_error_format("text"), Some(false));
        assert_eq!(parse_error_format("json"), Some(true));
        assert_eq!(parse_error_format("yaml"), None);

        assert_eq!(json_escape("a\"b\\c\n\t\x01"), "a\\\"b\\\\c\\n\\t\\u0001");
        assert_eq!(errno_name(libc::ENOENT), "ENOENT");
        assert_eq!(errno_name(libc::EBUSY), "EBUSY");
        assert_eq!(errno_name(999), "ERRNO_999");

        let with_cmd = format_error_json(
            ErrorCode::VolumeNotFound,
            libc::ENOENT,
            Some("info"),
            "info: \"vol\" not found\n",
        );
        assert_eq!(
            with_cmd,
            "{\"version\":1,\"code\":\"VOLUME_NOT_FOUND\",\"errno\":2,\"errno_name\":\"ENOENT\",\"command\":\"info\",\"message\":\"info: \\\"vol\\\" not found\\n\"}"
        );

        let without_cmd =
            format_error_json(ErrorCode::InvalidArgument, libc::EINVAL, None, "bad flag");
        assert_eq!(
            without_cmd,
            "{\"version\":1,\"code\":\"INVALID_ARGUMENT\",\"errno\":22,\"errno_name\":\"EINVAL\",\"message\":\"bad flag\"}"
        );
    }

    #[test]
    fn detect_command_name_handles_prefixes_and_subcommands() {
        let s = |parts: &[&str]| parts.iter().map(|p| (*p).to_string()).collect::<Vec<_>>();
        assert_eq!(
            detect_command_name(&s(&["info", "--name", "v"])).as_deref(),
            Some("info")
        );
        assert_eq!(
            detect_command_name(&s(&["local", "delete", "--name", "v"])).as_deref(),
            Some("delete")
        );
        assert_eq!(
            detect_command_name(&s(&["overlay", "sync", "--name", "v"])).as_deref(),
            Some("sync")
        );
        assert_eq!(
            detect_command_name(&s(&["list", "volume"])).as_deref(),
            Some("list volume")
        );
        assert_eq!(detect_command_name(&s(&["--help"])), None);
        assert_eq!(detect_command_name(&s(&[])), None);
    }

    #[test]
    fn infer_error_code_maps_strictly_by_errno() {
        assert_eq!(infer_error_code(libc::EINVAL), ErrorCode::InvalidArgument);
        assert_eq!(infer_error_code(libc::ENOENT), ErrorCode::NotFound);
        assert_eq!(infer_error_code(libc::EEXIST), ErrorCode::AlreadyExists);
        assert_eq!(infer_error_code(libc::EBUSY), ErrorCode::Busy);
        assert_eq!(infer_error_code(libc::EACCES), ErrorCode::PermissionDenied);
        assert_eq!(infer_error_code(libc::EPERM), ErrorCode::PermissionDenied);
        assert_eq!(infer_error_code(libc::EROFS), ErrorCode::ReadOnly);
        assert_eq!(infer_error_code(libc::ENOSPC), ErrorCode::NoSpace);
        assert_eq!(infer_error_code(libc::EDQUOT), ErrorCode::NoSpace);
        assert_eq!(infer_error_code(libc::ENOTSUP), ErrorCode::Unsupported);
        assert_eq!(infer_error_code(libc::ETIMEDOUT), ErrorCode::Timeout);
        assert_eq!(
            infer_error_code(libc::ECONNREFUSED),
            ErrorCode::DaemonUnavailable
        );
        assert_eq!(infer_error_code(libc::EIO), ErrorCode::IoError);
        assert_eq!(infer_error_code(libc::ESTALE), ErrorCode::IoError);
    }

    #[test]
    fn try_fetch_control_reads_busy_reply_when_peer_closes_early() {
        let reply = format!(
            "error errno={} busy: control connection queue full (4)\n",
            libc::EBUSY
        );

        let tcp = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = tcp.local_addr().unwrap();
        let reply_tcp = reply.clone();
        let tcp_server = std::thread::spawn(move || {
            let (mut s, _) = tcp.accept().unwrap();
            let _ = s.write_all(reply_tcp.as_bytes());
            let _ = s.shutdown(std::net::Shutdown::Write);
            drop(s);
        });
        let err = try_fetch_control(&addr.to_string(), "STATS\n").unwrap_err();
        assert_eq!(err.1, libc::EBUSY, "expected EBUSY, got {err:?}");
        assert!(
            err.2.contains("busy: control connection queue full (4)"),
            "{err:?}"
        );
        tcp_server.join().unwrap();

        let dir =
            std::env::temp_dir().join(format!("cubestorcli-busy-unix-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let sock = dir.join("daemon.ctl");
        let unix = std::os::unix::net::UnixListener::bind(&sock).unwrap();
        let reply_unix = reply;
        let unix_server = std::thread::spawn(move || {
            let (mut s, _) = unix.accept().unwrap();
            let _ = s.write_all(reply_unix.as_bytes());
            let _ = s.shutdown(std::net::Shutdown::Write);
            drop(s);
        });
        let err = try_fetch_control(
            &sock.to_string_lossy(),
            "SET_LOCAL_FLAGS vol readonly reclaimable\n",
        )
        .unwrap_err();
        assert_eq!(err.1, libc::EBUSY, "expected EBUSY, got {err:?}");
        assert!(
            err.2.contains("busy: control connection queue full (4)"),
            "{err:?}"
        );
        unix_server.join().unwrap();
        let _ = fs::remove_dir_all(&dir);
    }

    struct RecordingSink {
        data: std::sync::Mutex<Vec<u8>>,
        reads: std::sync::Mutex<Vec<(u64, usize)>>,
        writes: std::sync::Mutex<Vec<(u64, usize)>>,
        discards: std::sync::Mutex<Vec<(u64, u64)>>,
    }

    impl RecordingSink {
        fn new(len: usize) -> Self {
            Self {
                data: std::sync::Mutex::new(vec![0u8; len]),
                reads: std::sync::Mutex::new(Vec::new()),
                writes: std::sync::Mutex::new(Vec::new()),
                discards: std::sync::Mutex::new(Vec::new()),
            }
        }
    }

    impl SharedSink for RecordingSink {
        fn read_exact(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
            self.reads.lock().unwrap().push((offset, buf.len()));
            let data = self.data.lock().unwrap();
            let start = offset as usize;
            buf.copy_from_slice(&data[start..start + buf.len()]);
            Ok(())
        }
        fn write_exact(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
            self.writes.lock().unwrap().push((offset, buf.len()));
            let mut data = self.data.lock().unwrap();
            let start = offset as usize;
            if start + buf.len() > data.len() {
                data.resize(start + buf.len(), 0);
            }
            data[start..start + buf.len()].copy_from_slice(buf);
            Ok(())
        }
        fn file_len(&self) -> io::Result<u64> {
            Ok(self.data.lock().unwrap().len() as u64)
        }
        fn datasync(&self) -> io::Result<()> {
            Ok(())
        }
        fn discard(&self, offset: u64, len: u64) -> io::Result<()> {
            self.discards.lock().unwrap().push((offset, len));
            let mut data = self.data.lock().unwrap();
            let start = offset as usize;
            let end = (start + len as usize).min(data.len());
            data[start..end].fill(0);
            Ok(())
        }
        fn try_lock(&self) -> io::Result<bool> {
            Ok(true)
        }
    }

    #[test]
    fn import_never_rolls_back_a_published_name() {
        use cubestor::backend::overlay::shared::SharedCapabilities;

        #[derive(Debug, PartialEq, Clone, Copy)]
        enum Fault {
            Legacy,
            StageCollision,
            UnsupportedFs,
            LostReply,
            NamespaceSync,
            LocalCollision,
        }
        // Model a backend that rejects namespace changes on open volumes.
        struct OpenStage {
            volume: Box<dyn SharedVolume>,
            _lease: Arc<()>,
        }
        impl SharedVolume for OpenStage {
            fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
                self.volume.read_at(offset, buf)
            }
            fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
                self.volume.write_at(offset, buf)
            }
            fn get_size(&self) -> io::Result<u64> {
                self.volume.get_size()
            }
            fn sync_data(&self) -> io::Result<()> {
                self.volume.sync_data()
            }
        }
        struct Store {
            shared: DirectoryShared,
            local: PathBuf,
            fault: Fault,
            lease: Arc<()>,
        }
        impl Store {
            fn require_closed(&self) -> cubestor::Result<()> {
                if Arc::strong_count(&self.lease) != 1 {
                    return Err(Error::ebusy("stage is still open"));
                }
                Ok(())
            }
        }
        impl SharedStore for Store {
            fn capabilities(&self) -> SharedCapabilities {
                self.shared.capabilities()
            }
            fn supports_rename_noreplace(&self) -> bool {
                self.fault != Fault::Legacy
            }
            fn list_volumes(&self) -> cubestor::Result<Vec<String>> {
                unreachable!()
            }
            fn open_volume(
                &self,
                name: &str,
                writable: bool,
            ) -> cubestor::Result<Box<dyn SharedVolume>> {
                self.shared.open_volume(name, writable)
            }
            fn create_volume(
                &self,
                name: &str,
                len: u64,
            ) -> cubestor::Result<Box<dyn SharedVolume>> {
                assert_ne!(self.fault, Fault::Legacy);
                assert!(name.starts_with(IMPORT_PREFIX));
                Ok(Box::new(OpenStage {
                    volume: self.shared.create_volume(name, len)?,
                    _lease: Arc::clone(&self.lease),
                }))
            }
            fn remove_volume(&self, name: &str) -> cubestor::Result<bool> {
                self.require_closed()?;
                assert!(name.starts_with(IMPORT_PREFIX));
                self.shared.remove_volume(name)
            }
            fn rename_volume_noreplace(&self, src: &str, dst: &str) -> cubestor::Result<()> {
                self.require_closed()?;
                if self.fault == Fault::UnsupportedFs {
                    return Err(Error::enotsup("no atomic rename"));
                }
                self.shared.rename_volume_noreplace(src, dst)?;
                if self.fault == Fault::LostReply {
                    return Err(Error::new(libc::ETIMEDOUT, "response lost"));
                }
                if self.fault == Fault::LocalCollision {
                    fs::write(self.local.join(dst), b"peer")?;
                }
                Ok(())
            }
            fn sync_namespace(&self) -> cubestor::Result<()> {
                if self.fault == Fault::NamespaceSync {
                    return Err(Error::eio("namespace sync failed"));
                }
                self.shared.sync_namespace()
            }
        }
        for (fault, errno) in [
            (Fault::Legacy, libc::ENOTSUP),
            (Fault::StageCollision, libc::EEXIST),
            (Fault::UnsupportedFs, libc::ENOTSUP),
            (Fault::LostReply, libc::ETIMEDOUT),
            (Fault::NamespaceSync, libc::EIO),
            (Fault::LocalCollision, libc::EEXIST),
        ] {
            let uuid = new_volume_uuid().unwrap();
            let tmp = import_temp_name(uuid, "test").unwrap();
            let root = StagedShared {
                dir: env::temp_dir().join(&tmp),
            };
            let local = root.dir.join("local");
            let shared = root.dir.join("shared");
            fs::create_dir_all(&local).unwrap();
            fs::create_dir(&shared).unwrap();
            let source = root.dir.join("image.raw");
            fs::write(&source, [42; 4096]).unwrap();
            let store = Store {
                shared: DirectoryShared::open(&shared).unwrap(),
                local: local.clone(),
                fault,
                lease: Arc::new(()),
            };
            let end = SharedEnd::Store(Arc::new(store), "test".into());
            if fault == Fault::StageCollision {
                fs::write(local.join(&tmp), b"peer").unwrap();
            }
            let mut info = CubestorHeader::new_empty(4096, "vol", "").unwrap();
            info.global_flags |= CUBESTOR_G_F_FULL;
            info.uuid = uuid;
            let err = write_imported_images(
                &end,
                local.to_str(),
                true,
                "vol",
                &tmp,
                &info,
                &open_import_source(source.to_str().unwrap()),
            )
            .unwrap_err();
            assert_eq!(err.errno, errno, "{fault:?}: {err}");
            assert_ne!(err.code, Some(ErrorCode::VolumeAlreadyExists));
            assert!(!shared.join(&tmp).exists());
            if matches!(
                fault,
                Fault::Legacy | Fault::StageCollision | Fault::UnsupportedFs
            ) {
                assert!(!shared.join("vol").exists());
            } else {
                let published = fs::read(shared.join("vol")).unwrap();
                assert_eq!(&published[info.data_begin as usize..][..4096], &[42; 4096]);
            }
            assert_eq!(local.join(&tmp).exists(), fault == Fault::StageCollision);
            assert_eq!(local.join("vol").exists(), fault == Fault::LocalCollision);
            if matches!(fault, Fault::LocalCollision | Fault::StageCollision) {
                let name = if fault == Fault::LocalCollision {
                    "vol"
                } else {
                    &tmp
                };
                assert_eq!(fs::read(local.join(name)).unwrap(), b"peer");
            }
        }
    }

    #[test]
    fn diff_merges_across_boundaries_and_limits_fragmented_output() {
        let mut spans = DiffSpans::default();
        let mut data = [0u8; 8192];
        data[4095..4097].fill(1);
        for i in (4099..8192).step_by(2) {
            data[i] = 1;
        }
        diff_bytes(&mut spans, 0, &data, &[0; 8192], None);
        assert_eq!(spans.shown[0].offset, 4095);
        assert_eq!(spans.shown[0].length, 2);
        assert_eq!(spans.shown.len(), 32);
        assert_eq!(spans.truncated, 2048 - 32);
        diff_bytes(&mut spans, 8192, &[1], &[0], None);
        assert_eq!(spans.truncated, 2048 - 32);
        spans.push(8193, 1, Some("cache"));
        assert_eq!(spans.truncated, 2049 - 32);
    }

    #[test]
    fn populate_packs_sparse_batches_and_restarts_block_numbers_per_chunk() {
        let bs = 4096usize;
        let info = CubestorHeader::new_empty(IMAGE_BATCH as u64, "vol", "")
            .unwrap()
            .grown_to((IMAGE_BATCH + 3 * bs) as u64)
            .unwrap();
        assert_eq!(info.chunk_count, 2);
        let mut reads = Vec::new();
        let sink = RecordingSink::new(0);
        let filled = populate_cubestor_image(
            &info,
            |offset, buf| {
                reads.push((offset, buf.len()));
                buf.fill(0);
                buf[0] = 1;
                buf[2 * bs] = 2;
                Ok(())
            },
            |offset, buf| Ok(sink.write_exact(offset, buf)?),
        )
        .unwrap();
        assert_eq!(filled, 4);
        assert_eq!(reads, [(0, IMAGE_BATCH), (IMAGE_BATCH as u64, 3 * bs)]);
        let data = sink.data.lock().unwrap();
        let writes = sink.writes.lock().unwrap();
        for chunk in 0..2 {
            let meta = chunk_meta_begin(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                chunk,
            );
            let start = meta + info.chunk_meta_bytes;
            assert!(writes.contains(&(start, 2 * bs)));
            assert_eq!(data[start as usize], 1);
            assert_eq!(data[start as usize + bs], 2);
            let mut entries = [0; 3];
            decode_u32s(&data[meta as usize..], &mut entries);
            assert_eq!(entries, [1, 0, 2]);
            let bitmap = chunk_alloc_bitmap_begin(meta, info.nentries, info.block_size);
            assert_eq!(data[bitmap as usize], 0b11);
        }
    }

    #[test]
    fn export_batches_only_adjacent_blocks_in_the_same_layer() {
        use std::sync::Mutex;
        struct Reader {
            tag: u8,
            reads: Arc<Mutex<Vec<(u8, u64, usize)>>>,
        }
        impl SharedVolume for Reader {
            fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
                self.reads
                    .lock()
                    .unwrap()
                    .push((self.tag, offset, buf.len()));
                buf.fill(self.tag);
                Ok(())
            }
            fn write_at(&self, _: u64, _: &[u8]) -> io::Result<()> {
                unreachable!()
            }
            fn get_size(&self) -> io::Result<u64> {
                unreachable!()
            }
            fn sync_data(&self) -> io::Result<()> {
                unreachable!()
            }
        }
        let reads = Arc::new(Mutex::new(Vec::new()));
        let bs = 4096usize;
        let info = CubestorHeader::new_empty(8 * bs as u64, "vol", "").unwrap();
        let image = |tag, map| ExportImage {
            info: info.clone(),
            path: format!("layer{tag}"),
            map,
            data: ImageData::Volume(Box::new(Reader {
                tag,
                reads: reads.clone(),
            })),
        };
        let local = image(1, vec![1, 2, 3, 4, 0, 0, CUBESTOR_ZERO, 7]);
        let parent = image(2, vec![1, 2, 3, 4]);
        let shared = image(3, vec![0, 0, 0, 0, 6, 5, 8, 0]);
        let sources = ExportSources {
            local: &local,
            parent: Some(&parent),
            shared: Some(&shared),
            delta: &[0b1100],
        };
        let mut buf = vec![0xff; 8 * bs];
        sources.read_at(0, &mut buf).unwrap();
        for (block, tag) in buf.chunks_exact(bs).zip([2, 2, 1, 1, 3, 3, 0, 1]) {
            assert!(block.iter().all(|&b| b == tag));
        }
        let base = info.data_begin;
        assert_eq!(
            *reads.lock().unwrap(),
            [
                (2, base, 2 * bs),
                (1, base + 8192, 2 * bs),
                (3, base + 5 * 4096, bs),
                (3, base + 4 * 4096, bs),
                (1, base + 6 * 4096, bs),
            ]
        );
    }

    #[test]
    fn sync_remap_data_appends_new_blocks_after_max_used_sblk_and_wraps_when_tail_fills() {
        let block_size = 4096u32;
        let total_pages = 1024usize; // 4 MiB virtual volume
        let virtual_size = (total_pages as u64) * u64::from(block_size);
        let dir = std::env::temp_dir().join(format!(
            "cubestorcli-sync-remap-tail-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let local_path = dir.join("local.img");
        let local_file = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&local_path)
            .unwrap();

        let shared_info =
            CubestorHeader::with_block_size(virtual_size, "vol", "", block_size).expect("header");
        let mut local_info = shared_info.clone();
        local_info.local_header_present = true;
        local_info.local_incompat_features = CUBESTOR_L_INCOMPAT_BLOCK_REMAP;

        let data_begin = chunk_data_begin(
            local_info.chunk_meta_offset,
            local_info.chunk_meta_bytes,
            local_info.chunk_blocks,
            local_info.block_size,
            0,
        );
        let full_len = data_begin + virtual_size;
        local_file.set_len(full_len).unwrap();

        // Populate shared_map with 256 scattered holes (odd sblks 1,3,5..511 used;
        // even sblks 2,4,6..512 free; max_used_sblk = 511).
        let mut shared_map = vec![CUBESTOR_ABSENT; total_pages];
        for (i, slot) in shared_map.iter_mut().enumerate().take(256usize) {
            *slot = (2 * i + 1) as u32;
        }
        // Write 256 brand-new pages in local (lblks 1..=256).
        let mut local_map = vec![CUBESTOR_ABSENT; total_pages];
        for i in 0..256usize {
            let page = 256 + i;
            let lblk = (i + 1) as u32;
            local_map[page] = lblk;
            let off = data_begin + u64::from(lblk - 1) * u64::from(block_size);
            let pattern = vec![(i as u8).wrapping_add(1); block_size as usize];
            pwrite_full(local_file.as_raw_fd(), &pattern, off).unwrap();
        }

        let sink = RecordingSink::new(full_len as usize);
        let limiter = DirectionLimit::off();
        let mut dirty_crc = Vec::new();
        let mut dirty_map = std::collections::BTreeSet::new();
        let alloc_chunks = sync_remap_data(
            local_file.as_raw_fd(),
            local_path.to_str().unwrap(),
            &local_info,
            "shared.img",
            &shared_info,
            &sink,
            &limiter,
            &local_map,
            &mut shared_map,
            false,
            &[],
            &mut dirty_crc,
            &mut dirty_map,
            None,
        );

        // All 256 new pages must append contiguously at sblk 512..=767 in ONE
        // single 1 MiB write (instead of 256 scattered 4 KiB writes into holes).
        let writes = sink.writes.lock().unwrap().clone();
        assert_eq!(
            writes.len(),
            1,
            "expected 1 contiguous 1 MiB write, got {writes:?}"
        );
        assert_eq!(writes[0].1, 256 * block_size as usize);
        for i in 0..256usize {
            assert_eq!(shared_map[256 + i], 512 + i as u32);
        }
        assert_eq!(alloc_chunks.len(), 1);
        assert_eq!(alloc_chunks[0].2.len(), 1);

        // Phase 2: write 512 more new pages (pages 512..1024). Tail only has
        // 257 slots left (768..=1024), so the remaining 255 must wrap around
        // cleanly into the earlier free holes (2, 4, 6, ...).
        let mut local_map2 = vec![CUBESTOR_ABSENT; total_pages];
        for i in 0..512usize {
            let page = 512 + i;
            let lblk = (i + 1) as u32;
            local_map2[page] = lblk;
            let off = data_begin + u64::from(lblk - 1) * u64::from(block_size);
            let pattern = vec![((i & 0x7f) as u8).wrapping_add(0x80); block_size as usize];
            pwrite_full(local_file.as_raw_fd(), &pattern, off).unwrap();
        }
        let sink2 = RecordingSink::new(full_len as usize);
        let mut dirty_crc2 = Vec::new();
        let mut dirty_map2 = std::collections::BTreeSet::new();
        sync_remap_data(
            local_file.as_raw_fd(),
            local_path.to_str().unwrap(),
            &local_info,
            "shared.img",
            &shared_info,
            &sink2,
            &limiter,
            &local_map2,
            &mut shared_map,
            false,
            &[],
            &mut dirty_crc2,
            &mut dirty_map2,
            None,
        );
        let mut seen = std::collections::HashSet::new();
        for &entry in &shared_map {
            assert!(is_block(entry));
            assert!(seen.insert(block_index(entry)), "duplicate sblk {entry}");
        }
        assert_eq!(seen.len(), total_pages);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn sync_remap_data_coalesces_out_of_order_lblk_reads_and_preserves_holes_and_bridges() {
        let block_size = 4096u32;
        let total_pages = 64usize;
        let virtual_size = (total_pages as u64) * u64::from(block_size);
        let dir =
            std::env::temp_dir().join(format!("cubestorcli-sync-remap-ooo-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let local_path = dir.join("local.img");
        let local_file = fs::OpenOptions::new()
            .read(true)
            .write(true)
            .create(true)
            .truncate(true)
            .open(&local_path)
            .unwrap();

        let shared_info =
            CubestorHeader::with_block_size(virtual_size, "vol", "", block_size).expect("header");
        let mut local_info = shared_info.clone();
        local_info.local_header_present = true;
        local_info.local_incompat_features = CUBESTOR_L_INCOMPAT_BLOCK_REMAP;

        let data_begin = chunk_data_begin(
            local_info.chunk_meta_offset,
            local_info.chunk_meta_bytes,
            local_info.chunk_blocks,
            local_info.block_size,
            0,
        );
        let full_len = data_begin + virtual_size;
        local_file.set_len(full_len).unwrap();

        let mut shared_map = vec![CUBESTOR_ABSENT; total_pages];
        let mut local_map = vec![CUBESTOR_ABSENT; total_pages];
        let write_lblk = |lblk: u32, byte: u8| {
            let off = data_begin + u64::from(lblk - 1) * u64::from(block_size);
            pwrite_full(
                local_file.as_raw_fd(),
                &vec![byte; block_size as usize],
                off,
            )
            .unwrap();
        };

        // Construct a single bridged sblk run 10..=17 with scrambled lblks:
        // - sblk 10 (dirty, lblk 40): data 0x10
        // - sblk 11 (dirty, lblk 20): data 0x11
        // - sblk 12 (bridged cached, lblk 21): data 0x12 (never discarded)
        // - sblk 13 (dirty, lblk 22): all-zero allocated data (must write zeros, NOT discard)
        // - sblk 14 (dirty, lblk 23): punched hole (must discard!)
        // - sblk 15 (dirty, lblk 24): punched hole (must coalesce discard with sblk 14!)
        // - sblk 16 (dirty, lblk 41): data 0x16
        // - sblk 17 (dirty, lblk 1): isolated lblk, data 0x17
        for (page, (sblk, lblk, cached)) in [
            (0usize, (10u32, 40u32, false)),
            (1, (11, 20, false)),
            (2, (12, 21, true)),
            (3, (13, 22, false)),
            (4, (14, 23, false)),
            (5, (15, 24, false)),
            (6, (16, 41, false)),
            (7, (17, 1, false)),
        ]
        .into_iter()
        {
            shared_map[page] = sblk;
            local_map[page] = if cached {
                lblk | CUBESTOR_FROM_SHARED
            } else {
                lblk
            };
        }
        write_lblk(40, 0x10);
        write_lblk(20, 0x11);
        write_lblk(21, 0x12);
        write_lblk(22, 0x00); // allocated all-zero block
                              // lblks 23 & 24 remain sparse holes (never written -> genuine filesystem hole)
        write_lblk(41, 0x16);
        write_lblk(1, 0x17);

        let sink = RecordingSink::new(full_len as usize);
        // Pre-fill shared sblks 14 & 15 with non-zero bytes to confirm discard zeroes them.
        {
            let mut buf = sink.data.lock().unwrap();
            let off14 = (data_begin + 13 * u64::from(block_size)) as usize;
            buf[off14..off14 + 2 * block_size as usize].fill(0xee);
        }

        let limiter = DirectionLimit::off();
        let mut dirty_crc = Vec::new();
        let mut dirty_map = std::collections::BTreeSet::new();
        sync_remap_data(
            local_file.as_raw_fd(),
            local_path.to_str().unwrap(),
            &local_info,
            "shared.img",
            &shared_info,
            &sink,
            &limiter,
            &local_map,
            &mut shared_map,
            false,
            &[],
            &mut dirty_crc,
            &mut dirty_map,
            None,
        );

        let discards = sink.discards.lock().unwrap().clone();
        let expected_hole_off = data_begin + 13 * u64::from(block_size);
        assert_eq!(
            discards,
            vec![(expected_hole_off, 2 * u64::from(block_size))],
            "only punched dirty holes 14..=15 should be discarded"
        );
        let shared_bytes = sink.data.lock().unwrap();
        let check_sblk = |sblk: u32, want: u8| {
            let off = (data_begin + u64::from(sblk - 1) * u64::from(block_size)) as usize;
            assert!(
                shared_bytes[off..off + block_size as usize]
                    .iter()
                    .all(|&b| b == want),
                "sblk {sblk} mismatch"
            );
        };
        check_sblk(10, 0x10);
        check_sblk(11, 0x11);
        check_sblk(12, 0x12);
        check_sblk(13, 0x00);
        check_sblk(14, 0x00);
        check_sblk(15, 0x00);
        check_sblk(16, 0x16);
        check_sblk(17, 0x17);
        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn materialize_local_copies_global_meta_in_both_prefix_layouts() {
        use cubestor::backend::overlay::format::{
            CUBESTOR_OFF_CHUNK_META_OFFSET, CUBESTOR_OFF_GLOBAL_META_BYTES,
            CUBESTOR_OFF_GLOBAL_META_OFFSET,
        };
        let stamp = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let root = std::env::temp_dir().join(format!(
            "cubestor-prepare-global-meta-{}-{stamp}",
            process::id()
        ));
        let local_dir = root.join("local");
        let shared_dir = root.join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();

        let run_case = |name: &str, chunk_meta_offset: u64, gm_off: u64, gm_len: u64, fill: u8| {
            let mut info =
                CubestorHeader::with_block_size(4 << 20, name, "", CUBESTOR_BLOCK_SIZE).unwrap();
            info.global_flags |= CUBESTOR_G_F_FULL;
            info.global_meta_offset = gm_off;
            info.global_meta_bytes = gm_len;
            info.chunk_meta_offset = chunk_meta_offset;
            let end = volume_image_len(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                info.chunk_count,
            );
            let shared_path = shared_dir.join(name);
            let f = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&shared_path)
                .unwrap();
            f.set_len(end).unwrap();
            let mut hdr = [0u8; CUBESTOR_HEADER_SIZE];
            info.store(&mut hdr);
            patch_u64(&mut hdr, CUBESTOR_OFF_GLOBAL_META_OFFSET, gm_off);
            patch_u64(&mut hdr, CUBESTOR_OFF_GLOBAL_META_BYTES, gm_len);
            patch_u64(&mut hdr, CUBESTOR_OFF_CHUNK_META_OFFSET, chunk_meta_offset);
            pwrite_full(f.as_raw_fd(), &hdr, 0).unwrap();
            let payload = vec![fill; gm_len as usize];
            pwrite_full(f.as_raw_fd(), &payload, gm_off).unwrap();
            drop(f);

            materialize_local(
                local_dir.to_str().unwrap(),
                shared_dir.to_str().unwrap(),
                name,
                false,
                LocalCacheOptions::default(),
                0,
            );

            let local_path = local_dir.join(name);
            let lf = fs::File::open(&local_path).unwrap();
            let mut got = vec![0u8; gm_len as usize];
            pread_full(lf.as_raw_fd(), &mut got, gm_off).unwrap();
            assert_eq!(got, payload, "global_meta bytes must be copied for {name}");
            let local_info = load_info(lf.as_raw_fd(), local_path.to_str().unwrap());
            assert_eq!(local_info.global_meta_offset, gm_off);
            assert_eq!(local_info.global_meta_bytes, gm_len);
            assert_eq!(local_info.chunk_meta_offset, chunk_meta_offset);
        };

        // 1) global_meta inside standard 64 KiB prefix (chunk_meta_offset == standard_meta_end).
        run_case("gm_standard", 65536, 8192, 8192, 0x5a);
        // 2) global_meta inside extended prefix (chunk_meta_offset > standard_meta_end; covered by prefix copy).
        run_case("gm_extended", 131072, 8192, 65536, 0xa5);

        let _ = fs::remove_dir_all(&root);
    }

    #[test]
    fn resize_overlay_rolls_back_on_prepare_and_commit_shared_failures() {
        use cubestor::backend::overlay::shared::SharedCapabilities;
        use std::sync::atomic::AtomicUsize;

        struct FaultyVolume {
            inner: Box<dyn SharedVolume>,
            fail_set_size: bool,
            fail_sync_calls: Arc<Vec<usize>>,
            sync_calls: AtomicUsize,
        }

        impl SharedVolume for FaultyVolume {
            fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
                self.inner.read_at(offset, buf)
            }
            fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
                self.inner.write_at(offset, buf)
            }
            fn get_size(&self) -> io::Result<u64> {
                self.inner.get_size()
            }
            fn sync_data(&self) -> io::Result<()> {
                let n = self.sync_calls.fetch_add(1, Ordering::Relaxed) + 1;
                if self.fail_sync_calls.contains(&n) {
                    return Err(io::Error::from_raw_os_error(libc::EIO));
                }
                self.inner.sync_data()
            }
            fn set_size(&self, size_bytes: u64) -> io::Result<()> {
                if self.fail_set_size {
                    return Err(io::Error::from_raw_os_error(libc::ENOSPC));
                }
                self.inner.set_size(size_bytes)
            }
            fn lock_exclusive(&self, nonblock: bool) -> io::Result<bool> {
                self.inner.lock_exclusive(nonblock)
            }
            fn unlock(&self) -> io::Result<()> {
                self.inner.unlock()
            }
        }

        struct FaultyStore {
            inner: DirectoryShared,
            fail_set_size: bool,
            fail_sync_calls: Arc<Vec<usize>>,
        }

        impl SharedStore for FaultyStore {
            fn capabilities(&self) -> SharedCapabilities {
                self.inner.capabilities()
            }
            fn open_volume(
                &self,
                name: &str,
                writable: bool,
            ) -> cubestor::Result<Box<dyn SharedVolume>> {
                Ok(Box::new(FaultyVolume {
                    inner: self.inner.open_volume(name, writable)?,
                    fail_set_size: self.fail_set_size,
                    fail_sync_calls: Arc::clone(&self.fail_sync_calls),
                    sync_calls: AtomicUsize::new(0),
                }))
            }
            fn list_volumes(&self) -> cubestor::Result<Vec<String>> {
                self.inner.list_volumes()
            }
        }

        let root = std::env::temp_dir().join(format!(
            "cubestorcli-resize-rollback-{}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&root);
        let local_dir = root.join("local");
        let shared_dir = root.join("shared");
        fs::create_dir_all(&local_dir).unwrap();
        fs::create_dir_all(&shared_dir).unwrap();

        let make_pair = |name: &str| -> (PathBuf, PathBuf, u64, u64) {
            let info = CubestorHeader::with_journal_verify(
                1024 * 1024,
                name,
                "",
                CUBESTOR_BLOCK_SIZE,
                0,
                true,
            )
            .unwrap();
            let end = volume_image_len(
                info.chunk_meta_offset,
                info.chunk_meta_bytes,
                info.chunk_blocks,
                info.block_size,
                info.chunk_count,
            );
            let shared_path = shared_dir.join(name);
            let sf = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&shared_path)
                .unwrap();
            sf.set_len(end).unwrap();
            let mut hdr = [0u8; CUBESTOR_HEADER_SIZE];
            info.store(&mut hdr);
            pwrite_full(sf.as_raw_fd(), &hdr, 0).unwrap();
            drop(sf);

            let local_path = local_dir.join(name);
            let lf = fs::OpenOptions::new()
                .create(true)
                .truncate(true)
                .read(true)
                .write(true)
                .open(&local_path)
                .unwrap();
            lf.set_len(end).unwrap();
            pwrite_full(lf.as_raw_fd(), &hdr, 0).unwrap();
            let mut lhdr = [0u8; CUBESTOR_HEADER_SIZE];
            info.store_local(&mut lhdr);
            pwrite_full(lf.as_raw_fd(), &lhdr, info.local_header_begin).unwrap();
            drop(lf);

            (local_path, shared_path, end, end)
        };

        // 1) prepare_shared set_size fails -> local file is truncated back.
        let (lp1, sp1, orig_l1, orig_s1) = make_pair("vol_prep_fail");
        let store1: Arc<dyn SharedStore> = Arc::new(FaultyStore {
            inner: DirectoryShared::open(&shared_dir).unwrap(),
            fail_set_size: true,
            fail_sync_calls: Arc::new(vec![]),
        });
        let err = resize_overlay_image(
            local_dir.to_str().unwrap(),
            &SharedEnd::Store(store1, "faulty".to_string()),
            "vol_prep_fail",
            3 * 1024 * 1024,
        )
        .unwrap_err();
        assert_eq!(err.errno, libc::ENOSPC);
        assert_eq!(fs::metadata(&lp1).unwrap().len(), orig_l1);
        assert_eq!(fs::metadata(&sp1).unwrap().len(), orig_s1);
        assert_eq!(
            load_info(fs::File::open(&lp1).unwrap().as_raw_fd(), "lp1").virtual_size,
            1024 * 1024
        );
        assert_eq!(
            load_info(fs::File::open(&sp1).unwrap().as_raw_fd(), "sp1").virtual_size,
            1024 * 1024
        );

        // 2) commit_shared sync_data (#2) fails, rollback sync_data (#3) succeeds ->
        //    shared header is restored and both files are truncated back.
        let (lp2, sp2, orig_l2, orig_s2) = make_pair("vol_commit_rb_ok");
        let store2: Arc<dyn SharedStore> = Arc::new(FaultyStore {
            inner: DirectoryShared::open(&shared_dir).unwrap(),
            fail_set_size: false,
            fail_sync_calls: Arc::new(vec![2]),
        });
        let err = resize_overlay_image(
            local_dir.to_str().unwrap(),
            &SharedEnd::Store(store2, "faulty".to_string()),
            "vol_commit_rb_ok",
            3 * 1024 * 1024,
        )
        .unwrap_err();
        assert!(
            !err.message.contains("resize incomplete"),
            "clean rollback should not report incomplete resize: {}",
            err.message
        );
        assert_eq!(fs::metadata(&lp2).unwrap().len(), orig_l2);
        assert_eq!(fs::metadata(&sp2).unwrap().len(), orig_s2);
        assert_eq!(
            load_info(fs::File::open(&lp2).unwrap().as_raw_fd(), "lp2").virtual_size,
            1024 * 1024
        );
        assert_eq!(
            load_info(fs::File::open(&sp2).unwrap().as_raw_fd(), "sp2").virtual_size,
            1024 * 1024
        );

        // 3) commit_shared sync_data (#2) AND rollback sync_data (#3) both fail ->
        //    surfaces actionable `cubestorcli check` + resize recovery hint.
        let (_lp3, _sp3, _, _) = make_pair("vol_commit_rb_fail");
        let store3: Arc<dyn SharedStore> = Arc::new(FaultyStore {
            inner: DirectoryShared::open(&shared_dir).unwrap(),
            fail_set_size: false,
            fail_sync_calls: Arc::new(vec![2, 3]),
        });
        let err = resize_overlay_image(
            local_dir.to_str().unwrap(),
            &SharedEnd::Store(store3, "faulty".to_string()),
            "vol_commit_rb_fail",
            3 * 1024 * 1024,
        )
        .unwrap_err();
        assert!(
            err.message.contains("resize incomplete") && err.message.contains("cubestorcli check"),
            "expected recovery hint on double fault, got: {}",
            err.message
        );

        let _ = fs::remove_dir_all(&root);
    }

    #[test]
    fn try_stage_shared_volume_cleans_up_temp_dir_on_failure() {
        use cubestor::backend::overlay::shared::SharedCapabilities;

        #[derive(Clone, Copy)]
        enum StageFault {
            None,
            Ftruncate,
            CopyMap,
            CopySpan,
        }

        struct FaultVolume {
            image: Vec<u8>,
            chunk_meta_offset: u64,
            fault: StageFault,
        }

        impl SharedVolume for FaultVolume {
            fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
                match self.fault {
                    // Header reads at offset 0 are CUBESTOR_HEADER_SIZE bytes; the prefix
                    // span copy reads from offset 0 through chunk_meta_offset (> header size).
                    StageFault::CopySpan if offset == 0 && buf.len() > CUBESTOR_HEADER_SIZE => {
                        return Err(io::Error::from_raw_os_error(libc::EIO));
                    }
                    // Map reads begin at chunk_meta_offset.
                    StageFault::CopyMap if offset >= self.chunk_meta_offset => {
                        return Err(io::Error::from_raw_os_error(libc::EIO));
                    }
                    _ => {}
                }
                let start = offset as usize;
                let end = start + buf.len();
                if end > self.image.len() {
                    return Err(io::Error::from_raw_os_error(libc::EIO));
                }
                buf.copy_from_slice(&self.image[start..end]);
                Ok(())
            }

            fn write_at(&self, _offset: u64, _buf: &[u8]) -> io::Result<()> {
                Err(io::Error::from_raw_os_error(libc::EROFS))
            }

            fn get_size(&self) -> io::Result<u64> {
                match self.fault {
                    StageFault::Ftruncate => Ok(u64::MAX),
                    _ => Ok(self.image.len() as u64),
                }
            }

            fn set_size(&self, _len: u64) -> io::Result<()> {
                Ok(())
            }

            fn sync_data(&self) -> io::Result<()> {
                Ok(())
            }
        }

        struct FaultStore {
            image: Vec<u8>,
            chunk_meta_offset: u64,
            fault: StageFault,
        }

        impl SharedStore for FaultStore {
            fn capabilities(&self) -> SharedCapabilities {
                SharedCapabilities {
                    shared_fallback: false,
                }
            }

            fn open_volume(
                &self,
                _name: &str,
                _writable: bool,
            ) -> cubestor::Result<Box<dyn SharedVolume>> {
                Ok(Box::new(FaultVolume {
                    image: self.image.clone(),
                    chunk_meta_offset: self.chunk_meta_offset,
                    fault: self.fault,
                }))
            }

            fn list_volumes(&self) -> cubestor::Result<Vec<String>> {
                Ok(Vec::new())
            }
        }

        let mut info =
            CubestorHeader::with_block_size(4 << 20, "stage-test", "", CUBESTOR_BLOCK_SIZE)
                .unwrap();
        info.global_flags |= CUBESTOR_G_F_FULL;
        let len = volume_image_len(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            info.chunk_count,
        ) as usize;
        let mut image = vec![0u8; len];
        let mut hdr = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut hdr);
        image[..CUBESTOR_HEADER_SIZE].copy_from_slice(&hdr);

        let leftover_staged_dirs = |name: &str| -> Vec<PathBuf> {
            let prefix = format!("cubestor-shared-{}-{name}-", process::id());
            fs::read_dir(std::env::temp_dir())
                .unwrap()
                .filter_map(|entry| entry.ok())
                .map(|entry| entry.path())
                .filter(|path| {
                    path.file_name()
                        .and_then(|n| n.to_str())
                        .is_some_and(|n| n.starts_with(&prefix))
                })
                .collect()
        };

        let cases = [
            ("ftruncate", StageFault::Ftruncate, None, libc::EINVAL),
            ("copy-map", StageFault::CopyMap, None, libc::EIO),
            ("copy-span", StageFault::CopySpan, None, libc::EIO),
            (
                "copy-prepare",
                StageFault::CopySpan,
                Some(LocalCacheOptions::default()),
                libc::EIO,
            ),
        ];

        for (label, fault, prepare_cache, expected_errno) in cases {
            let name = format!("stage-raii-{label}");
            let store = FaultStore {
                image: image.clone(),
                chunk_meta_offset: info.chunk_meta_offset,
                fault,
            };
            let err = match try_stage_shared_volume(&store, &name, prepare_cache) {
                Ok(_) => panic!("expected {label} failure"),
                Err(StageSharedError::Fatal(err)) => err,
                Err(StageSharedError::Header(err)) => {
                    panic!("expected Fatal error for {label}, got Header: {err}")
                }
            };
            assert_eq!(err.errno, expected_errno, "{label}: {err}");
            assert!(
                leftover_staged_dirs(&name).is_empty(),
                "{label} leaked staged dir: {:?}",
                leftover_staged_dirs(&name)
            );
        }

        // Verify happy path creates the staged file, publish_staged_volume returns Err on
        // write failure without exiting, and try_materialize_local returns Err on invalid
        // input so callers can drop `staged` cleanly before exiting.
        let ok_name = "stage-raii-ok";
        let ok_store = FaultStore {
            image,
            chunk_meta_offset: info.chunk_meta_offset,
            fault: StageFault::None,
        };
        let staged = match try_stage_shared_volume(&ok_store, ok_name, None) {
            Ok(staged) => staged,
            Err(_) => panic!("expected happy-path staging to succeed"),
        };
        let staged_dir = staged.dir.clone();
        let staged_file = staged_dir.join(ok_name);
        assert!(staged_file.is_file());

        let pub_err = publish_staged_volume(&ok_store, ok_name, &staged_file).unwrap_err();
        assert_eq!(pub_err.errno, libc::EROFS, "publish error: {pub_err}");

        let staged_dir_str = staged_dir.to_str().unwrap();
        let mat_err = try_materialize_local(
            staged_dir_str,
            staged_dir_str,
            ok_name,
            false,
            LocalCacheOptions::default(),
            0,
        )
        .unwrap_err();
        assert_eq!(mat_err.errno, libc::EINVAL, "materialize error: {mat_err}");

        drop(staged);
        assert!(!staged_dir.exists());
    }

    #[test]
    fn try_stage_shared_volume_preserves_error_kinds() {
        use cubestor::backend::overlay::shared::SharedCapabilities;

        enum OpenBehavior {
            Missing,
            ReadError,
            BadHeader,
        }

        struct ErrVolume(bool);
        impl SharedVolume for ErrVolume {
            fn read_at(&self, _offset: u64, buf: &mut [u8]) -> io::Result<()> {
                if self.0 {
                    Err(io::Error::from_raw_os_error(libc::EIO))
                } else {
                    buf.fill(0xff);
                    Ok(())
                }
            }
            fn write_at(&self, _offset: u64, _buf: &[u8]) -> io::Result<()> {
                Err(io::Error::from_raw_os_error(libc::EROFS))
            }
            fn get_size(&self) -> io::Result<u64> {
                Ok(4096)
            }
            fn sync_data(&self) -> io::Result<()> {
                Ok(())
            }
        }

        struct ErrStore(OpenBehavior);
        impl SharedStore for ErrStore {
            fn capabilities(&self) -> SharedCapabilities {
                SharedCapabilities {
                    shared_fallback: false,
                }
            }
            fn open_volume(
                &self,
                _name: &str,
                _writable: bool,
            ) -> cubestor::Result<Box<dyn SharedVolume>> {
                match self.0 {
                    OpenBehavior::Missing => Err(Error::new(libc::ENOENT, "not found")),
                    OpenBehavior::ReadError => Ok(Box::new(ErrVolume(true))),
                    OpenBehavior::BadHeader => Ok(Box::new(ErrVolume(false))),
                }
            }
            fn list_volumes(&self) -> cubestor::Result<Vec<String>> {
                Ok(Vec::new())
            }
        }

        match try_stage_shared_volume(&ErrStore(OpenBehavior::Missing), "vol", None) {
            Err(StageSharedError::Fatal(err)) => {
                assert_eq!(err.errno, libc::ENOENT);
                assert_eq!(err.code, Some(ErrorCode::VolumeNotFound));
            }
            _ => panic!("missing volume must be Fatal with VolumeNotFound"),
        }

        match try_stage_shared_volume(&ErrStore(OpenBehavior::ReadError), "vol", None) {
            Err(StageSharedError::Fatal(err)) => {
                assert_eq!(err.errno, libc::EIO);
            }
            _ => panic!("header read I/O error must be Fatal"),
        }

        match try_stage_shared_volume(&ErrStore(OpenBehavior::BadHeader), "vol", None) {
            Err(StageSharedError::Header(err)) => {
                assert_eq!(err.code, Some(ErrorCode::VolumeCorrupt));
            }
            _ => panic!("malformed header must be Header error"),
        }
    }
}
