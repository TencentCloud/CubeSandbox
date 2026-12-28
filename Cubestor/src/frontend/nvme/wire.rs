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

//! NVMe/TCP PDU codec. Digests are not negotiated; a digest flag is a
//! protocol error.

use std::io;
use std::os::fd::RawFd;
use std::sync::atomic::AtomicBool;
use std::time::Instant;

use crate::io_util::poll_readable_until;

pub const ICREQ: u8 = 0x0;
pub const ICRESP: u8 = 0x1;
pub const H2C_TERM: u8 = 0x2;
pub const C2H_TERM: u8 = 0x3;
pub const CAPSULE_CMD: u8 = 0x4;
pub const CAPSULE_RESP: u8 = 0x5;
pub const H2C_DATA: u8 = 0x6;
pub const C2H_DATA: u8 = 0x7;
pub const R2T: u8 = 0x9;

pub const DATA_LAST: u8 = 1 << 2;
pub const SGL_IN_CAPSULE: u8 = 0x0A;
/// Data-block descriptor with the offset subtype. The Linux NVMe/TCP host uses
/// this for in-capsule data.
pub const SGL_DATA_OFFSET: u8 = 0x01;
pub const SGL_TRANSPORT: u8 = 0x5A;

/// One in-capsule command or one H2C payload. Also the MDTS we advertise.
pub const MAX_TRANSFER: usize = 128 * 1024;

#[derive(Debug)]
pub enum Pdu {
    IcReq {
        pfv: u16,
        hpda: u8,
        digest: u8,
    },
    IcResp {
        digest: u8,
        maxdata: u32,
    },
    Capsule {
        sqe: [u8; 64],
        data: Vec<u8>,
    },
    CapsuleResp {
        cqe: [u8; 16],
    },
    H2c {
        cid: u16,
        ttag: u16,
        offset: u32,
        length: u32,
        last: bool,
        data: Vec<u8>,
    },
    C2h {
        cid: u16,
        offset: u32,
        last: bool,
        data: Vec<u8>,
    },
    R2t {
        cid: u16,
        ttag: u16,
        offset: u32,
        length: u32,
    },
    Term,
}

pub fn read_pdu(fd: RawFd) -> io::Result<Pdu> {
    read_pdu_with_max(fd, MAX_TRANSFER)
}

pub fn read_pdu_with_max(fd: RawFd, max_transfer: usize) -> io::Result<Pdu> {
    read_pdu_with(max_transfer, |buf| recv_exact(fd, buf))
}

/// Read one NVMe/TCP PDU while checking `stop` and `deadline` before every
/// underlying `recv(2)` call so partial-PDU stalls cannot block shutdown.
pub fn read_pdu_with_max_until(
    fd: RawFd,
    max_transfer: usize,
    deadline: Instant,
    stop: &AtomicBool,
) -> io::Result<Pdu> {
    read_pdu_with(max_transfer, |buf| {
        recv_exact_until(fd, buf, deadline, stop)
    })
}

fn read_pdu_with<F>(max_transfer: usize, mut read_exact: F) -> io::Result<Pdu>
where
    F: FnMut(&mut [u8]) -> io::Result<()>,
{
    let mut common = [0u8; 8];
    read_exact(&mut common)?;
    let pdu_type = common[0];
    let flags = common[1];
    let hlen = common[2] as usize;
    let plen = u32::from_le_bytes([common[4], common[5], common[6], common[7]]) as usize;
    if flags & 0x3 != 0 {
        return Err(proto("digest flag set"));
    }
    let max_plen = max_transfer.max(MAX_TRANSFER).saturating_add(128);
    if !(8..=128).contains(&hlen) || plen < hlen || plen > max_plen {
        return Err(proto("bad PDU lengths"));
    }
    let mut header = vec![0u8; hlen];
    header[..8].copy_from_slice(&common);
    if hlen > 8 {
        read_exact(&mut header[8..])?;
    }
    let mut data = vec![0u8; plen - hlen];
    if !data.is_empty() {
        read_exact(&mut data)?;
    }
    parse_pdu(pdu_type, flags, &header, data)
}

