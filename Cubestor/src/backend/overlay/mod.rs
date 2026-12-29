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

#[cfg(test)]
mod tests {
    use super::*;
    use crate::backend::overlay::format::{
        local_header_store, volume_image_len, CubestorInfo, CUBESTOR_HEADER_SIZE,
    };
    use crate::backend::overlay::shared::{SharedCapabilities, SharedVolume};
    use crate::core::IoFlags;
    use crate::frontend::nbd::protocol::{
        NBD_CMD_DISC, NBD_CMD_READ, NBD_CMD_WRITE, NBD_FLAG_C_FIXED_NEWSTYLE, NBD_FLAG_C_NO_ZEROES,
        NBD_MAGIC, NBD_OPT_GO, NBD_REP_ACK, NBD_REP_INFO, NBD_REQUEST_MAGIC,
        NBD_SIMPLE_REPLY_MAGIC,
    };
    use crate::frontend::nbd::{NbdConfig, NbdServer};
    use crate::io_util::{pwrite_full, read_header};
    use std::io::{self, Read, Write};
    use std::net::{TcpListener, TcpStream};
    use std::os::fd::AsRawFd;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::thread;
    use std::time::{Duration, Instant};

    struct ToggleVol {
        inner: Box<dyn SharedVolume>,
        down: Arc<AtomicBool>,
    }

    impl SharedVolume for ToggleVol {
        fn read_at(&self, offset: u64, buf: &mut [u8]) -> io::Result<()> {
            if self.down.load(Ordering::Acquire) {
                return Err(io::Error::from_raw_os_error(libc::ENOTCONN));
            }
            self.inner.read_at(offset, buf)
        }
        fn write_at(&self, offset: u64, buf: &[u8]) -> io::Result<()> {
            self.inner.write_at(offset, buf)
        }
        fn get_size(&self) -> io::Result<u64> {
            self.inner.get_size()
        }
        fn sync_data(&self) -> io::Result<()> {
            self.inner.sync_data()
        }
    }

    struct ToggleStore {
        inner: DirectoryShared,
        down: Arc<AtomicBool>,
    }

    impl SharedStore for ToggleStore {
        fn capabilities(&self) -> SharedCapabilities {
            self.inner.capabilities()
        }
        fn open_volume(&self, name: &str, writable: bool) -> Result<Box<dyn SharedVolume>> {
            if self.down.load(Ordering::Acquire) {
                return Err(Error::new(libc::ENOTCONN, "shared outage"));
            }
            Ok(Box::new(ToggleVol {
                inner: self.inner.open_volume(name, writable)?,
                down: Arc::clone(&self.down),
            }))
        }
        fn list_volumes(&self) -> Result<Vec<String>> {
            self.inner.list_volumes()
        }
    }

    fn nbd_connect(addr: std::net::SocketAddr, export: &str) -> TcpStream {
        let mut sock = TcpStream::connect(addr).unwrap();
        sock.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
        sock.set_write_timeout(Some(Duration::from_secs(5)))
            .unwrap();
        let mut init = [0u8; 18];
        sock.read_exact(&mut init).unwrap();
        assert_eq!(
            u64::from_be_bytes(init[0..8].try_into().unwrap()),
            NBD_MAGIC
        );
        let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
        sock.write_all(&cflags.to_be_bytes()).unwrap();

        let nb = export.as_bytes();
        let mut body = Vec::with_capacity(6 + nb.len());
        body.extend_from_slice(&(nb.len() as u32).to_be_bytes());
        body.extend_from_slice(nb);
        body.extend_from_slice(&0u16.to_be_bytes());
        let mut opt = Vec::with_capacity(16 + body.len());
        opt.extend_from_slice(&0x4948_4156_454F_5054u64.to_be_bytes());
        opt.extend_from_slice(&NBD_OPT_GO.to_be_bytes());
        opt.extend_from_slice(&(body.len() as u32).to_be_bytes());
        opt.extend_from_slice(&body);
        sock.write_all(&opt).unwrap();

        loop {
            let mut hdr = [0u8; 20];
            sock.read_exact(&mut hdr).unwrap();
            let rep = u32::from_be_bytes(hdr[12..16].try_into().unwrap());
            let len = u32::from_be_bytes(hdr[16..20].try_into().unwrap()) as usize;
            let mut payload = vec![0u8; len];
            if len > 0 {
                sock.read_exact(&mut payload).unwrap();
            }
            if rep == NBD_REP_ACK {
                break;
            }
            assert_eq!(rep, NBD_REP_INFO, "unexpected NBD option reply {rep:#x}");
        }
        sock
    }

