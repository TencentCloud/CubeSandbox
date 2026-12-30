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

//! One Cubestor export is one NVMe subsystem. Connect opens the volume;
//! the last queue to drop releases the session and its file lock.

use std::collections::{HashMap, HashSet};
use std::net::SocketAddr;
use std::sync::atomic::{AtomicBool, AtomicU16, AtomicU32, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, MutexGuard};

use crate::core::{Backend, Session};
use crate::observe;

pub const DISCOVERY_NQN: &str = "nqn.2014-08.org.nvmexpress.discovery";
pub const NQN_PREFIX: &str = "nqn.2026-11.io.cubestor:";
const NQN_MAX: usize = 223;
const SUCCESS: u16 = 0;
const INVALID_PARAM: u16 = 0x182 | 0x4000;
const CTRL_BUSY: u16 = 0x181 | 0x4000;
/// Non-DNR `NVME_SC_CONNECT_CTRL_BUSY` for transient backend open failures so
/// Linux NVMe-oF initiators treat outages as retryable rather than misconfigured.
const CTRL_BUSY_TRANSIENT: u16 = 0x181;

pub struct Target {
    backend: Arc<dyn Backend>,
    readonly: bool,
    max_io_queues: u16,
    max_transfer: usize,
    pub traddr: String,
    pub trsvcid: String,
    next_cntlid: AtomicU16,
    controllers: Mutex<HashMap<u16, Arc<Controller>>>,
}

pub struct Controller {
    pub cntlid: u16,
    pub discovery: bool,
    pub nqn: String,
    pub export: String,
    pub hostnqn: String,
    pub session: Option<Arc<dyn Session>>,
    pub blocks: u64,
    pub writable: bool,
    pub max_transfer: usize,
    pub alive: AtomicBool,
    /// Set by `DRAIN_EXPORT` right before kernel `delete_controller` so I/O
    /// queues fail fast instead of parking deferred requests while keeping the
    /// admin queue alive for `CC.SHN`.
    pub draining: AtomicBool,
    regs: Mutex<Regs>,
    allowed_io_queues: AtomicU16,
    max_io_queues: u16,
    io_qids: Mutex<HashSet<u16>>,
    kato_ms: AtomicU32,
    /// `CLOCK_MONOTONIC` milliseconds of the last received command.
    last_active_ms: AtomicU64,
}

struct Regs {
    cc: u32,
    csts: u32,
    cap: u64,
}

pub struct AttachedQueue {
    pub controller: Arc<Controller>,
    pub qid: u16,
    pub depth: u16,
    pub sqhd: u16,
    pub sqhd_disabled: bool,
}

pub struct ConnectResult {
    pub cid: u16,
    pub status: u16,
    pub dw0: u32,
    pub queue: Option<AttachedQueue>,
}

impl Target {
    pub fn new(
        backend: Arc<dyn Backend>,
        readonly: bool,
        max_io_queues: u16,
        max_transfer: usize,
        bound: SocketAddr,
    ) -> Arc<Self> {
        Arc::new(Self {
            backend,
            readonly,
            max_io_queues: max_io_queues.max(1),
            max_transfer,
            traddr: bound.ip().to_string(),
            trsvcid: bound.port().to_string(),
            next_cntlid: AtomicU16::new(1),
            controllers: Mutex::new(HashMap::new()),
        })
    }

    pub fn max_transfer(&self) -> usize {
        self.max_transfer
    }

    /// Mark matching non-discovery controllers serving `export_name` as draining
    /// so their I/O queues fail fast instead of parking deferred requests while
    /// keeping their admin queues alive for kernel `delete_controller` shutdown.
    /// When `target_cntlid` is `Some(id)`, only that specific controller is
    /// drained so sibling `--readonly` controllers for the same export remain
    /// unaffected.
    pub fn drain_export(&self, export_name: &str, target_cntlid: Option<u16>) -> Vec<u16> {
        let map = lock(&self.controllers);
        let mut cntlids = Vec::new();
        for (&cntlid, ctrl) in map.iter() {
            if !ctrl.discovery
                && ctrl.export == export_name
                && target_cntlid.is_none_or(|want| want == cntlid)
            {
                ctrl.draining.store(true, Ordering::SeqCst);
                cntlids.push(cntlid);
            }
        }
        cntlids
    }

