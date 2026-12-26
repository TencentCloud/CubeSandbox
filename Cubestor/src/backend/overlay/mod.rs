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

//! Overlay backend: local files stacked on shared baselines.

pub mod format;
pub mod hotpages;
pub mod preload;
pub mod reclaim;
pub mod shared;
mod store;
mod writebehind;

use std::fs;
use std::os::unix::fs::MetadataExt;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};

pub use format::*;
pub use hotpages::*;
pub use preload::{
    HotpagesPreloadConfig, PreloadState, PreloadStatus, DEFAULT_PRELOAD_THREADS,
    MAX_PRELOAD_THREADS,
};
pub use store::{
    CubestorState, ExportSession, VerifyPolicy, DEFAULT_LOCAL_PREALLOC_WINDOW_BYTES,
    DEFAULT_SHARED_META_CACHE_BYTES,
};
pub use writebehind::WriteBehindConfig;

/// Maximum read request size copied from shared into local by default.
/// Zero (the default) disables the size limit so reads of any size are eligible.
pub const DEFAULT_SHARED_CACHE_MAX_IO_BYTES: u64 = 0;

use crate::core::{Backend, Error, Result};
use crate::io_util::open_path;
use crate::observe;
use crate::plugins::shared_grpc::connect_shared_grpc;
use crate::plugins::shared_plugin::load_shared_plugin;
use crate::ratelimit::{RwLimit, StorageRateLimit};

use shared::{DirectoryShared, SharedStore};

pub struct OverlayBackend {
    state: Arc<CubestorState>,
    reclaim_thread: Mutex<Option<reclaim::ReclaimThread>>,
}

impl OverlayBackend {
    pub fn set_verify_policy(&self, policy: VerifyPolicy) {
        self.state.set_verify_policy(policy);
    }

    pub fn set_shared_meta_cache_bytes(&self, max_bytes: usize) {
        self.state.set_shared_meta_cache_bytes(max_bytes);
    }

    pub fn set_local_prealloc_window_bytes(&self, window_bytes: u64) {
        self.state.set_local_prealloc_window_bytes(window_bytes);
    }

    pub fn set_local_cache_policy(&self, policy: LocalCachePolicy) {
        self.state.set_local_cache_policy(policy);
    }

    pub fn set_hotpages_preload_config(&self, config: HotpagesPreloadConfig) {
        self.state.set_hotpages_preload_config(config);
    }

    pub(crate) fn configure_local_cache(
        &self,
        policy: LocalCachePolicy,
        config: WriteBehindConfig,
    ) -> Result<()> {
        self.state.configure_local_cache(policy, config)
    }

    pub fn open(local_dir: &Path, shared_dir: &Path, follow_enabled: bool) -> Result<Self> {
        Self::open_with_fallback(local_dir, shared_dir, follow_enabled, 0, 0, false)
    }

    #[allow(clippy::too_many_arguments)]
    pub fn open_with_limits(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
        low_bytes: u64,
        high_bytes: u64,
        cache_shared: bool,
        volume: RwLimit,
        local: RwLimit,
        shared: RwLimit,
    ) -> Result<Self> {
        let backend = Self::open_with_limits_and_cache_limit(
            local_dir,
            shared_dir,
            follow_enabled,
            low_bytes,
            high_bytes,
            cache_shared,
            DEFAULT_SHARED_CACHE_MAX_IO_BYTES,
            volume,
            local,
            shared,
        )?;
        Ok(backend)
    }

    #[allow(clippy::too_many_arguments)]
    pub fn open_with_limits_and_cache_limit(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
        low_bytes: u64,
        high_bytes: u64,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
        volume: RwLimit,
        local: RwLimit,
        shared: RwLimit,
    ) -> Result<Self> {
        let mut backend = Self::open_with_fallback_and_cache_limit(
            local_dir,
            shared_dir,
            follow_enabled,
            low_bytes,
            high_bytes,
            cache_shared,
            cache_shared_max_io_bytes,
        )?;
        let state = Arc::get_mut(&mut backend.state).ok_or_else(|| {
            Error::einval("rate limit must be installed before an export is opened")
        })?;
        state.install_limits(volume, StorageRateLimit { local, shared });
        Ok(backend)
    }

