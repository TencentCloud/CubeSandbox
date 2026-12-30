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

//! Configuration file plus command-line overlay.
//!
//! Values are collected into common / frontend / backend maps. The file is
//! loaded first. Command-line options replace the same key. Parsing then
//! reads common, selects the frontend and backend, and validates only the
//! keys that belong to the selected modules.

use std::collections::BTreeMap;
use std::fs;
use std::net::SocketAddr;
use std::path::{Path, PathBuf};

use crate::backend::overlay::{
    LocalCachePolicy, VerifyPolicy, WriteBehindConfig, DEFAULT_LOCAL_PREALLOC_WINDOW_BYTES,
    DEFAULT_SHARED_CACHE_MAX_IO_BYTES, DEFAULT_SHARED_META_CACHE_BYTES,
};
use crate::control::{self, ListenAddr};
use crate::core::{Backend, Error, Frontend, Result};
use crate::frontend::nbd::{NbdConfig as NbdListenConfig, NbdServer, DEFAULT_CONN_BATCH};
use crate::frontend::nvme::{NvmeConfig as NvmeListenConfig, NvmeServer};
use crate::frontend::ublk::{
    UblkConfig as UblkListenConfig, UblkServer, BIND_DIR as UBLK_BIND_DIR, DEFAULT_UBLK_LISTEN,
    DEFAULT_UBLK_QUEUE_DEPTH,
};
use crate::frontend::{DEFAULT_FRONTEND_IO_QUEUES, MAX_FRONTEND_IO_QUEUES};
use crate::io_util::{ACCEPT_QUEUE_CAPACITY, MAX_ACCEPT_QUEUE_CAPACITY};
use crate::ratelimit::RateSpec;

#[derive(Clone, Debug)]
pub struct CommonConfig {
    pub threads: Option<usize>,
    pub conn_batch: usize,
    /// Bounded pending-connection queue depth for control/frontend accept loops
    /// and matching socket `listen(2)` backlog (default 512).
    pub accept_queue: usize,
    pub readonly: bool,
    pub pidfile: Option<PathBuf>,
    pub log_level: Option<String>,
    pub log_file: Option<PathBuf>,
    pub stats_file: Option<PathBuf>,
    pub control_socket: Option<ListenAddr>,
    /// Per-request iops, throughput, latency, and error counters. On by default.
    pub metrics: bool,
    /// Per-worker I/O stage latency profiling (HDR histograms). Off by default.
    pub perf: bool,
    /// HTTP /metrics listen address (default 127.0.0.1:19092; empty or "off" disables).
    pub metrics_listen: Option<SocketAddr>,
    /// True when metrics-listen was explicitly set via config, CLI, or env.
    pub metrics_listen_explicit: bool,
    /// Allow another cubestord besides the one holding the global instance lock.
    pub multi_instance: bool,
    pub verify_policy: VerifyPolicy,
}

impl CommonConfig {
    /// `--debug` still enables collection so existing start scripts keep working.
    pub fn collect_metrics(&self, debug: bool) -> bool {
        self.metrics || debug
    }
}

pub const MIN_FRONTEND_MAX_IO_SIZE: u32 = 64 * 1024;
pub const MAX_FRONTEND_MAX_IO_SIZE: u32 = 1024 * 1024;

/// Validate a frontend-neutral `max-io-size` setting shared across NBD, NVMe,
/// and ublk. Must be a power of two in `64 KiB..=1 MiB` (which guarantees
/// compatibility with both 4 KiB and 64 KiB Linux host page sizes, exact NVMe
/// MDTS power-of-two encoding, ublk `max_io_buf_bytes` alignment, and fitting
/// within the overlay backend's single-batch page cap).
pub fn validate_frontend_max_io_size(bytes: u32) -> std::result::Result<u32, String> {
    if !(MIN_FRONTEND_MAX_IO_SIZE..=MAX_FRONTEND_MAX_IO_SIZE).contains(&bytes)
        || !bytes.is_power_of_two()
    {
        return Err(format!(
            "max-io-size must be a power of two between 64K and 1M (got {bytes})"
        ));
    }
    Ok(bytes)
}

#[derive(Clone, Debug)]
pub struct NbdConfig {
    pub listen: SocketAddr,
    /// Default per-volume connection count for `cubestorcli attach` when
    /// `--io-queues` is omitted. Not enforced by `cubestord` because NBD
    /// connection count is client-driven.
    pub io_queues: u16,
    pub max_io_size: Option<u32>,
}

#[derive(Clone, Debug)]
pub struct NvmeConfig {
    pub listen: String,
    /// Default per-volume queue count for `cubestorcli attach` when
    /// `--io-queues` is omitted. The NVMe target enforces the runtime cap
    /// `min(online CPUs, threads)` rather than using this value as a ceiling.
    pub io_queues: u16,
    pub max_io_size: Option<u32>,
}

#[derive(Clone, Debug)]
pub struct UblkConfig {
    pub listen: SocketAddr,
    pub io_queues: u16,
    pub queue_depth: u16,
    pub max_io_size: Option<u32>,
}

#[derive(Clone, Debug)]
pub enum FrontendConfig {
    Nbd(NbdConfig),
    Nvme(NvmeConfig),
    Ublk(UblkConfig),
}

#[derive(Clone, Debug)]
#[allow(clippy::large_enum_variant)]
pub enum BackendConfig {
    Overlay {
        local_dir: PathBuf,
        shared_dir: PathBuf,
        shared_plugin_so: Option<PathBuf>,
        shared_plugin_so_config: String,
        shared_plugin_grpc: String,
        follow_enabled: bool,
        /// Copy shared data pages into local on read. `false` is `off`.
        cache_shared: bool,
        /// Maximum read request size eligible for shared-to-local cache fill.
        /// `0` means unlimited.
        cache_shared_max_io_bytes: u64,
        /// Process-wide memory cap for cached shared-layer metadata pages.
        /// `0` disables shared metadata caching.
        shared_meta_cache_bytes: usize,
        /// Sliding `fallocate(FALLOC_FL_KEEP_SIZE)` window for newly allocated
        /// sequential blocks in local writable images. `0` disables preallocation.
        local_prealloc_window_bytes: u64,
        /// Host page-cache policy for local image data-region writes.
        local_cache_policy: LocalCachePolicy,
        writebehind: WriteBehindConfig,
        /// Default policy for newly prepared sparse local overlay images:
        /// decouple local physical block numbers and `alloc_bitmap` from shared.
        local_block_remap: bool,
        /// Maximum wait time in seconds for retrying shared-directory I/O in
        /// `cubestord`. `0` (default) retries until shared recovers or shutdown.
        shared_io_timeout_secs: u64,
        /// Local free-space reserve guard (`local-space-reserve` and
        /// `local-nospace-retry-timeout`).
        local_space_reserve: crate::backend::space_guard::LocalSpaceReserveSettings,
        local_ratelimit: RateSpec,
        shared_ratelimit: RateSpec,
        reclaim: crate::backend::overlay::reclaim::ReclaimSettings,
    },
    Local {
        dir: PathBuf,
        follow_enabled: bool,
        local_prealloc_window_bytes: u64,
        local_cache_policy: LocalCachePolicy,
        writebehind: WriteBehindConfig,
        local_space_reserve: crate::backend::space_guard::LocalSpaceReserveSettings,
        local_ratelimit: RateSpec,
    },
}

#[derive(Clone, Debug)]
pub struct AppConfig {
    pub common: CommonConfig,
    pub frontend: FrontendConfig,
    /// Per-volume read/write limits from `[frontend]`. Zero means unlimited.
    pub volume_ratelimit: RateSpec,
    pub backend: BackendConfig,
    /// `cubestorcli sync` copy operations per second.
    /// Zero means unlimited. `cubestord` does not use this value.
    pub sync_iops: u64,
    /// `cubestorcli sync` data-copy bandwidth, bytes per second.
    /// Zero means unlimited. `cubestord` does not use this value.
    pub sync_bandwidth: u64,
}

#[derive(Clone, Debug, Default)]
pub struct RuntimeFlags {
    pub daemonize: bool,
    pub debug: bool,
    pub run_cmd: Option<String>,
}

type Map = BTreeMap<String, String>;

#[derive(Default)]
struct Sections {
    common: Map,
    frontend: Map,
    backend: Map,
    cli: Map,
}

const COMMON_KEYS: &[&str] = &[
    "threads",
    "conn-batch",
    "accept-queue",
    "readonly",
    "pidfile",
    "log-level",
    "log-file",
    "stats-file",
    "control-socket",
    "metrics",
    "perf",
    "metrics-listen",
    "multi-instance",
    "verify-policy",
];
const FRONTEND_KEYS: &[&str] = &[
    "type",
    "socket",
    "listen",
    "io-queues",
    "queue-depth",
    "max-io-size",
    "vol-read-iops",
    "vol-read-bandwidth",
    "vol-write-iops",
    "vol-write-bandwidth",
];
const OVERLAY_KEYS: &[&str] = &[
    "type",
    "local-dir",
    "shared-dir",
    "shared-plugin-so",
    "shared-plugin-so-config",
    "shared-plugin-grpc",
    "follow",
    "shared-fallback-low",
    "shared-fallback-high",
    "shared-cache",
    "shared-cache-max-io",
    "shared-meta-cache",
    "local-prealloc-window",
    "local-cache-policy",
    "local-cache-writebehind-threads-max",
    "local-cache-writebehind-threshold",
    "local-cache-writebehind-max-age-ms",
    "local-cache-writebehind-max-dirty",
    "local-block-remap",
    "reclaim",
    "reclaim-low",
    "reclaim-high",
    "reclaim-interval",
    "reclaim-orphan-grace",
    "shared-io-timeout",
    "local-space-reserve",
    "local-nospace-retry-timeout",
    "local-read-iops",
    "local-read-bandwidth",
    "local-write-iops",
    "local-write-bandwidth",
    "shared-read-iops",
    "shared-read-bandwidth",
    "shared-write-iops",
    "shared-write-bandwidth",
];
const FILE_KEYS: &[&str] = &[
    "type",
    "dir",
    "follow",
    "local-prealloc-window",
    "local-cache-policy",
    "local-cache-writebehind-threads-max",
    "local-cache-writebehind-threshold",
    "local-cache-writebehind-max-age-ms",
    "local-cache-writebehind-max-dirty",
    "local-space-reserve",
    "local-nospace-retry-timeout",
    "local-read-iops",
    "local-read-bandwidth",
    "local-write-iops",
    "local-write-bandwidth",
];
const VOLUME_LIMIT_KEYS: &[&str] = &[
    "vol-read-iops",
    "vol-read-bandwidth",
    "vol-write-iops",
    "vol-write-bandwidth",
];
const CLI_KEYS: &[&str] = &["sync-iops", "sync-bandwidth"];
const STORAGE_LIMIT_KEYS: &[&str] = &[
    "local-read-iops",
    "local-read-bandwidth",
    "local-write-iops",
    "local-write-bandwidth",
    "shared-read-iops",
    "shared-read-bandwidth",
    "shared-write-iops",
    "shared-write-bandwidth",
];

/// Omitted `shared-cache`. `all` copies every shared data page a read touches.
const DEFAULT_SHARED_CACHE: bool = true;
const DEFAULT_NBD_LISTEN: &str = "127.0.0.1:10809";
const DEFAULT_NVME_LISTEN: &str = "127.0.0.1:4420";

