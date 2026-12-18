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

//! Linux ublk UAPI constants and `#[repr(C)]` structures (Linux 6.6+).

use std::mem::size_of;

pub const UBLK_CONTROL_DEV: &str = "/dev/ublk-control";
pub const UBLK_CHAR_DEV_PREFIX: &str = "/dev/ublkc";
pub const UBLK_BLOCK_DEV_PREFIX: &str = "/dev/ublkb";

const IOC_NRBITS: u32 = 8;
const IOC_TYPEBITS: u32 = 8;
const IOC_SIZEBITS: u32 = 14;
const IOC_NRSHIFT: u32 = 0;
const IOC_TYPESHIFT: u32 = IOC_NRSHIFT + IOC_NRBITS;
const IOC_SIZESHIFT: u32 = IOC_TYPESHIFT + IOC_TYPEBITS;
const IOC_DIRSHIFT: u32 = IOC_SIZESHIFT + IOC_SIZEBITS;
const IOC_WRITE: u32 = 1;
const IOC_READ: u32 = 2;

const fn ioc(dir: u32, ty: u8, nr: u8, size: usize) -> u32 {
    (dir << IOC_DIRSHIFT)
        | ((ty as u32) << IOC_TYPESHIFT)
        | ((nr as u32) << IOC_NRSHIFT)
        | ((size as u32) << IOC_SIZESHIFT)
}

const fn ior(ty: u8, nr: u8, size: usize) -> u32 {
    ioc(IOC_READ, ty, nr, size)
}

const fn iowr(ty: u8, nr: u8, size: usize) -> u32 {
    ioc(IOC_READ | IOC_WRITE, ty, nr, size)
}

// Control commands (ioctl-encoded, Linux 6.5+).
pub const UBLK_U_CMD_GET_QUEUE_AFFINITY: u32 = ior(b'u', 0x01, size_of::<UblkCtrlCmd>());
pub const UBLK_U_CMD_GET_DEV_INFO: u32 = ior(b'u', 0x02, size_of::<UblkCtrlCmd>());
pub const UBLK_U_CMD_ADD_DEV: u32 = iowr(b'u', 0x04, size_of::<UblkCtrlCmd>());
pub const UBLK_U_CMD_DEL_DEV: u32 = iowr(b'u', 0x05, size_of::<UblkCtrlCmd>());
pub const UBLK_U_CMD_START_DEV: u32 = iowr(b'u', 0x06, size_of::<UblkCtrlCmd>());
pub const UBLK_U_CMD_STOP_DEV: u32 = iowr(b'u', 0x07, size_of::<UblkCtrlCmd>());
pub const UBLK_U_CMD_SET_PARAMS: u32 = iowr(b'u', 0x08, size_of::<UblkCtrlCmd>());
pub const UBLK_U_CMD_GET_PARAMS: u32 = ior(b'u', 0x09, size_of::<UblkCtrlCmd>());
pub const UBLK_U_CMD_START_USER_RECOVERY: u32 = iowr(b'u', 0x10, size_of::<UblkCtrlCmd>());
pub const UBLK_U_CMD_END_USER_RECOVERY: u32 = iowr(b'u', 0x11, size_of::<UblkCtrlCmd>());
pub const UBLK_U_CMD_GET_DEV_INFO2: u32 = ior(b'u', 0x12, size_of::<UblkCtrlCmd>());
pub const UBLK_U_CMD_GET_FEATURES: u32 = ior(b'u', 0x13, size_of::<UblkCtrlCmd>());

// Data-path I/O commands (ioctl-encoded, Linux 6.5+).
pub const UBLK_U_IO_FETCH_REQ: u32 = iowr(b'u', 0x20, size_of::<UblkIoCmd>());
pub const UBLK_U_IO_COMMIT_AND_FETCH_REQ: u32 = iowr(b'u', 0x21, size_of::<UblkIoCmd>());

// Feature flags (`ublksrv_ctrl_dev_info.flags`).
pub const UBLK_F_SUPPORT_ZERO_COPY: u64 = 1 << 0;
pub const UBLK_F_URING_CMD_COMP_IN_TASK: u64 = 1 << 1;
pub const UBLK_F_NEED_GET_DATA: u64 = 1 << 2;
pub const UBLK_F_USER_RECOVERY: u64 = 1 << 3;
pub const UBLK_F_USER_RECOVERY_REISSUE: u64 = 1 << 4;
pub const UBLK_F_UNPRIVILEGED_DEV: u64 = 1 << 5;
pub const UBLK_F_CMD_IOCTL_ENCODE: u64 = 1 << 6;
pub const UBLK_F_USER_COPY: u64 = 1 << 7;

// Device states (`ublksrv_ctrl_dev_info.state`).
pub const UBLK_S_DEV_DEAD: u16 = 0;
pub const UBLK_S_DEV_LIVE: u16 = 1;
pub const UBLK_S_DEV_QUIESCED: u16 = 2;

