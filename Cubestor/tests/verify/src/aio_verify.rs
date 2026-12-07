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

//! Pure-Rust Linux native `libaio` verifier, page-signature checker, and continuous soak shadow verifier.

use std::ffi::CString;
use std::fs::{self, OpenOptions};
use std::io;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::path::Path;

use cubestor::backend::overlay::format::{
    chunk_data_begin, chunk_meta_begin, cubestor_block, cubestor_is_block, CubestorInfo,
    CUBESTOR_ABSENT, CUBESTOR_HEADER_SIZE, CUBESTOR_ZERO,
};
use cubestor::io_util::{pread_block, pread_full, pwrite_full};

fn crc32_buf(data: &[u8]) -> u32 {
    let mut crc = 0xffff_ffffu32;
    for &b in data {
        crc ^= b as u32;
        for _ in 0..8 {
            let mask = (crc & 1).wrapping_neg();
            crc = (crc >> 1) ^ (0xedb8_8320 & mask);
        }
    }
    !crc
}

pub const BS: usize = 4096;
const PAGE_MAGIC: u64 = 0x4355_4245_4441_5441; // "CUBEDATA"

const IOCB_CMD_PREAD: u16 = 0;
const IOCB_CMD_PWRITE: u16 = 1;

type AioContext = libc::c_ulong;

#[repr(C)]
#[derive(Copy, Clone)]
struct IoEvent {
    data: u64,
    obj: u64,
    res: i64,
    res2: i64,
}

#[repr(C)]
#[derive(Copy, Clone)]
struct IoCb {
    aio_data: u64,
    aio_key: u32,
    aio_reserved1: u32,
    aio_lio_opcode: u16,
    aio_reqprio: i16,
    aio_fildes: u32,
    aio_buf: u64,
    aio_nbytes: u64,
    aio_offset: i64,
    aio_reserved2: u64,
    aio_flags: u32,
    aio_resfd: u32,
}

pub struct AlignedBuf {
    ptr: *mut u8,
    len: usize,
}

unsafe impl Send for AlignedBuf {}
unsafe impl Sync for AlignedBuf {}

impl AlignedBuf {
    pub fn new(len: usize) -> Result<Self, String> {
        let mut out: *mut libc::c_void = std::ptr::null_mut();
        let rc = unsafe { libc::posix_memalign(&mut out, BS, len.max(BS)) };
        if rc != 0 || out.is_null() {
            return Err(format!("posix_memalign({len}) failed: rc={rc}"));
        }
        unsafe { std::ptr::write_bytes(out as *mut u8, 0, len.max(BS)) };
        Ok(Self {
            ptr: out as *mut u8,
            len,
        })
    }

    pub fn as_slice(&self) -> &[u8] {
        unsafe { std::slice::from_raw_parts(self.ptr, self.len) }
    }

    pub fn as_mut_slice(&mut self) -> &mut [u8] {
        unsafe { std::slice::from_raw_parts_mut(self.ptr, self.len) }
    }
}

impl Drop for AlignedBuf {
    fn drop(&mut self) {
        if !self.ptr.is_null() {
            unsafe { libc::free(self.ptr as *mut libc::c_void) };
        }
    }
}

/// Stamp a 4096-byte page with `(PAGE_MAGIC, offset, pass, crc32)` + deterministic payload.
pub fn stamp_page(page: &mut [u8], offset: u64, pass: u32) {
    assert_eq!(page.len(), BS);
    page[0..8].copy_from_slice(&PAGE_MAGIC.to_le_bytes());
    page[8..16].copy_from_slice(&offset.to_le_bytes());
    page[16..20].copy_from_slice(&pass.to_le_bytes());
    page[20..24].fill(0);
    let page_no = offset / (BS as u64);
    for (i, b) in page[24..].iter_mut().enumerate() {
        *b = (page_no
            .wrapping_mul(131)
            .wrapping_add((i + 24) as u64)
            .wrapping_add(pass as u64 * 17)) as u8;
    }
    let crc = crc32_buf(&page[24..]);
    page[20..24].copy_from_slice(&crc.to_le_bytes());
}