pub fn load(args: &[String]) -> std::result::Result<(AppConfig, RuntimeFlags), String> {
    load_with_errno(args).map_err(|err| err.message)
}

/// Preserve file I/O errors for cubestorcli; syntax and option errors are EINVAL.
pub fn load_with_errno(args: &[String]) -> Result<(AppConfig, RuntimeFlags)> {
    let mut sections = Sections::default();
    let mut runtime = RuntimeFlags::default();
    let config_path = find_config_path(args).map_err(Error::einval)?;
    if let Some(path) = config_path {
        let bytes =
            fs::read(&path).map_err(|e| Error::from_io(&format!("read {}", path.display()), e))?;
        let text = String::from_utf8(bytes)
            .map_err(|e| Error::einval(format!("read {}: invalid UTF-8: {e}", path.display())))?;
        parse_file(&path, &text, &mut sections).map_err(Error::einval)?;
    }
    apply_args(args, &mut sections, &mut runtime).map_err(Error::einval)?;
    assemble(sections, runtime).map_err(Error::einval)
}

fn find_config_path(args: &[String]) -> std::result::Result<Option<PathBuf>, String> {
    let mut found = None;
    let mut i = 1;
    while i < args.len() {
        let a = &args[i];
        if a == "--config" || a == "-c" {
            i += 1;
            let path = args
                .get(i)
                .ok_or_else(|| "--config requires a path".to_string())?;
            found = Some(PathBuf::from(path));
        } else if let Some(v) = a.strip_prefix("--config=") {
            found = Some(PathBuf::from(v));
        }
        i += 1;
    }
    Ok(found)
}

fn parse_file(path: &Path, text: &str, sections: &mut Sections) -> std::result::Result<(), String> {
    let mut current = "common";
    for (lineno, raw) in text.lines().enumerate() {
        let line = strip_comment(raw).trim();
        if line.is_empty() {
            continue;
        }
        if line.starts_with('[') && line.ends_with(']') {
            current = match &line[1..line.len() - 1].trim().to_ascii_lowercase()[..] {
                "common" => "common",
                "frontend" => "frontend",
                "backend" => "backend",
                "cli" => "cli",
                other => {
                    return Err(format!(
                        "{}:{}: unknown section [{other}]",
                        path.display(),
                        lineno + 1
                    ))
                }
            };
            continue;
        }
        let (key, value) = split_kv(line)
            .ok_or_else(|| format!("{}:{}: expected key = value", path.display(), lineno + 1))?;
        let key = normalize_key(key);
        insert(
            sections,
            current,
            key,
            unquote(value),
            &format!("{}:{}", path.display(), lineno + 1),
        )?;
    }
    Ok(())
}

fn strip_comment(line: &str) -> &str {
    let mut quote = false;
    for (i, c) in line.char_indices() {
        if c == '"' {
            quote = !quote;
        } else if c == '#' && !quote {
            return &line[..i];
        }
    }
    line
}

fn split_kv(line: &str) -> Option<(&str, &str)> {
    let eq = line.find('=')?;
    Some((line[..eq].trim(), line[eq + 1..].trim()))
}

fn unquote(v: &str) -> String {
    if v.len() >= 2 && v.starts_with('"') && v.ends_with('"') {
        v[1..v.len() - 1].to_string()
    } else {
        v.to_string()
    }
}

fn normalize_key(key: &str) -> String {
    key.trim().replace('_', "-").to_ascii_lowercase()
}

fn insert(
    sections: &mut Sections,
    section: &str,
    key: String,
    value: String,
    origin: &str,
) -> std::result::Result<(), String> {
    let allowed = match section {
        "common" => COMMON_KEYS,
        "frontend" => FRONTEND_KEYS,
        "backend" => {
            if OVERLAY_KEYS.contains(&key.as_str()) || FILE_KEYS.contains(&key.as_str()) {
                &[]
            } else {
                return Err(format!("{origin}: unknown backend key '{key}'"));
            }
        }
        "cli" => CLI_KEYS,
        _ => return Err(format!("{origin}: unknown section")),
    };
    if section != "backend" && !allowed.contains(&key.as_str()) {
        return Err(format!("{origin}: unknown {section} key '{key}'"));
    }
    let map = match section {
        "common" => &mut sections.common,
        "frontend" => &mut sections.frontend,
        "backend" => &mut sections.backend,
        "cli" => &mut sections.cli,
        _ => unreachable!(),
    };
    map.insert(key, value);
    Ok(())
}

fn apply_args(
    args: &[String],
    sections: &mut Sections,
    runtime: &mut RuntimeFlags,
) -> std::result::Result<(), String> {
    let mut i = 1;
    let mut positional = false;
    while i < args.len() {
        let a = &args[i];
        if !positional && a == "--" {
            positional = true;
            i += 1;
            continue;
        }
        if !positional && (a == "--config" || a == "-c") {
            i += 2;
            continue;
        }
        if !positional && a.starts_with("--config=") {
            i += 1;
            continue;
        }
        if !positional && a.starts_with('-') {
            apply_flag(args, &mut i, sections, runtime)?;
            i += 1;
            continue;
        }
        if let Some((k, v)) = a.split_once('=') {
            let key = normalize_key(k);
            if VOLUME_LIMIT_KEYS.contains(&key.as_str()) {
                insert(sections, "frontend", key, v.to_string(), "command line")?;
                i += 1;
                continue;
            }
            if STORAGE_LIMIT_KEYS.contains(&key.as_str())
                || OVERLAY_KEYS.contains(&key.as_str())
                || FILE_KEYS.contains(&key.as_str())
            {
                insert(sections, "backend", key, v.to_string(), "command line")?;
                i += 1;
                continue;
            }
            return Err(format!("unknown parameter '{a}'"));
        }
        return Err(format!("unexpected argument '{a}'"));
    }
    Ok(())
}

fn apply_flag(
    args: &[String],
    i: &mut usize,
    sections: &mut Sections,
    runtime: &mut RuntimeFlags,
) -> std::result::Result<(), String> {
    let a = &args[*i];
    let (name, inline) = if let Some(rest) = a.strip_prefix("--") {
        match rest.split_once('=') {
            Some((n, v)) => (n.to_string(), Some(v.to_string())),
            None => (rest.to_string(), None),
        }
    } else {
        (a.clone(), None)
    };

    match name.as_str() {
        "-d" | "daemon" => runtime.daemonize = true,
        "debug" => {
            runtime.debug = match &inline {
                Some(v) => parse_bool(v)?,
                None => true,
            };
        }
        "metrics" => {
            let v = inline.unwrap_or_else(|| "true".into());
            insert(sections, "common", "metrics".into(), v, "command line")?;
        }
        "perf" => {
            let v = inline.unwrap_or_else(|| "true".into());
            insert(sections, "common", "perf".into(), v, "command line")?;
        }
        "metrics-listen" => {
            let v = take_val(args, i, inline, "--metrics-listen")?;
            insert(
                sections,
                "common",
                "metrics-listen".into(),
                v,
                "command line",
            )?;
        }
        "multi-instance" => {
            let v = inline.unwrap_or_else(|| "true".into());
            insert(
                sections,
                "common",
                "multi-instance".into(),
                v,
                "command line",
            )?;
        }
        "verify-policy" => {
            let v = take_val(args, i, inline, "--verify-policy")?;
            insert(
                sections,
                "common",
                "verify-policy".into(),
                v,
                "command line",
            )?;
        }
        "-r" | "readonly" => {
            let v = inline.unwrap_or_else(|| "true".into());
            insert(sections, "common", "readonly".into(), v, "command line")?;
        }
        "follow" => {
            let v = inline.unwrap_or_else(|| "true".into());
            insert(sections, "backend", "follow".into(), v, "command line")?;
        }
        "-h" | "help" | "-V" | "version" => {}
        "-t" | "threads" => {
            let v = take_val(args, i, inline, "--threads")?;
            insert(sections, "common", "threads".into(), v, "command line")?;
        }
        "conn-batch" => {
            let v = take_val(args, i, inline, "--conn-batch")?;
            insert(sections, "common", "conn-batch".into(), v, "command line")?;
        }
        "accept-queue" => {
            let v = take_val(args, i, inline, "--accept-queue")?;
            insert(sections, "common", "accept-queue".into(), v, "command line")?;
        }
        "-P" | "pidfile" => {
            let v = take_val(args, i, inline, "--pidfile")?;
            insert(sections, "common", "pidfile".into(), v, "command line")?;
        }
        "log-level" => {
            let v = take_val(args, i, inline, "--log-level")?;
            insert(sections, "common", "log-level".into(), v, "command line")?;
        }
        "log-file" => {
            let v = take_val(args, i, inline, "--log-file")?;
            insert(sections, "common", "log-file".into(), v, "command line")?;
        }
        "stats-file" => {
            let v = take_val(args, i, inline, "--stats-file")?;
            insert(sections, "common", "stats-file".into(), v, "command line")?;
        }
        "control" => {
            let v = take_val(args, i, inline, "--control")?;
            insert(
                sections,
                "common",
                "control-socket".into(),
                v,
                "command line",
            )?;
        }
        "-U" | "unix" | "socket" => {
            return Err(
                "listen with --listen ADDR:PORT; Unix sockets are not a frontend listener".into(),
            );
        }
        "listen" => {
            let v = take_val(args, i, inline, "--listen")?;
            insert(sections, "frontend", "listen".into(), v, "command line")?;
        }
        "io-queues" => {
            let v = take_val(args, i, inline, "--io-queues")?;
            insert(sections, "frontend", "io-queues".into(), v, "command line")?;
        }
        "queue-depth" => {
            let v = take_val(args, i, inline, "--queue-depth")?;
            insert(
                sections,
                "frontend",
                "queue-depth".into(),
                v,
                "command line",
            )?;
        }
        "max-io-size" => {
            let v = take_val(args, i, inline, "--max-io-size")?;
            insert(
                sections,
                "frontend",
                "max-io-size".into(),
                v,
                "command line",
            )?;
        }
        "frontend" => {
            let v = take_val(args, i, inline, "--frontend")?;
            insert(sections, "frontend", "type".into(), v, "command line")?;
        }
        "backend" => {
            let v = take_val(args, i, inline, "--backend")?;
            insert(sections, "backend", "type".into(), v, "command line")?;
        }
        "local-dir"
        | "shared-dir"
        | "dir"
        | "shared-plugin-so"
        | "shared-plugin-so-config"
        | "shared-plugin-grpc" => {
            let v = take_val(args, i, inline, &format!("--{name}"))?;
            insert(sections, "backend", name, v, "command line")?;
        }
        "shared-cache" => {
            let v = take_val(args, i, inline, "--shared-cache")?;
            insert(sections, "backend", name, v, "command line")?;
        }
        "shared-cache-max-io" => {
            let v = take_val(args, i, inline, "--shared-cache-max-io")?;
            insert(sections, "backend", name, v, "command line")?;
        }
        "shared-meta-cache" => {
            let v = take_val(args, i, inline, "--shared-meta-cache")?;
            insert(sections, "backend", name, v, "command line")?;
        }
        "local-prealloc-window" => {
            let v = take_val(args, i, inline, "--local-prealloc-window")?;
            insert(sections, "backend", name, v, "command line")?;
        }
        "local-space-reserve" | "local-nospace-retry-timeout" => {
            let v = take_val(args, i, inline, &format!("--{name}"))?;
            insert(sections, "backend", name, v, "command line")?;
        }
        "local-cache-policy"
        | "local-cache-writebehind-threads-max"
        | "local-cache-writebehind-threshold"
        | "local-cache-writebehind-max-age-ms"
        | "local-cache-writebehind-max-dirty" => {
            let v = take_val(args, i, inline, &format!("--{name}"))?;
            insert(sections, "backend", name, v, "command line")?;
        }
        "local-block-remap" => {
            let v = match inline {
                Some(v) => v,
                None => match args.get(*i + 1) {
                    Some(next) if parse_bool(next).is_ok() => {
                        *i += 1;
                        next.clone()
                    }
                    _ => "true".into(),
                },
            };
            insert(sections, "backend", name, v, "command line")?;
        }
        "reclaim"
        | "reclaim-low"
        | "reclaim-high"
        | "reclaim-interval"
        | "reclaim-orphan-grace"
        | "shared-io-timeout" => {
            let v = take_val(args, i, inline, &format!("--{name}"))?;
            insert(sections, "backend", name, v, "command line")?;
        }
        "shared-fallback-low" | "shared-fallback-high" => {
            let v = take_val(args, i, inline, &format!("--{name}"))?;
            insert(sections, "backend", name, v, "command line")?;
        }
        "vol-read-iops" | "vol-read-bandwidth" | "vol-write-iops" | "vol-write-bandwidth" => {
            let v = take_val(args, i, inline, &format!("--{name}"))?;
            insert(sections, "frontend", name, v, "command line")?;
        }
        "local-read-iops"
        | "local-read-bandwidth"
        | "local-write-iops"
        | "local-write-bandwidth"
        | "shared-read-iops"
        | "shared-read-bandwidth"
        | "shared-write-iops"
        | "shared-write-bandwidth" => {
            let v = take_val(args, i, inline, &format!("--{name}"))?;
            insert(sections, "backend", name, v, "command line")?;
        }
        "run" => {
            runtime.run_cmd = Some(take_val(args, i, inline, "--run")?);
        }
        other => return Err(format!("unknown option '{other}'")),
    }
    Ok(())
}