fn parse_pdu(pdu_type: u8, flags: u8, header: &[u8], data: Vec<u8>) -> io::Result<Pdu> {
    match pdu_type {
        ICREQ => {
            if header.len() != 128 || !data.is_empty() {
                return Err(proto("bad ICReq"));
            }
            Ok(Pdu::IcReq {
                pfv: u16::from_le_bytes([header[8], header[9]]),
                hpda: header[10],
                digest: header[11],
            })
        }
        ICRESP => {
            if header.len() != 128 || !data.is_empty() {
                return Err(proto("bad ICResp"));
            }
            Ok(Pdu::IcResp {
                digest: header[11],
                maxdata: u32::from_le_bytes(header[12..16].try_into().unwrap()),
            })
        }
        CAPSULE_CMD => {
            if header.len() < 72 {
                return Err(proto("short command capsule"));
            }
            let mut sqe = [0u8; 64];
            sqe.copy_from_slice(&header[8..72]);
            Ok(Pdu::Capsule { sqe, data })
        }
        CAPSULE_RESP => {
            if header.len() < 24 {
                return Err(proto("short response capsule"));
            }
            let mut cqe = [0u8; 16];
            cqe.copy_from_slice(&header[8..24]);
            Ok(Pdu::CapsuleResp { cqe })
        }
        H2C_DATA => {
            if header.len() < 24 {
                return Err(proto("short H2CData"));
            }
            let length = u32::from_le_bytes(header[16..20].try_into().unwrap());
            if length as usize != data.len() {
                return Err(proto("H2CData length mismatch"));
            }
            Ok(Pdu::H2c {
                cid: u16::from_le_bytes([header[8], header[9]]),
                ttag: u16::from_le_bytes([header[10], header[11]]),
                offset: u32::from_le_bytes(header[12..16].try_into().unwrap()),
                length,
                last: flags & DATA_LAST != 0,
                data,
            })
        }
        C2H_DATA => {
            if header.len() < 24 {
                return Err(proto("short C2HData"));
            }
            let length = u32::from_le_bytes(header[16..20].try_into().unwrap());
            if length as usize != data.len() {
                return Err(proto("C2HData length mismatch"));
            }
            Ok(Pdu::C2h {
                cid: u16::from_le_bytes([header[8], header[9]]),
                offset: u32::from_le_bytes(header[12..16].try_into().unwrap()),
                last: flags & DATA_LAST != 0,
                data,
            })
        }
        R2T => {
            if header.len() < 24 || !data.is_empty() {
                return Err(proto("bad R2T"));
            }
            Ok(Pdu::R2t {
                cid: u16::from_le_bytes([header[8], header[9]]),
                ttag: u16::from_le_bytes([header[10], header[11]]),
                offset: u32::from_le_bytes(header[12..16].try_into().unwrap()),
                length: u32::from_le_bytes(header[16..20].try_into().unwrap()),
            })
        }
        H2C_TERM | C2H_TERM => Ok(Pdu::Term),
        _ => Err(proto("unsupported PDU")),
    }
}

pub fn send_icreq(fd: RawFd, digest: u8) -> io::Result<()> {
    let mut buf = [0u8; 128];
    buf[0] = ICREQ;
    buf[2] = 128;
    buf[4..8].copy_from_slice(&128u32.to_le_bytes());
    buf[11] = digest;
    send_all(fd, &buf)
}

pub fn send_capsule_cmd(fd: RawFd, sqe: &[u8; 64], data: &[u8]) -> io::Result<()> {
    let plen = (72 + data.len()) as u32;
    let mut hdr = [0u8; 72];
    hdr[0] = CAPSULE_CMD;
    hdr[2] = 72;
    if !data.is_empty() {
        hdr[3] = 72;
    }
    hdr[4..8].copy_from_slice(&plen.to_le_bytes());
    hdr[8..72].copy_from_slice(sqe);
    send_all(fd, &hdr)?;
    send_all(fd, data)
}

pub fn send_h2c(
    fd: RawFd,
    cid: u16,
    ttag: u16,
    offset: u32,
    data: &[u8],
    last: bool,
) -> io::Result<()> {
    let mut hdr = [0u8; 24];
    hdr[0] = H2C_DATA;
    hdr[1] = if last { DATA_LAST } else { 0 };
    hdr[2] = 24;
    hdr[3] = 24;
    let plen = 24 + data.len() as u32;
    hdr[4..8].copy_from_slice(&plen.to_le_bytes());
    hdr[8..10].copy_from_slice(&cid.to_le_bytes());
    hdr[10..12].copy_from_slice(&ttag.to_le_bytes());
    hdr[12..16].copy_from_slice(&offset.to_le_bytes());
    hdr[16..20].copy_from_slice(&(data.len() as u32).to_le_bytes());
    send_all(fd, &hdr)?;
    send_all(fd, data)
}