pub fn check_stamped_page(page: &[u8], offset: u64, pass: u32) -> Result<(), String> {
    if page.len() != BS {
        return Err(format!("bad page slice len {}", page.len()));
    }
    let magic = u64::from_le_bytes(page[0..8].try_into().unwrap());
    let got_off = u64::from_le_bytes(page[8..16].try_into().unwrap());
    let got_pass = u32::from_le_bytes(page[16..20].try_into().unwrap());
    let got_crc = u32::from_le_bytes(page[20..24].try_into().unwrap());
    let want_crc = crc32_buf(&page[24..]);
    if magic != PAGE_MAGIC || got_off != offset || got_pass != pass || got_crc != want_crc {
        return Err(format!(
            "page mismatch at offset {offset} (page {}): want pass={pass}, got magic={magic:#x} off={got_off} pass={got_pass} crc={got_crc:#x}/{want_crc:#x}",
            offset / BS as u64
        ));
    }
    Ok(())
}

pub fn try_drop_caches() -> bool {
    unsafe { libc::sync() };
    if let Ok(mut f) = OpenOptions::new()
        .write(true)
        .open("/proc/sys/vm/drop_caches")
    {
        use std::io::Write;
        f.write_all(b"3\n").is_ok()
    } else {
        false
    }
}

struct AioSlot {
    cb: Box<IoCb>,
    buf: AlignedBuf,
    offset: u64,
    pass: u32,
    is_write: bool,
}

struct LinuxAio {
    ctx: AioContext,
}

impl LinuxAio {
    fn new(maxevents: u32) -> Result<Self, String> {
        assert_eq!(std::mem::size_of::<IoCb>(), 64);
        assert_eq!(std::mem::size_of::<IoEvent>(), 32);
        let mut ctx: AioContext = 0;
        let rc = unsafe { libc::syscall(libc::SYS_io_setup, maxevents as libc::c_uint, &mut ctx) };
        if rc < 0 {
            return Err(format!(
                "SYS_io_setup({maxevents}): {}",
                io::Error::last_os_error()
            ));
        }
        Ok(Self { ctx })
    }

    fn submit_one(&self, cb: &mut IoCb) -> Result<(), String> {
        let mut ptr: *mut IoCb = cb as *mut IoCb;
        loop {
            let rc = unsafe {
                libc::syscall(
                    libc::SYS_io_submit,
                    self.ctx,
                    1 as libc::c_long,
                    &mut ptr as *mut *mut IoCb,
                )
            };
            if rc == 1 {
                return Ok(());
            }
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(format!("SYS_io_submit: {err} (rc={rc})"));
        }
    }

    fn reap_one(&self) -> Result<IoEvent, String> {
        let mut ev = IoEvent {
            data: 0,
            obj: 0,
            res: 0,
            res2: 0,
        };
        loop {
            let rc = unsafe {
                libc::syscall(
                    libc::SYS_io_getevents,
                    self.ctx,
                    1 as libc::c_long,
                    1 as libc::c_long,
                    &mut ev as *mut IoEvent,
                    std::ptr::null::<libc::timespec>(),
                )
            };
            if rc == 1 {
                return Ok(ev);
            }
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(format!("SYS_io_getevents: {err} (rc={rc})"));
        }
    }
}

impl Drop for LinuxAio {
    fn drop(&mut self) {
        if self.ctx != 0 {
            unsafe {
                let _ = libc::syscall(libc::SYS_io_destroy, self.ctx);
            }
        }
    }
}

fn open_block_or_file(path: &Path, writable: bool, direct: bool) -> Result<OwnedFd, String> {
    let cpath = CString::new(path.as_os_str().as_encoded_bytes()).map_err(|e| e.to_string())?;
    let mut flags = if writable {
        libc::O_RDWR
    } else {
        libc::O_RDONLY
    } | libc::O_CLOEXEC;
    if direct {
        flags |= libc::O_DIRECT;
    }
    let fd = unsafe { libc::open(cpath.as_ptr(), flags, 0o600) };
    if fd < 0 {
        return Err(format!(
            "open {} (direct={direct}): {}",
            path.display(),
            io::Error::last_os_error()
        ));
    }
    Ok(unsafe { OwnedFd::from_raw_fd(fd) })
}