fn take_val(
    args: &[String],
    i: &mut usize,
    inline: Option<String>,
    opt: &str,
) -> std::result::Result<String, String> {
    if let Some(v) = inline {
        return Ok(v);
    }
    if *i + 1 >= args.len() {
        return Err(format!("{opt} requires a value"));
    }
    *i += 1;
    Ok(args[*i].clone())
}

fn assemble(
    sections: Sections,
    runtime: RuntimeFlags,
) -> std::result::Result<(AppConfig, RuntimeFlags), String> {
    let threads = match sections.common.get("threads") {
        Some(v) => {
            let n: usize = v.parse().map_err(|_| format!("invalid threads '{v}'"))?;
            if n < 1 {
                return Err("threads must be >= 1".into());
            }
            Some(n)
        }
        None => None,
    };
    let conn_batch = match sections.common.get("conn-batch") {
        Some(v) => {
            let n: usize = v.parse().map_err(|_| format!("invalid conn-batch '{v}'"))?;
            if n < 1 {
                return Err("conn-batch must be >= 1".into());
            }
            n
        }
        None => DEFAULT_CONN_BATCH,
    };
    let accept_queue = match sections.common.get("accept-queue") {
        Some(v) => {
            let n: usize = v
                .parse()
                .map_err(|_| format!("invalid accept-queue '{v}'"))?;
            if !(1..=MAX_ACCEPT_QUEUE_CAPACITY).contains(&n) {
                return Err(format!(
                    "accept-queue must be in 1..={MAX_ACCEPT_QUEUE_CAPACITY}"
                ));
            }
            n
        }
        None => ACCEPT_QUEUE_CAPACITY,
    };
    let readonly = match sections.common.get("readonly") {
        Some(v) => parse_bool(v)?,
        None => false,
    };
    let pidfile = sections.common.get("pidfile").map(PathBuf::from);
    let log_level = sections.common.get("log-level").cloned();
    let log_file = sections.common.get("log-file").map(PathBuf::from);
    let stats_file = sections.common.get("stats-file").map(PathBuf::from);
    let metrics = match sections.common.get("metrics") {
        Some(v) => parse_bool(v)?,
        None => true,
    };
    let perf = match sections.common.get("perf") {
        Some(v) => parse_bool(v)?,
        None => false,
    };
    let env_metrics_listen = std::env::var("CUBESTOR_METRICS_LISTEN").ok();
    let raw_metrics_listen = sections
        .common
        .get("metrics-listen")
        .map(String::as_str)
        .or(env_metrics_listen.as_deref());
    let metrics_listen_explicit = raw_metrics_listen.is_some();
    let metrics_listen = match raw_metrics_listen.map(str::trim) {
        Some("") => None,
        Some(v) if v.eq_ignore_ascii_case("off") => None,
        Some(v) => Some(
            v.parse::<SocketAddr>()
                .map_err(|e| format!("invalid metrics-listen '{v}': {e}"))?,
        ),
        None => Some(
            "127.0.0.1:19092"
                .parse()
                .expect("valid default socket addr"),
        ),
    };
    let multi_instance = match sections.common.get("multi-instance") {
        Some(v) => parse_bool(v)?,
        None => false,
    };
    let verify_policy = match sections.common.get("verify-policy").map(String::as_str) {
        None | Some("off") => VerifyPolicy::Off,
        Some("warn") => VerifyPolicy::Warn,
        Some("error") => VerifyPolicy::Error,
        Some("abort") => VerifyPolicy::Abort,
        Some("fence") => VerifyPolicy::Fence,
        Some(value) => {
            return Err(format!(
                "invalid verify-policy '{value}': expected off, warn, error, abort, or fence"
            ));
        }
    };
    let control_socket = match sections.common.get("control-socket") {
        Some(v) => Some(control::parse_endpoint(v)?),
        None => None,
    };
    if let Some(level) = &log_level {
        crate::observe::set_level(crate::observe::parse_level(level)?);
    }
    if let Some(path) = &stats_file {
        crate::observe::set_stats_path(path.clone());
    }

    let volume_ratelimit = parse_rw_limit(&sections.frontend, "vol")?;
    let max_io_size = match sections.frontend.get("max-io-size") {
        Some(v) => {
            let bytes = parse_size_key("max-io-size", v)?;
            let bytes = u32::try_from(bytes)
                .map_err(|_| format!("max-io-size '{v}' exceeds 1M maximum"))?;
            Some(validate_frontend_max_io_size(bytes)?)
        }
        None => None,
    };
    let frontend_type = sections
        .frontend
        .get("type")
        .map(|s| s.as_str())
        .unwrap_or("nvme");
    let parse_io_queues = |raw: Option<&String>| -> std::result::Result<u16, String> {
        match raw {
            Some(v) => {
                let n: u16 = v.parse().map_err(|_| format!("invalid io-queues '{v}'"))?;
                if !(1..=MAX_FRONTEND_IO_QUEUES).contains(&n) {
                    return Err(format!("io-queues must be in 1..={MAX_FRONTEND_IO_QUEUES}"));
                }
                Ok(n)
            }
            None => Ok(DEFAULT_FRONTEND_IO_QUEUES),
        }
    };
    let frontend = match frontend_type {
        "nbd" => {
            reject_frontend_keys(&sections.frontend, &["queue-depth", "socket"], "nbd")?;
            let listen = match sections.frontend.get("listen") {
                Some(v) => parse_tcp_loopback(v)?,
                None => parse_tcp_loopback(DEFAULT_NBD_LISTEN)?,
            };
            if !listen.ip().is_loopback() {
                return Err(format!("nbd listen {listen} must be loopback"));
            }
            let io_queues = parse_io_queues(sections.frontend.get("io-queues"))?;
            FrontendConfig::Nbd(NbdConfig {
                listen,
                io_queues,
                max_io_size,
            })
        }
        "nvme" => {
            reject_frontend_keys(&sections.frontend, &["queue-depth", "socket"], "nvme")?;
            let listen_addr = match sections.frontend.get("listen") {
                Some(v) => parse_tcp_loopback(v)?,
                None => parse_tcp_loopback(DEFAULT_NVME_LISTEN)?,
            };
            if !listen_addr.ip().is_loopback() {
                return Err(format!("nvme listen {listen_addr} must be loopback"));
            }
            let listen = listen_addr.to_string();
            let io_queues = parse_io_queues(sections.frontend.get("io-queues"))?;
            FrontendConfig::Nvme(NvmeConfig {
                listen,
                io_queues,
                max_io_size,
            })
        }
        "ublk" => {
            reject_frontend_keys(&sections.frontend, &["socket"], "ublk")?;
            let listen = match sections.frontend.get("listen") {
                Some(v) => parse_tcp_loopback(v)?,
                None => parse_tcp_loopback(DEFAULT_UBLK_LISTEN)?,
            };
            if !listen.ip().is_loopback() {
                return Err(format!("ublk listen {listen} must be loopback"));
            }
            let io_queues = parse_io_queues(sections.frontend.get("io-queues"))?;
            let queue_depth = match sections.frontend.get("queue-depth") {
                Some(v) => {
                    let n: u16 = v
                        .parse()
                        .map_err(|_| format!("invalid queue-depth '{v}'"))?;
                    if !(1..=1024).contains(&n) {
                        return Err("queue-depth must be in 1..=1024".into());
                    }
                    n
                }
                None => DEFAULT_UBLK_QUEUE_DEPTH,
            };
            FrontendConfig::Ublk(UblkConfig {
                listen,
                io_queues,
                queue_depth,
                max_io_size,
            })
        }
        other => return Err(format!("unknown frontend '{other}'")),
    };

    let backend_type = sections
        .backend
        .get("type")
        .map(|s| s.as_str())
        .or_else(|| infer_backend(&sections.backend))
        .ok_or_else(|| "missing --backend (overlay or local)".to_string())?;
    let backend = match backend_type {
        "overlay" => {
            reject_backend_keys(&sections.backend, &["dir"], "overlay")?;
            let local_dir = sections
                .backend
                .get("local-dir")
                .ok_or_else(|| "overlay backend requires local-dir".to_string())?;
            let shared_dir = sections.backend.get("shared-dir");
            let shared_plugin_so = sections.backend.get("shared-plugin-so");
            let shared_plugin_so_config = sections
                .backend
                .get("shared-plugin-so-config")
                .cloned()
                .unwrap_or_default();
            let shared_plugin_grpc = sections
                .backend
                .get("shared-plugin-grpc")
                .cloned()
                .unwrap_or_default();
            let chosen = [
                shared_dir.is_some(),
                shared_plugin_so.is_some(),
                !shared_plugin_grpc.is_empty(),
            ]
            .into_iter()
            .filter(|selected| *selected)
            .count();
            if chosen > 1 {
                return Err(
                    "shared-dir, shared-plugin-so, and shared-plugin-grpc are mutually exclusive"
                        .to_string(),
                );
            }
            if chosen == 0 {
                return Err(
                    "overlay backend requires shared-dir, shared-plugin-so, or shared-plugin-grpc"
                        .to_string(),
                );
            }
            if shared_plugin_so.is_none() && !shared_plugin_so_config.is_empty() {
                return Err("shared-plugin-so-config requires shared-plugin-so".to_string());
            }
            let (shared_dir, shared_plugin_so) = match shared_dir {
                Some(dir) => (PathBuf::from(dir), None),
                None => (PathBuf::new(), shared_plugin_so.map(PathBuf::from)),
            };
            let follow = match sections.backend.get("follow") {
                Some(v) => parse_bool(v)?,
                None => true,
            };
            // Accept old configs and launch scripts without applying their watermarks.
            let mut legacy_fallback = false;
            for key in ["shared-fallback-low", "shared-fallback-high"] {
                if let Some(value) = sections.backend.get(key) {
                    legacy_fallback |= parse_u64_key(key, value)? != 0;
                }
            }
            if legacy_fallback {
                crate::observe::warn(format_args!(
                    "shared fallback has been removed; shared-fallback-low and shared-fallback-high are deprecated and ignored. Device writes stay local even when disk space is low"
                ));
            }
            let cache_shared = match sections.backend.get("shared-cache") {
                Some(v) => parse_shared_cache(v)?,
                None => DEFAULT_SHARED_CACHE,
            };
            let cache_shared_max_io_bytes = match sections.backend.get("shared-cache-max-io") {
                Some(v) => parse_size_key("shared-cache-max-io", v)?,
                None => DEFAULT_SHARED_CACHE_MAX_IO_BYTES,
            };
            let shared_meta_cache_bytes = match sections.backend.get("shared-meta-cache") {
                Some(v) => {
                    let bytes = parse_size_key("shared-meta-cache", v)?;
                    usize::try_from(bytes)
                        .map_err(|_| "shared-meta-cache overflows usize".to_string())?
                }
                None => DEFAULT_SHARED_META_CACHE_BYTES,
            };
            let local_prealloc_window_bytes = match sections.backend.get("local-prealloc-window") {
                Some(v) => parse_size_key("local-prealloc-window", v)?,
                None => DEFAULT_LOCAL_PREALLOC_WINDOW_BYTES,
            };
            let (local_cache_policy, writebehind) = parse_local_cache(&sections.backend)?;
            let local_block_remap = match sections.backend.get("local-block-remap") {
                Some(v) => parse_bool(v)?,
                None => true,
            };
            let shared_io_timeout_secs = match sections.backend.get("shared-io-timeout") {
                Some(value) => parse_u64_key("shared-io-timeout", value)?,
                None => 0,
            };
            let local_space_reserve = parse_local_space_reserve(&sections.backend)?;
            let reclaim = parse_reclaim_settings(&sections.backend)?;
            if reclaim.level == 2 {
                if let (Some(reserve), Some(low)) =
                    (local_space_reserve.reserve_bytes, reclaim.low_bytes)
                {
                    if reserve > 0 && reserve >= low {
                        return Err(format!(
                            "local-space-reserve ({reserve} bytes) must be smaller than reclaim-low ({low} bytes) when reclaim=2"
                        ));
                    }
                }
            }
            let local_ratelimit = parse_rw_limit(&sections.backend, "local")?;
            let shared_ratelimit = parse_rw_limit(&sections.backend, "shared")?;
            BackendConfig::Overlay {
                local_dir: PathBuf::from(local_dir),
                shared_dir,
                shared_plugin_so,
                shared_plugin_so_config,
                shared_plugin_grpc,
                follow_enabled: follow,
                cache_shared,
                cache_shared_max_io_bytes,
                shared_meta_cache_bytes,
                local_prealloc_window_bytes,
                local_cache_policy,
                writebehind,
                local_block_remap,
                shared_io_timeout_secs,
                local_space_reserve,
                local_ratelimit,
                shared_ratelimit,
                reclaim,
            }
        }
        "local" => {
            reject_backend_keys(
                &sections.backend,
                &[
                    "local-dir",
                    "shared-dir",
                    "shared-plugin-so",
                    "shared-plugin-so-config",
                    "shared-plugin-grpc",
                    "shared-fallback-low",
                    "shared-fallback-high",
                    "shared-cache",
                    "shared-cache-max-io",
                    "shared-meta-cache",
                    "local-block-remap",
                    "reclaim",
                    "reclaim-low",
                    "reclaim-high",
                    "reclaim-interval",
                    "reclaim-orphan-grace",
                    "shared-io-timeout",
                    "shared-read-iops",
                    "shared-read-bandwidth",
                    "shared-write-iops",
                    "shared-write-bandwidth",
                ],
                "local",
            )?;
            let dir = sections
                .backend
                .get("dir")
                .ok_or_else(|| "local backend requires dir".to_string())?;
            let follow = match sections.backend.get("follow") {
                Some(v) => parse_bool(v)?,
                None => true,
            };
            let local_prealloc_window_bytes = match sections.backend.get("local-prealloc-window") {
                Some(v) => parse_size_key("local-prealloc-window", v)?,
                None => DEFAULT_LOCAL_PREALLOC_WINDOW_BYTES,
            };
            let (local_cache_policy, writebehind) = parse_local_cache(&sections.backend)?;
            let local_space_reserve = parse_local_space_reserve(&sections.backend)?;
            let local_ratelimit = parse_rw_limit(&sections.backend, "local")?;
            BackendConfig::Local {
                dir: PathBuf::from(dir),
                follow_enabled: follow,
                local_prealloc_window_bytes,
                local_cache_policy,
                writebehind,
                local_space_reserve,
                local_ratelimit,
            }
        }
        other => return Err(format!("unknown backend '{other}'")),
    };
    let sync_iops = parse_iops(&sections.cli, "sync-iops")?;
    let sync_bandwidth = parse_bandwidth(&sections.cli, "sync-bandwidth")?;

    Ok((
        AppConfig {
            common: CommonConfig {
                threads,
                conn_batch,
                accept_queue,
                readonly,
                pidfile,
                log_level,
                log_file,
                stats_file,
                control_socket,
                metrics,
                perf,
                metrics_listen,
                metrics_listen_explicit,
                multi_instance,
                verify_policy,
            },
            frontend,
            volume_ratelimit,
            backend,
            sync_iops,
            sync_bandwidth,
        },
        runtime,
    ))
}

