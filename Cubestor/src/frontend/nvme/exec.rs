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

//! Admin and I/O command execution on top of a `Session`.

use std::cell::RefCell;
use std::sync::Arc;
use std::time::{Duration, Instant};

/// Cap for thread-local read/write scratch buffers, aligned with the maximum
/// configurable `NvmeConfig::max_io_size` (`MAX_FRONTEND_MAX_IO_SIZE`, 1 MiB)
/// so steady-state workloads up to 1 MiB reuse buffers without reallocating.
const BUF_SHRINK_THRESHOLD: usize = crate::config::MAX_FRONTEND_MAX_IO_SIZE as usize;

thread_local! {
    static RESPONSE_BUF: RefCell<Vec<u8>> = const { RefCell::new(Vec::new()) };
    // At most one completed payload per worker, bounded by BUF_SHRINK_THRESHOLD.
    static WRITE_BUF: RefCell<AlignedBuf> = RefCell::new(AlignedBuf::empty());
}

use super::controller::{Controller, Target, DISCOVERY_NQN};
use super::wire::{self, SGL_DATA_OFFSET, SGL_IN_CAPSULE, SGL_TRANSPORT};
use crate::core::{Error, IoFlags, ReadCache, Session};
use crate::io_util::AlignedBuf;
use crate::observe;

const DNR: u16 = 0x4000;
const SUCCESS: u16 = 0;
const INVALID_OPCODE: u16 = 0x1 | DNR;
const INVALID_FIELD: u16 = 0x2 | DNR;
const DATA_XFER: u16 = 0x4 | DNR;
const INTERNAL: u16 = 0x6 | DNR;
const CMD_SEQ: u16 = 0xC | DNR;
const INVALID_NS: u16 = 0xB | DNR;
const SGL_LEN: u16 = 0xF | DNR;
const LBA_RANGE: u16 = 0x80 | DNR;
const INVALID_LOG: u16 = 0x109 | DNR;
const FEATURE_FIXED: u16 = 0x10D | DNR;
const READ_ONLY: u16 = 0x182 | DNR;
const NS_NO_CAP: u16 = 0x115 | DNR;
const LBA: u64 = 512;

pub struct Pending {
    pub cid: u16,
    pub offset: u64,
    pub len: u32,
    pub fua: bool,
    pub filled: u32,
    pub buf: AlignedBuf,
}

pub enum IoJob {
    Read {
        cid: u16,
        offset: u64,
        len: u32,
    },
    Write(Pending),
    Flush {
        cid: u16,
    },
    Zero {
        cid: u16,
        offset: u64,
        len: u32,
        fua: bool,
    },
}

pub enum Step {
    Response {
        cid: u16,
        dw0: u32,
        dw1: u32,
        status: u16,
        data: Vec<u8>,
        cache: Option<ReadCache>,
    },
    R2t {
        cid: u16,
        ttag: u16,
        offset: u32,
        length: u32,
    },
    /// The command is complete but waiting for tokens. No completion is sent.
    Wait { wait: Duration, job: IoJob },
    /// Async Event Request stays outstanding.
    Idle,
}

pub enum ExecError {
    Fatal(&'static str),
}

/// Drop guard that recycles an unconsumed `AlignedBuf` back to `WRITE_BUF` on
/// early returns or non-write paths.
struct OwnedWriteBuf(AlignedBuf);

impl OwnedWriteBuf {
    fn take(&mut self) -> AlignedBuf {
        std::mem::replace(&mut self.0, AlignedBuf::empty())
    }
}

impl std::ops::Deref for OwnedWriteBuf {
    type Target = [u8];