fn run_aio_pass(
    fd: RawFd,
    page_order: &[u64],
    pass: u32,
    is_write: bool,
    depth: usize,
) -> Result<(), String> {
    let aio = LinuxAio::new((depth * 2) as u32)?;
    let mut slots: Vec<AioSlot> = (0..depth)
        .map(|i| {
            Ok(AioSlot {
                cb: Box::new(IoCb {
                    aio_data: i as u64,
                    aio_key: 0,
                    aio_reserved1: 0,
                    aio_lio_opcode: 0,
                    aio_reqprio: 0,
                    aio_fildes: fd as u32,
                    aio_buf: 0,
                    aio_nbytes: BS as u64,
                    aio_offset: 0,
                    aio_reserved2: 0,
                    aio_flags: 0,
                    aio_resfd: 0,
                }),
                buf: AlignedBuf::new(BS)?,
                offset: 0,
                pass,
                is_write,
            })
        })
        .collect::<Result<Vec<_>, String>>()?;

    let mut free_ids: Vec<usize> = (0..depth).rev().collect();
    let mut inflight = 0usize;

    let complete_one = |aio: &LinuxAio,
                        slots: &mut [AioSlot],
                        free_ids: &mut Vec<usize>,
                        inflight: &mut usize|
     -> Result<(), String> {
        let ev = aio.reap_one()?;
        let idx = ev.data as usize;
        let slot = &mut slots[idx];
        if ev.res != BS as i64 {
            return Err(format!(
                "libaio {} at offset {} returned {}",
                if slot.is_write { "write" } else { "read" },
                slot.offset,
                ev.res
            ));
        }
        if !slot.is_write {
            check_stamped_page(slot.buf.as_slice(), slot.offset, slot.pass)?;
        }
        *inflight -= 1;
        free_ids.push(idx);
        Ok(())
    };

    for &page_no in page_order {
        if free_ids.is_empty() {
            complete_one(&aio, &mut slots, &mut free_ids, &mut inflight)?;
        }
        let idx = free_ids.pop().unwrap();
        let offset = page_no * (BS as u64);
        let slot = &mut slots[idx];
        slot.offset = offset;
        slot.pass = pass;
        slot.is_write = is_write;
        if is_write {
            stamp_page(slot.buf.as_mut_slice(), offset, pass);
        } else {
            slot.buf.as_mut_slice().fill(0);
        }
        slot.cb.aio_data = idx as u64;
        slot.cb.aio_fildes = fd as u32;
        slot.cb.aio_lio_opcode = if is_write {
            IOCB_CMD_PWRITE
        } else {
            IOCB_CMD_PREAD
        };
        slot.cb.aio_buf = slot.buf.as_mut_slice().as_mut_ptr() as u64;
        slot.cb.aio_nbytes = BS as u64;
        slot.cb.aio_offset = offset as i64;
        aio.submit_one(&mut slot.cb)?;
        inflight += 1;
    }

    while inflight > 0 {
        complete_one(&aio, &mut slots, &mut free_ids, &mut inflight)?;
    }

    if is_write {
        unsafe {
            let _ = libc::fsync(fd);
        }
    }
    Ok(())
}

fn permuted_order(npages: u64, seed: u64) -> Vec<u64> {
    let mut v: Vec<u64> = (0..npages).collect();
    let mut state = seed ^ 0x9e37_79b9_7f4a_7c15;
    for i in (1..v.len()).rev() {
        state ^= state >> 12;
        state ^= state << 25;
        state ^= state >> 27;
        let rnd = state.wrapping_mul(0x2545_f491_4f6c_dd1d);
        let j = (rnd as usize) % (i + 1);
        v.swap(i, j);
    }
    v
}