    #[allow(clippy::too_many_arguments)]
    pub fn open_with_reclaim(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
        low_bytes: u64,
        high_bytes: u64,
        cache_shared: bool,
        volume: RwLimit,
        local: RwLimit,
        shared: RwLimit,
        reclaim: reclaim::ReclaimSettings,
    ) -> Result<Self> {
        Self::open_with_reclaim_and_cache_limit(
            local_dir,
            shared_dir,
            follow_enabled,
            low_bytes,
            high_bytes,
            cache_shared,
            DEFAULT_SHARED_CACHE_MAX_IO_BYTES,
            volume,
            local,
            shared,
            reclaim,
        )
    }

    #[allow(clippy::too_many_arguments)]
    pub fn open_with_reclaim_and_cache_limit(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
        low_bytes: u64,
        high_bytes: u64,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
        volume: RwLimit,
        local: RwLimit,
        shared: RwLimit,
        reclaim: reclaim::ReclaimSettings,
    ) -> Result<Self> {
        let backend = Self::open_with_limits_and_cache_limit(
            local_dir,
            shared_dir,
            follow_enabled,
            low_bytes,
            high_bytes,
            cache_shared,
            cache_shared_max_io_bytes,
            volume,
            local,
            shared,
        )?;
        if reclaim.level == 0 {
            observe::info(format_args!("reclaim disabled"));
            return Ok(backend);
        }
        backend.enable_reclaim(reclaim)
    }

    /// `cache_shared` copies eligible shared data pages into local.
    pub fn open_with_fallback(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
        low_bytes: u64,
        high_bytes: u64,
        cache_shared: bool,
    ) -> Result<Self> {
        Self::open_with_fallback_and_cache_limit(
            local_dir,
            shared_dir,
            follow_enabled,
            low_bytes,
            high_bytes,
            cache_shared,
            DEFAULT_SHARED_CACHE_MAX_IO_BYTES,
        )
    }

    /// A zero `cache_shared_max_io_bytes` makes every read eligible for
    /// shared-to-local cache fill.
    pub fn open_with_fallback_and_cache_limit(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
        low_bytes: u64,
        high_bytes: u64,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
    ) -> Result<Self> {
        if high_bytes != 0 && (low_bytes == 0 || high_bytes <= low_bytes) {
            return Err(Error::einval(
                "shared-fallback-high must be greater than shared-fallback-low",
            ));
        }
        let local_abs = fs::canonicalize(local_dir).map_err(|e| Error::from_io("local-dir", e))?;
        let shared_abs =
            fs::canonicalize(shared_dir).map_err(|e| Error::from_io("shared-dir", e))?;
        if local_abs == shared_abs {
            return Err(Error::einval(
                "local-dir and shared-dir must be different directories",
            ));
        }
        if !local_abs.is_dir() || !shared_abs.is_dir() {
            return Err(Error::einval(
                "local-dir and shared-dir must be directories",
            ));
        }
        let (low_bytes, high_bytes) =
            fallback_limits(&local_abs, &shared_abs, low_bytes, high_bytes)?;
        let shared_store = Arc::new(DirectoryShared::open(&shared_abs)?);
        finish_open(
            local_abs,
            shared_abs.to_string_lossy().into_owned(),
            false,
            shared_store,
            follow_enabled,
            low_bytes,
            high_bytes,
            cache_shared,
            cache_shared_max_io_bytes,
        )
    }

