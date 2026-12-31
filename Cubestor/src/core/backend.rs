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

use std::any::Any;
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

/// Opaque post-reply cache work returned by [`Session::pread_for_reply`].
/// Pass it back to [`Session::finish_read_cache`] on the same worker with the
/// unmodified reply bytes, or drop it if delivery fails.
pub struct ReadCache(Box<dyn Any + Send>);

impl ReadCache {
    pub(crate) fn new<T: Send + 'static>(work: T) -> Self {
        Self(Box::new(work))
    }

    pub(crate) fn take<T: 'static>(self) -> Option<T> {
        self.0.downcast::<T>().ok().map(|b| *b)
    }
}

/// One open volume. Frontends share it across connections and queues.
pub trait Session: Send + Sync + 'static {
    fn info(&self) -> SessionInfo;
    fn volume_stats(&self) -> &VolumeStats;
    fn pread(&self, buf: &mut [u8], offset: u64, flags: IoFlags) -> Result<()>;
    /// Read and validate the response, releasing all locks before delivery.
    /// Pass the optional work to [`Self::finish_read_cache`] only after
    /// sending the successful reply.
    fn pread_for_reply(
        &self,
        buf: &mut [u8],
        offset: u64,
        flags: IoFlags,
    ) -> Result<Option<ReadCache>> {
        self.pread(buf, offset, flags)?;
        Ok(None)
    }

    /// Run optional post-reply cache fill on this worker using the unmodified
    /// reply bytes. A cache error must never retry a completed I/O.
    fn finish_read_cache(&self, _cache: ReadCache, _buf: &[u8]) {}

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

/// Result of checking a quiesced device after kernel writeback.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum WriteCheck {
    Ready,
    NeedFlush,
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
    /// Report write errors and whether the caller needs a device flush.
    /// Never perform the flush on a control worker.
    fn check_write(&self, _export_name: &str) -> Result<WriteCheck> {
        Err(unsupported("check-write"))
    }
    fn append_space_stats(&self, _out: &mut String) {}
    /// Signal the backend that daemon shutdown has started, before frontend
    /// worker pools are joined. Backends with blocking retry loops use this to
    /// wake and abort in-flight waits so `pool.shutdown()` cannot deadlock.
    fn begin_shutdown(&self) {}
    fn shutdown(&self);
}

pub fn unsupported(op: &str) -> Error {
    Error::enotsup(format!("{op} is not supported"))
}