/// Full two-pass `libaio` (`O_DIRECT` optional) data integrity check:
/// 1) Sequential write pass 1 -> read back -> drop_caches -> read back
/// 2) Random write pass 2 -> read back -> drop_caches -> read back
pub fn verify_device_libaio(
    path: &Path,
    size: u64,
    direct: bool,
    depth: usize,
    drop_cache: bool,
) -> Result<(), String> {
    if size == 0 || size % (BS as u64) != 0 {
        return Err(format!("size {size} must be a non-zero multiple of 4096"));
    }
    let npages = size / (BS as u64);
    let seq: Vec<u64> = (0..npages).collect();
    let rnd = permuted_order(npages, 0xC0BE_5702);

    let fd = open_block_or_file(path, true, direct)?;
    run_aio_pass(fd.as_raw_fd(), &seq, 1, true, depth)?;
    run_aio_pass(fd.as_raw_fd(), &seq, 1, false, depth)?;
    if drop_cache {
        let _ = try_drop_caches();
        run_aio_pass(fd.as_raw_fd(), &rnd, 1, false, depth)?;
    }

    run_aio_pass(fd.as_raw_fd(), &rnd, 2, true, depth)?;
    run_aio_pass(fd.as_raw_fd(), &seq, 2, false, depth)?;
    if drop_cache {
        let _ = try_drop_caches();
        run_aio_pass(fd.as_raw_fd(), &rnd, 2, false, depth)?;
    }
    Ok(())
}

/// Read-only `libaio` pass verifying all pages equal `expect_pass`.
pub fn verify_device_readonly_libaio(
    path: &Path,
    size: u64,
    direct: bool,
    expect_pass: u32,
    depth: usize,
) -> Result<(), String> {
    let npages = size / (BS as u64);
    let seq: Vec<u64> = (0..npages).collect();
    let fd = open_block_or_file(path, false, direct)?;
    run_aio_pass(fd.as_raw_fd(), &seq, expect_pass, false, depth)
}

/// Inspect an on-disk overlay v1 file directly (bypassing `cubestord`) and verify every logical page.
pub fn verify_overlay_image_all(path: &Path, expect_pass: Option<u32>) -> Result<(), String> {
    let f = fs::File::open(path).map_err(|e| format!("open {}: {e}", path.display()))?;
    let fd = f.as_raw_fd();
    let mut raw_hdr = [0u8; CUBESTOR_HEADER_SIZE];
    pread_full(fd, &mut raw_hdr, 0).map_err(|e| format!("read header: {e}"))?;
    let info = CubestorInfo::load(&raw_hdr).map_err(|e| format!("bad header: {e}"))?;

    let mut page = [0u8; BS];
    let entries = info.virtual_size / u64::from(info.block_size);
    for i in 0..entries {
        let chunk = (i / u64::from(info.chunk_blocks)) as u32;
        let local = (i % u64::from(info.chunk_blocks)) as u32;
        let mut raw_ent = [0u8; 4];
        let map_off = chunk_meta_begin(
            info.chunk_meta_offset,
            info.chunk_meta_bytes,
            info.chunk_blocks,
            info.block_size,
            chunk,
        ) + u64::from(local) * 4;
        pread_full(fd, &mut raw_ent, map_off).map_err(|e| format!("read map: {e}"))?;
        let ent = u32::from_ne_bytes(raw_ent);
        match expect_pass {
            None => {
                if ent != CUBESTOR_ABSENT && ent != CUBESTOR_ZERO {
                    return Err(format!("expected empty image, page {i} has ent={ent:#x}"));
                }
            }
            Some(pass) => {
                if !cubestor_is_block(ent) {
                    return Err(format!("page {i} missing data block: ent={ent:#x}"));
                }
                let blk = cubestor_block(ent);
                let data_begin = chunk_data_begin(
                    info.chunk_meta_offset,
                    info.chunk_meta_bytes,
                    info.chunk_blocks,
                    info.block_size,
                    chunk,
                );
                pread_block(fd, data_begin, blk, info.block_size, &mut page)
                    .map_err(|e| format!("read blk {blk}: {e}"))?;
                check_stamped_page(&page, i * info.block_size as u64, pass)?;
            }
        }
    }
    Ok(())
}

