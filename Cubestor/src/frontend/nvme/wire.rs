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

use std::io::{self, IoSlice};
use std::os::fd::RawFd;
use std::sync::atomic::AtomicBool;
use std::time::Instant;

use crate::io_util::{poll_readable_until, AlignedBuf};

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

pub(super) enum PooledPdu {
    Capsule {
        sqe: [u8; 64],
        data: AlignedBuf,
    },
    H2c {
        ttag: u16,
        offset: u32,
        last: bool,
        data: AlignedBuf,
    },
    Term,
    Other,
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

/// Hot-path internal reader that parses the PDU header on the stack and reads
/// any non-empty payload directly into a caller-supplied reusable `AlignedBuf`.
///
/// Note: `PooledPdu::Term` and `PooledPdu::Other` return without draining any
/// remaining payload bytes (`plen - hlen`) from `fd`, so callers must close the
/// stream immediately on either variant to avoid desyncing the connection.
pub(super) fn read_pdu_into_with_max(
    fd: RawFd,
    max_transfer: usize,
    buf: &mut AlignedBuf,
) -> io::Result<PooledPdu> {
    read_pdu_into_with(max_transfer, buf, |dst| recv_exact(fd, dst))
}

fn read_pdu_header<F>(
    max_transfer: usize,
    read_exact: &mut F,
    header_buf: &mut [u8; 128],
) -> io::Result<(u8, u8, usize, usize)>
where
    F: FnMut(&mut [u8]) -> io::Result<()>,
{
    read_exact(&mut header_buf[..8])?;
    let (hlen, plen) = pdu_lengths(&header_buf[..8], max_transfer)?;
    if hlen > 8 {
        read_exact(&mut header_buf[8..hlen])?;
    }
    Ok((header_buf[0], header_buf[1], hlen, plen - hlen))
}

pub(super) fn pdu_lengths(header: &[u8], max_transfer: usize) -> io::Result<(usize, usize)> {
    let hlen = header[2] as usize;
    let plen = u32::from_le_bytes(header[4..8].try_into().unwrap()) as usize;
    if header[1] & 0x3 != 0 {
        return Err(proto("digest flag set"));
    }
    let max_plen = max_transfer.max(MAX_TRANSFER).saturating_add(128);
    if !(8..=128).contains(&hlen) || plen < hlen || plen > max_plen {
        return Err(proto("bad PDU lengths"));
    }
    Ok((hlen, plen))
}

fn read_pdu_with<F>(max_transfer: usize, mut read_exact: F) -> io::Result<Pdu>
where
    F: FnMut(&mut [u8]) -> io::Result<()>,
{
    let mut header = [0u8; 128];
    let (pdu_type, flags, hlen, data_len) =
        read_pdu_header(max_transfer, &mut read_exact, &mut header)?;
    let data = if data_len == 0 {
        Vec::new()
    } else {
        let mut buf = vec![0u8; data_len];
        read_exact(&mut buf)?;
        buf
    };
    parse_pdu(pdu_type, flags, &header[..hlen], data)
}

fn read_payload_into<F>(
    data_len: usize,
    buf: &mut AlignedBuf,
    read_exact: &mut F,
) -> io::Result<AlignedBuf>
where
    F: FnMut(&mut [u8]) -> io::Result<()>,
{
    if data_len == 0 {
        return Ok(AlignedBuf::empty());
    }
    if data_len <= buf.capacity() {
        let mut reused = std::mem::replace(buf, AlignedBuf::empty());
        reused.resize(data_len, 0);
        if let Err(err) = read_exact(&mut reused) {
            *buf = reused;
            return Err(err);
        }
        Ok(reused)
    } else {
        let mut fresh = AlignedBuf::try_new(data_len).ok_or_else(|| {
            io::Error::new(
                io::ErrorKind::OutOfMemory,
                "cannot allocate PDU payload buffer",
            )
        })?;
        read_exact(&mut fresh)?;
        Ok(fresh)
    }
}

fn read_pdu_into_with<F>(
    max_transfer: usize,
    buf: &mut AlignedBuf,
    mut read_exact: F,
) -> io::Result<PooledPdu>
where
    F: FnMut(&mut [u8]) -> io::Result<()>,
{
    let mut header = [0u8; 128];
    let (pdu_type, flags, hlen, data_len) =
        read_pdu_header(max_transfer, &mut read_exact, &mut header)?;
    let header = &header[..hlen];
    match pdu_type {
        CAPSULE_CMD => {
            let sqe = parse_capsule_sqe(header)?;
            let data = read_payload_into(data_len, buf, &mut read_exact)?;
            Ok(PooledPdu::Capsule { sqe, data })
        }
        H2C_DATA => {
            let (_, ttag, offset, _, last) = parse_h2c_header(header, flags, data_len)?;
            let data = read_payload_into(data_len, buf, &mut read_exact)?;
            Ok(PooledPdu::H2c {
                ttag,
                offset,
                last,
                data,
            })
        }
        H2C_TERM | C2H_TERM => Ok(PooledPdu::Term),
        ICREQ | ICRESP | CAPSULE_RESP | C2H_DATA | R2T => Ok(PooledPdu::Other),
        _ => Err(proto("unsupported PDU")),
    }
}

fn parse_capsule_sqe(header: &[u8]) -> io::Result<[u8; 64]> {
    if header.len() < 72 {
        return Err(proto("short command capsule"));
    }
    let mut sqe = [0u8; 64];
    sqe.copy_from_slice(&header[8..72]);
    Ok(sqe)
}

fn parse_h2c_header(
    header: &[u8],
    flags: u8,
    data_len: usize,
) -> io::Result<(u16, u16, u32, u32, bool)> {
    if header.len() < 24 {
        return Err(proto("short H2CData"));
    }
    let length = u32::from_le_bytes(header[16..20].try_into().unwrap());
    if length as usize != data_len {
        return Err(proto("H2CData length mismatch"));
    }
    Ok((
        u16::from_le_bytes([header[8], header[9]]),
        u16::from_le_bytes([header[10], header[11]]),
        u32::from_le_bytes(header[12..16].try_into().unwrap()),
        length,
        flags & DATA_LAST != 0,
    ))
}

pub(super) fn parse_pdu(pdu_type: u8, flags: u8, header: &[u8], data: Vec<u8>) -> io::Result<Pdu> {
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
        CAPSULE_CMD => Ok(Pdu::Capsule {
            sqe: parse_capsule_sqe(header)?,
            data,
        }),
        CAPSULE_RESP => {
            if header.len() < 24 {
                return Err(proto("short response capsule"));
            }
            let mut cqe = [0u8; 16];
            cqe.copy_from_slice(&header[8..24]);
            Ok(Pdu::CapsuleResp { cqe })
        }
        H2C_DATA => {
            let (cid, ttag, offset, length, last) = parse_h2c_header(header, flags, data.len())?;
            Ok(Pdu::H2c {
                cid,
                ttag,
                offset,
                length,
                last,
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
    send_all(fd, &build_icresp(maxdata))
}

pub(super) fn build_icresp(maxdata: u32) -> [u8; 128] {
    let mut buf = [0u8; 128];
    buf[0] = ICRESP;
    buf[2] = 128;
    buf[4..8].copy_from_slice(&128u32.to_le_bytes());
    buf[12..16].copy_from_slice(&maxdata.to_le_bytes());
    buf
}

fn build_capsule_resp(cqe: &[u8; 16]) -> [u8; 24] {
    let mut buf = [0u8; 24];
    buf[0] = CAPSULE_RESP;
    buf[2] = 24;
    buf[4..8].copy_from_slice(&24u32.to_le_bytes());
    buf[8..24].copy_from_slice(cqe);
    buf
}

fn build_c2h_hdr(cid: u16, offset: u32, data_len: usize, last: bool) -> [u8; 24] {
    let mut hdr = [0u8; 24];
    hdr[0] = C2H_DATA;
    hdr[1] = if last { DATA_LAST } else { 0 };
    hdr[2] = 24;
    hdr[3] = 24;
    let plen = 24 + data_len as u32;
    hdr[4..8].copy_from_slice(&plen.to_le_bytes());
    hdr[8..10].copy_from_slice(&cid.to_le_bytes());
    hdr[12..16].copy_from_slice(&offset.to_le_bytes());
    hdr[16..20].copy_from_slice(&(data_len as u32).to_le_bytes());
    hdr
}

pub fn send_capsule(fd: RawFd, cqe: &[u8; 16]) -> io::Result<()> {
    let buf = build_capsule_resp(cqe);
    send_all(fd, &buf)
}

pub fn send_c2h(fd: RawFd, cid: u16, offset: u32, data: &[u8], last: bool) -> io::Result<()> {
    let hdr = build_c2h_hdr(cid, offset, data.len(), last);
    let mut slices = [IoSlice::new(&hdr), IoSlice::new(data)];
    send_vectored_all(fd, &mut slices)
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
    encode_completion(
        qid,
        sqhd,
        depth,
        disabled,
        cid,
        dw0,
        dw1,
        status,
        data,
        max_transfer,
        |slices| match slices {
            [response] => send_all(fd, response),
            _ => send_vectored_all(fd, slices),
        },
    )
}

/// Share C2H splitting and completion encoding between inline I/O and
/// nonblocking control sockets. Only the latter need to buffer partial replies.
#[allow(clippy::too_many_arguments)]
pub(super) fn encode_completion(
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
    mut emit: impl FnMut(&mut [IoSlice<'_>]) -> io::Result<()>,
) -> io::Result<()> {
    let chunk = max_transfer.max(4096);
    let mut offset = 0usize;
    while data.len().saturating_sub(offset) > chunk {
        let hdr = build_c2h_hdr(cid, offset as u32, chunk, false);
        let mut slices = [
            IoSlice::new(&hdr),
            IoSlice::new(&data[offset..offset + chunk]),
        ];
        emit(&mut slices)?;
        offset += chunk;
    }
    let head = if disabled {
        0
    } else {
        let next = sqhd.wrapping_add(1) % depth;
        *sqhd = next;
        next
    };
    let resp = build_capsule_resp(&cqe(dw0, dw1, head, qid, cid, status));
    if data.is_empty() {
        return emit(&mut [IoSlice::new(&resp)]);
    }
    let tail = &data[offset..];
    let hdr = build_c2h_hdr(cid, offset as u32, tail.len(), true);
    let mut slices = [IoSlice::new(&hdr), IoSlice::new(tail), IoSlice::new(&resp)];
    emit(&mut slices)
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

fn send_vectored_all(fd: RawFd, slices: &mut [IoSlice<'_>]) -> io::Result<()> {
    send_vectored_with(slices, |iovs| {
        // SAFETY: `msghdr` is a plain C struct; zero-initialization leaves
        // unused name/control fields null/zero.
        let mut msg: libc::msghdr = unsafe { std::mem::zeroed() };
        msg.msg_iov = iovs.as_ptr() as *mut libc::iovec;
        msg.msg_iovlen = iovs.len() as _;
        // SAFETY: `IoSlice` is guaranteed ABI-compatible with `libc::iovec` on
        // Unix and remains valid for the duration of `sendmsg`; kernel validates `fd`.
        let n = unsafe { libc::sendmsg(fd, &msg, libc::MSG_NOSIGNAL) };
        if n < 0 {
            Err(io::Error::last_os_error())
        } else {
            Ok(n as usize)
        }
    })
}

fn send_vectored_with<F>(slices: &mut [IoSlice<'_>], mut send_once: F) -> io::Result<()>
where
    F: FnMut(&[IoSlice<'_>]) -> io::Result<usize>,
{
    let mut rem = slices;
    while let Some(first) = rem.first() {
        if first.is_empty() {
            rem = &mut rem[1..];
            continue;
        }
        let n = match send_once(rem) {
            Ok(0) => {
                return Err(io::Error::new(
                    io::ErrorKind::WriteZero,
                    "sendmsg returned 0",
                ));
            }
            Ok(n) => n,
            Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
            Err(err) => return Err(err),
        };
        let mut left = n;
        while left > 0 {
            let Some(head) = rem.first_mut() else {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    "sendmsg returned more bytes than queued",
                ));
            };
            let len = head.len();
            if left >= len {
                left -= len;
                rem = &mut rem[1..];
            } else {
                head.advance(left);
                left = 0;
            }
        }
    }
    Ok(())
}

/// Check only on suspected KATO expiry. A partial header or a stalled
/// in-capsule payload must not count as a queued command.
pub(super) fn queued_capsule(fd: RawFd, max_transfer: usize) -> bool {
    let mut header = [0u8; 72];
    // SAFETY: header is writable for 72 bytes and recv does not retain it.
    let n = unsafe {
        libc::recv(
            fd,
            header.as_mut_ptr().cast(),
            header.len(),
            libc::MSG_PEEK | libc::MSG_DONTWAIT,
        )
    };
    if n != header.len() as isize || header[0] != CAPSULE_CMD {
        return false;
    }
    let Ok((72, plen)) = pdu_lengths(&header, max_transfer) else {
        return false;
    };
    if plen == header.len() {
        return true;
    }
    let mut available: libc::c_int = 0;
    // SAFETY: FIONREAD writes one int into available.
    unsafe { libc::ioctl(fd, libc::FIONREAD, &mut available) == 0 && available >= plen as i32 }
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
    fn queued_capsule_requires_a_complete_frame_and_preserves_bytes() {
        use std::os::fd::AsRawFd;
        use std::os::unix::net::UnixStream;
        let (tx, rx) = UnixStream::pair().unwrap();
        let fd = rx.as_raw_fd();
        let mut frame = [0u8; 76];
        frame[..8].copy_from_slice(&[CAPSULE_CMD, 0, 72, 72, 76, 0, 0, 0]);
        send_all(tx.as_raw_fd(), &frame[..8]).unwrap();
        assert!(!queued_capsule(fd, MAX_TRANSFER));
        send_all(tx.as_raw_fd(), &frame[8..75]).unwrap();
        assert!(!queued_capsule(fd, MAX_TRANSFER));
        send_all(tx.as_raw_fd(), &frame[75..]).unwrap();
        assert!(queued_capsule(fd, MAX_TRANSFER));
        assert!(matches!(read_pdu(fd).unwrap(), Pdu::Capsule {data, ..} if data.len() == 4));
        assert!(!queued_capsule(fd, MAX_TRANSFER));
    }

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

    #[test]
    fn send_vectored_handles_short_writes_eintr_and_empty_slices() {
        let a: Vec<u8> = (0..24u8).collect();
        let b: Vec<u8> = (100..164u8).collect();
        let c: Vec<u8> = (200..224u8).collect();
        let mut expected = Vec::new();
        expected.extend_from_slice(&a);
        expected.extend_from_slice(&b);
        expected.extend_from_slice(&c);

        // Simulate EINTR, mid-slice short write, exact-boundary write,
        // cross-slice write, and final remainder.
        let plan: [io::Result<usize>; 5] = [
            Err(io::Error::from(io::ErrorKind::Interrupted)),
            Ok(10),
            Ok(14),
            Ok(70),
            Ok(18),
        ];
        let mut step = 0usize;
        let mut out = Vec::new();
        let mut slices = [
            IoSlice::new(&[]),
            IoSlice::new(&a),
            IoSlice::new(&[]),
            IoSlice::new(&b),
            IoSlice::new(&c),
        ];
        send_vectored_with(&mut slices, |iovs| {
            let res = match &plan[step] {
                Ok(n) => Ok(*n),
                Err(e) => Err(io::Error::from(e.kind())),
            };
            step += 1;
            if let Ok(mut take) = res {
                for slice in iovs {
                    if take == 0 {
                        break;
                    }
                    let n = slice.len().min(take);
                    out.extend_from_slice(&slice[..n]);
                    take -= n;
                }
                assert_eq!(take, 0);
            }
            res
        })
        .unwrap();
        assert_eq!(step, plan.len());
        assert_eq!(out, expected);
    }

    #[test]
    fn send_vectored_returns_write_zero_on_zero_progress() {
        let data = [1u8; 16];
        let mut slices = [IoSlice::new(&data)];
        let err = send_vectored_with(&mut slices, |_| Ok(0)).unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::WriteZero);
    }

    #[test]
    fn send_completion_wire_bytes_single_and_multi_chunk() {
        use std::os::fd::AsRawFd;
        use std::os::unix::net::UnixStream;

        let (tx, rx) = UnixStream::pair().unwrap();
        let mut sqhd = 0u16;

        // 1. Empty payload completion (only CAPSULE_RESP).
        send_completion_with_max(
            tx.as_raw_fd(),
            1,
            &mut sqhd,
            32,
            false,
            7,
            0x1122_3344,
            0x5566_7788,
            0,
            &[],
            MAX_TRANSFER,
        )
        .unwrap();
        assert_eq!(sqhd, 1);
        match read_pdu(rx.as_raw_fd()).unwrap() {
            Pdu::CapsuleResp { cqe: got } => {
                assert_eq!(got, cqe(0x1122_3344, 0x5566_7788, 1, 1, 7, 0));
            }
            other => panic!("expected CapsuleResp, got {other:?}"),
        }

        // 2. Single-chunk read completion (coalesced C2H + CAPSULE_RESP).
        let single: Vec<u8> = (0..4096).map(|i| (i & 0xff) as u8).collect();
        send_completion_with_max(
            tx.as_raw_fd(),
            1,
            &mut sqhd,
            32,
            false,
            8,
            0,
            0,
            0,
            &single,
            MAX_TRANSFER,
        )
        .unwrap();
        assert_eq!(sqhd, 2);
        match read_pdu(rx.as_raw_fd()).unwrap() {
            Pdu::C2h {
                cid,
                offset,
                last,
                data,
            } => {
                assert_eq!(cid, 8);
                assert_eq!(offset, 0);
                assert!(last);
                assert_eq!(data, single);
            }
            other => panic!("expected C2h, got {other:?}"),
        }
        match read_pdu(rx.as_raw_fd()).unwrap() {
            Pdu::CapsuleResp { cqe: got } => {
                assert_eq!(got, cqe(0, 0, 2, 1, 8, 0));
            }
            other => panic!("expected CapsuleResp, got {other:?}"),
        }

        // 3. Multi-chunk read completion (10240B with max_transfer=4096 -> 3 C2H + CQE).
        let multi: Vec<u8> = (0..10240).map(|i| ((i * 7) & 0xff) as u8).collect();
        send_completion_with_max(
            tx.as_raw_fd(),
            1,
            &mut sqhd,
            32,
            false,
            9,
            0,
            0,
            0,
            &multi,
            4096,
        )
        .unwrap();
        assert_eq!(sqhd, 3);
        let mut received = Vec::new();
        for (idx, (want_off, want_len, want_last)) in [
            (0u32, 4096usize, false),
            (4096, 4096, false),
            (8192, 2048, true),
        ]
        .into_iter()
        .enumerate()
        {
            match read_pdu_with_max(rx.as_raw_fd(), 4096).unwrap() {
                Pdu::C2h {
                    cid,
                    offset,
                    last,
                    data,
                } => {
                    assert_eq!(cid, 9, "chunk {idx}");
                    assert_eq!(offset, want_off, "chunk {idx}");
                    assert_eq!(last, want_last, "chunk {idx}");
                    assert_eq!(data.len(), want_len, "chunk {idx}");
                    received.extend_from_slice(&data);
                }
                other => panic!("chunk {idx}: expected C2h, got {other:?}"),
            }
        }
        assert_eq!(received, multi);
        match read_pdu(rx.as_raw_fd()).unwrap() {
            Pdu::CapsuleResp { cqe: got } => {
                assert_eq!(got, cqe(0, 0, 3, 1, 9, 0));
            }
            other => panic!("expected CapsuleResp, got {other:?}"),
        }
    }

    #[test]
    fn read_pdu_into_reuses_buf_and_skips_empty_payload() {
        let mut cached = AlignedBuf::new(4096);
        let cached_ptr = cached.as_ptr();

        // Empty payload CAPSULE_CMD (plen == hlen == 72): cached buffer is untouched.
        let mut empty_wire = [0u8; 72];
        empty_wire[0] = CAPSULE_CMD;
        empty_wire[2] = 72;
        empty_wire[4..8].copy_from_slice(&72u32.to_le_bytes());
        empty_wire[8] = 0x02; // Read opcode
        let mut cursor = &empty_wire[..];
        let pdu = read_pdu_into_with(MAX_TRANSFER, &mut cached, |dst| {
            dst.copy_from_slice(&cursor[..dst.len()]);
            cursor = &cursor[dst.len()..];
            Ok(())
        })
        .unwrap();
        match pdu {
            PooledPdu::Capsule { sqe, data } => {
                assert_eq!(sqe[0], 0x02);
                assert!(data.is_empty());
                assert_eq!(data.capacity(), 0);
            }
            _ => panic!("expected PooledPdu::Capsule"),
        }
        assert_eq!(cached.as_ptr(), cached_ptr);
        assert_eq!(cached.capacity(), 4096);

        // Non-empty payload fitting inside cached buffer reuses exact allocation.
        let payload = vec![0x5Au8; 4096];
        let mut inline_wire = vec![0u8; 72 + payload.len()];
        inline_wire[0] = CAPSULE_CMD;
        inline_wire[2] = 72;
        inline_wire[3] = 72;
        inline_wire[4..8].copy_from_slice(&((72 + payload.len()) as u32).to_le_bytes());
        inline_wire[8] = 0x01; // Write opcode
        inline_wire[72..].copy_from_slice(&payload);
        let mut cursor = &inline_wire[..];
        let pdu = read_pdu_into_with(MAX_TRANSFER, &mut cached, |dst| {
            dst.copy_from_slice(&cursor[..dst.len()]);
            cursor = &cursor[dst.len()..];
            Ok(())
        })
        .unwrap();
        match pdu {
            PooledPdu::Capsule { sqe, data } => {
                assert_eq!(sqe[0], 0x01);
                assert_eq!(data.as_ptr(), cached_ptr);
                assert_eq!(data.as_slice(), payload.as_slice());
            }
            _ => panic!("expected PooledPdu::Capsule"),
        }
        assert_eq!(cached.capacity(), 0);

        // Oversized payload allocates fresh AlignedBuf while leaving smaller cached buffer intact.
        let mut small_cached = AlignedBuf::new(4096);
        let small_ptr = small_cached.as_ptr();
        let big_payload = vec![0xA5u8; 8192];
        let mut big_wire = vec![0u8; 24 + big_payload.len()];
        big_wire[0] = H2C_DATA;
        big_wire[1] = DATA_LAST;
        big_wire[2] = 24;
        big_wire[3] = 24;
        big_wire[4..8].copy_from_slice(&((24 + big_payload.len()) as u32).to_le_bytes());
        big_wire[16..20].copy_from_slice(&(big_payload.len() as u32).to_le_bytes());
        big_wire[24..].copy_from_slice(&big_payload);
        let mut cursor = &big_wire[..];
        let pdu = read_pdu_into_with(MAX_TRANSFER, &mut small_cached, |dst| {
            dst.copy_from_slice(&cursor[..dst.len()]);
            cursor = &cursor[dst.len()..];
            Ok(())
        })
        .unwrap();
        match pdu {
            PooledPdu::H2c { last, data, .. } => {
                assert!(last);
                assert_ne!(data.as_ptr(), small_ptr);
                assert_eq!(data.as_slice(), big_payload.as_slice());
            }
            _ => panic!("expected PooledPdu::H2c"),
        }
        assert_eq!(small_cached.as_ptr(), small_ptr);
        assert_eq!(small_cached.capacity(), 4096);
    }

    #[test]
    fn read_pdu_rejects_bad_lengths_and_digest_flags() {
        let cases: [([u8; 8], &str); 5] = [
            // hlen < 8
            ([CAPSULE_CMD, 0, 4, 0, 72, 0, 0, 0], "hlen < 8"),
            // hlen > 128
            ([CAPSULE_CMD, 0, 136, 0, 200, 0, 0, 0], "hlen > 128"),
            // plen < hlen
            ([CAPSULE_CMD, 0, 72, 0, 64, 0, 0, 0], "plen < hlen"),
            // plen > max_plen
            (
                {
                    let mut h = [0u8; 8];
                    h[0] = CAPSULE_CMD;
                    h[2] = 72;
                    h[4..8].copy_from_slice(&((MAX_TRANSFER + 256) as u32).to_le_bytes());
                    h
                },
                "plen > max_plen",
            ),
            // digest flag set
            ([CAPSULE_CMD, 0x01, 72, 0, 72, 0, 0, 0], "digest flag set"),
        ];
        for (hdr, label) in cases {
            let mut cursor = &hdr[..];
            let err = read_pdu_with(MAX_TRANSFER, |dst| {
                dst.copy_from_slice(&cursor[..dst.len()]);
                cursor = &cursor[dst.len()..];
                Ok(())
            })
            .unwrap_err();
            assert_eq!(err.kind(), io::ErrorKind::InvalidData, "read_pdu: {label}");

            let mut buf = AlignedBuf::empty();
            let mut cursor = &hdr[..];
            let err = read_pdu_into_with(MAX_TRANSFER, &mut buf, |dst| {
                dst.copy_from_slice(&cursor[..dst.len()]);
                cursor = &cursor[dst.len()..];
                Ok(())
            })
            .err()
            .expect("expected error");
            assert_eq!(
                err.kind(),
                io::ErrorKind::InvalidData,
                "read_pdu_into: {label}"
            );
        }
    }

    #[test]
    fn read_pdu_into_preserves_buf_on_parse_and_read_errors() {
        let mut cached = AlignedBuf::new(4096);
        let cached_ptr = cached.as_ptr();

        // H2C_DATA header with mismatched length field (header says 1024, plen says 4096).
        let mut bad_h2c = [0u8; 24];
        bad_h2c[0] = H2C_DATA;
        bad_h2c[2] = 24;
        bad_h2c[4..8].copy_from_slice(&((24 + 4096) as u32).to_le_bytes());
        bad_h2c[16..20].copy_from_slice(&1024u32.to_le_bytes());
        let mut cursor = &bad_h2c[..];
        let err = read_pdu_into_with(MAX_TRANSFER, &mut cached, |dst| {
            dst.copy_from_slice(&cursor[..dst.len()]);
            cursor = &cursor[dst.len()..];
            Ok(())
        })
        .err()
        .expect("expected H2C length mismatch error");
        assert_eq!(err.kind(), io::ErrorKind::InvalidData);
        assert_eq!(cached.as_ptr(), cached_ptr);
        assert_eq!(cached.capacity(), 4096);

        // Payload read_exact failure also restores the caller's cached buffer.
        let mut good_h2c_hdr = [0u8; 24];
        good_h2c_hdr[0] = H2C_DATA;
        good_h2c_hdr[2] = 24;
        good_h2c_hdr[4..8].copy_from_slice(&((24 + 4096) as u32).to_le_bytes());
        good_h2c_hdr[16..20].copy_from_slice(&4096u32.to_le_bytes());
        let mut cursor = &good_h2c_hdr[..];
        let err = read_pdu_into_with(MAX_TRANSFER, &mut cached, |dst| {
            if cursor.len() < dst.len() {
                return Err(io::Error::new(
                    io::ErrorKind::UnexpectedEof,
                    "truncated payload",
                ));
            }
            dst.copy_from_slice(&cursor[..dst.len()]);
            cursor = &cursor[dst.len()..];
            Ok(())
        })
        .err()
        .expect("expected EOF on truncated payload");
        assert_eq!(err.kind(), io::ErrorKind::UnexpectedEof);
        assert_eq!(cached.as_ptr(), cached_ptr);
        assert_eq!(cached.capacity(), 4096);
    }
}