    /// Open overlay storage whose shared layer is a C ABI plugin.
    /// `shared-dir` and this plugin are alternatives. Reclaim still deletes
    /// only local files; a plugin supplies the shared header check.
    #[allow(clippy::too_many_arguments)]
    pub fn open_plugin(
        local_dir: &Path,
        plugin: &Path,
        plugin_config: &str,
        follow_enabled: bool,
        low_bytes: u64,
        high_bytes: u64,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
    ) -> Result<Self> {
        if high_bytes != 0 && (low_bytes == 0 || high_bytes <= low_bytes) {
            return Err(Error::einval(
                "shared-fallback-high must be greater than shared-fallback-low",
            ));
        }
        let local_abs = fs::canonicalize(local_dir).map_err(|e| Error::from_io("local-dir", e))?;
        if !local_abs.is_dir() {
            return Err(Error::einval("local-dir must be a directory"));
        }
        let store = load_shared_plugin(plugin, plugin_config)?;
        if low_bytes != 0 && !store.capabilities().shared_fallback {
            return Err(Error::einval(
                "shared plugin does not support shared-fallback; set shared-fallback-low to 0 and omit shared-fallback-high, or set both to 0",
            ));
        }
        let config_path = Path::new(plugin_config);
        let (low_bytes, high_bytes) = if low_bytes != 0 && config_path.is_dir() {
            fallback_limits(&local_abs, config_path, low_bytes, high_bytes)?
        } else {
            (low_bytes, high_bytes)
        };
        let label = plugin.display().to_string();
        observe::info(format_args!(
            "overlay shared plugin {label} config {plugin_config}"
        ));
        finish_open(
            local_abs,
            String::new(),
            true,
            store,
            follow_enabled,
            low_bytes,
            high_bytes,
            cache_shared,
            cache_shared_max_io_bytes,
        )
    }

    /// Open overlay storage whose shared layer is the filesystem gRPC forwarder.
    /// The endpoint is `HOST:PORT` or a URL. Reclaim still deletes only local files.
    #[allow(clippy::too_many_arguments)]
    pub fn open_grpc(
        local_dir: &Path,
        endpoint: &str,
        follow_enabled: bool,
        low_bytes: u64,
        high_bytes: u64,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
    ) -> Result<Self> {
        if high_bytes != 0 && (low_bytes == 0 || high_bytes <= low_bytes) {
            return Err(Error::einval(
                "shared-fallback-high must be greater than shared-fallback-low",
            ));
        }
        let local_abs = fs::canonicalize(local_dir).map_err(|e| Error::from_io("local-dir", e))?;
        if !local_abs.is_dir() {
            return Err(Error::einval("local-dir must be a directory"));
        }
        let store = connect_shared_grpc(endpoint)?;
        if low_bytes != 0 && !store.capabilities().shared_fallback {
            return Err(Error::einval(
                "shared grpc server does not support shared-fallback; set shared-fallback-low to 0 and omit shared-fallback-high, or set both to 0",
            ));
        }
        observe::info(format_args!("overlay shared grpc {endpoint}"));
        finish_open(
            local_abs,
            endpoint.to_string(),
            true,
            store,
            follow_enabled,
            low_bytes,
            high_bytes,
            cache_shared,
            cache_shared_max_io_bytes,
        )
    }

    /// Replace limits before any export is opened.
    pub fn install_limits(
        mut self,
        volume: RwLimit,
        local: RwLimit,
        shared: RwLimit,
    ) -> Result<Self> {
        let state = Arc::get_mut(&mut self.state).ok_or_else(|| {
            Error::einval("rate limit must be installed before an export is opened")
        })?;
        state.install_limits(volume, StorageRateLimit { local, shared });
        Ok(self)
    }