    fn nbd_pread(sock: &mut TcpStream, handle: u64, offset: u64, len: u32) -> Vec<u8> {
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_READ.to_be_bytes());
        req[8..16].copy_from_slice(&handle.to_be_bytes());
        req[16..24].copy_from_slice(&offset.to_be_bytes());
        req[24..28].copy_from_slice(&len.to_be_bytes());
        sock.write_all(&req).unwrap();

        let mut rep = [0u8; 16];
        sock.read_exact(&mut rep).unwrap();
        assert_eq!(
            u32::from_be_bytes(rep[0..4].try_into().unwrap()),
            NBD_SIMPLE_REPLY_MAGIC
        );
        assert_eq!(u32::from_be_bytes(rep[4..8].try_into().unwrap()), 0);
        let mut data = vec![0u8; len as usize];
        sock.read_exact(&mut data).unwrap();
        data
    }

    fn nbd_pwrite(sock: &mut TcpStream, handle: u64, offset: u64, data: &[u8]) {
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_WRITE.to_be_bytes());
        req[8..16].copy_from_slice(&handle.to_be_bytes());
        req[16..24].copy_from_slice(&offset.to_be_bytes());
        req[24..28].copy_from_slice(&(data.len() as u32).to_be_bytes());
        sock.write_all(&req).unwrap();
        sock.write_all(data).unwrap();

        let mut rep = [0u8; 16];
        sock.read_exact(&mut rep).unwrap();
        assert_eq!(
            u32::from_be_bytes(rep[0..4].try_into().unwrap()),
            NBD_SIMPLE_REPLY_MAGIC
        );
        assert_eq!(u32::from_be_bytes(rep[4..8].try_into().unwrap()), 0);
    }

    fn nbd_disc(sock: &mut TcpStream) {
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_DISC.to_be_bytes());
        let _ = sock.write_all(&req);
    }

    fn write_empty_local_image(
        dir: &Path,
        name: &str,
        virtual_size: u64,
        uuid: Option<[u8; 16]>,
        full: bool,
    ) {
        let mut info = CubestorInfo::new_empty(virtual_size, name, "").unwrap();
        if let Some(u) = uuid {
            info.uuid = u;
        }
        if full {
            info.global_flags |= crate::backend::overlay::format::CUBESTOR_G_F_FULL;
        }
        info.local_header_present = true;
        let mut raw = [0u8; CUBESTOR_HEADER_SIZE];
        info.store(&mut raw);
        let mut lraw = [0u8; CUBESTOR_HEADER_SIZE];
        local_header_store(&mut lraw, &info);
        let min_len = volume_image_len(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            info.chunk_count,
        );
        let f = std::fs::OpenOptions::new()
            .create(true)
            .truncate(true)
            .read(true)
            .write(true)
            .open(dir.join(name))
            .unwrap();
        f.set_len(min_len).unwrap();
        pwrite_full(f.as_raw_fd(), &raw, 0).unwrap();
        pwrite_full(f.as_raw_fd(), &lraw, info.local_header_begin).unwrap();
    }

    #[test]
    fn nbd_dual_volume_local_hits_stay_responsive_during_shared_outage() {
        let root = std::env::temp_dir().join(format!(
            "cubestor-nbd-isolation-{}-{}",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        let local = root.join("local");
        let shared = root.join("shared");
        let seed_local = root.join("seed");
        std::fs::create_dir_all(&local).unwrap();
        std::fs::create_dir_all(&shared).unwrap();
        std::fs::create_dir_all(&seed_local).unwrap();

        let virtual_size = 64 * 1024;
        // Volume A: overlay volume whose pages are written/read locally (100% local hits).
        write_empty_local_image(&seed_local, "vol-a", virtual_size, None, true);
        std::fs::copy(seed_local.join("vol-a"), shared.join("vol-a")).unwrap();
        let shdr_a = read_header(
            std::fs::File::open(shared.join("vol-a"))
                .unwrap()
                .as_raw_fd(),
        )
        .unwrap();
        write_empty_local_image(&local, "vol-a", virtual_size, Some(shdr_a.uuid), false);

        // Volume B: shared image seeded with 0xCC on page 0 + clean local overlay.
        let shared_payload = vec![0xCCu8; 4096];
        write_empty_local_image(&seed_local, "vol-b", virtual_size, None, true);
        {
            let seed = crate::backend::local::LocalBackend::open(&seed_local, false).unwrap();
            let s = seed.open("vol-b", false).unwrap();
            s.pwrite(&shared_payload, 0, IoFlags::default()).unwrap();
            s.flush().unwrap();
            drop(s);
            seed.shutdown();
        }
        std::fs::copy(seed_local.join("vol-b"), shared.join("vol-b")).unwrap();
        let shdr = read_header(
            std::fs::File::open(shared.join("vol-b"))
                .unwrap()
                .as_raw_fd(),
        )
        .unwrap();
        write_empty_local_image(&local, "vol-b", virtual_size, Some(shdr.uuid), false);

        let down = Arc::new(AtomicBool::new(false));
        let shutdown = Arc::new(ShutdownSignal::new());
        let raw_store = Arc::new(ToggleStore {
            inner: DirectoryShared::open(&shared).unwrap(),
            down: Arc::clone(&down),
        });
        let recovering: Arc<dyn SharedStore> = Arc::new(RecoveringSharedStore::new(
            raw_store,
            SharedRetryPolicy::daemon(None, Arc::clone(&shutdown)),
        ));
        let backend = Arc::new(
            finish_open(
                local.clone(),
                String::new(),
                true,
                recovering,
                false,
                false,
                0,
                shutdown,
                None,
                None,
            )
            .unwrap(),
        );

        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        drop(listener);

        // Only 2 NBD workers while 4 concurrent clients stall on Volume B's
        // shared outage -> proves workers are NOT blocked during recovery.
        let srv = NbdServer::start(
            NbdConfig {
                listen: addr,
                threads: Some(2),
                conn_batch: 4,
                readonly: false,
                max_io_size: None,
            },
            backend,
        )
        .unwrap();

        // Connect Volume A (already warm locally) and 4 Volume B clients while
        // healthy, then inject the shared outage before issuing Volume B cold reads.
        let mut a_sock = nbd_connect(addr, "vol-a");
        nbd_pwrite(&mut a_sock, 99, 0, &vec![0xAAu8; 4096]);
        let mut b_socks = Vec::new();
        for _ in 0..4 {
            b_socks.push(nbd_connect(addr, "vol-b"));
        }
        down.store(true, Ordering::Release);

        let mut b_handles = Vec::new();
        for (idx, mut sock) in b_socks.into_iter().enumerate() {
            b_handles.push(thread::spawn(move || {
                let got = nbd_pread(&mut sock, idx as u64 + 1, 0, 4096);
                nbd_disc(&mut sock);
                got
            }));
        }

        // Give all 4 Volume B cold reads time to enter the outage and park.
        thread::sleep(Duration::from_millis(60));

        // Meanwhile Volume A (100% local hits) must stay completely responsive!
        let a_started = Instant::now();
        for i in 0..20u64 {
            let pat = vec![(i as u8).wrapping_add(1); 4096];
            nbd_pwrite(&mut a_sock, 100 + i, 0, &pat);
            let got = nbd_pread(&mut a_sock, 200 + i, 0, 4096);
            assert_eq!(got, pat);
        }
        nbd_disc(&mut a_sock);
        assert!(
            a_started.elapsed() < Duration::from_secs(1),
            "Volume A local I/O was stalled during Volume B shared outage: {:?}",
            a_started.elapsed()
        );

        // Heal shared storage: all 4 parked Volume B cold reads must recover
        // transparently and return the exact shared payload.
        down.store(false, Ordering::Release);
        for h in b_handles {
            let got = h.join().expect("Volume B reader panicked");
            assert_eq!(got, shared_payload);
        }

        srv.shutdown();
        let _ = std::fs::remove_dir_all(&root);
    }
}