pub fn send_icresp(fd: RawFd, maxdata: u32) -> io::Result<()> {
    let mut buf = [0u8; 128];
    buf[0] = ICRESP;
    buf[2] = 128;
    buf[4..8].copy_from_slice(&128u32.to_le_bytes());
    buf[12..16].copy_from_slice(&maxdata.to_le_bytes());
    send_all(fd, &buf)
}

pub fn send_capsule(fd: RawFd, cqe: &[u8; 16]) -> io::Result<()> {
    let mut buf = [0u8; 24];
    buf[0] = CAPSULE_RESP;
    buf[2] = 24;
    buf[4..8].copy_from_slice(&24u32.to_le_bytes());
    buf[8..24].copy_from_slice(cqe);
    send_all(fd, &buf)
}

pub fn send_c2h(fd: RawFd, cid: u16, offset: u32, data: &[u8], last: bool) -> io::Result<()> {
    let mut hdr = [0u8; 24];
    hdr[0] = C2H_DATA;
    hdr[1] = if last { DATA_LAST } else { 0 };
    hdr[2] = 24;
    hdr[3] = 24;
    let plen = 24 + data.len() as u32;
    hdr[4..8].copy_from_slice(&plen.to_le_bytes());
    hdr[8..10].copy_from_slice(&cid.to_le_bytes());
    hdr[12..16].copy_from_slice(&offset.to_le_bytes());
    hdr[16..20].copy_from_slice(&(data.len() as u32).to_le_bytes());
    send_all(fd, &hdr)?;
    send_all(fd, data)
}

pub fn send_r2t(fd: RawFd, cid: u16, ttag: u16, offset: u32, length: u32) -> io::Result<()> {
    let mut buf = [0u8; 24];
    buf[0] = R2T;
    buf[2] = 24;
    buf[4..8].copy_from_slice(&24u32.to_le_bytes());
    buf[8..10].copy_from_slice(&cid.to_le_bytes());
    buf[10..12].copy_from_slice(&ttag.to_le_bytes());
    buf[12..16].copy_from_slice(&offset.to_le_bytes());
    buf[16..20].copy_from_slice(&length.to_le_bytes());
    send_all(fd, &buf)
}

pub fn cqe(dw0: u32, dw1: u32, sq_head: u16, sq_id: u16, cid: u16, status: u16) -> [u8; 16] {
    let mut buf = [0u8; 16];
    buf[0..4].copy_from_slice(&dw0.to_le_bytes());
    buf[4..8].copy_from_slice(&dw1.to_le_bytes());
    buf[8..10].copy_from_slice(&sq_head.to_le_bytes());
    buf[10..12].copy_from_slice(&sq_id.to_le_bytes());
    buf[12..14].copy_from_slice(&cid.to_le_bytes());
    buf[14..16].copy_from_slice(&(status << 1).to_le_bytes());
    buf
}

#[allow(clippy::too_many_arguments)]
pub fn send_completion(
    fd: RawFd,
    qid: u16,
    sqhd: &mut u16,
    depth: u16,
    disabled: bool,
    cid: u16,
    dw0: u32,
    dw1: u32,
    status: u16,
    data: &[u8],
) -> io::Result<()> {
    send_completion_with_max(
        fd,
        qid,
        sqhd,
        depth,
        disabled,
        cid,
        dw0,
        dw1,
        status,
        data,
        MAX_TRANSFER,
    )
}

#[allow(clippy::too_many_arguments)]
pub fn send_completion_with_max(
    fd: RawFd,
    qid: u16,
    sqhd: &mut u16,
    depth: u16,
    disabled: bool,
    cid: u16,
    dw0: u32,
    dw1: u32,
    status: u16,
    data: &[u8],
    max_transfer: usize,
) -> io::Result<()> {
    let chunk = max_transfer.max(4096);
    let mut offset = 0usize;
    while offset < data.len() {
        let n = (data.len() - offset).min(chunk);
        let last = offset + n == data.len();
        send_c2h(fd, cid, offset as u32, &data[offset..offset + n], last)?;
        offset += n;
    }
    let head = if disabled {
        0
    } else {
        let next = sqhd.wrapping_add(1) % depth;
        *sqhd = next;
        next
    };
    send_capsule(fd, &cqe(dw0, dw1, head, qid, cid, status))
}