    /// Start the local reclaim thread. Shared data is only inspected.
    pub fn enable_reclaim(self, settings: reclaim::ReclaimSettings) -> Result<Self> {
        if settings.level == 0 {
            observe::info(format_args!("reclaim disabled"));
            return Ok(self);
        }
        let local_path = Path::new(&self.state.local_dir).to_path_buf();
        let total = reclaim::filesystem_total_bytes(&local_path)
            .map_err(|e| Error::from_io("statvfs local-dir", e))?;
        let effective = settings
            .resolve(
                total,
                self.state.fallback_low_bytes,
                self.state.fallback_high_bytes,
            )
            .map_err(Error::einval)?;
        let shared = if self.state.uses_shared_plugin() {
            reclaim::ReclaimTarget::Store(self.state.shared_store_arc())
        } else {
            reclaim::ReclaimTarget::Directory(PathBuf::from(&self.state.shared_dir))
        };
        let state = Arc::clone(&self.state);
        let thread = reclaim::ReclaimThread::start(
            effective,
            local_path,
            shared,
            Arc::new(move || {
                state.refresh_local_available_sample();
                if state.under_preload_watermark() {
                    state.cancel_all_preloads();
                }
            }),
        );
        *self
            .reclaim_thread
            .lock()
            .unwrap_or_else(|error| error.into_inner()) = Some(thread);
        Ok(self)
    }
}

#[allow(clippy::too_many_arguments)]
fn finish_open(
    local_abs: std::path::PathBuf,
    shared_label: String,
    plugin: bool,
    shared_store: Arc<dyn SharedStore>,
    follow_enabled: bool,
    low_bytes: u64,
    high_bytes: u64,
    cache_shared: bool,
    cache_shared_max_io_bytes: u64,
) -> Result<OverlayBackend> {
    let local_dirfd = open_path(
        &local_abs,
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC,
        0,
    )
    .map_err(|e| Error::from_io("open local-dir", e))?;
    let state = Arc::new(CubestorState::new(
        local_abs.to_string_lossy().into_owned(),
        shared_label.clone(),
        plugin,
        local_dirfd,
        shared_store,
        follow_enabled,
        low_bytes,
        high_bytes,
        cache_shared,
        cache_shared_max_io_bytes,
    )?);
    observe::info(format_args!(
        "overlay backend local {} shared {} follow {follow_enabled} shared-fallback-low {low_bytes} shared-fallback-high {high_bytes} shared-cache {} shared-cache-max-io {cache_shared_max_io_bytes}",
        local_abs.display(),
        if shared_label.is_empty() { "plugin" } else { shared_label.as_str() },
        if cache_shared { "all" } else { "off" },
    ));
    Ok(OverlayBackend {
        state,
        reclaim_thread: Mutex::new(None),
    })
}

fn fallback_limits(local: &Path, shared: &Path, low: u64, high: u64) -> Result<(u64, u64)> {
    if low == 0 {
        return Ok((0, 0));
    }
    let local_meta = fs::metadata(local).map_err(|e| Error::from_io("stat local-dir", e))?;
    let shared_meta = fs::metadata(shared).map_err(|e| Error::from_io("stat shared-dir", e))?;
    if local_meta.dev() == shared_meta.dev() {
        observe::warn(format_args!(
            "shared fallback disabled: local-dir and shared-dir are on the same filesystem"
        ));
        return Ok((0, 0));
    }
    Ok((low, high))
}

impl Backend for OverlayBackend {
    fn name(&self) -> &'static str {
        "cubestor"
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

    fn preload_hotpages(
        &self,
        export_name: &str,
        max_tier: Option<u8>,
        wait: bool,
    ) -> Result<PreloadStatus> {
        self.state.preload_volume(export_name, max_tier, wait)
    }

    fn preload_status(&self, export_name: &str) -> Result<PreloadStatus> {
        Ok(self.state.preload_status(export_name))
    }

    fn preload_cancel(&self, export_name: &str) -> Result<bool> {
        Ok(self.state.preload_cancel(export_name))
    }

    fn shutdown(&self) {
        if let Some(mut thread) = self
            .reclaim_thread
            .lock()
            .unwrap_or_else(|error| error.into_inner())
            .take()
        {
            thread.stop();
        }
        self.state.flush_all_and_drain();
    }

    fn maintenance_interval_ms(&self) -> Option<u64> {
        if self.state.fallback_low_bytes == 0 {
            None
        } else {
            Some(5_000)
        }
    }

    fn maintain(&self) {
        self.state.refresh_local_available();
    }
}