// I/O command results delivered via CQE.
pub const UBLK_IO_RES_OK: i32 = 0;
pub const UBLK_IO_RES_ABORT: i32 = -libc::ENODEV;

// I/O opcodes in `ublksrv_io_desc.op_flags & 0xff`.
pub const UBLK_IO_OP_READ: u32 = 0;
pub const UBLK_IO_OP_WRITE: u32 = 1;
pub const UBLK_IO_OP_FLUSH: u32 = 2;
pub const UBLK_IO_OP_DISCARD: u32 = 3;
pub const UBLK_IO_OP_WRITE_SAME: u32 = 4;
pub const UBLK_IO_OP_WRITE_ZEROES: u32 = 5;

// I/O flags in `ublksrv_io_desc.op_flags`.
pub const UBLK_IO_F_FUA: u32 = 1 << 13;
pub const UBLK_IO_F_NOUNMAP: u32 = 1 << 15;

// Parameter types & attributes.
pub const UBLK_PARAM_TYPE_BASIC: u32 = 1 << 0;
pub const UBLK_PARAM_TYPE_DISCARD: u32 = 1 << 1;

pub const UBLK_ATTR_READ_ONLY: u32 = 1 << 0;
pub const UBLK_ATTR_VOLATILE_CACHE: u32 = 1 << 2;
pub const UBLK_ATTR_FUA: u32 = 1 << 3;

// Offsets and bit layout for `mmap` and `UBLK_F_USER_COPY`.
pub const UBLKSRV_CMD_BUF_OFFSET: u64 = 0;
pub const UBLKSRV_IO_BUF_OFFSET: u64 = 0x8000_0000;
pub const UBLK_MAX_QUEUE_DEPTH: usize = 4096;
pub const UBLK_IO_BUF_BITS: u32 = 25;
pub const UBLK_TAG_OFF: u32 = UBLK_IO_BUF_BITS;
pub const UBLK_TAG_BITS: u32 = 16;
pub const UBLK_QID_OFF: u32 = UBLK_TAG_OFF + UBLK_TAG_BITS;

#[repr(C)]
#[derive(Clone, Copy, Debug, Default)]
pub struct UblkCtrlCmd {
    pub dev_id: u32,
    pub queue_id: u16,
    pub len: u16,
    pub addr: u64,
    pub data: [u64; 1],
    pub dev_path_len: u16,
    pub pad: u16,
    pub reserved: u32,
}

#[repr(C)]
#[derive(Clone, Copy, Debug, Default)]
pub struct UblkCtrlDevInfo {
    pub nr_hw_queues: u16,
    pub queue_depth: u16,
    pub state: u16,
    pub pad0: u16,
    pub max_io_buf_bytes: u32,
    pub dev_id: u32,
    pub ublksrv_pid: i32,
    pub pad1: u32,
    pub flags: u64,
    pub ublksrv_flags: u64,
    pub owner_uid: u32,
    pub owner_gid: u32,
    pub reserved1: u64,
    pub reserved2: u64,
}

#[repr(C)]
#[derive(Clone, Copy, Debug, Default)]
pub struct UblkIoCmd {
    pub q_id: u16,
    pub tag: u16,
    pub result: i32,
    pub addr: u64,
}

#[repr(C)]
#[derive(Clone, Copy, Debug, Default)]
pub struct UblkIoDesc {
    pub op_flags: u32,
    pub nr_sectors: u32,
    pub start_sector: u64,
    pub addr: u64,
}

impl UblkIoDesc {
    #[inline]
    pub fn op(&self) -> u32 {
        self.op_flags & 0xff
    }

    #[inline]
    pub fn has_flag(&self, bit: u32) -> bool {
        (self.op_flags & bit) != 0
    }
}

#[repr(C)]
#[derive(Clone, Copy, Debug, Default)]
pub struct UblkParamBasic {
    pub attrs: u32,
    pub logical_bs_shift: u8,
    pub physical_bs_shift: u8,
    pub io_opt_shift: u8,
    pub io_min_shift: u8,
    pub max_sectors: u32,
    pub chunk_sectors: u32,
    pub dev_sectors: u64,
    pub virt_boundary_mask: u64,
}

#[repr(C)]
#[derive(Clone, Copy, Debug, Default)]
pub struct UblkParamDiscard {
    pub discard_alignment: u32,
    pub discard_granularity: u32,
    pub max_discard_sectors: u32,
    pub max_write_zeroes_sectors: u32,
    pub max_discard_segments: u16,
    pub reserved0: u16,
}

#[repr(C)]
#[derive(Clone, Copy, Debug, Default)]
pub struct UblkParamDevt {
    pub char_major: u32,
    pub char_minor: u32,
    pub disk_major: u32,
    pub disk_minor: u32,
}

#[repr(C)]
#[derive(Clone, Copy, Debug, Default)]
pub struct UblkParamZoned {
    pub max_open_zones: u32,
    pub max_active_zones: u32,
    pub max_zone_append_sectors: u32,
    pub reserved: [u8; 20],
}

