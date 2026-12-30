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

//! Linux ublk frontend (Linux 6.6+, `UBLK_F_USER_COPY`, `UBLK_F_USER_RECOVERY_REISSUE`).
//!
//! One `cubestord` hosts all attached ublk devices on a sharded inline `io_uring`
//! worker pool and exposes a loopback TCP control endpoint for `cubestorcli`
//! `attach`, `detach`, `devices`, and mapping checks.

use std::fs;
use std::io;
use std::os::unix::fs::MetadataExt;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};

pub mod ctrl;
mod server;
pub mod uapi;
mod worker;

#[cfg(test)]
mod tests;

pub const BIND_DIR: &str = "/run/cubestor/ublk";
pub const DEFAULT_UBLK_LISTEN: &str = "127.0.0.1:10810";
pub const DEFAULT_UBLK_IO_QUEUES: u16 = crate::frontend::DEFAULT_FRONTEND_IO_QUEUES;
pub const DEFAULT_UBLK_QUEUE_DEPTH: u16 = 16;

static BIND_TMP_SEQ: AtomicU64 = AtomicU64::new(0);

pub use server::{
    cleanup_stale_bindings, rpc_attach, rpc_detach_all, rpc_detach_dev, rpc_detach_name, rpc_list,
    rpc_lookup, rpc_lookup_dev, AttachRequest, AttachResponse, DetachedDevice, ListedDevice,
    UblkConfig, UblkServer,
};

/// Persisted mapping metadata for one attached ublk device.
///
/// Written atomically to `<bind_dir>/ublkb<dev_id>` on attach so a restarted
/// `cubestord` can recover `QUIESCED` devices via `UBLK_F_USER_RECOVERY`, and
/// `cubestorcli` can inspect or force-detach devices even while the daemon is down.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct UblkBinding {
    pub dev_id: u32,
    pub listen: String,
    pub export: String,
    pub readonly: bool,
    pub io_queues: u16,
    pub queue_depth: u16,
    pub max_io_bytes: u32,
    pub size: u64,
    pub blocksize: u32,
    pub pid: u32,
    pub sysfs_ino: u64,
}

impl UblkBinding {
    pub fn device_name(&self) -> String {
        format!("ublkb{}", self.dev_id)
    }

    pub fn device_path(&self) -> String {
        format!("/dev/ublkb{}", self.dev_id)
    }

    pub fn encode(&self) -> String {
        format!(
            "version=1\n\
             dev_id={}\n\
             listen={}\n\
             export={}\n\
             readonly={}\n\
             io_queues={}\n\
             queue_depth={}\n\
             max_io_bytes={}\n\
             size={}\n\
             blocksize={}\n\
             pid={}\n\
             sysfs_ino={}\n",
            self.dev_id,
            self.listen,
            self.export,
            if self.readonly { 1 } else { 0 },
            self.io_queues,
            self.queue_depth,
            self.max_io_bytes,
            self.size,
            self.blocksize,
            self.pid,
            self.sysfs_ino,
        )
    }

    pub fn decode(text: &str) -> Option<Self> {
        let mut dev_id = None;
        let mut listen = None;
        let mut export = None;
        let mut readonly = false;
        let mut io_queues = DEFAULT_UBLK_IO_QUEUES;
        let mut queue_depth = DEFAULT_UBLK_QUEUE_DEPTH;
        let mut max_io_bytes = 512 * 1024;
        let mut size = 0u64;
        let mut blocksize = 4096u32;
        let mut pid = 0u32;
        let mut sysfs_ino = 0u64;
        for line in text.lines() {
            let Some((k, v)) = line.split_once('=') else {
                continue;
            };
            match k.trim() {
                "dev_id" => dev_id = v.trim().parse::<u32>().ok(),
                "listen" => listen = Some(v.trim().to_string()),
                "export" => export = Some(v.trim().to_string()),
                "readonly" => readonly = v.trim() == "1" || v.trim() == "true",
                "io_queues" => {
                    if let Ok(n) = v.trim().parse::<u16>() {
                        io_queues = n;
                    }
                }
                "queue_depth" => {
                    if let Ok(n) = v.trim().parse::<u16>() {
                        queue_depth = n;
                    }
                }
                "max_io_bytes" => {
                    if let Ok(n) = v.trim().parse::<u32>() {
                        max_io_bytes = n;
                    }
                }
                "size" => {
                    if let Ok(n) = v.trim().parse::<u64>() {
                        size = n;
                    }
                }
                "blocksize" => {
                    if let Ok(n) = v.trim().parse::<u32>() {
                        blocksize = n;
                    }
                }
                "pid" => {
                    if let Ok(n) = v.trim().parse::<u32>() {
                        pid = n;
                    }
                }
                "sysfs_ino" => {
                    if let Ok(n) = v.trim().parse::<u64>() {
                        sysfs_ino = n;
                    }
                }
                _ => {}
            }
        }
        Some(Self {
            dev_id: dev_id?,
            listen: listen?,
            export: export.filter(|s| !s.is_empty())?,
            readonly,
            io_queues,
            queue_depth,
            max_io_bytes,
            size,
            blocksize,
            pid,
            sysfs_ino,
        })
    }
}

