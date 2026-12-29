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
pub mod reclaim;
pub mod shared;
mod store;
mod writebehind;

use std::fs;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::Duration;

pub use format::*;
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
use crate::plugins::shared_grpc::connect_shared_grpc_with_options;
use crate::plugins::shared_plugin::load_shared_plugin;
use crate::ratelimit::{RwLimit, StorageRateLimit};

use shared::{
    DirectoryShared, MountFingerprint, RecoveringSharedStore, SharedRetryPolicy, SharedStore,
    ShutdownSignal,
};

pub struct OverlayBackend {
    state: Arc<CubestorState>,
    reclaim_thread: Mutex<Option<reclaim::ReclaimThread>>,
    shutdown: Arc<ShutdownSignal>,
    shared_mount: Option<MountFingerprint>,
    /// Unwrapped external store used by reclaim so a down plugin/gRPC backend
    /// fails fast and pauses reclaim rather than holding `.reclaim.lock` in
    /// daemon retry loops.
    reclaim_store: Option<Arc<dyn SharedStore>>,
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

    pub(crate) fn configure_local_cache(
        &self,
        policy: LocalCachePolicy,
        config: WriteBehindConfig,
    ) -> Result<()> {
        self.state.configure_local_cache(policy, config)
    }

    pub fn open(local_dir: &Path, shared_dir: &Path, follow_enabled: bool) -> Result<Self> {
        Self::open_with_cache(local_dir, shared_dir, follow_enabled, false)
    }

    pub fn open_with_limits(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
        cache_shared: bool,
        volume: RwLimit,
        local: RwLimit,
        shared: RwLimit,
    ) -> Result<Self> {
        Self::open_with_limits_and_cache_limit(
            local_dir,
            shared_dir,
            follow_enabled,
            cache_shared,
            DEFAULT_SHARED_CACHE_MAX_IO_BYTES,
            volume,
            local,
            shared,
        )
    }

    #[allow(clippy::too_many_arguments)]
    pub fn open_with_limits_and_cache_limit(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
        volume: RwLimit,
        local: RwLimit,
        shared: RwLimit,
    ) -> Result<Self> {
        Self::open_with_cache_limit(
            local_dir,
            shared_dir,
            follow_enabled,
            cache_shared,
            cache_shared_max_io_bytes,
        )?
        .install_limits(volume, local, shared)
    }

    #[allow(clippy::too_many_arguments)]
    pub fn open_with_reclaim(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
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
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
        volume: RwLimit,
        local: RwLimit,
        shared: RwLimit,
        reclaim: reclaim::ReclaimSettings,
    ) -> Result<Self> {
        Self::open_with_reclaim_and_options(
            local_dir,
            shared_dir,
            follow_enabled,
            cache_shared,
            cache_shared_max_io_bytes,
            None,
            volume,
            local,
            shared,
            reclaim,
        )
    }

    #[allow(clippy::too_many_arguments)]
    pub fn open_with_reclaim_and_options(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
        shared_io_timeout: Option<Duration>,
        volume: RwLimit,
        local: RwLimit,
        shared: RwLimit,
        reclaim: reclaim::ReclaimSettings,
    ) -> Result<Self> {
        Self::open_with_cache_limit_and_shared_timeout(
            local_dir,
            shared_dir,
            follow_enabled,
            cache_shared,
            cache_shared_max_io_bytes,
            shared_io_timeout,
        )?
        .install_limits(volume, local, shared)?
        .enable_reclaim(reclaim)
    }

    /// `cache_shared` copies eligible shared data pages into local.
    pub fn open_with_cache(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
        cache_shared: bool,
    ) -> Result<Self> {
        Self::open_with_cache_limit(
            local_dir,
            shared_dir,
            follow_enabled,
            cache_shared,
            DEFAULT_SHARED_CACHE_MAX_IO_BYTES,
        )
    }

    /// A zero `cache_shared_max_io_bytes` makes every read eligible for
    /// shared-to-local cache fill.
    pub fn open_with_cache_limit(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
    ) -> Result<Self> {
        Self::open_with_cache_limit_and_shared_timeout(
            local_dir,
            shared_dir,
            follow_enabled,
            cache_shared,
            cache_shared_max_io_bytes,
            None,
        )
    }

    pub fn open_with_cache_limit_and_shared_timeout(
        local_dir: &Path,
        shared_dir: &Path,
        follow_enabled: bool,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
        shared_io_timeout: Option<Duration>,
    ) -> Result<Self> {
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
        let shutdown = Arc::new(ShutdownSignal::new());
        let policy = SharedRetryPolicy::daemon(shared_io_timeout, Arc::clone(&shutdown));
        let dir_store = DirectoryShared::open_with_policy(&shared_abs, policy)?;
        let shared_mount = Some(dir_store.mount_fingerprint().clone());
        let shared_store = Arc::new(dir_store);
        finish_open(
            local_abs,
            shared_abs.to_string_lossy().into_owned(),
            false,
            shared_store,
            follow_enabled,
            cache_shared,
            cache_shared_max_io_bytes,
            shutdown,
            shared_mount,
            None,
        )
    }