#[derive(Copy, Clone, Debug)]
enum PageState {
    Zero,
    Stamped(u32),
}

/// Stateful page-by-page random I/O + write-zeroes + readback shadow verifier for `soak` testing.
pub struct ShadowVerifier {
    size: u64,
    npages: usize,
    states: Vec<PageState>,
    rng: u64,
    next_gen: u32,
}

impl ShadowVerifier {
    pub fn new(size: u64, seed: u64) -> Self {
        let npages = (size / BS as u64) as usize;
        Self {
            size,
            npages,
            states: vec![PageState::Zero; npages],
            rng: seed ^ 0x517c_c1b7_2722_0a95,
            next_gen: 10,
        }
    }

    fn rand_u64(&mut self) -> u64 {
        self.rng ^= self.rng >> 12;
        self.rng ^= self.rng << 25;
        self.rng ^= self.rng >> 27;
        self.rng.wrapping_mul(0x2545_f491_4f6c_dd1d)
    }

    /// Execute `steps` mixed operations (`pwrite`, multi-page `pwrite`, `fallocate` zero/punch if supported,
    /// `fsync`, and random read verification) on `dev_path`, then verify a sample or full scan.
    pub fn run_round(
        &mut self,
        dev_path: &Path,
        steps: usize,
        full_scan_after: bool,
    ) -> Result<(), String> {
        let fd = open_block_or_file(dev_path, true, false)?;
        let raw_fd = fd.as_raw_fd();
        let mut buf = vec![0u8; BS * 4];

        for _ in 0..steps {
            let op = self.rand_u64() % 100;
            if op < 55 {
                // Single or multi-page stamped write (1..=4 pages)
                let count = ((self.rand_u64() % 4) + 1) as usize;
                let max_start = self.npages.saturating_sub(count);
                let start_pg = (self.rand_u64() as usize) % (max_start + 1);
                let gen = self.next_gen;
                self.next_gen = self.next_gen.wrapping_add(1).max(1);
                for k in 0..count {
                    let off = ((start_pg + k) * BS) as u64;
                    stamp_page(&mut buf[k * BS..(k + 1) * BS], off, gen);
                    self.states[start_pg + k] = PageState::Stamped(gen);
                }
                pwrite_full(raw_fd, &buf[..count * BS], (start_pg * BS) as u64)
                    .map_err(|e| format!("soak pwrite: {e}"))?;
            } else if op < 70 {
                // Explicit zero write
                let pg = (self.rand_u64() as usize) % self.npages;
                buf[..BS].fill(0);
                pwrite_full(raw_fd, &buf[..BS], (pg * BS) as u64)
                    .map_err(|e| format!("soak zero write: {e}"))?;
                self.states[pg] = PageState::Zero;
            } else if op < 75 {
                unsafe {
                    let _ = libc::fdatasync(raw_fd);
                }
            } else {
                // Immediate spot-read verification
                let pg = (self.rand_u64() as usize) % self.npages;
                self.verify_page_fd(raw_fd, pg, &mut buf[..BS])?;
            }
        }

        unsafe {
            let _ = libc::fsync(raw_fd);
        }

        if full_scan_after {
            for pg in 0..self.npages {
                self.verify_page_fd(raw_fd, pg, &mut buf[..BS])?;
            }
        }
        let _ = self.size;
        Ok(())
    }

    fn verify_page_fd(&self, fd: RawFd, pg: usize, page: &mut [u8]) -> Result<(), String> {
        let off = (pg * BS) as u64;
        pread_full(fd, page, off).map_err(|e| format!("soak pread page {pg}: {e}"))?;
        match self.states[pg] {
            PageState::Zero => {
                if let Some(pos) = page.iter().position(|&b| b != 0) {
                    return Err(format!(
                        "soak page {pg} (off {off}) expected all-zero, byte[{pos}]={:#x}",
                        page[pos]
                    ));
                }
                Ok(())
            }
            PageState::Stamped(gen) => check_stamped_page(page, off, gen),
        }
    }
}