fn reject_frontend_keys(
    map: &Map,
    keys: &[&str],
    frontend: &str,
) -> std::result::Result<(), String> {
    for key in keys {
        if map.contains_key(*key) {
            return Err(format!(
                "parameter '{key}' does not belong to {frontend} frontend"
            ));
        }
    }
    Ok(())
}

fn reject_backend_keys(map: &Map, keys: &[&str], backend: &str) -> std::result::Result<(), String> {
    for key in keys {
        if map.contains_key(*key) {
            return Err(format!(
                "parameter '{key}' does not belong to {backend} backend"
            ));
        }
    }
    Ok(())
}

fn infer_backend(map: &Map) -> Option<&str> {
    if map.contains_key("local-dir")
        || map.contains_key("shared-dir")
        || map.contains_key("shared-plugin-so")
        || map.contains_key("shared-plugin-grpc")
    {
        Some("overlay")
    } else if map.contains_key("dir") {
        Some("local")
    } else {
        None
    }
}

fn parse_rw_limit(map: &Map, prefix: &str) -> std::result::Result<RateSpec, String> {
    Ok(RateSpec {
        read_iops: parse_iops(map, &format!("{prefix}-read-iops"))?,
        read_bandwidth: parse_bandwidth(map, &format!("{prefix}-read-bandwidth"))?,
        write_iops: parse_iops(map, &format!("{prefix}-write-iops"))?,
        write_bandwidth: parse_bandwidth(map, &format!("{prefix}-write-bandwidth"))?,
    })
}

fn parse_iops(map: &Map, name: &str) -> std::result::Result<u64, String> {
    let Some(value) = map.get(name) else {
        return Ok(0);
    };
    if value.starts_with('-') || value.starts_with('+') {
        return Err(format!("{name} must be >= 0"));
    }
    let n: u64 = value
        .parse()
        .map_err(|_| format!("invalid {name} '{value}'"))?;
    if n > u64::MAX / 1_000_000_000 {
        return Err(format!("{name} is too large"));
    }
    Ok(n)
}

fn parse_bandwidth(map: &Map, name: &str) -> std::result::Result<u64, String> {
    let Some(value) = map.get(name) else {
        return Ok(0);
    };
    if value.starts_with('-') || value.starts_with('+') {
        return Err(format!("{name} must be >= 0"));
    }
    crate::backend::overlay::parse_size(value).map_err(|_| format!("invalid {name} '{value}'"))
}

fn parse_u64_key(name: &str, value: &str) -> std::result::Result<u64, String> {
    value
        .parse::<u64>()
        .map_err(|_| format!("invalid {name} '{value}'"))
}

fn parse_shared_cache(value: &str) -> std::result::Result<bool, String> {
    match value {
        "off" => Ok(false),
        "all" => Ok(true),
        _ => Err(format!("shared-cache must be off or all, not '{value}'")),
    }
}

fn parse_local_cache(
    map: &Map,
) -> std::result::Result<(LocalCachePolicy, WriteBehindConfig), String> {
    let policy = match map.get("local-cache-policy") {
        Some(value) => LocalCachePolicy::parse(value)?,
        None => LocalCachePolicy::WriteBack,
    };
    let defaults = WriteBehindConfig::default();
    let max_threads = match map.get("local-cache-writebehind-threads-max") {
        Some(value) => value
            .parse::<usize>()
            .map_err(|_| format!("invalid local-cache-writebehind-threads-max '{value}'"))?,
        None => defaults.max_threads,
    };
    let threshold_bytes = match map.get("local-cache-writebehind-threshold") {
        Some(value) => parse_size_key("local-cache-writebehind-threshold", value)?,
        None => defaults.threshold_bytes,
    };
    let max_age_ms = match map.get("local-cache-writebehind-max-age-ms") {
        Some(value) => parse_u64_key("local-cache-writebehind-max-age-ms", value)?,
        None => defaults.max_age_ms,
    };
    let max_dirty_bytes = match map.get("local-cache-writebehind-max-dirty") {
        Some(value) => parse_size_key("local-cache-writebehind-max-dirty", value)?,
        None => defaults.max_dirty_bytes,
    };
    Ok((
        policy,
        WriteBehindConfig::with_limits(max_threads, threshold_bytes, max_age_ms, max_dirty_bytes)?,
    ))
}

fn parse_size_key(name: &str, value: &str) -> std::result::Result<u64, String> {
    if value.starts_with('-') || value.starts_with('+') {
        return Err(format!("{name} must be >= 0"));
    }
    crate::backend::overlay::parse_size(value).map_err(|_| format!("invalid {name} '{value}'"))
}

fn parse_local_space_reserve(
    map: &Map,
) -> std::result::Result<crate::backend::space_guard::LocalSpaceReserveSettings, String> {
    let reserve_bytes = match map.get("local-space-reserve") {
        Some(v) => Some(parse_size_key("local-space-reserve", v)?),
        None => None,
    };
    let retry_timeout_secs = match map.get("local-nospace-retry-timeout") {
        Some(v) => parse_u64_key("local-nospace-retry-timeout", v)?,
        None => 0,
    };
    Ok(crate::backend::space_guard::LocalSpaceReserveSettings {
        reserve_bytes,
        retry_timeout_secs,
    })
}