#[repr(C)]
#[derive(Clone, Copy, Debug, Default)]
pub struct UblkParams {
    pub len: u32,
    pub types: u32,
    pub basic: UblkParamBasic,
    pub discard: UblkParamDiscard,
    pub devt: UblkParamDevt,
    pub zoned: UblkParamZoned,
}

#[inline]
pub fn page_size() -> usize {
    // SAFETY: `sysconf(_SC_PAGESIZE)` is a read-only POSIX query.
    let sz = unsafe { libc::sysconf(libc::_SC_PAGESIZE) };
    if sz <= 0 {
        4096
    } else {
        sz as usize
    }
}

#[inline]
fn round_up(val: usize, align: usize) -> usize {
    (val + align - 1) & !(align - 1)
}

/// Per-queue stride used by kernel `ublk_ch_mmap` to compute `q_id` from `vm_pgoff`.
#[inline]
pub fn max_cmd_buf_size() -> usize {
    round_up(UBLK_MAX_QUEUE_DEPTH * size_of::<UblkIoDesc>(), page_size())
}

/// Actual bytes to `mmap` for one queue's `ublksrv_io_desc` array.
#[inline]
pub fn cmd_buf_size(queue_depth: u16) -> usize {
    round_up(
        usize::from(queue_depth) * size_of::<UblkIoDesc>(),
        page_size(),
    )
}

/// File offset in `/dev/ublkcN` for `mmap` of queue `q_id`.
#[inline]
pub fn cmd_buf_mmap_offset(q_id: u16) -> i64 {
    (UBLKSRV_CMD_BUF_OFFSET + (u64::from(q_id) * max_cmd_buf_size() as u64)) as i64
}

/// File offset in `/dev/ublkcN` for `pread`/`pwrite` under `UBLK_F_USER_COPY`.
#[inline]
pub fn user_copy_offset(q_id: u16, tag: u16, buf_off: u32) -> i64 {
    (UBLKSRV_IO_BUF_OFFSET
        + (u64::from(q_id) << UBLK_QID_OFF)
        + (u64::from(tag) << UBLK_TAG_OFF)
        + u64::from(buf_off)) as i64
}

/// Pack a `UblkCtrlCmd` into an 80-byte `UringCmd80` payload.
#[inline]
pub fn ctrl_cmd_bytes(cmd: &UblkCtrlCmd) -> [u8; 80] {
    let mut out = [0u8; 80];
    // SAFETY: `UblkCtrlCmd` is `#[repr(C)]` with no padding invariants and size 32 <= 80.
    let src = unsafe {
        std::slice::from_raw_parts(
            (cmd as *const UblkCtrlCmd).cast::<u8>(),
            size_of::<UblkCtrlCmd>(),
        )
    };
    out[..src.len()].copy_from_slice(src);
    out
}

/// Pack a `UblkIoCmd` into a 16-byte `UringCmd16` payload.
#[inline]
pub fn io_cmd_bytes(cmd: &UblkIoCmd) -> [u8; 16] {
    let mut out = [0u8; 16];
    // SAFETY: `UblkIoCmd` is `#[repr(C)]` with size exactly 16 bytes.
    let src = unsafe {
        std::slice::from_raw_parts(
            (cmd as *const UblkIoCmd).cast::<u8>(),
            size_of::<UblkIoCmd>(),
        )
    };
    out.copy_from_slice(src);
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn uapi_struct_sizes_match_linux_6_6() {
        assert_eq!(size_of::<UblkCtrlCmd>(), 32);
        assert_eq!(size_of::<UblkCtrlDevInfo>(), 64);
        assert_eq!(size_of::<UblkIoCmd>(), 16);
        assert_eq!(size_of::<UblkIoDesc>(), 24);
        assert_eq!(size_of::<UblkParamBasic>(), 32);
        assert_eq!(size_of::<UblkParamDiscard>(), 20);
        assert_eq!(size_of::<UblkParamDevt>(), 16);
        assert_eq!(size_of::<UblkParamZoned>(), 32);
        assert_eq!(size_of::<UblkParams>(), 112);
    }

    #[test]
    fn uapi_offsets_match_kernel_encoding() {
        assert_eq!(UBLK_U_CMD_ADD_DEV, 0xc020_7504);
        assert_eq!(UBLK_U_CMD_GET_DEV_INFO, 0x8020_7502);
        assert_eq!(UBLK_U_CMD_GET_FEATURES, 0x8020_7513);
        assert_eq!(UBLK_U_IO_FETCH_REQ, 0xc010_7520);
        assert_eq!(UBLK_U_IO_COMMIT_AND_FETCH_REQ, 0xc010_7521);
        assert_eq!(
            user_copy_offset(3, 17, 4096),
            (0x8000_0000u64 + (3u64 << 41) + (17u64 << 25) + 4096u64) as i64
        );
    }
}