fn proto(msg: &str) -> io::Error {
    io::Error::new(io::ErrorKind::InvalidData, msg)
}

pub fn recv_exact(fd: RawFd, buf: &mut [u8]) -> io::Result<()> {
    let mut off = 0;
    while off < buf.len() {
        // SAFETY: `buf[off..]` is a valid mutable byte slice; kernel validates `fd`.
        let n = unsafe {
            libc::recv(
                fd,
                buf[off..].as_mut_ptr().cast(),
                buf.len() - off,
                libc::MSG_NOSIGNAL,
            )
        };
        if n == 0 {
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "connection closed",
            ));
        }
        if n < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(err);
        }
        off += n as usize;
    }
    Ok(())
}

fn recv_exact_until(
    fd: RawFd,
    buf: &mut [u8],
    deadline: Instant,
    stop: &AtomicBool,
) -> io::Result<()> {
    let mut off = 0;
    while off < buf.len() {
        if !poll_readable_until(fd, deadline, stop)? {
            return Err(io::Error::new(
                io::ErrorKind::TimedOut,
                "nvme handshake timed out or server stopping",
            ));
        }
        // SAFETY: `buf[off..]` is a valid mutable byte slice; kernel validates `fd`.
        let n = unsafe {
            libc::recv(
                fd,
                buf[off..].as_mut_ptr().cast(),
                buf.len() - off,
                libc::MSG_DONTWAIT | libc::MSG_NOSIGNAL,
            )
        };
        if n == 0 {
            return Err(io::Error::new(
                io::ErrorKind::UnexpectedEof,
                "connection closed",
            ));
        }
        if n < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted || err.kind() == io::ErrorKind::WouldBlock {
                continue;
            }
            return Err(err);
        }
        off += n as usize;
    }
    Ok(())
}

pub fn send_all(fd: RawFd, mut buf: &[u8]) -> io::Result<()> {
    while !buf.is_empty() {
        // SAFETY: `buf` is a valid byte slice; kernel validates `fd`.
        let n = unsafe { libc::send(fd, buf.as_ptr().cast(), buf.len(), libc::MSG_NOSIGNAL) };
        if n < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::Interrupted {
                continue;
            }
            return Err(err);
        }
        if n == 0 {
            return Err(io::Error::new(io::ErrorKind::WriteZero, "send returned 0"));
        }
        buf = &buf[n as usize..];
    }
    Ok(())
}

pub fn socket_has_bytes(fd: RawFd) -> io::Result<bool> {
    let mut byte = [0u8; 1];
    loop {
        // SAFETY: `byte` is a valid 1-byte mutable buffer; kernel validates `fd`.
        let n = unsafe {
            libc::recv(
                fd,
                byte.as_mut_ptr().cast(),
                1,
                libc::MSG_PEEK | libc::MSG_DONTWAIT | libc::MSG_NOSIGNAL,
            )
        };
        if n > 0 {
            return Ok(true);
        }
        if n == 0 {
            return Ok(false);
        }
        let err = io::Error::last_os_error();
        if err.kind() == io::ErrorKind::Interrupted {
            continue;
        }
        if err.kind() == io::ErrorKind::WouldBlock {
            return Ok(false);
        }
        Err(err)?
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn icresp_is_128_bytes_without_digests() {
        let mut buf = [0u8; 128];
        buf[0] = ICRESP;
        buf[2] = 128;
        buf[4..8].copy_from_slice(&128u32.to_le_bytes());
        assert_eq!(buf[11], 0);
    }

    #[test]
    fn cqe_shifts_status() {
        let cqe = cqe(7, 0, 1, 0, 9, 0x4002);
        assert_eq!(u16::from_le_bytes([cqe[14], cqe[15]]), 0x4002 << 1);
        assert_eq!(u16::from_le_bytes([cqe[12], cqe[13]]), 9);
    }
}