    pub fn connect(&self, sqe: &[u8; 64], data: &[u8]) -> ConnectResult {
        let cid = u16_at(sqe, 2);
        let fail = |status| ConnectResult {
            cid,
            status,
            dw0: 0,
            queue: None,
        };
        if sqe[0] != 0x7f || sqe[4] != 0x01 {
            return fail(0x1 | 0x4000);
        }
        if data.len() != 1024 {
            return fail(INVALID_PARAM);
        }
        let recfmt = u16_at(sqe, 40);
        let qid = u16_at(sqe, 42);
        let sqsize = u16_at(sqe, 44);
        let cattr = sqe[46];
        let kato = u32_at(sqe, 48);
        if recfmt != 0 {
            return fail(0x180 | 0x4000);
        }
        let depth = sqsize as u32 + 1;
        if !(2..=256).contains(&depth) {
            return fail(INVALID_PARAM);
        }
        let cntlid_field = u16::from_le_bytes([data[16], data[17]]);
        let subsys = field_str(&data[256..512]);
        let host = field_str(&data[512..768]);
        if qid == 0 {
            self.connect_admin(cid, subsys, host, depth as u16, cattr, kato, cntlid_field)
        } else {
            self.connect_io(cid, subsys, host, qid, depth as u16, cattr, cntlid_field)
                .unwrap_or_else(fail)
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn connect_admin(
        &self,
        cid: u16,
        subsys: &str,
        host: &str,
        depth: u16,
        cattr: u8,
        kato: u32,
        cntlid_field: u16,
    ) -> ConnectResult {
        if cntlid_field != 0xffff {
            return ConnectResult {
                cid,
                status: INVALID_PARAM,
                dw0: 16 << 16 | 1,
                queue: None,
            };
        }
        let discovery = subsys == DISCOVERY_NQN;
        let (export, session, blocks, writable) = if discovery {
            (String::new(), None, 0, false)
        } else {
            let Some(export) = export_from_nqn(subsys) else {
                return ConnectResult {
                    cid,
                    status: INVALID_PARAM,
                    dw0: 256 << 16 | 1,
                    queue: None,
                };
            };
            match self.backend.open(export, self.readonly) {
                Ok(session) => {
                    let info = session.info();
                    if info.virtual_size % 512 != 0 {
                        return ConnectResult {
                            cid,
                            status: 0x2 | 0x4000,
                            dw0: 0,
                            queue: None,
                        };
                    }
                    let writable = info.writable;
                    let blocks = info.virtual_size / 512;
                    (export.to_string(), Some(session), blocks, writable)
                }
                Err(err) => {
                    observe::info(format_args!("nvme open {export} failed: {err}"));
                    let permanent = matches!(
                        err.errno,
                        libc::ENOENT
                            | libc::EINVAL
                            | libc::EROFS
                            | libc::ENAMETOOLONG
                            | libc::EACCES
                            | libc::EPERM
                    );
                    let (status, dw0) = if permanent {
                        (INVALID_PARAM, 256 << 16 | 1)
                    } else {
                        (CTRL_BUSY_TRANSIENT, 0)
                    };
                    return ConnectResult {
                        cid,
                        status,
                        dw0,
                        queue: None,
                    };
                }
            }
        };
        let mut controllers = lock(&self.controllers);
        let Some(cntlid) = alloc_cntlid(&self.next_cntlid, |id| controllers.contains_key(&id))
        else {
            return ConnectResult {
                cid,
                status: CTRL_BUSY,
                dw0: 0,
                queue: None,
            };
        };
        let controller = Arc::new(Controller {
            cntlid,
            discovery,
            nqn: subsys.to_string(),
            export,
            hostnqn: host.to_string(),
            session,
            blocks,
            writable,
            max_transfer: self.max_transfer,
            alive: AtomicBool::new(true),
            draining: AtomicBool::new(false),
            regs: Mutex::new(Regs {
                cc: 0,
                csts: 0,
                cap: 127 | (1 << 16) | (30 << 24),
            }),
            allowed_io_queues: AtomicU16::new(self.max_io_queues),
            max_io_queues: self.max_io_queues,
            io_qids: Mutex::new(HashSet::new()),
            kato_ms: AtomicU32::new(kato),
            last_active_ms: AtomicU64::new(mono_ms()),
        });
        controllers.insert(cntlid, Arc::clone(&controller));
        drop(controllers);
        observe::info(format_args!(
            "nvme controller {cntlid} nqn {subsys} host {host} discovery {discovery}"
        ));
        ConnectResult {
            cid,
            status: SUCCESS,
            dw0: u32::from(cntlid),
            queue: Some(AttachedQueue {
                controller,
                qid: 0,
                depth,
                sqhd: 0,
                sqhd_disabled: cattr & (1 << 2) != 0,
            }),
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn connect_io(
        &self,
        cid: u16,
        subsys: &str,
        host: &str,
        qid: u16,
        depth: u16,
        cattr: u8,
        cntlid_field: u16,
    ) -> Result<ConnectResult, u16> {
        let controllers = lock(&self.controllers);
        let Some(controller) = controllers.get(&cntlid_field).cloned() else {
            return Err(INVALID_PARAM);
        };
        drop(controllers);
        if !controller.alive.load(Ordering::Acquire)
            || controller.discovery
            || controller.nqn != subsys
            || controller.hostnqn != host
        {
            return Err(INVALID_PARAM);
        }
        let allowed = controller.allowed_io_queues.load(Ordering::Acquire);
        if qid == 0 || qid > allowed {
            return Err(INVALID_PARAM);
        }
        let mut qids = lock(&controller.io_qids);
        if !qids.insert(qid) {
            return Err(CTRL_BUSY);
        }
        drop(qids);
        observe::info(format_args!(
            "nvme io queue cntlid {} qid {qid}",
            controller.cntlid
        ));
        Ok(ConnectResult {
            cid,
            status: SUCCESS,
            dw0: u32::from(controller.cntlid),
            queue: Some(AttachedQueue {
                controller,
                qid,
                depth,
                sqhd: 0,
                sqhd_disabled: cattr & (1 << 2) != 0,
            }),
        })
    }

    pub fn detach_admin(&self, controller: &Controller) {
        if !controller.alive.swap(false, Ordering::AcqRel) {
            return;
        }
        lock(&self.controllers).remove(&controller.cntlid);
        observe::info(format_args!("nvme controller {} closed", controller.cntlid));
    }

    pub fn exports(&self) -> Vec<String> {
        self.backend.list_exports().unwrap_or_default()
    }
}

impl Controller {
    pub fn ready(&self) -> bool {
        lock(&self.regs).csts & 1 != 0
    }

    pub fn property_get(&self, offset: u32) -> Option<u64> {
        let regs = lock(&self.regs);
        match offset {
            0x00 => Some(regs.cap),
            0x08 => Some(0x0001_0300),
            0x14 => Some(u64::from(regs.cc)),
            0x1c => Some(u64::from(regs.csts)),
            _ => None,
        }
    }

    pub fn property_set_cc(&self, value: u32) -> bool {
        let mut regs = lock(&self.regs);
        let was = regs.cc & 1 != 0;
        let now = value & 1 != 0;
        let shutdown = value & (0b11 << 14) != 0;
        regs.cc = value;
        if shutdown {
            regs.csts |= 0b10 << 2;
        } else if !was && now {
            regs.csts |= 1;
        } else if was && !now {
            regs.csts &= !1;
        }
        true
    }

    pub fn set_queues(&self, requested_zero_based: u32) -> u32 {
        let max = u32::from(self.max_io_queues.saturating_sub(1));
        let granted = requested_zero_based.min(max);
        self.allowed_io_queues
            .store((granted as u16).saturating_add(1), Ordering::Release);
        granted
    }

    pub fn queue_count_zero_based(&self) -> u32 {
        u32::from(
            self.allowed_io_queues
                .load(Ordering::Acquire)
                .saturating_sub(1),
        )
    }

    pub fn note_activity(&self) {
        if self.kato_ms.load(Ordering::Relaxed) == 0 {
            return;
        }
        let now = mono_ms();
        let prev = self.last_active_ms.load(Ordering::Relaxed);
        if now.saturating_sub(prev) >= 100 {
            self.last_active_ms.store(now, Ordering::Relaxed);
        }
    }

    /// `kato == 0` disables the timer. A command received inside the window
    /// keeps the controller. The scan runs once a second, so expiry can be
    /// up to one second late.
    pub fn kato_expired(&self) -> bool {
        keep_alive_expired(
            self.kato_ms.load(Ordering::Relaxed),
            self.last_active_ms.load(Ordering::Relaxed),
            mono_ms(),
        )
    }

    pub fn set_kato(&self, kato: u32) {
        if kato != 0 {
            self.last_active_ms.store(mono_ms(), Ordering::Relaxed);
        }
        self.kato_ms.store(kato, Ordering::Relaxed);
    }

    pub fn kato(&self) -> u32 {
        self.kato_ms.load(Ordering::Relaxed)
    }

    pub fn release_io_qid(&self, qid: u16) {
        lock(&self.io_qids).remove(&qid);
    }
}

/// Skip `0` and `0xffff`, and skip an id that is still attached. One full
/// `u16` cycle without a free id means every controller slot is in use.
fn alloc_cntlid(next: &AtomicU16, used: impl Fn(u16) -> bool) -> Option<u16> {
    for _ in 0..u16::MAX as u32 {
        let id = next.fetch_add(1, Ordering::Relaxed);
        if id != 0 && id != 0xffff && !used(id) {
            return Some(id);
        }
    }
    None
}

fn keep_alive_expired(kato_ms: u32, last_ms: u64, now_ms: u64) -> bool {
    kato_ms != 0 && now_ms.saturating_sub(last_ms) > u64::from(kato_ms)
}

fn mono_ms() -> u64 {
    let mut ts = libc::timespec {
        tv_sec: 0,
        tv_nsec: 0,
    };
    // SAFETY: `&mut ts` is a valid `libc::timespec` pointer.
    unsafe {
        libc::clock_gettime(libc::CLOCK_MONOTONIC, &mut ts);
    }
    (ts.tv_sec as u64).saturating_mul(1_000) + (ts.tv_nsec as u64) / 1_000_000
}

pub fn nqn_for_export(name: &str) -> Option<String> {
    let nqn = format!("{NQN_PREFIX}{name}");
    (nqn.len() <= NQN_MAX).then_some(nqn)
}

pub fn export_from_nqn(nqn: &str) -> Option<&str> {
    let name = nqn.strip_prefix(NQN_PREFIX)?;
    if name.is_empty() || nqn.len() > NQN_MAX {
        return None;
    }
    Some(name)
}

fn field_str(raw: &[u8]) -> &str {
    let end = raw.iter().position(|&b| b == 0).unwrap_or(raw.len());
    std::str::from_utf8(&raw[..end]).unwrap_or("").trim_end()
}

fn u16_at(buf: &[u8], off: usize) -> u16 {
    u16::from_le_bytes([buf[off], buf[off + 1]])
}

fn u32_at(buf: &[u8], off: usize) -> u32 {
    u32::from_le_bytes(buf[off..off + 4].try_into().unwrap())
}

fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(|err| err.into_inner())
}

#[cfg(test)]
mod tests {
    use std::collections::HashSet;
    use std::sync::atomic::AtomicU16;

    use super::{alloc_cntlid, keep_alive_expired};

    #[test]
    fn controller_ids_skip_reserved_and_live_values() {
        let next = AtomicU16::new(0xffff);
        let mut used = HashSet::new();
        let first = alloc_cntlid(&next, |id| used.contains(&id)).unwrap();
        assert_eq!(first, 1);
        used.insert(1);
        let second = alloc_cntlid(&next, |id| used.contains(&id)).unwrap();
        assert_eq!(second, 2);
        used.insert(2);

        let next = AtomicU16::new(1);
        let busy = |id| id != 0 && id != 0xffff;
        assert!(alloc_cntlid(&next, busy).is_none());
    }

    #[test]
    fn keep_alive_zero_never_expires() {
        assert!(!keep_alive_expired(0, 0, u64::MAX));
        assert!(!keep_alive_expired(1_000, 500, 1_500));
        assert!(keep_alive_expired(1_000, 500, 1_501));
    }
}