fn parse_reclaim_settings(
    map: &Map,
) -> std::result::Result<crate::backend::overlay::reclaim::ReclaimSettings, String> {
    let mut settings = crate::backend::overlay::reclaim::ReclaimSettings::default();
    if let Some(value) = map.get("reclaim") {
        settings.level = parse_u64_key("reclaim", value)?
            .try_into()
            .map_err(|_| "reclaim expects 0, 1, or 2".to_string())?;
        if settings.level > 2 {
            return Err("reclaim expects 0, 1, or 2".to_string());
        }
    }
    if let Some(value) = map.get("reclaim-low") {
        let mb = parse_u64_key("reclaim-low", value)?;
        if mb == 0 {
            return Err("reclaim-low must be greater than 0".to_string());
        }
        settings.low_bytes = Some(
            mb.checked_mul(1024 * 1024)
                .ok_or_else(|| "reclaim-low overflows".to_string())?,
        );
    }
    if let Some(value) = map.get("reclaim-high") {
        let mb = parse_u64_key("reclaim-high", value)?;
        if mb == 0 {
            return Err("reclaim-high must be greater than 0".to_string());
        }
        settings.high_bytes = Some(
            mb.checked_mul(1024 * 1024)
                .ok_or_else(|| "reclaim-high overflows".to_string())?,
        );
    }
    if let Some(value) = map.get("reclaim-interval") {
        settings.interval_secs = parse_u64_key("reclaim-interval", value)?;
        if settings.interval_secs == 0 {
            return Err("reclaim-interval must be greater than 0".to_string());
        }
    }
    if let Some(value) = map.get("reclaim-orphan-grace") {
        settings.orphan_grace_secs = parse_u64_key("reclaim-orphan-grace", value)?;
    }
    crate::backend::overlay::reclaim::validate_watermark_pair(
        settings.low_bytes,
        settings.high_bytes,
    )?;
    Ok(settings)
}

fn parse_tcp_loopback(raw: &str) -> std::result::Result<SocketAddr, String> {
    match control::parse_endpoint(raw)? {
        ListenAddr::Tcp(addr) => Ok(addr),
        ListenAddr::Unix(_) => Err(format!("listen '{raw}' must be a tcp loopback address")),
    }
}

pub fn parse_bool(v: &str) -> std::result::Result<bool, String> {
    match v.to_ascii_lowercase().as_str() {
        "1" | "true" | "yes" | "on" => Ok(true),
        "0" | "false" | "no" | "off" => Ok(false),
        _ => Err(format!("invalid boolean '{v}'")),
    }
}

pub fn start_frontend(
    cfg: &FrontendConfig,
    common: &CommonConfig,
    backend: std::sync::Arc<dyn Backend>,
) -> Result<Box<dyn Frontend>> {
    match cfg {
        FrontendConfig::Nbd(nbd) => {
            let server = NbdServer::start_with_accept_queue(
                NbdListenConfig {
                    listen: nbd.listen,
                    threads: common.threads,
                    conn_batch: common.conn_batch,
                    readonly: common.readonly,
                    max_io_size: nbd.max_io_size,
                },
                backend,
                common.accept_queue,
            )?;
            Ok(Box::new(server))
        }
        FrontendConfig::Nvme(nvme) => {
            let listen = nvme
                .listen
                .parse()
                .map_err(|_| Error::einval(format!("invalid nvme listen '{}'", nvme.listen)))?;
            let server = NvmeServer::start_with_accept_queue(
                NvmeListenConfig {
                    listen,
                    threads: common.threads,
                    conn_batch: common.conn_batch,
                    readonly: common.readonly,
                    io_queues: nvme.io_queues,
                    max_io_size: nvme.max_io_size,
                },
                backend,
                common.accept_queue,
            )?;
            Ok(Box::new(server))
        }
        FrontendConfig::Ublk(ublk) => {
            let control_endpoint = common
                .control_socket
                .as_ref()
                .map(|addr| addr.to_string_lossy())
                .unwrap_or_default();
            let server = UblkServer::start_with_accept_queue(
                UblkListenConfig {
                    listen: ublk.listen,
                    threads: common.threads,
                    readonly: common.readonly,
                    io_queues: ublk.io_queues,
                    queue_depth: ublk.queue_depth,
                    max_io_size: ublk.max_io_size,
                    bind_dir: PathBuf::from(UBLK_BIND_DIR),
                    bindings_dir: PathBuf::from(crate::bindings::BINDINGS_DIR),
                    control_endpoint,
                },
                backend,
                common.accept_queue,
            )?;
            Ok(Box::new(server))
        }
    }
}

pub fn build_backend(
    cfg: &BackendConfig,
    volume: &RateSpec,
) -> Result<std::sync::Arc<dyn Backend>> {
    build_backend_with_verify(cfg, volume, VerifyPolicy::Off)
}

pub fn build_backend_with_verify(
    cfg: &BackendConfig,
    volume: &RateSpec,
    verify_policy: VerifyPolicy,
) -> Result<std::sync::Arc<dyn Backend>> {
    match cfg {
        BackendConfig::Overlay {
            local_dir,
            shared_dir,
            shared_plugin_so,
            shared_plugin_so_config,
            shared_plugin_grpc,
            follow_enabled,
            cache_shared,
            cache_shared_max_io_bytes,
            shared_meta_cache_bytes,
            local_prealloc_window_bytes,
            local_cache_policy,
            writebehind,
            local_block_remap: _,
            shared_io_timeout_secs,
            local_space_reserve,
            local_ratelimit,
            shared_ratelimit,
            reclaim,
        } => {
            let shared_io_timeout = (*shared_io_timeout_secs > 0)
                .then(|| std::time::Duration::from_secs(*shared_io_timeout_secs));
            let options = crate::backend::overlay::OverlayOptions {
                follow_enabled: *follow_enabled,
                cache_shared: *cache_shared,
                cache_shared_max_io_bytes: *cache_shared_max_io_bytes,
                shared_io_timeout,
            };
            let backend = if let Some(plugin) = shared_plugin_so {
                crate::backend::overlay::OverlayBackend::open_plugin(
                    local_dir,
                    plugin,
                    shared_plugin_so_config,
                    options,
                )?
            } else if !shared_plugin_grpc.is_empty() {
                crate::backend::overlay::OverlayBackend::open_grpc(
                    local_dir,
                    shared_plugin_grpc,
                    options,
                )?
            } else {
                crate::backend::overlay::OverlayBackend::open_with_options(
                    local_dir, shared_dir, options,
                )?
            }
            .install_limits(
                volume.to_limit(),
                local_ratelimit.to_limit(),
                shared_ratelimit.to_limit(),
            )?
            .enable_reclaim(reclaim.clone())?
            .enable_local_space_guard(*local_space_reserve)?;
            backend.set_shared_meta_cache_bytes(*shared_meta_cache_bytes);
            backend.set_local_prealloc_window_bytes(*local_prealloc_window_bytes);
            backend.configure_local_cache(*local_cache_policy, *writebehind)?;
            backend.set_verify_policy(verify_policy);
            Ok(std::sync::Arc::new(backend))
        }
        BackendConfig::Local {
            dir,
            follow_enabled,
            local_prealloc_window_bytes,
            local_cache_policy,
            writebehind,
            local_space_reserve,
            local_ratelimit,
        } => {
            let backend = crate::backend::local::LocalBackend::open_with_limits(
                dir,
                *follow_enabled,
                volume.to_limit(),
                local_ratelimit.to_limit(),
            )?;
            backend.enable_local_space_guard(*local_space_reserve)?;
            backend.set_local_prealloc_window_bytes(*local_prealloc_window_bytes);
            backend.configure_local_cache(*local_cache_policy, *writebehind)?;
            backend.set_verify_policy(verify_policy);
            Ok(std::sync::Arc::new(backend))
        }
    }
}

#[cfg(test)]
mod tests {
    use super::{
        parse_shared_cache, DEFAULT_LOCAL_PREALLOC_WINDOW_BYTES, DEFAULT_SHARED_CACHE_MAX_IO_BYTES,
        DEFAULT_SHARED_META_CACHE_BYTES,
    };
    use crate::ratelimit::RateSpec;

    #[test]
    fn legacy_shared_fallback_config_does_not_affect_reclaim() {
        let mut sections = super::Sections::default();
        super::parse_file(
            std::path::Path::new("cubestord.conf"),
            "[backend]\nlocal-dir = /tmp/local\nshared-dir = /tmp/shared\n\
             shared-fallback-low = 2048\nshared-fallback-high = 4096\n\
             reclaim-low = 1\nreclaim-high = 2\n",
            &mut sections,
        )
        .unwrap();
        let (cfg, _) = super::assemble(sections, super::RuntimeFlags::default()).unwrap();
        let super::BackendConfig::Overlay { reclaim, .. } = cfg.backend else {
            panic!("expected overlay backend");
        };
        let effective = reclaim.resolve(10 << 30).unwrap();
        assert_eq!(effective.low_bytes, 1 << 20);
        assert_eq!(effective.high_bytes, 2 << 20);
    }

    #[test]
    fn nvme_listen_rejects_a_non_loopback_address() {
        let args = [
            "cubestord",
            "--backend",
            "local",
            "--dir",
            "/tmp/images",
            "--frontend",
            "nvme",
            "--listen",
            "10.0.0.8:4420",
        ]
        .into_iter()
        .map(str::to_string)
        .collect::<Vec<_>>();
        let err = super::load(&args).unwrap_err();
        assert!(
            err.contains("loopback") || err.contains("tcp address"),
            "{err}"
        );
    }

    #[test]
    fn legacy_shared_fallback_arguments_only_require_unsigned_numbers() {
        let load = |args: &[&str]| {
            let mut argv = vec![
                "cubestord".to_string(),
                "--local-dir=/tmp/local".into(),
                "--shared-plugin-grpc=localhost:9000".into(),
            ];
            argv.extend(args.iter().map(|arg| arg.to_string()));
            super::load(&argv)
        };
        load(&["--shared-fallback-low", "0"]).unwrap();
        load(&["--shared-fallback-low=0", "--shared-fallback-high=4096"]).unwrap();
        load(&[
            "shared-fallback-low=18446744073709551615",
            "shared-fallback-high=1",
        ])
        .unwrap();
        let err = load(&["--shared-fallback-low=-1"]).unwrap_err();
        assert!(err.contains("invalid shared-fallback-low"), "{err}");
        let err = load(&["--shared-fallback-low=1", "--shared-fallback-high=bad"]).unwrap_err();
        assert!(err.contains("invalid shared-fallback-high"), "{err}");
    }

    #[test]
    fn shared_cache_parse() {
        assert!(parse_shared_cache("all").unwrap());
        assert!(!parse_shared_cache("off").unwrap());
        assert!(parse_shared_cache("0").is_err());
        assert!(parse_shared_cache("ALL").is_err());
    }