/// Read the kernfs inode number of `/sys/block/ublkb<dev_id>` (following symlink).
/// Matches `bindings::sysfs_block_ino(major, minor)` and uniquely identifies one
/// kernel gendisk lifetime against `dev_id` reuse.
pub fn ublk_block_sysfs_ino(dev_id: u32) -> Option<u64> {
    let path = format!("/sys/block/ublkb{dev_id}");
    fs::metadata(&path).ok().map(|m| m.ino())
}

pub fn is_ublk_disk(name: &str) -> bool {
    let Some(rest) = name.strip_prefix("ublkb") else {
        return false;
    };
    !rest.is_empty() && rest.bytes().all(|b| b.is_ascii_digit())
}

pub fn parse_ublk_dev_id(dev: &str) -> Option<u32> {
    let base = dev.rsplit('/').next().unwrap_or(dev);
    let rest = base.strip_prefix("ublkb")?;
    if rest.is_empty() || !rest.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    rest.parse::<u32>().ok()
}

pub fn binding_file_path(dir: &Path, dev_id: u32) -> PathBuf {
    dir.join(format!("ublkb{dev_id}"))
}

pub fn write_binding(dir: &Path, binding: &UblkBinding) -> io::Result<()> {
    fs::create_dir_all(dir)?;
    let final_path = binding_file_path(dir, binding.dev_id);
    let seq = BIND_TMP_SEQ.fetch_add(1, Ordering::Relaxed);
    let tmp_path = dir.join(format!(
        ".ublkb{}.{}.{}.tmp",
        binding.dev_id,
        std::process::id(),
        seq,
    ));
    fs::write(&tmp_path, binding.encode())?;
    if let Err(err) = fs::rename(&tmp_path, &final_path) {
        let _ = fs::remove_file(&tmp_path);
        return Err(err);
    }
    Ok(())
}

pub fn remove_binding(dir: &Path, dev_id: u32) {
    let _ = fs::remove_file(binding_file_path(dir, dev_id));
}

/// Remove `<dir>/ublkb<dev_id>` only if its `sysfs_ino` matches `expected_ino`
/// (or either side is `0`). Prevents a finishing detach from removing a binding
/// written by a concurrent attach that reused the same `dev_id`.
pub fn remove_binding_if_matches(dir: &Path, dev_id: u32, expected_ino: u64) {
    if expected_ino != 0 {
        if let Some(cur) = read_binding(dir, dev_id) {
            if cur.sysfs_ino != 0 && cur.sysfs_ino != expected_ino {
                return;
            }
        }
    }
    remove_binding(dir, dev_id);
}

pub fn read_binding(dir: &Path, dev_id: u32) -> Option<UblkBinding> {
    let text = fs::read_to_string(binding_file_path(dir, dev_id)).ok()?;
    UblkBinding::decode(&text)
}

pub fn list_bindings(dir: &Path) -> Vec<UblkBinding> {
    let Ok(entries) = fs::read_dir(dir) else {
        return Vec::new();
    };
    let mut out = Vec::new();
    for entry in entries.flatten() {
        let Some(name) = entry.file_name().to_str().map(str::to_owned) else {
            continue;
        };
        if !is_ublk_disk(&name) {
            continue;
        }
        let Ok(text) = fs::read_to_string(entry.path()) else {
            continue;
        };
        if let Some(binding) = UblkBinding::decode(&text) {
            out.push(binding);
        }
    }
    out.sort_by_key(|b| b.dev_id);
    out
}

/// Query kernel `GET_DEV_INFO` for `dev_id`; returns `Ok(None)` when `ENODEV`.
pub fn probe_kernel_device(dev_id: u32) -> io::Result<Option<uapi::UblkCtrlDevInfo>> {
    let mut ctrl = ctrl::UblkControl::open()?;
    match ctrl.get_dev_info(dev_id) {
        Ok(info) => Ok(Some(info)),
        Err(err) if err.raw_os_error() == Some(libc::ENODEV) => Ok(None),
        Err(err) => Err(err),
    }
}

/// Force-stop and remove a kernel ublk device directly via `/dev/ublk-control`.
///
/// Used as an escape hatch by `cubestorcli detach` when `cubestord` is gone and
/// a `QUIESCED` ublk device remains in the kernel.
pub fn force_detach_kernel_device(dev_id: u32) -> io::Result<()> {
    let mut ctrl = ctrl::UblkControl::open()?;
    match ctrl.stop_dev(dev_id) {
        Ok(()) => {}
        Err(err) if matches!(err.raw_os_error(), Some(libc::ENODEV) | Some(libc::EINVAL)) => {}
        Err(err) => return Err(err),
    }
    match ctrl.del_dev(dev_id) {
        Ok(()) => Ok(()),
        Err(err) if err.raw_os_error() == Some(libc::ENODEV) => Ok(()),
        Err(err) => Err(err),
    }
}
