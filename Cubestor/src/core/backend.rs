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

use std::sync::Arc;

use crate::stats::VolumeStats;

use super::{Error, Result};

/// Request flags shared by NBD, ublk, and NVMe frontends.
#[derive(Copy, Clone, Debug, Default, PartialEq, Eq)]
pub struct IoFlags(pub u32);

impl IoFlags {
    pub const FUA: u32 = 1 << 0;
    pub const FAST_ZERO: u32 = 1 << 1;
    pub const NO_HOLE: u32 = 1 << 2;
    pub const REQ_ONE: u32 = 1 << 3;

    #[inline]
    pub fn contains(self, bit: u32) -> bool {
        (self.0 & bit) != 0
    }

    #[inline]
    pub fn insert(&mut self, bit: u32) {
        self.0 |= bit;
    }
}

/// One contiguous block-status run. `flags` uses the NBD base:allocation bits.
#[derive(Copy, Clone, Debug)]
pub struct Extent {
    pub length: u32,
    pub flags: u32,
}

/// Static capabilities of one open export.
#[derive(Clone, Debug)]
pub struct SessionInfo {
    pub virtual_size: u64,
    pub min_block: u32,
    pub preferred_block: u32,
    pub max_block: u32,
    pub writable: bool,
    pub can_flush: bool,
    pub can_fua: bool,
    pub can_zero: bool,
    pub can_fast_zero: bool,
    pub can_extents: bool,
    pub can_multi_conn: bool,
}

/// One open volume. Frontends share it across connections and queues.
pub trait Session: Send + Sync + 'static {
    fn info(&self) -> SessionInfo;
    fn volume_stats(&self) -> &VolumeStats;
    fn pread(&self, buf: &mut [u8], offset: u64, flags: IoFlags) -> Result<()>;
    /// Non-consuming write rate-limit precheck for frontends (such as ublk
    /// `USER_COPY`) that must copy payload from the kernel before calling
    /// [`Self::pwrite`]. Returns `Err(Error::throttle(_))` if a write of
    /// `bytes` would currently be deferred, avoiding wasted payload copies.
    fn check_write_throttle(&self, _bytes: u64) -> Result<()> {
        Ok(())
    }
    fn pwrite(&self, buf: &[u8], offset: u64, flags: IoFlags) -> Result<()>;
    fn flush(&self) -> Result<()>;
    /// Copy dirty metadata into the local file page cache. Does not `fdatasync`.
    fn flush_cache(&self) -> Result<()>;
    fn write_zeroes(&self, offset: u64, len: u32, flags: IoFlags) -> Result<()>;
    fn extents(&self, offset: u64, len: u32, flags: IoFlags, out: &mut Vec<Extent>) -> Result<()>;
}

/// A storage plugin. Frontends only see this trait.
pub trait Backend: Send + Sync + 'static {
    fn name(&self) -> &'static str;
    fn list_exports(&self) -> Result<Vec<String>>;
    fn open(&self, export_name: &str, force_readonly: bool) -> Result<Arc<dyn Session>>;
    /// Set policy local header flags (such as `CUBESTOR_L_F_READONLY` and
    /// `CUBESTOR_L_F_RECLAIMABLE`) on a currently attached export while the
    /// daemon holds its exclusive file lock.
    fn set_local_flags(&self, _export_name: &str, _flags: u64) -> Result<()> {
        Err(unsupported("set-local-flags"))
    }
    /// Trigger background or synchronous `hotpages` preloading for an export.
    fn preload_hotpages(
        &self,
        _export_name: &str,
        _max_tier: Option<u8>,
        _wait: bool,
    ) -> Result<crate::backend::overlay::PreloadStatus> {
        Err(unsupported("preload"))
    }
    /// Query the current `hotpages` preload status for an export.
    fn preload_status(&self, _export_name: &str) -> Result<crate::backend::overlay::PreloadStatus> {
        Err(unsupported("preload-status"))
    }
    /// Cancel an active `hotpages` preload job for an export. Returns whether
    /// an active or tracked job was cancelled.
    fn preload_cancel(&self, _export_name: &str) -> Result<bool> {
        Err(unsupported("preload-cancel"))
    }
    fn shutdown(&self);

    /// How often the daemon main thread should call `maintain`. `None` means never.
    fn maintenance_interval_ms(&self) -> Option<u64> {
        None
    }

    /// Periodic work for the daemon main thread. Not called from the data path.
    fn maintain(&self) {}
}

pub fn unsupported(op: &str) -> Error {
    Error::enotsup(format!("{op} is not supported"))
}