    #[test]
    fn overlay_plugin_is_exclusive_with_shared_dir() {
        let plugin = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "overlay".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10809".to_string(),
            "--local-dir".to_string(),
            "/tmp/local".to_string(),
            "--shared-plugin-so".to_string(),
            "/tmp/libshared.so".to_string(),
            "--shared-plugin-so-config".to_string(),
            "/tmp/shared".to_string(),
            "--reclaim".to_string(),
            "0".to_string(),
        ];
        let (cfg, _) = super::load(&plugin).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                shared_dir,
                shared_plugin_so,
                shared_plugin_so_config,
                ..
            } => {
                assert!(shared_dir.as_os_str().is_empty());
                assert_eq!(
                    shared_plugin_so.as_deref(),
                    Some(std::path::Path::new("/tmp/libshared.so"))
                );
                assert_eq!(shared_plugin_so_config, "/tmp/shared");
            }
            other => panic!("expected overlay backend, got {other:?}"),
        }

        let mut both = plugin.clone();
        both.push("--shared-dir".to_string());
        both.push("/tmp/shared".to_string());
        let err = super::load(&both).unwrap_err();
        assert!(
            err.contains("mutually exclusive"),
            "unexpected error: {err}"
        );

        let missing = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "overlay".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10809".to_string(),
            "--local-dir".to_string(),
            "/tmp/local".to_string(),
        ];
        let err = super::load(&missing).unwrap_err();
        assert!(
            err.contains("shared-dir, shared-plugin-so, or shared-plugin-grpc"),
            "unexpected error: {err}"
        );
    }

    #[test]
    fn shared_cache_defaults_to_all() {
        let args = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "overlay".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10809".to_string(),
            "--local-dir".to_string(),
            "/tmp/local".to_string(),
            "--shared-dir".to_string(),
            "/tmp/shared".to_string(),
        ];
        let (cfg, _) = super::load(&args).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                cache_shared,
                cache_shared_max_io_bytes,
                shared_meta_cache_bytes,
                ..
            } => {
                assert!(cache_shared);
                assert_eq!(cache_shared_max_io_bytes, 0);
                assert_eq!(cache_shared_max_io_bytes, DEFAULT_SHARED_CACHE_MAX_IO_BYTES);
                assert_eq!(shared_meta_cache_bytes, DEFAULT_SHARED_META_CACHE_BYTES);
            }
            other => panic!("expected overlay backend, got {other:?}"),
        }
    }

    #[test]
    fn shared_meta_cache_parses_sizes_and_zero() {
        let mut args = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "overlay".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10809".to_string(),
            "--local-dir".to_string(),
            "/tmp/local".to_string(),
            "--shared-dir".to_string(),
            "/tmp/shared".to_string(),
            "--shared-meta-cache".to_string(),
            "64M".to_string(),
        ];
        let (cfg, _) = super::load(&args).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                shared_meta_cache_bytes,
                ..
            } => assert_eq!(shared_meta_cache_bytes, 64 * 1024 * 1024),
            other => panic!("expected overlay backend, got {other:?}"),
        }

        let last = args.len() - 1;
        args[last] = "0".to_string();
        let (cfg, _) = super::load(&args).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                shared_meta_cache_bytes,
                ..
            } => assert_eq!(shared_meta_cache_bytes, 0),
            other => panic!("expected overlay backend, got {other:?}"),
        }
    }

    #[test]
    fn shared_cache_max_io_parses_sizes_and_zero() {
        let mut args = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "overlay".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10809".to_string(),
            "--local-dir".to_string(),
            "/tmp/local".to_string(),
            "--shared-dir".to_string(),
            "/tmp/shared".to_string(),
            "--shared-cache-max-io".to_string(),
            "512K".to_string(),
        ];
        let (cfg, _) = super::load(&args).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                cache_shared_max_io_bytes,
                ..
            } => assert_eq!(cache_shared_max_io_bytes, 512 * 1024),
            other => panic!("expected overlay backend, got {other:?}"),
        }

        let last = args.len() - 1;
        args[last] = "0".to_string();
        let (cfg, _) = super::load(&args).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                cache_shared_max_io_bytes,
                ..
            } => assert_eq!(cache_shared_max_io_bytes, 0),
            other => panic!("expected overlay backend, got {other:?}"),
        }
    }

    #[test]
    fn local_prealloc_window_parses_sizes_zero_and_both_backends() {
        let mut overlay_args = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "overlay".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10809".to_string(),
            "--local-dir".to_string(),
            "/tmp/local".to_string(),
            "--shared-dir".to_string(),
            "/tmp/shared".to_string(),
        ];
        let (cfg, _) = super::load(&overlay_args).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                local_prealloc_window_bytes,
                ..
            } => assert_eq!(
                local_prealloc_window_bytes,
                DEFAULT_LOCAL_PREALLOC_WINDOW_BYTES
            ),
            other => panic!("expected overlay backend, got {other:?}"),
        }

        overlay_args.push("--local-prealloc-window".to_string());
        overlay_args.push("16M".to_string());
        let (cfg, _) = super::load(&overlay_args).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                local_prealloc_window_bytes,
                ..
            } => assert_eq!(local_prealloc_window_bytes, 16 * 1024 * 1024),
            other => panic!("expected overlay backend, got {other:?}"),
        }

        let last = overlay_args.len() - 1;
        overlay_args[last] = "0".to_string();
        let (cfg, _) = super::load(&overlay_args).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                local_prealloc_window_bytes,
                ..
            } => assert_eq!(local_prealloc_window_bytes, 0),
            other => panic!("expected overlay backend, got {other:?}"),
        }

        overlay_args[last] = "-4M".to_string();
        assert!(super::load(&overlay_args).is_err());

        let local_args = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "local".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10809".to_string(),
            "--dir".to_string(),
            "/tmp/local".to_string(),
            "--local-prealloc-window".to_string(),
            "4M".to_string(),
        ];
        let (cfg, _) = super::load(&local_args).unwrap();
        match cfg.backend {
            super::BackendConfig::Local {
                local_prealloc_window_bytes,
                ..
            } => assert_eq!(local_prealloc_window_bytes, 4 * 1024 * 1024),
            other => panic!("expected local backend, got {other:?}"),
        }
    }

    #[test]
    fn reclaim_settings_parse_and_reject_invalid_values() {
        let args = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "overlay".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10809".to_string(),
            "--local-dir".to_string(),
            "/tmp/local".to_string(),
            "--shared-dir".to_string(),
            "/tmp/shared".to_string(),
            "--reclaim".to_string(),
            "2".to_string(),
            "--reclaim-low".to_string(),
            "2048".to_string(),
            "--reclaim-high".to_string(),
            "4096".to_string(),
            "--reclaim-interval".to_string(),
            "5".to_string(),
        ];
        let (cfg, _) = super::load(&args).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                reclaim,
                shared_io_timeout_secs,
                ..
            } => {
                assert_eq!(reclaim.level, 2);
                assert_eq!(reclaim.low_bytes, Some(2048 * 1024 * 1024));
                assert_eq!(reclaim.high_bytes, Some(4096 * 1024 * 1024));
                assert_eq!(reclaim.interval_secs, 5);
                assert_eq!(
                    reclaim.orphan_grace_secs,
                    crate::backend::overlay::reclaim::DEFAULT_ORPHAN_GRACE_SECS
                );
                assert_eq!(shared_io_timeout_secs, 0);
            }
            other => panic!("expected overlay backend, got {other:?}"),
        }

        let mut custom = args.clone();
        custom.extend([
            "--reclaim-orphan-grace".to_string(),
            "120".to_string(),
            "--shared-io-timeout".to_string(),
            "45".to_string(),
        ]);
        let (cfg, _) = super::load(&custom).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                reclaim,
                shared_io_timeout_secs,
                ..
            } => {
                assert_eq!(reclaim.orphan_grace_secs, 120);
                assert_eq!(shared_io_timeout_secs, 45);
            }
            other => panic!("expected overlay backend, got {other:?}"),
        }

        let mut invalid = args.clone();
        let pos = invalid.iter().position(|arg| arg == "2").unwrap();
        invalid[pos] = "3".to_string();
        assert!(super::load(&invalid).is_err());

        for flag in ["--reclaim", "--reclaim-orphan-grace", "--shared-io-timeout"] {
            let local = vec![
                "cubestord".to_string(),
                "--backend".to_string(),
                "local".to_string(),
                "--frontend".to_string(),
                "nbd".to_string(),
                "--listen".to_string(),
                "127.0.0.1:10809".to_string(),
                "--dir".to_string(),
                "/tmp/local".to_string(),
                flag.to_string(),
                "1".to_string(),
            ];
            let err = super::load(&local).unwrap_err();
            assert!(err.contains(flag.trim_start_matches("--")), "{err}");
        }
    }

    #[test]
    fn metrics_comes_from_the_config_and_the_command_line() {
        let dir = std::env::temp_dir().join(format!(
            "cubestor-metrics-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("cubestord.conf");
        std::fs::write(
            &path,
            "[common]\nmetrics = true\n\n[frontend]\ntype = nbd\nlisten = 127.0.0.1:10809\n\n\
             [backend]\ntype = local\ndir = /tmp/local\n",
        )
        .unwrap();
        let path = path.to_string_lossy().into_owned();
        let base = vec!["cubestord".to_string(), "--config".to_string(), path];
        let (cfg, runtime) = super::load(&base).unwrap();
        assert!(cfg.common.metrics);
        assert!(!cfg.common.multi_instance);
        assert!(!runtime.debug);
        assert!(cfg.common.collect_metrics(false));

        let mut off = base.clone();
        off.push("--metrics=false".into());
        let (cfg, runtime) = super::load(&off).unwrap();
        assert!(!cfg.common.metrics);
        assert!(!cfg.common.collect_metrics(runtime.debug));

        let mut flagged = base.clone();
        flagged.push("--metrics".into());
        let (cfg, _) = super::load(&flagged).unwrap();
        assert!(cfg.common.metrics);

        let mut multi = base.clone();
        multi.push("--multi-instance".into());
        let (cfg, _) = super::load(&multi).unwrap();
        assert!(cfg.common.multi_instance);
        assert!(!cfg.common.perf);

        let mut perf_on = base;
        perf_on.push("--perf".into());
        let (cfg, _) = super::load(&perf_on).unwrap();
        assert!(cfg.common.perf);

        let debug = vec![
            "cubestord".to_string(),
            "--debug".to_string(),
            "--backend".to_string(),
            "local".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10809".to_string(),
            "--dir".to_string(),
            "/tmp/local".to_string(),
        ];
        let (cfg, runtime) = super::load(&debug).unwrap();
        assert!(cfg.common.metrics);
        assert!(runtime.debug);
        assert!(cfg.common.collect_metrics(runtime.debug));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn frontend_defaults_to_nvme() {
        let args = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "local".to_string(),
            "--dir".to_string(),
            "/tmp/cubestor".to_string(),
        ];
        let (cfg, _) = super::load(&args).unwrap();
        match cfg.frontend {
            super::FrontendConfig::Nvme(nvme) => {
                assert_eq!(nvme.listen, "127.0.0.1:4420");
                assert_eq!(nvme.io_queues, 4);
            }
            other => panic!("expected nvme frontend, got {other:?}"),
        }
        assert_eq!(cfg.volume_ratelimit, RateSpec::default());
    }

    #[test]
    fn nbd_defaults_to_registered_tcp_port() {
        let args = vec![
            "cubestord".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--backend".to_string(),
            "local".to_string(),
            "--dir".to_string(),
            "/tmp/cubestor".to_string(),
        ];
        let (cfg, _) = super::load(&args).unwrap();
        match cfg.frontend {
            super::FrontendConfig::Nbd(nbd) => {
                assert_eq!(nbd.listen.to_string(), "127.0.0.1:10809");
                assert_eq!(nbd.io_queues, 4);
            }
            other => panic!("expected nbd frontend, got {other:?}"),
        }
        let mut custom = args.clone();
        custom.extend(["--io-queues".into(), "6".into()]);
        let (cfg, _) = super::load(&custom).unwrap();
        match cfg.frontend {
            super::FrontendConfig::Nbd(nbd) => assert_eq!(nbd.io_queues, 6),
            other => panic!("expected nbd frontend, got {other:?}"),
        }
        let mut bad_zero = args.clone();
        bad_zero.extend(["--io-queues".into(), "0".into()]);
        assert!(super::load(&bad_zero).is_err());
        let mut bad_high = args;
        bad_high.extend(["--io-queues".into(), "129".into()]);
        assert!(super::load(&bad_high).is_err());
        assert_eq!(cfg.volume_ratelimit, RateSpec::default());
    }

    #[test]
    fn ratelimit_defaults_to_unlimited_and_parses_suffixes() {
        let path =
            std::env::temp_dir().join(format!("cubestor-ratelimit-{}.conf", std::process::id()));
        std::fs::write(
            &path,
            "\
[frontend]
type = nvme
vol-read-iops = 8000
vol-read-bandwidth = 100M
vol-write-iops = 0
vol-write-bandwidth = 50M

[backend]
type = overlay
local-dir = /tmp/local
shared-dir = /tmp/shared
local-read-iops = 50000
local-read-bandwidth = 1G
shared-write-bandwidth = 4096

[cli]
sync-iops = 40
sync-bandwidth = 100M
",
        )
        .unwrap();
        let args = vec![
            "cubestord".to_string(),
            "--config".to_string(),
            path.display().to_string(),
            "--vol-read-iops".to_string(),
            "9000".to_string(),
        ];
        let (cfg, _) = super::load(&args).unwrap();
        assert_eq!(cfg.volume_ratelimit.read_iops, 9000);
        assert_eq!(cfg.volume_ratelimit.read_bandwidth, 100 * 1024 * 1024);
        assert_eq!(cfg.volume_ratelimit.write_iops, 0);
        assert_eq!(cfg.volume_ratelimit.write_bandwidth, 50 * 1024 * 1024);
        assert_eq!(cfg.sync_iops, 40);
        assert_eq!(cfg.sync_bandwidth, 100 * 1024 * 1024);
        match cfg.backend {
            super::BackendConfig::Overlay {
                local_ratelimit,
                shared_ratelimit,
                ..
            } => {
                assert_eq!(local_ratelimit.read_iops, 50000);
                assert_eq!(local_ratelimit.read_bandwidth, 1024 * 1024 * 1024);
                assert_eq!(local_ratelimit.write_iops, 0);
                assert_eq!(shared_ratelimit.read_iops, 0);
                assert_eq!(shared_ratelimit.write_bandwidth, 4096);
            }
            other => panic!("expected overlay, got {other:?}"),
        }
        let _ = std::fs::remove_file(path);
    }

    #[test]
    fn ratelimit_rejects_negative_and_shared_on_local() {
        let negative = vec![
            "cubestord".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--backend".to_string(),
            "local".to_string(),
            "--dir".to_string(),
            "/tmp/cubestor".to_string(),
            "--vol-read-iops".to_string(),
            "-1".to_string(),
        ];
        assert!(super::load(&negative).unwrap_err().contains("must be >= 0"));

        let shared = vec![
            "cubestord".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--backend".to_string(),
            "local".to_string(),
            "--dir".to_string(),
            "/tmp/cubestor".to_string(),
            "shared-read-iops=10".to_string(),
        ];
        let err = super::load(&shared).unwrap_err();
        assert!(err.contains("shared-read-iops"), "{err}");
    }

    #[test]
    fn ublk_defaults_and_options_parse_and_validate() {
        let base = vec![
            "cubestord".to_string(),
            "--frontend".to_string(),
            "ublk".to_string(),
            "--backend".to_string(),
            "local".to_string(),
            "--dir".to_string(),
            "/tmp/cubestor".to_string(),
        ];
        let (cfg, _) = super::load(&base).unwrap();
        match cfg.frontend {
            super::FrontendConfig::Ublk(ublk) => {
                assert_eq!(ublk.listen.to_string(), "127.0.0.1:10810");
                assert_eq!(ublk.io_queues, 4);
                assert_eq!(ublk.queue_depth, 16);
            }
            other => panic!("expected ublk frontend, got {other:?}"),
        }

        let mut custom = base.clone();
        custom.extend([
            "--listen".into(),
            "127.0.0.1:10820".into(),
            "--io-queues".into(),
            "8".into(),
            "--queue-depth".into(),
            "32".into(),
        ]);
        let (cfg, _) = super::load(&custom).unwrap();
        match cfg.frontend {
            super::FrontendConfig::Ublk(ublk) => {
                assert_eq!(ublk.listen.to_string(), "127.0.0.1:10820");
                assert_eq!(ublk.io_queues, 8);
                assert_eq!(ublk.queue_depth, 32);
            }
            other => panic!("expected ublk frontend, got {other:?}"),
        }

        let mut non_loopback = base.clone();
        non_loopback.extend(["--listen".into(), "10.0.0.1:10810".into()]);
        assert!(super::load(&non_loopback).is_err());

        let mut bad_depth = base;
        bad_depth.extend(["--queue-depth".into(), "0".into()]);
        assert!(super::load(&bad_depth).is_err());

        let nvme_depth = vec![
            "cubestord".to_string(),
            "--frontend".to_string(),
            "nvme".to_string(),
            "--queue-depth".to_string(),
            "16".to_string(),
            "--backend".to_string(),
            "local".to_string(),
            "--dir".to_string(),
            "/tmp/cubestor".to_string(),
        ];
        assert!(super::load(&nvme_depth)
            .unwrap_err()
            .contains("queue-depth"));
    }

    #[test]
    fn local_block_remap_parses_overlay_and_rejects_local_backend() {
        let base = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "overlay".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10809".to_string(),
            "--local-dir".to_string(),
            "/tmp/local".to_string(),
            "--shared-dir".to_string(),
            "/tmp/shared".to_string(),
        ];
        let (cfg, _) = super::load(&base).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                local_block_remap, ..
            } => assert!(local_block_remap),
            other => panic!("expected overlay backend, got {other:?}"),
        }

        let mut on = base.clone();
        on.push("--local-block-remap=true".to_string());
        let (cfg, _) = super::load(&on).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                local_block_remap, ..
            } => assert!(local_block_remap),
            other => panic!("expected overlay backend, got {other:?}"),
        }

        let mut off = base.clone();
        off.push("--local-block-remap".to_string());
        off.push("false".to_string());
        let (cfg, _) = super::load(&off).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                local_block_remap, ..
            } => assert!(!local_block_remap),
            other => panic!("expected overlay backend, got {other:?}"),
        }

        let mut flag_only = base;
        flag_only.push("--local-block-remap".to_string());
        let (cfg, _) = super::load(&flag_only).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                local_block_remap, ..
            } => assert!(local_block_remap),
            other => panic!("expected overlay backend, got {other:?}"),
        }

        let local = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "local".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10809".to_string(),
            "--dir".to_string(),
            "/tmp/local".to_string(),
            "--local-block-remap=true".to_string(),
        ];
        let err = super::load(&local).unwrap_err();
        assert!(err.contains("local-block-remap"), "{err}");
    }

    fn local_cache_settings(args: &[String]) -> (super::LocalCachePolicy, usize, u64, u64, u64) {
        let (cfg, _) = super::load(args).unwrap();
        match cfg.backend {
            super::BackendConfig::Local {
                local_cache_policy,
                writebehind,
                ..
            }
            | super::BackendConfig::Overlay {
                local_cache_policy,
                writebehind,
                ..
            } => (
                local_cache_policy,
                writebehind.max_threads,
                writebehind.threshold_bytes,
                writebehind.max_age_ms,
                writebehind.max_dirty_bytes,
            ),
        }
    }

    #[test]
    fn local_cache_policy_parses_modes_and_both_backends() {
        use super::LocalCachePolicy::{WriteAround, WriteBack, WriteBehind};

        for backend in [
            vec!["--dir=/tmp/local"],
            vec!["--local-dir=/tmp/local", "--shared-dir=/tmp/shared"],
            vec![
                "--local-dir=/tmp/local",
                "--shared-plugin-so=/tmp/shared.so",
            ],
            vec![
                "--local-dir=/tmp/local",
                "--shared-plugin-grpc=localhost:9000",
            ],
        ] {
            let mut base = vec!["cubestord".to_string()];
            base.extend(backend.into_iter().map(str::to_string));
            assert_eq!(
                local_cache_settings(&base),
                (WriteBack, 4, 4 << 20, 1000, 256 << 20)
            );
            for (raw, expected) in [
                ("writeback", WriteBack),
                ("writebehind", WriteBehind),
                ("writearound", WriteAround),
            ] {
                let mut args = base.clone();
                args.extend([
                    "--local-cache-policy".into(),
                    raw.into(),
                    "--local-cache-writebehind-threads-max=1".into(),
                    "--local-cache-writebehind-threshold=4K".into(),
                    "--local-cache-writebehind-max-age-ms=250".into(),
                    "--local-cache-writebehind-max-dirty=128M".into(),
                ]);
                assert_eq!(
                    local_cache_settings(&args),
                    (expected, 1, 4096, 250, 128 << 20)
                );
            }
        }
    }

    #[test]
    fn local_cache_cli_overrides_backend_config() {
        use super::LocalCachePolicy::{WriteAround, WriteBehind};

        let path =
            std::env::temp_dir().join(format!("cubestor-local-cache-{}.conf", std::process::id()));
        std::fs::write(
            &path,
            "[backend]\ntype = local\ndir = /tmp/local\n\
             local-cache-policy = writearound\n\
             local-cache-writebehind-threads-max = 2\n\
             local-cache-writebehind-threshold = 12K\n\
             local-cache-writebehind-max-age-ms = 500\n\
             local-cache-writebehind-max-dirty = 96M\n",
        )
        .unwrap();
        let mut args = vec![
            "cubestord".into(),
            "--config".into(),
            path.display().to_string(),
        ];
        assert_eq!(
            local_cache_settings(&args),
            (WriteAround, 2, 12 << 10, 500, 96 << 20)
        );
        args.extend([
            "--local-cache-policy=writebehind".into(),
            "--local-cache-writebehind-threads-max".into(),
            "64".into(),
            "--local-cache-writebehind-threshold".into(),
            "8M".into(),
            "--local-cache-writebehind-max-age-ms".into(),
            "50".into(),
            "--local-cache-writebehind-max-dirty".into(),
            "256M".into(),
        ]);
        assert_eq!(
            local_cache_settings(&args),
            (WriteBehind, 64, 8 << 20, 50, 256 << 20)
        );
        std::fs::remove_file(path).unwrap();
    }

    #[test]
    fn local_cache_rejects_invalid_daemon_settings() {
        for (key, values) in [
            (
                "local-cache-policy",
                &["direct", "inherit", "writethrough"][..],
            ),
            (
                "local-cache-writebehind-threads-max",
                &["0", "65", "-1", "many"][..],
            ),
            (
                "local-cache-writebehind-threshold",
                &["0", "2K", "4097", "9M", "-4K", "bad"][..],
            ),
            (
                "local-cache-writebehind-max-age-ms",
                &["0", "3600001", "-1", "bad"][..],
            ),
            (
                "local-cache-writebehind-max-dirty",
                &["0", "4M", "8388609", "65G", "-8M", "bad"][..],
            ),
        ] {
            for value in values {
                let args = [
                    "cubestord".into(),
                    "--dir=/tmp/local".into(),
                    format!("--{key}={value}"),
                ];
                let err = super::load(&args).unwrap_err();
                assert!(err.contains(key), "{err}");
            }
        }
    }

    #[test]
    fn load_with_errno_treats_invalid_utf8_config_as_einval() {
        let path =
            std::env::temp_dir().join(format!("cubestor-invalid-utf8-{}.conf", std::process::id()));
        std::fs::write(&path, [0xff, 0xfe, 0x00]).unwrap();
        let args = [
            "cubestorcli".into(),
            "--config".into(),
            path.display().to_string(),
        ];
        let err = super::load_with_errno(&args).unwrap_err();
        let _ = std::fs::remove_file(&path);
        assert_eq!(err.errno, libc::EINVAL, "{err}");
    }

    #[test]
    fn frontend_max_io_size_defaults_parsing_and_validation() {
        let max_io = |args: &[String]| match super::load(args).unwrap().0.frontend {
            super::FrontendConfig::Nbd(c) => c.max_io_size,
            super::FrontendConfig::Nvme(c) => c.max_io_size,
            super::FrontendConfig::Ublk(c) => c.max_io_size,
        };

        // Omitting max-io-size yields None across all three frontends so each
        // keeps its own protocol default.
        for frontend in ["nvme", "nbd", "ublk"] {
            let base = vec![
                "cubestord".to_string(),
                "--frontend".to_string(),
                frontend.to_string(),
                "--backend".to_string(),
                "local".to_string(),
                "--dir".to_string(),
                "/tmp/cubestor".to_string(),
            ];
            assert_eq!(max_io(&base), None, "default for {frontend}");

            for (raw, want) in [
                ("64K", 64 * 1024),
                ("128K", 128 * 1024),
                ("256K", 256 * 1024),
                ("512K", 512 * 1024),
                ("1M", 1024 * 1024),
                ("262144", 262_144),
            ] {
                let mut args = base.clone();
                args.extend(["--max-io-size".to_string(), raw.to_string()]);
                assert_eq!(max_io(&args), Some(want), "{frontend} --max-io-size {raw}");
            }

            for bad in [
                "0", "4K", "8K", "16K", "32K", "192K", "300K", "2M", "-64K", "bogus",
            ] {
                let mut args = base.clone();
                args.extend(["--max-io-size".to_string(), bad.to_string()]);
                assert!(
                    super::load(&args).is_err(),
                    "{frontend} should reject --max-io-size {bad}"
                );
            }
        }

        // Config file + CLI override.
        let path =
            std::env::temp_dir().join(format!("cubestor-max-io-{}.conf", std::process::id()));
        std::fs::write(
            &path,
            "[frontend]\ntype = nvme\nmax-io-size = 256K\n\n\
             [backend]\ntype = local\ndir = /tmp/cubestor\n",
        )
        .unwrap();
        let mut args = vec![
            "cubestord".to_string(),
            "--config".to_string(),
            path.display().to_string(),
        ];
        assert_eq!(max_io(&args), Some(256 * 1024));
        args.extend(["--max-io-size=1M".to_string()]);
        assert_eq!(max_io(&args), Some(1024 * 1024));
        let _ = std::fs::remove_file(path);
    }

    #[test]
    fn accept_queue_defaults_to_512_overrides_and_validates() {
        let base = vec![
            "cubestord".to_string(),
            "--frontend".to_string(),
            "nvme".to_string(),
            "--backend".to_string(),
            "local".to_string(),
            "--dir".to_string(),
            "/tmp/cubestor".to_string(),
        ];
        let (cfg, _) = super::load(&base).unwrap();
        assert_eq!(cfg.common.accept_queue, 512);

        let mut custom = base.clone();
        custom.extend(["--accept-queue".to_string(), "1024".to_string()]);
        let (cfg, _) = super::load(&custom).unwrap();
        assert_eq!(cfg.common.accept_queue, 1024);

        for bad in ["0", "65537", "-1", "abc"] {
            let mut args = base.clone();
            args.extend(["--accept-queue".to_string(), bad.to_string()]);
            assert!(
                super::load(&args).is_err(),
                "expected --accept-queue {bad} to fail validation"
            );
        }

        let path =
            std::env::temp_dir().join(format!("cubestor-accept-queue-{}.conf", std::process::id()));
        std::fs::write(
            &path,
            "[common]\naccept-queue = 256\n\n\
             [frontend]\ntype = ublk\n\n\
             [backend]\ntype = local\ndir = /tmp/cubestor\n",
        )
        .unwrap();
        let mut args = vec![
            "cubestord".to_string(),
            "--config".to_string(),
            path.display().to_string(),
        ];
        assert_eq!(super::load(&args).unwrap().0.common.accept_queue, 256);
        args.push("--accept-queue=2048".to_string());
        assert_eq!(super::load(&args).unwrap().0.common.accept_queue, 2048);
        let _ = std::fs::remove_file(path);
    }

    #[test]
    fn local_space_reserve_settings_parse_and_validate() {
        let base_overlay = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "overlay".to_string(),
            "--frontend".to_string(),
            "nbd".to_string(),
            "--listen".to_string(),
            "127.0.0.1:10809".to_string(),
            "--local-dir".to_string(),
            "/tmp/local".to_string(),
            "--shared-dir".to_string(),
            "/tmp/shared".to_string(),
        ];

        // Defaults: reserve_bytes = None (auto min(100M, 5%)), retry_timeout_secs = 0.
        let (cfg, _) = super::load(&base_overlay).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                local_space_reserve,
                ..
            } => {
                assert_eq!(local_space_reserve.reserve_bytes, None);
                assert_eq!(local_space_reserve.retry_timeout_secs, 0);
            }
            other => panic!("expected overlay backend, got {other:?}"),
        }

        // Explicit CLI values on overlay.
        let mut custom = base_overlay.clone();
        custom.extend([
            "--local-space-reserve".to_string(),
            "256M".to_string(),
            "--local-nospace-retry-timeout".to_string(),
            "30".to_string(),
            "--reclaim".to_string(),
            "2".to_string(),
            "--reclaim-low".to_string(),
            "512".to_string(),
            "--reclaim-high".to_string(),
            "1024".to_string(),
        ]);
        let (cfg, _) = super::load(&custom).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                local_space_reserve,
                ..
            } => {
                assert_eq!(local_space_reserve.reserve_bytes, Some(256 * 1024 * 1024));
                assert_eq!(local_space_reserve.retry_timeout_secs, 30);
            }
            other => panic!("expected overlay backend, got {other:?}"),
        }

        // Explicit local-space-reserve >= reclaim-low with reclaim=2 is rejected.
        let mut bad_overlay = base_overlay.clone();
        bad_overlay.extend([
            "--local-space-reserve".to_string(),
            "512M".to_string(),
            "--reclaim".to_string(),
            "2".to_string(),
            "--reclaim-low".to_string(),
            "512".to_string(),
            "--reclaim-high".to_string(),
            "1024".to_string(),
        ]);
        assert!(super::load(&bad_overlay).is_err());

        // Setting local-space-reserve = 0 explicitly disables even with small reclaim-low.
        let mut disabled = base_overlay.clone();
        disabled.extend([
            "--local-space-reserve".to_string(),
            "0".to_string(),
            "--reclaim".to_string(),
            "2".to_string(),
            "--reclaim-low".to_string(),
            "1".to_string(),
            "--reclaim-high".to_string(),
            "2".to_string(),
        ]);
        let (cfg, _) = super::load(&disabled).unwrap();
        match cfg.backend {
            super::BackendConfig::Overlay {
                local_space_reserve,
                ..
            } => {
                assert_eq!(local_space_reserve.reserve_bytes, Some(0));
            }
            other => panic!("expected overlay backend, got {other:?}"),
        }

        // Local backend INI + CLI parsing.
        let path = std::env::temp_dir().join(format!(
            "cubestor-local-space-reserve-{}.conf",
            std::process::id()
        ));
        std::fs::write(
            &path,
            "[frontend]\ntype = ublk\n\n\
             [backend]\ntype = local\ndir = /tmp/cubestor\n\
             local-space-reserve = 64M\n\
             local-nospace-retry-timeout = 12\n",
        )
        .unwrap();
        let args = vec![
            "cubestord".to_string(),
            "--config".to_string(),
            path.display().to_string(),
        ];
        let (cfg, _) = super::load(&args).unwrap();
        match cfg.backend {
            super::BackendConfig::Local {
                local_space_reserve,
                ..
            } => {
                assert_eq!(local_space_reserve.reserve_bytes, Some(64 * 1024 * 1024));
                assert_eq!(local_space_reserve.retry_timeout_secs, 12);
            }
            other => panic!("expected local backend, got {other:?}"),
        }
        let _ = std::fs::remove_file(path);

        // End-to-end build_backend_with_verify on both local and overlay.
        let root = std::env::temp_dir().join(format!(
            "cubestor-space-reserve-open-{}",
            std::process::id()
        ));
        let local_dir = root.join("local");
        let shared_dir = root.join("shared");
        std::fs::create_dir_all(&local_dir).unwrap();
        std::fs::create_dir_all(&shared_dir).unwrap();

        let local_args = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "local".to_string(),
            "--dir".to_string(),
            local_dir.display().to_string(),
        ];
        let (local_cfg, _) = super::load(&local_args).unwrap();
        let local_be = super::build_backend_with_verify(
            &local_cfg.backend,
            &local_cfg.volume_ratelimit,
            local_cfg.common.verify_policy,
        )
        .unwrap();
        local_be.begin_shutdown();
        local_be.shutdown();

        let ovl_args = vec![
            "cubestord".to_string(),
            "--backend".to_string(),
            "overlay".to_string(),
            "--local-dir".to_string(),
            local_dir.display().to_string(),
            "--shared-dir".to_string(),
            shared_dir.display().to_string(),
            "--reclaim".to_string(),
            "2".to_string(),
        ];
        let (ovl_cfg, _) = super::load(&ovl_args).unwrap();
        let ovl_be = super::build_backend_with_verify(
            &ovl_cfg.backend,
            &ovl_cfg.volume_ratelimit,
            ovl_cfg.common.verify_policy,
        )
        .unwrap();
        ovl_be.begin_shutdown();
        ovl_be.shutdown();

        // Explicit huge reserve >= auto-resolved reclaim-low must fail at backend open.
        let mut huge_ovl = ovl_args.clone();
        huge_ovl.extend(["--local-space-reserve".to_string(), "1000000G".to_string()]);
        let (huge_cfg, _) = super::load(&huge_ovl).unwrap();
        assert!(super::build_backend_with_verify(
            &huge_cfg.backend,
            &huge_cfg.volume_ratelimit,
            huge_cfg.common.verify_policy,
        )
        .is_err());

        let _ = std::fs::remove_dir_all(&root);
    }
}