    /// Open overlay storage whose shared layer is a C ABI plugin.
    /// `shared-dir` and this plugin are alternatives. Reclaim still deletes
    /// only local files; a plugin supplies the shared header check.
    pub fn open_plugin(
        local_dir: &Path,
        plugin: &Path,
        plugin_config: &str,
        follow_enabled: bool,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
    ) -> Result<Self> {
        Self::open_plugin_with_shared_timeout(
            local_dir,
            plugin,
            plugin_config,
            follow_enabled,
            cache_shared,
            cache_shared_max_io_bytes,
            None,
        )
    }

    pub fn open_plugin_with_shared_timeout(
        local_dir: &Path,
        plugin: &Path,
        plugin_config: &str,
        follow_enabled: bool,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
        shared_io_timeout: Option<Duration>,
    ) -> Result<Self> {
        let local_abs = fs::canonicalize(local_dir).map_err(|e| Error::from_io("local-dir", e))?;
        if !local_abs.is_dir() {
            return Err(Error::einval("local-dir must be a directory"));
        }
        let raw_store = load_shared_plugin(plugin, plugin_config)?;
        let shutdown = Arc::new(ShutdownSignal::new());
        let policy = SharedRetryPolicy::daemon(shared_io_timeout, Arc::clone(&shutdown));
        let store: Arc<dyn SharedStore> =
            Arc::new(RecoveringSharedStore::new(Arc::clone(&raw_store), policy));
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
            cache_shared,
            cache_shared_max_io_bytes,
            shutdown,
            None,
            Some(raw_store),
        )
    }

    /// Open overlay storage whose shared layer is the filesystem gRPC forwarder.
    /// The endpoint is `HOST:PORT` or a URL. Reclaim still deletes only local files.
    pub fn open_grpc(
        local_dir: &Path,
        endpoint: &str,
        follow_enabled: bool,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
    ) -> Result<Self> {
        Self::open_grpc_with_shared_timeout(
            local_dir,
            endpoint,
            follow_enabled,
            cache_shared,
            cache_shared_max_io_bytes,
            None,
        )
    }

    pub fn open_grpc_with_shared_timeout(
        local_dir: &Path,
        endpoint: &str,
        follow_enabled: bool,
        cache_shared: bool,
        cache_shared_max_io_bytes: u64,
        shared_io_timeout: Option<Duration>,
    ) -> Result<Self> {
        let local_abs = fs::canonicalize(local_dir).map_err(|e| Error::from_io("local-dir", e))?;
        if !local_abs.is_dir() {
            return Err(Error::einval("local-dir must be a directory"));
        }
        let shutdown = Arc::new(ShutdownSignal::new());
        let raw_store =
            connect_shared_grpc_with_options(endpoint, shared_io_timeout, Some(&shutdown))?;
        let policy = SharedRetryPolicy::daemon(shared_io_timeout, Arc::clone(&shutdown));
        let store: Arc<dyn SharedStore> =
            Arc::new(RecoveringSharedStore::new(Arc::clone(&raw_store), policy));
        observe::info(format_args!("overlay shared grpc {endpoint}"));
        finish_open(
            local_abs,
            endpoint.to_string(),
            true,
            store,
            follow_enabled,
            cache_shared,
            cache_shared_max_io_bytes,
            shutdown,
            None,
            Some(raw_store),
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
        let effective = settings.resolve(total).map_err(Error::einval)?;
        let shared = if self.state.uses_shared_plugin() {
            let store = self
                .reclaim_store
                .as_ref()
                .map(Arc::clone)
                .unwrap_or_else(|| self.state.shared_store_arc());
            reclaim::ReclaimTarget::Store(store)
        } else {
            reclaim::ReclaimTarget::Directory {
                path: PathBuf::from(&self.state.shared_dir),
                expected_mount: self.shared_mount.clone(),
            }
        };
        let thread = reclaim::ReclaimThread::start(effective, local_path, shared);
        if let Some(paused) = &thread.cache_fill_paused {
            self.state
                .cache_fill_paused
                .set(Arc::clone(paused))
                .map_err(|_| Error::einval("level-2 reclaim already enabled"))?;
        }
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
    cache_shared: bool,
    cache_shared_max_io_bytes: u64,
    shutdown: Arc<ShutdownSignal>,
    shared_mount: Option<MountFingerprint>,
    reclaim_store: Option<Arc<dyn SharedStore>>,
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
        cache_shared,
        cache_shared_max_io_bytes,
    )?);
    observe::info(format_args!(
        "overlay backend local {} shared {} follow {follow_enabled} shared-cache {} shared-cache-max-io {cache_shared_max_io_bytes}",
        local_abs.display(),
        if shared_label.is_empty() { "plugin" } else { shared_label.as_str() },
        if cache_shared { "all" } else { "off" },
    ));
    Ok(OverlayBackend {
        state,
        reclaim_thread: Mutex::new(None),
        shutdown,
        shared_mount,
        reclaim_store,
    })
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

    fn begin_shutdown(&self) {
        self.shutdown.trigger();
    }

    fn shutdown(&self) {
        self.shutdown.trigger();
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
}
