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

//! Per-volume counters shared by every frontend.
//!
//! The hot path keeps an `Arc` on the open session and only bumps atomics.
//! The registry lock is taken when a volume name is first seen and when a
//! control client asks for a snapshot.

use std::collections::BTreeMap;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, OnceLock};

pub const FRONTEND_OPS: [&str; 5] = ["read", "write", "flush", "zero", "other"];
pub const BACKEND_OPS: [&str; 5] = ["read", "write", "flush", "zero", "extents"];
pub const LATENCY: [&str; 5] = ["lt_100us", "lt_1ms", "lt_10ms", "lt_100ms", "ge_100ms"];

pub struct VolumeStats {
    pub name: String,
    pub sessions: AtomicU64,
    pub opens: AtomicU64,
    pub backend_ops: [AtomicU64; 5],
    pub backend_errors: AtomicU64,
    pub backend_read_bytes: AtomicU64,
    pub backend_written_bytes: AtomicU64,
    pub backend_latency: [AtomicU64; 5],
    pub frontend_ops: [AtomicU64; 5],
    pub frontend_errors: AtomicU64,
    pub frontend_read_bytes: AtomicU64,
    pub frontend_written_bytes: AtomicU64,
    pub frontend_slow: AtomicU64,
    pub frontend_latency: [AtomicU64; 5],
}

impl VolumeStats {
    fn new(name: &str) -> Self {
        Self {
            name: name.to_string(),
            sessions: AtomicU64::new(0),
            opens: AtomicU64::new(0),
            backend_ops: std::array::from_fn(|_| AtomicU64::new(0)),
            backend_errors: AtomicU64::new(0),
            backend_read_bytes: AtomicU64::new(0),
            backend_written_bytes: AtomicU64::new(0),
            backend_latency: std::array::from_fn(|_| AtomicU64::new(0)),
            frontend_ops: std::array::from_fn(|_| AtomicU64::new(0)),
            frontend_errors: AtomicU64::new(0),
            frontend_read_bytes: AtomicU64::new(0),
            frontend_written_bytes: AtomicU64::new(0),
            frontend_slow: AtomicU64::new(0),
            frontend_latency: std::array::from_fn(|_| AtomicU64::new(0)),
        }
    }

    pub fn session_open(&self) {
        self.sessions.fetch_add(1, Ordering::Relaxed);
        self.opens.fetch_add(1, Ordering::Relaxed);
    }

    pub fn session_close(&self) {
        let _ = self
            .sessions
            .fetch_update(Ordering::Relaxed, Ordering::Relaxed, |n| {
                Some(n.saturating_sub(1))
            });
    }
}

fn registry() -> &'static Mutex<BTreeMap<String, Arc<VolumeStats>>> {
    static REGISTRY: OnceLock<Mutex<BTreeMap<String, Arc<VolumeStats>>>> = OnceLock::new();
    REGISTRY.get_or_init(|| Mutex::new(BTreeMap::new()))
}

pub fn volume_stats(name: &str) -> Arc<VolumeStats> {
    let mut map = registry().lock().unwrap_or_else(|err| err.into_inner());
    if let Some(stats) = map.get(name) {
        return Arc::clone(stats);
    }
    let stats = Arc::new(VolumeStats::new(name));
    map.insert(name.to_string(), Arc::clone(&stats));
    stats
}

pub fn volumes() -> Vec<Arc<VolumeStats>> {
    let map = registry().lock().unwrap_or_else(|err| err.into_inner());
    map.values().cloned().collect()
}

pub fn volume(name: &str) -> Option<Arc<VolumeStats>> {
    let map = registry().lock().unwrap_or_else(|err| err.into_inner());
    map.get(name).cloned()
}

/// Map an NBD command number onto the frontend-neutral op slots.
pub fn frontend_op_from_nbd(cmd: u16) -> usize {
    match cmd {
        0 => 0,
        1 => 1,
        3 => 2,
        6 => 3,
        _ => 4,
    }
}