    fn deref(&self) -> &[u8] {
        self.0.as_slice()
    }
}

impl Drop for OwnedWriteBuf {
    fn drop(&mut self) {
        let buf = std::mem::replace(&mut self.0, AlignedBuf::empty());
        recycle_write_buf(buf);
    }
}

pub(super) fn io_capsule(
    controller: &Arc<Controller>,
    sqe: &[u8; 64],
    data: AlignedBuf,
    pendings: &mut [Option<Pending>],
) -> Result<Step, ExecError> {
    let mut data = OwnedWriteBuf(data);
    let cid = u16_at(sqe, 2);
    if sqe[0] == 0x7f {
        return Ok(fabrics(controller, cid, sqe));
    }
    if !controller.alive.load(std::sync::atomic::Ordering::Acquire) {
        return Err(ExecError::Fatal("controller closed"));
    }
    if !controller.ready() {
        return Ok(status(cid, CMD_SEQ));
    }
    io_cmd(controller, cid, sqe, data.take(), pendings)
}

pub(super) fn on_h2c(
    controller: &Controller,
    ttag: u16,
    offset: u32,
    last: bool,
    data: AlignedBuf,
    pendings: &mut [Option<Pending>],
) -> Result<Step, ExecError> {
    let mut data = OwnedWriteBuf(data);
    if !controller.alive.load(std::sync::atomic::Ordering::Acquire) {
        return Err(ExecError::Fatal("controller closed"));
    }
    let slot = ttag as usize;
    let Some(pending) = pendings.get_mut(slot).and_then(|slot| slot.as_mut()) else {
        return Err(ExecError::Fatal("H2C for unknown tag"));
    };
    let end = offset as usize + data.len();
    if end > pending.len as usize {
        return Err(ExecError::Fatal("H2C out of range"));
    }
    // Single-chunk complete H2C transfer: take ownership of the already
    // 4 KiB-aligned receive buffer directly without copying.
    if pending.buf.is_empty()
        && pending.filled == 0
        && offset == 0
        && last
        && data.len() == pending.len as usize
    {
        pending.buf = data.take();
        pending.filled = pending.len;
        let done = pendings[slot].take().expect("pending still present");
        return Ok(finish_write(controller, done));
    }
    // Commands often arrive in a burst before any H2C data. Wait for data so
    // consecutive transfers can reuse the same buffer even at high queue depth.
    if pending.buf.is_empty() {
        let Some(buf) = take_write_buf(pending.len as usize) else {
            if !last {
                return Err(ExecError::Fatal("cannot buffer H2C data"));
            }
            let cid = pending.cid;
            pendings[slot] = None;
            return Ok(status(cid, INTERNAL));
        };
        pending.buf = buf;
    }
    pending.buf[offset as usize..end].copy_from_slice(&data);
    let data_len = data.len() as u32;
    drop(data);
    if offset == pending.filled {
        pending.filled = pending.filled.saturating_add(data_len);
    }
    if !last {
        return Ok(Step::Idle);
    }
    if pending.filled != pending.len {
        let cid = pending.cid;
        if let Some(done) = pendings[slot].take() {
            recycle_write_buf(done.buf);
        }
        return Ok(status(cid, DATA_XFER));
    }
    let done = pendings[slot].take().expect("pending still present");
    Ok(finish_write(controller, done))
}

fn fabrics(controller: &Controller, cid: u16, sqe: &[u8; 64]) -> Step {
    match sqe[4] {
        0x00 | 0x04 => property(controller, cid, sqe),
        _ => status(cid, INVALID_OPCODE),
    }
}

fn property(controller: &Controller, cid: u16, sqe: &[u8; 64]) -> Step {
    if sqe.len() < 64 {
        return status(cid, INVALID_FIELD);
    }
    let offset = u32_at(sqe, 44);
    if sqe[4] == 0x04 {
        match controller.property_get(offset) {
            Some(value) => Step::Response {
                cid,
                dw0: value as u32,
                dw1: (value >> 32) as u32,
                status: SUCCESS,
                data: Vec::new(),
                cache: None,
            },
            None => status(cid, INVALID_FIELD),
        }
    } else if offset == 0x14 {
        controller.property_set_cc(u32_at(sqe, 48));
        status(cid, SUCCESS)
    } else {
        status(cid, INVALID_FIELD)
    }
}

pub(super) fn admin_capsule(target: &Target, controller: &Controller, sqe: &[u8; 64]) -> Step {
    let cid = u16_at(sqe, 2);
    if sqe[0] == 0x7f {
        return fabrics(controller, cid, sqe);
    }
    if !controller.ready() {
        return status(cid, CMD_SEQ);
    }
    match sqe[0] {
        0x02 => get_log(target, controller, cid, sqe),
        0x06 => identify(controller, cid, sqe),
        0x09 => set_features(controller, cid, sqe),
        0x0a => get_features(controller, cid, sqe),
        0x0c => Step::Idle,
        0x18 => status(cid, SUCCESS),
        _ => status(cid, INVALID_OPCODE),
    }
}

fn identify(controller: &Controller, cid: u16, sqe: &[u8; 64]) -> Step {
    let cns = (u32_at(sqe, 40) & 0xff) as u8;
    let nsid = u32_at(sqe, 4);
    let want = sgl_len(sqe).max(1) as usize;
    if want > controller.max_transfer.max(wire::MAX_TRANSFER) {
        return status(cid, INVALID_FIELD);
    }
    let page = match cns {
        0x01 => id_controller(controller),
        0x00 if nsid == 1 && !controller.discovery => id_namespace(controller),
        0x00 if nsid == 1 => take_response_buf(4096),
        0x02 if !controller.discovery => {
            let mut list = take_response_buf(4096);
            if nsid < 1 {
                list[..4].copy_from_slice(&1u32.to_le_bytes());
            }
            list
        }
        0x03 if nsid == 1 && !controller.discovery => ns_descriptor(&controller.export),
        _ => return status(cid, INVALID_FIELD),
    };
    data_status(cid, SUCCESS, fit(page, want))
}

fn get_log(target: &Target, controller: &Controller, cid: u16, sqe: &[u8; 64]) -> Step {
    let lid = (u32_at(sqe, 40) & 0xff) as u8;
    let numdl = u32_at(sqe, 40) >> 16;
    let numdu = u32_at(sqe, 44) & 0xffff;
    let nbytes = ((u64::from(numdu) << 16 | u64::from(numdl)) + 1) * 4;
    let offset = u64::from(u32_at(sqe, 48)) | (u64::from(u32_at(sqe, 52)) << 32);
    let want = if sgl_len(sqe) > 0 {
        sgl_len(sqe) as usize
    } else {
        nbytes as usize
    };
    if want > controller.max_transfer.max(wire::MAX_TRANSFER) {
        return status(cid, INVALID_FIELD);
    }
    let data = match lid {
        0x70 if controller.discovery => {
            let page = discovery_log(target);
            let start = usize::try_from(offset).unwrap_or(usize::MAX);
            let slice = page.get(start..).unwrap_or_default();
            let len = want.min(slice.len());
            let mut data = take_response_buf(want);
            data[..len].copy_from_slice(&slice[..len]);
            data
        }
        0x01..=0x04 => take_response_buf(want),
        _ => return status(cid, INVALID_LOG),
    };
    data_status(cid, SUCCESS, data)
}

fn set_features(controller: &Controller, cid: u16, sqe: &[u8; 64]) -> Step {
    let fid = (u32_at(sqe, 40) & 0xff) as u8;
    let value = u32_at(sqe, 44);
    match fid {
        0x07 if !controller.discovery => {
            let granted = controller.set_queues(value & 0xffff);
            status_dw(cid, granted | (granted << 16))
        }
        0x0f => {
            controller.set_kato(value);
            status(cid, SUCCESS)
        }
        0x0b | 0x06 | 0x81 => status(cid, SUCCESS),
        _ => status(cid, FEATURE_FIXED),
    }
}

fn get_features(controller: &Controller, cid: u16, sqe: &[u8; 64]) -> Step {
    let fid = (u32_at(sqe, 40) & 0xff) as u8;
    match fid {
        0x07 if !controller.discovery => {
            let n = controller.queue_count_zero_based();
            status_dw(cid, n | (n << 16))
        }
        0x0f => status_dw(cid, controller.kato()),
        0x06 if !controller.discovery => status_dw(cid, 1),
        0x0b => status_dw(cid, 0),
        _ => status(cid, INVALID_FIELD),
    }
}

fn io_cmd(
    controller: &Controller,
    cid: u16,
    sqe: &[u8; 64],
    data: AlignedBuf,
    pendings: &mut [Option<Pending>],
) -> Result<Step, ExecError> {
    let mut data = OwnedWriteBuf(data);
    let nsid = u32_at(sqe, 4);
    match sqe[0] {
        0x00 => {
            if nsid != 1 && nsid != 0xffff_ffff {
                return Ok(status(cid, INVALID_NS));
            }
            Ok(run_flush(controller, cid))
        }
        0x01 | 0x02 | 0x08 => {
            if nsid != 1 {
                return Ok(status(cid, INVALID_NS));
            }
            match sqe[0] {
                0x01 => write_cmd(controller, cid, sqe, data.take(), pendings),
                0x02 => read_cmd(controller, cid, sqe),
                _ => write_zeroes(controller, cid, sqe),
            }
        }
        _ => Ok(status(cid, INVALID_OPCODE)),
    }
}

fn read_cmd(controller: &Controller, cid: u16, sqe: &[u8; 64]) -> Result<Step, ExecError> {
    let (offset, len) = match xfer(controller, sqe) {
        Ok(v) => v,
        Err(status) => return Ok(status_code(cid, status)),
    };
    if sgl_len(sqe) != len {
        return Ok(status(cid, SGL_LEN));
    }
    Ok(read_at(controller, cid, offset, len))
}

fn read_at(controller: &Controller, cid: u16, offset: u64, len: u32) -> Step {
    let started = observe::metrics_enabled().then(Instant::now);
    let mut buf = take_response_buf(len as usize);
    let record = |errno| {
        if let Some(t0) = started {
            observe::record_frontend(
                "nvme",
                controller.session().volume_stats(),
                0,
                offset,
                len,
                t0.elapsed(),
                errno,
            );
        }
    };
    match controller
        .session()
        .pread_for_reply(&mut buf, offset, IoFlags::default())
    {
        Ok(cache) => {
            record(0);
            Step::Response {
                cid,
                dw0: 0,
                dw1: 0,
                status: SUCCESS,
                data: buf,
                cache,
            }
        }
        Err(err) => {
            recycle_response_buf(buf);
            match err.throttle_wait() {
                Some(wait) => Step::Wait {
                    wait,
                    job: IoJob::Read { cid, offset, len },
                },
                None => {
                    record(err.errno);
                    status(cid, nvme_status(&err))
                }
            }
        }
    }
}

fn take_response_buf(len: usize) -> Vec<u8> {
    if len == 0 {
        return Vec::new();
    }
    let cached = RESPONSE_BUF.with(|slot| {
        let mut cached = slot.borrow_mut();
        if len <= cached.capacity() {
            Some(std::mem::take(&mut *cached))
        } else {
            None
        }
    });
    let mut buf = cached.unwrap_or_else(|| Vec::with_capacity(len));
    buf.clear();
    buf.resize(len, 0);
    buf
}

/// Return a response buffer once its bytes have been sent or copied into a frame.
pub(super) fn recycle_response_buf(buf: Vec<u8>) {
    if buf.capacity() == 0 || buf.capacity() > BUF_SHRINK_THRESHOLD {
        return;
    }
    RESPONSE_BUF.with(|slot| {
        let mut cached = slot.borrow_mut();
        if buf.capacity() >= cached.capacity() {
            *cached = buf;
        }
    });
}

/// Take the worker's cached write/receive `AlignedBuf` without allocating.
pub(super) fn take_cached_write_buf() -> AlignedBuf {
    WRITE_BUF.with(|slot| slot.replace(AlignedBuf::empty()))
}

/// Return a write/receive `AlignedBuf` to the worker thread if within the shrink cap.
pub(super) fn recycle_write_buf(buf: AlignedBuf) {
    if buf.capacity() == 0 || buf.capacity() > BUF_SHRINK_THRESHOLD {
        return;
    }
    WRITE_BUF.with(|slot| {
        let mut cached = slot.borrow_mut();
        if buf.capacity() >= cached.capacity() {
            *cached = buf;
        }
    });
}

fn take_write_buf(len: usize) -> Option<AlignedBuf> {
    if len == 0 {
        return Some(AlignedBuf::empty());
    }
    let cached = WRITE_BUF.with(|slot| {
        let mut cached = slot.borrow_mut();
        if len <= cached.capacity() {
            Some(std::mem::replace(&mut *cached, AlignedBuf::empty()))
        } else {
            None
        }
    });
    match cached {
        Some(mut buf) => {
            // Both capsule and H2C writes must fill all bytes before finish_write.
            buf.resize(len, 0);
            Some(buf)
        }
        None => AlignedBuf::try_new(len),
    }
}

fn write_cmd(
    controller: &Controller,
    cid: u16,
    sqe: &[u8; 64],
    data: AlignedBuf,
    pendings: &mut [Option<Pending>],
) -> Result<Step, ExecError> {
    let mut data = OwnedWriteBuf(data);
    if !controller.writable {
        return Ok(status(cid, READ_ONLY));
    }
    let (offset, len) = match xfer(controller, sqe) {
        Ok(v) => v,
        Err(code) => return Ok(status_code(cid, code)),
    };
    if sgl_len(sqe) != len {
        return Ok(status(cid, SGL_LEN));
    }
    let fua = u32_at(sqe, 48) & (1 << 30) != 0;
    match sgl_type(sqe) {
        SGL_IN_CAPSULE | SGL_DATA_OFFSET => {
            if data.len() != len as usize {
                return Ok(status(cid, SGL_LEN));
            }
            Ok(finish_write(
                controller,
                Pending {
                    cid,
                    offset,
                    len,
                    fua,
                    filled: len,
                    buf: data.take(),
                },
            ))
        }
        SGL_TRANSPORT => {
            if !data.is_empty() || len > controller.max_transfer as u32 {
                return Ok(status(cid, INVALID_FIELD));
            }
            let Some(ttag) = pendings.iter().position(|slot| slot.is_none()) else {
                return Ok(status(cid, INTERNAL));
            };
            pendings[ttag] = Some(Pending {
                cid,
                offset,
                len,
                fua,
                filled: 0,
                buf: AlignedBuf::empty(),
            });
            Ok(Step::R2t {
                cid,
                ttag: ttag as u16,
                offset: 0,
                length: len,
            })
        }
        _ => Ok(status(cid, INVALID_FIELD)),
    }
}

fn write_zeroes(controller: &Controller, cid: u16, sqe: &[u8; 64]) -> Result<Step, ExecError> {
    if !controller.writable {
        return Ok(status(cid, READ_ONLY));
    }
    let (offset, len) = match xfer(controller, sqe) {
        Ok(v) => v,
        Err(code) => return Ok(status_code(cid, code)),
    };
    let fua = u32_at(sqe, 48) & (1 << 30) != 0;
    Ok(run_zero(controller, cid, offset, len, fua))
}

fn run_flush(controller: &Controller, cid: u16) -> Step {
    let started = observe::metrics_enabled().then(Instant::now);
    let result = controller.session().flush();
    let errno = result.as_ref().err().map(|e| e.errno).unwrap_or(0);
    let step = map_io(cid, result, || IoJob::Flush { cid });
    if let Some(t0) = started {
        if !matches!(step, Step::Wait { .. }) {
            observe::record_frontend(
                "nvme",
                controller.session().volume_stats(),
                2,
                0,
                0,
                t0.elapsed(),
                errno,
            );
        }
    }
    step
}

fn run_zero(controller: &Controller, cid: u16, offset: u64, len: u32, fua: bool) -> Step {
    let started = observe::metrics_enabled().then(Instant::now);
    let mut flags = IoFlags::default();
    if fua {
        flags.insert(IoFlags::FUA);
    }
    let result = controller.session().write_zeroes(offset, len, flags);
    let errno = result.as_ref().err().map(|e| e.errno).unwrap_or(0);
    let step = map_io(cid, result, || IoJob::Zero {
        cid,
        offset,
        len,
        fua,
    });
    if let Some(t0) = started {
        if !matches!(step, Step::Wait { .. }) {
            observe::record_frontend(
                "nvme",
                controller.session().volume_stats(),
                3,
                offset,
                len,
                t0.elapsed(),
                errno,
            );
        }
    }
    step
}

fn finish_write(controller: &Controller, pending: Pending) -> Step {
    let started = observe::metrics_enabled().then(Instant::now);
    let mut flags = IoFlags::default();
    if pending.fua {
        flags.insert(IoFlags::FUA);
    }
    let cid = pending.cid;
    let offset = pending.offset;
    let len = pending.len;
    let result = controller
        .session()
        .pwrite(&pending.buf, pending.offset, flags);
    if result.is_ok() {
        if let Some(t0) = started {
            observe::record_frontend(
                "nvme",
                controller.session().volume_stats(),
                1,
                offset,
                len,
                t0.elapsed(),
                0,
            );
        }
        recycle_write_buf(pending.buf);
        status(cid, SUCCESS)
    } else {
        let errno = result.as_ref().err().map(|e| e.errno).unwrap_or(0);
        // A rate-limited operation retains its own buffer across retries.
        let step = map_io(cid, result, || IoJob::Write(pending));
        if let Some(t0) = started {
            if !matches!(step, Step::Wait { .. }) {
                observe::record_frontend(
                    "nvme",
                    controller.session().volume_stats(),
                    1,
                    offset,
                    len,
                    t0.elapsed(),
                    errno,
                );
            }
        }
        step
    }
}

pub fn run_job(controller: &Controller, job: IoJob) -> Step {
    match job {
        IoJob::Read { cid, offset, len } => read_at(controller, cid, offset, len),
        IoJob::Write(pending) => finish_write(controller, pending),
        IoJob::Flush { cid } => run_flush(controller, cid),
        IoJob::Zero {
            cid,
            offset,
            len,
            fua,
        } => run_zero(controller, cid, offset, len, fua),
    }
}

fn xfer(controller: &Controller, sqe: &[u8; 64]) -> Result<(u64, u32), u16> {
    let slba = u64::from(u32_at(sqe, 40)) | (u64::from(u32_at(sqe, 44)) << 32);
    let nlb = (u32_at(sqe, 48) & 0xffff) + 1;
    let len = nlb << 9;
    if len == 0 || len > controller.max_transfer as u32 {
        return Err(INVALID_FIELD);
    }
    if slba
        .checked_add(u64::from(nlb))
        .is_none_or(|end| end > controller.blocks)
    {
        return Err(LBA_RANGE);
    }
    let Some(offset) = slba.checked_mul(LBA) else {
        return Err(LBA_RANGE);
    };
    Ok((offset, len))
}

fn id_controller(controller: &Controller) -> Vec<u8> {
    let mut id = take_response_buf(4096);
    ascii_pad(
        &mut id[4..24],
        if controller.discovery {
            "cubestor-disc"
        } else {
            "cubestor"
        },
    );
    ascii_pad(&mut id[24..64], "Cubestor Volume");
    ascii_pad(&mut id[64..72], "1.0");
    id[78..80].copy_from_slice(&controller.cntlid.to_le_bytes());
    id[80..84].copy_from_slice(&0x0001_0300u32.to_le_bytes());
    id[111] = if controller.discovery { 2 } else { 1 };
    id[320..322].copy_from_slice(&100u16.to_le_bytes());
    id[512] = 0x66;
    id[513] = 0x44;
    id[514..516].copy_from_slice(&128u16.to_le_bytes());
    if controller.discovery {
        nul(&mut id[768..1024], DISCOVERY_NQN);
    } else {
        id[516..520].copy_from_slice(&1u32.to_le_bytes());
        id[520..522].copy_from_slice(&(1u16 << 3).to_le_bytes());
        id[525] = 1;
        id[77] = (controller.max_transfer / 4096).trailing_zeros() as u8;
        id[536..540].copy_from_slice(&1u32.to_le_bytes());
        let ioccsz: u32 = (64 + 16 * 1024) / 16;
        id[1792..1796].copy_from_slice(&ioccsz.to_le_bytes());
        id[1796..1800].copy_from_slice(&1u32.to_le_bytes());
        nul(&mut id[768..1024], &controller.nqn);
    }
    id
}

fn id_namespace(controller: &Controller) -> Vec<u8> {
    let mut id = take_response_buf(4096);
    id[0..8].copy_from_slice(&controller.blocks.to_le_bytes());
    id[8..16].copy_from_slice(&controller.blocks.to_le_bytes());
    id[16..24].copy_from_slice(&controller.blocks.to_le_bytes());
    id[33] = 0x01;
    if !controller.writable {
        id[99] = 1;
    }
    let bytes = controller.blocks.saturating_mul(LBA);
    id[48..56].copy_from_slice(&bytes.to_le_bytes());
    id[130] = 9;
    id
}

fn ns_descriptor(export: &str) -> Vec<u8> {
    let mut desc = take_response_buf(4096);
    desc[0] = 3;
    desc[1] = 16;
    desc[4..20].copy_from_slice(&export_uuid(export));
    desc
}

fn discovery_log(target: &Target) -> Vec<u8> {
    let exports: Vec<String> = target
        .exports()
        .into_iter()
        .filter(|name| super::controller::nqn_for_export(name).is_some())
        .collect();
    let mut log = vec![0u8; 1024 * (1 + exports.len())];
    log[0..8].copy_from_slice(&1u64.to_le_bytes());
    log[8..16].copy_from_slice(&(exports.len() as u64).to_le_bytes());
    for (index, name) in exports.iter().enumerate() {
        let entry = 1024 + index * 1024;
        log[entry] = 3;
        log[entry + 1] = 1;
        log[entry + 2] = 2;
        log[entry + 6..entry + 8].copy_from_slice(&0xffffu16.to_le_bytes());
        log[entry + 8..entry + 10].copy_from_slice(&32u16.to_le_bytes());
        ascii_pad(&mut log[entry + 32..entry + 64], &target.trsvcid);
        let nqn = super::controller::nqn_for_export(name).expect("filtered");
        nul(&mut log[entry + 256..entry + 512], &nqn);
        ascii_pad(&mut log[entry + 512..entry + 768], &target.traddr);
    }
    log
}

fn export_uuid(name: &str) -> [u8; 16] {
    let mut hash = 0xcbf2_9ce4_8422_2325u64;
    for &byte in name.as_bytes() {
        hash ^= u64::from(byte);
        hash = hash.wrapping_mul(0x0000_0100_0000_01b3);
    }
    let mut uuid = [0u8; 16];
    uuid[..8].copy_from_slice(&hash.to_be_bytes());
    uuid[8] = 0x80;
    let tail = (name.len() as u32).to_be_bytes();
    uuid[12..16].copy_from_slice(&tail);
    uuid
}

impl Controller {
    fn session(&self) -> &dyn Session {
        self.session
            .as_deref()
            .expect("io command on a controller with a namespace")
    }
}

fn map_io(cid: u16, result: Result<(), Error>, job: impl FnOnce() -> IoJob) -> Step {
    match result {
        Ok(()) => status(cid, SUCCESS),
        Err(err) => match err.throttle_wait() {
            Some(wait) => Step::Wait { wait, job: job() },
            None => status(cid, nvme_status(&err)),
        },
    }
}

fn nvme_status(err: &Error) -> u16 {
    match err.errno {
        libc::EROFS | libc::EPERM | libc::EACCES => READ_ONLY,
        libc::ENOSPC | libc::EDQUOT => NS_NO_CAP,
        libc::EINVAL | libc::EOVERFLOW => INVALID_FIELD,
        libc::ENOTSUP => INVALID_OPCODE,
        _ => INTERNAL,
    }
}

fn status(cid: u16, status: u16) -> Step {
    status_code(cid, status)
}

fn status_code(cid: u16, status: u16) -> Step {
    Step::Response {
        cid,
        dw0: 0,
        dw1: 0,
        status,
        data: Vec::new(),
        cache: None,
    }
}

fn status_dw(cid: u16, dw0: u32) -> Step {
    Step::Response {
        cid,
        dw0,
        dw1: 0,
        status: SUCCESS,
        data: Vec::new(),
        cache: None,
    }
}

fn data_status(cid: u16, status: u16, data: Vec<u8>) -> Step {
    Step::Response {
        cid,
        dw0: 0,
        dw1: 0,
        status,
        data,
        cache: None,
    }
}

fn fit(mut buf: Vec<u8>, want: usize) -> Vec<u8> {
    if buf.len() == want {
        return buf;
    }
    buf.resize(want, 0);
    buf
}

fn sgl_len(sqe: &[u8]) -> u32 {
    u32_at(sqe, 32)
}

fn sgl_type(sqe: &[u8]) -> u8 {
    sqe[39]
}

fn u16_at(buf: &[u8], off: usize) -> u16 {
    u16::from_le_bytes([buf[off], buf[off + 1]])
}

fn u32_at(buf: &[u8], off: usize) -> u32 {
    u32::from_le_bytes(buf[off..off + 4].try_into().unwrap())
}

fn ascii_pad(dst: &mut [u8], src: &str) {
    dst.fill(b' ');
    let n = src.len().min(dst.len());
    dst[..n].copy_from_slice(&src.as_bytes()[..n]);
}

fn nul(dst: &mut [u8], src: &str) {
    dst.fill(0);
    let n = src.len().min(dst.len().saturating_sub(1));
    dst[..n].copy_from_slice(&src.as_bytes()[..n]);
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::backend::local::{self, LocalBackend};
    use crate::frontend::nvme::nqn_for_export;
    use crate::io_util::DIRECT_IO_ALIGN;

    fn aligned_from_slice(bytes: &[u8]) -> AlignedBuf {
        if bytes.is_empty() {
            return AlignedBuf::empty();
        }
        let mut buf = AlignedBuf::new(bytes.len());
        buf.copy_from_slice(bytes);
        buf
    }

    #[test]
    fn aligned_writes_reuse_completed_buffers_but_not_pending_payloads() {
        let dir = std::env::temp_dir().join(format!("cubestor-nvme-buf-{}", std::process::id()));
        std::fs::create_dir(&dir).unwrap();
        local::create(&dir, "vol", 65536, 0, 4096).unwrap();
        let backend = Arc::new(LocalBackend::open(&dir, false).unwrap());
        let target = Target::new(
            backend,
            false,
            1,
            super::super::wire::MAX_TRANSFER,
            "127.0.0.1:0".parse().unwrap(),
        );
        let mut connect = [0; 64];
        connect[0] = 0x7f;
        connect[4] = 1;
        connect[44] = 7;
        let mut data = [0; 1024];
        data[16..18].copy_from_slice(&u16::MAX.to_le_bytes());
        nul(&mut data[256..512], &nqn_for_export("vol").unwrap());
        let ctrl = target.connect(&connect, &data).queue.unwrap().controller;
        let mut slots = [None, None];
        let mut sqe = [0; 64];
        sqe[32..36].copy_from_slice(&4096u32.to_le_bytes());
        sqe[48] = 7;
        sqe[39] = SGL_IN_CAPSULE;
        assert!(matches!(
            write_cmd(&ctrl, 1, &sqe, aligned_from_slice(&[1; 4096]), &mut slots),
            Ok(Step::Response {
                status: SUCCESS,
                ..
            })
        ));
        let cached = WRITE_BUF.with(|s| s.borrow().as_ptr());
        sqe[39] = SGL_TRANSPORT;
        for tag in 0..2 {
            sqe[40] = (tag + 1) * 8;
            assert!(matches!(
                write_cmd(&ctrl, tag as u16 + 2, &sqe, AlignedBuf::empty(), &mut slots),
                Ok(Step::R2t { ttag, .. }) if ttag == tag as u16
            ));
            assert!(slots[tag as usize].as_ref().unwrap().buf.is_empty());
        }
        assert!(matches!(
            on_h2c(
                &ctrl,
                0,
                0,
                false,
                aligned_from_slice(&[2; 2048]),
                &mut slots
            ),
            Ok(Step::Idle)
        ));
        assert!(matches!(
            on_h2c(
                &ctrl,
                1,
                0,
                false,
                aligned_from_slice(&[3; 512]),
                &mut slots
            ),
            Ok(Step::Idle)
        ));
        for (tag, slot) in slots.iter().enumerate() {
            let ptr = slot.as_ref().unwrap().buf.as_ptr();
            assert_eq!(ptr as usize % DIRECT_IO_ALIGN, 0);
            assert_eq!(ptr == cached, tag == 0);
        }
        // An incomplete payload must not submit stale bytes from a prior write.
        assert!(matches!(
            on_h2c(
                &ctrl,
                1,
                512,
                true,
                aligned_from_slice(&[3; 512]),
                &mut slots
            ),
            Ok(Step::Response {
                status: DATA_XFER,
                ..
            })
        ));
        assert!(matches!(
            on_h2c(
                &ctrl,
                0,
                2048,
                true,
                aligned_from_slice(&[4; 2048]),
                &mut slots
            ),
            Ok(Step::Response {
                status: SUCCESS,
                ..
            })
        ));
        let mut actual = vec![0; 12288];
        ctrl.session()
            .pread(&mut actual, 0, IoFlags::default())
            .unwrap();
        assert_eq!(
            actual,
            [&[1; 4096][..], &[2; 2048], &[4; 2048], &[0; 4096]].concat()
        );
        target.detach_admin(&ctrl);
        drop(ctrl);
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn zero_copy_inline_and_single_h2c_writes_take_aligned_buf() {
        let dir =
            std::env::temp_dir().join(format!("cubestor-nvme-zerocopy-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir(&dir).unwrap();
        local::create(&dir, "vol", 65536, 0, 4096).unwrap();
        let backend = Arc::new(LocalBackend::open(&dir, false).unwrap());
        let target = Target::new(
            backend,
            false,
            1,
            super::super::wire::MAX_TRANSFER,
            "127.0.0.1:0".parse().unwrap(),
        );
        let mut connect = [0; 64];
        connect[0] = 0x7f;
        connect[4] = 1;
        connect[44] = 7;
        let mut data = [0; 1024];
        data[16..18].copy_from_slice(&u16::MAX.to_le_bytes());
        nul(&mut data[256..512], &nqn_for_export("vol").unwrap());
        let ctrl = target.connect(&connect, &data).queue.unwrap().controller;
        ctrl.property_set_cc(1);

        // Clear thread-local write buffer so pointer identity proves zero-copy handoff.
        let _ = take_cached_write_buf();

        let mut slots = [None, None];
        let mut sqe = [0; 64];
        sqe[0] = 0x01; // Write
        sqe[2..4].copy_from_slice(&1u16.to_le_bytes());
        sqe[4..8].copy_from_slice(&1u32.to_le_bytes());
        sqe[32..36].copy_from_slice(&4096u32.to_le_bytes());
        sqe[39] = SGL_IN_CAPSULE;
        sqe[48] = 7; // 8 LBAs = 4096 bytes

        let mut inline_buf = AlignedBuf::new(4096);
        inline_buf.fill(0xAA);
        let inline_ptr = inline_buf.as_ptr();
        assert!(matches!(
            io_capsule(&ctrl, &sqe, inline_buf, &mut slots),
            Ok(Step::Response {
                status: SUCCESS,
                ..
            })
        ));
        let cached_after_inline = WRITE_BUF.with(|s| s.borrow().as_ptr());
        assert_eq!(cached_after_inline, inline_ptr);

        // Single-chunk H2C write should also take ownership of the AlignedBuf directly.
        let _ = take_cached_write_buf();
        sqe[2..4].copy_from_slice(&2u16.to_le_bytes());
        sqe[39] = SGL_TRANSPORT;
        sqe[40] = 8; // LBA 8 -> offset 4096
        assert!(matches!(
            io_capsule(&ctrl, &sqe, AlignedBuf::empty(), &mut slots),
            Ok(Step::R2t { ttag: 0, .. })
        ));
        let mut h2c_buf = AlignedBuf::new(4096);
        h2c_buf.fill(0xBB);
        let h2c_ptr = h2c_buf.as_ptr();
        assert!(matches!(
            on_h2c(&ctrl, 0, 0, true, h2c_buf, &mut slots),
            Ok(Step::Response {
                status: SUCCESS,
                ..
            })
        ));
        let cached_after_h2c = WRITE_BUF.with(|s| s.borrow().as_ptr());
        assert_eq!(cached_after_h2c, h2c_ptr);

        // Multi-chunk H2C write via on_h2c preserves per-offset copy semantics.
        sqe[2..4].copy_from_slice(&3u16.to_le_bytes());
        sqe[40] = 16; // LBA 16 -> offset 8192
        assert!(matches!(
            io_capsule(&ctrl, &sqe, AlignedBuf::empty(), &mut slots),
            Ok(Step::R2t { ttag: 0, .. })
        ));
        let mut chunk1 = AlignedBuf::new(2048);
        chunk1.fill(0xCC);
        assert!(matches!(
            on_h2c(&ctrl, 0, 0, false, chunk1, &mut slots),
            Ok(Step::Idle)
        ));
        let mut chunk2 = AlignedBuf::new(2048);
        chunk2.fill(0xDD);
        assert!(matches!(
            on_h2c(&ctrl, 0, 2048, true, chunk2, &mut slots),
            Ok(Step::Response {
                status: SUCCESS,
                ..
            })
        ));

        let mut actual = vec![0u8; 12288];
        ctrl.session()
            .pread(&mut actual, 0, IoFlags::default())
            .unwrap();
        assert_eq!(
            actual,
            [
                &[0xAA; 4096][..],
                &[0xBB; 4096],
                &[0xCC; 2048],
                &[0xDD; 2048],
            ]
            .concat()
        );

        target.detach_admin(&ctrl);
        drop(ctrl);
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn thread_local_buffers_shrink_after_oversized_io() {
        // Reset thread-local slots.
        RESPONSE_BUF.with(|s| *s.borrow_mut() = Vec::new());
        WRITE_BUF.with(|s| *s.borrow_mut() = AlignedBuf::empty());

        // Oversized buffers (> BUF_SHRINK_THRESHOLD) must not be retained.
        let big_resp = take_response_buf(BUF_SHRINK_THRESHOLD + 64 * 1024);
        assert!(big_resp.capacity() > BUF_SHRINK_THRESHOLD);
        recycle_response_buf(big_resp);
        assert_eq!(RESPONSE_BUF.with(|s| s.borrow().capacity()), 0);

        let big_write = take_write_buf(BUF_SHRINK_THRESHOLD + 64 * 1024).unwrap();
        assert!(big_write.capacity() > BUF_SHRINK_THRESHOLD);
        recycle_write_buf(big_write);
        assert_eq!(WRITE_BUF.with(|s| s.borrow().capacity()), 0);

        // Buffers up to BUF_SHRINK_THRESHOLD (including 512 KiB / 1 MiB max_io_size)
        // are retained and reused, and an intervening oversized I/O does not evict
        // or inflate the cached buffer.
        let max_io = BUF_SHRINK_THRESHOLD;
        let normal_resp = take_response_buf(max_io);
        let resp_ptr = normal_resp.as_ptr();
        recycle_response_buf(normal_resp);
        assert_eq!(RESPONSE_BUF.with(|s| s.borrow().capacity()), max_io);

        let spike_resp = take_response_buf(BUF_SHRINK_THRESHOLD + 64 * 1024);
        recycle_response_buf(spike_resp);
        assert_eq!(RESPONSE_BUF.with(|s| s.borrow().capacity()), max_io);
        assert_eq!(RESPONSE_BUF.with(|s| s.borrow().as_ptr()), resp_ptr);

        let normal_write = take_write_buf(max_io).unwrap();
        let write_ptr = normal_write.as_ptr();
        recycle_write_buf(normal_write);
        assert_eq!(WRITE_BUF.with(|s| s.borrow().capacity()), max_io);

        let spike_write = take_write_buf(BUF_SHRINK_THRESHOLD + 64 * 1024).unwrap();
        recycle_write_buf(spike_write);
        assert_eq!(WRITE_BUF.with(|s| s.borrow().capacity()), max_io);
        assert_eq!(WRITE_BUF.with(|s| s.borrow().as_ptr()), write_ptr);
    }
}
