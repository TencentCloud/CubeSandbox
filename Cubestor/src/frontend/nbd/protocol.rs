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

//! NBD Fixed Newstyle wire protocol (server negotiation, transmission I/O,
//! and client helpers for `cubestorcli`).

use std::io::{self, IoSlice, Read, Write};
use std::os::fd::RawFd;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, MutexGuard};
use std::time::Instant;

use crate::core::{Backend, Extent, IoFlags, Session, SessionInfo};
use crate::observe;

pub const NBD_MAX_STRING: usize = 4096;
pub const MAX_OPTION_LEN: usize = 16 * 1024;
pub const MAX_REQUEST_SIZE: usize = 64 * 1024 * 1024;
const MAX_NR_OPTIONS: usize = 32;
const MAX_OPTIONS_PER_LISTED_EXPORT: usize = 4;
pub const BASE_ALLOCATION_ID: u32 = 1;

pub const NBD_MAGIC: u64 = 0x4e42_444d_4147_4943;
pub const NBD_NEW_VERSION: u64 = 0x4948_4156_454f_5054;
pub const NBD_REP_MAGIC: u64 = 0x0003_e889_0455_65a9;

pub const NBD_FLAG_FIXED_NEWSTYLE: u16 = 1 << 0;
pub const NBD_FLAG_NO_ZEROES: u16 = 1 << 1;

pub const NBD_FLAG_C_FIXED_NEWSTYLE: u32 = 1 << 0;
pub const NBD_FLAG_C_NO_ZEROES: u32 = 1 << 1;

pub const NBD_FLAG_HAS_FLAGS: u16 = 1 << 0;
pub const NBD_FLAG_READ_ONLY: u16 = 1 << 1;
pub const NBD_FLAG_SEND_FLUSH: u16 = 1 << 2;
pub const NBD_FLAG_SEND_FUA: u16 = 1 << 3;
pub const NBD_FLAG_SEND_WRITE_ZEROES: u16 = 1 << 6;
pub const NBD_FLAG_SEND_DF: u16 = 1 << 7;
pub const NBD_FLAG_CAN_MULTI_CONN: u16 = 1 << 8;
pub const NBD_FLAG_SEND_FAST_ZERO: u16 = 1 << 11;

pub const NBD_OPT_EXPORT_NAME: u32 = 1;
pub const NBD_OPT_ABORT: u32 = 2;
pub const NBD_OPT_LIST: u32 = 3;
pub const NBD_OPT_INFO: u32 = 6;
pub const NBD_OPT_GO: u32 = 7;
pub const NBD_OPT_STRUCTURED_REPLY: u32 = 8;
pub const NBD_OPT_LIST_META_CONTEXT: u32 = 9;
pub const NBD_OPT_SET_META_CONTEXT: u32 = 10;
pub const NBD_REP_ACK: u32 = 1;
pub const NBD_REP_SERVER: u32 = 2;
pub const NBD_REP_INFO: u32 = 3;
pub const NBD_REP_META_CONTEXT: u32 = 4;

const fn rep_err(val: u32) -> u32 {
    0x8000_0000 | val
}
pub const NBD_REP_ERR_UNSUP: u32 = rep_err(1);
pub const NBD_REP_ERR_POLICY: u32 = rep_err(2);
pub const NBD_REP_ERR_INVALID: u32 = rep_err(3);
pub const NBD_REP_ERR_PLATFORM: u32 = rep_err(4);
pub const NBD_REP_ERR_UNKNOWN: u32 = rep_err(6);

pub const NBD_INFO_EXPORT: u16 = 0;
pub const NBD_INFO_NAME: u16 = 1;
pub const NBD_INFO_DESCRIPTION: u16 = 2;
pub const NBD_INFO_BLOCK_SIZE: u16 = 3;

pub const NBD_REQUEST_MAGIC: u32 = 0x2560_9513;
pub const NBD_SIMPLE_REPLY_MAGIC: u32 = 0x6744_6698;
pub const NBD_STRUCTURED_REPLY_MAGIC: u32 = 0x668e_33ef;

pub const NBD_REPLY_FLAG_DONE: u16 = 1 << 0;
pub const NBD_REPLY_TYPE_OFFSET_DATA: u16 = 1;
pub const NBD_REPLY_TYPE_BLOCK_STATUS: u16 = 5;
pub const NBD_REPLY_TYPE_ERROR: u16 = (1 << 15) | 1;

pub const NBD_CMD_READ: u16 = 0;
pub const NBD_CMD_WRITE: u16 = 1;
pub const NBD_CMD_DISC: u16 = 2;
pub const NBD_CMD_FLUSH: u16 = 3;
pub const NBD_CMD_CACHE: u16 = 5;
pub const NBD_CMD_WRITE_ZEROES: u16 = 6;
pub const NBD_CMD_BLOCK_STATUS: u16 = 7;

pub const NBD_CMD_FLAG_FUA: u16 = 1 << 0;
pub const NBD_CMD_FLAG_NO_HOLE: u16 = 1 << 1;
pub const NBD_CMD_FLAG_DF: u16 = 1 << 2;
pub const NBD_CMD_FLAG_REQ_ONE: u16 = 1 << 3;
pub const NBD_CMD_FLAG_FAST_ZERO: u16 = 1 << 4;

const KNOWN_CMD_FLAGS: u16 = NBD_CMD_FLAG_FUA
    | NBD_CMD_FLAG_NO_HOLE
    | NBD_CMD_FLAG_DF
    | NBD_CMD_FLAG_REQ_ONE
    | NBD_CMD_FLAG_FAST_ZERO;

pub const NBD_SUCCESS: u32 = 0;
pub const NBD_EPERM: u32 = 1;
pub const NBD_EIO: u32 = 5;
pub const NBD_ENOMEM: u32 = 12;
pub const NBD_EINVAL: u32 = 22;
pub const NBD_ENOSPC: u32 = 28;
pub const NBD_EOVERFLOW: u32 = 75;
pub const NBD_ENOTSUP: u32 = 95;
pub const NBD_ESHUTDOWN: u32 = 108;

pub struct NegotiatedExport {
    pub name: String,
    pub session: Arc<dyn Session>,
    pub size: u64,
    pub eflags: u16,
    pub structured_replies: bool,
    pub meta_context_base_allocation: bool,
    pub max_io_size: Option<u32>,
}

pub fn set_socket_timeout(fd: RawFd, secs: i64) {
    let tv = libc::timeval {
        tv_sec: secs as _,
        tv_usec: 0,
    };
    // SAFETY: `&tv` is a valid `libc::timeval` with matching `socklen_t`; kernel validates `fd`.
    unsafe {
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_RCVTIMEO,
            &tv as *const libc::timeval as *const libc::c_void,
            std::mem::size_of::<libc::timeval>() as libc::socklen_t,
        );
        libc::setsockopt(
            fd,
            libc::SOL_SOCKET,
            libc::SO_SNDTIMEO,
            &tv as *const libc::timeval as *const libc::c_void,
            std::mem::size_of::<libc::timeval>() as libc::socklen_t,
        );
    }
}

#[inline]
pub fn read_msg_or_eof<R: Read>(r: &mut R, buf: &mut [u8]) -> io::Result<bool> {
    let mut off = 0;
    while off < buf.len() {
        match r.read(&mut buf[off..]) {
            Ok(0) => {
                if off == 0 {
                    return Ok(false);
                }
                return Err(io::Error::new(
                    io::ErrorKind::UnexpectedEof,
                    "unexpected EOF mid-message",
                ));
            }
            Ok(n) => off += n,
            Err(ref e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(e) => return Err(e),
        }
    }
    Ok(true)
}

#[inline]
pub fn write_all_intr<W: Write>(w: &mut W, mut buf: &[u8]) -> io::Result<()> {
    while !buf.is_empty() {
        match w.write(buf) {
            Ok(0) => {
                return Err(io::Error::new(
                    io::ErrorKind::WriteZero,
                    "write returned 0 bytes",
                ))
            }
            Ok(n) => buf = &buf[n..],
            Err(ref e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(e) => return Err(e),
        }
    }
    Ok(())
}

#[inline]
pub fn write_vectored_all<W: Write>(w: &mut W, bufs: &mut [IoSlice<'_>]) -> io::Result<()> {
    let mut slices = bufs;
    while !slices.is_empty() {
        if slices[0].is_empty() {
            slices = &mut slices[1..];
            continue;
        }
        match w.write_vectored(slices) {
            Ok(0) => {
                return Err(io::Error::new(
                    io::ErrorKind::WriteZero,
                    "write_vectored returned 0 bytes",
                ))
            }
            Ok(mut n) => {
                while !slices.is_empty() && n >= slices[0].len() {
                    n -= slices[0].len();
                    slices = &mut slices[1..];
                }
                if !slices.is_empty() && n > 0 {
                    let owned = slices[0][n..].to_vec();
                    write_all_intr(w, &owned)?;
                    slices = &mut slices[1..];
                }
            }
            Err(ref e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(e) => return Err(e),
        }
    }
    Ok(())
}

fn send_option_reply<W: Write>(
    w: &mut W,
    option: u32,
    reply: u32,
    payload: &[u8],
) -> io::Result<()> {
    let mut hdr = [0u8; 20];
    hdr[0..8].copy_from_slice(&NBD_REP_MAGIC.to_be_bytes());
    hdr[8..12].copy_from_slice(&option.to_be_bytes());
    hdr[12..16].copy_from_slice(&reply.to_be_bytes());
    hdr[16..20].copy_from_slice(&(payload.len() as u32).to_be_bytes());
    if payload.is_empty() {
        write_all_intr(w, &hdr)
    } else {
        let mut iov = [IoSlice::new(&hdr), IoSlice::new(payload)];
        write_vectored_all(w, &mut iov)
    }
}

fn send_option_err<W: Write>(w: &mut W, option: u32, reply: u32, msg: &str) -> io::Result<()> {
    let bytes = msg.as_bytes();
    send_option_reply(w, option, reply, &bytes[..bytes.len().min(NBD_MAX_STRING)])
}

fn build_eflags(info: &SessionInfo, structured_replies: bool) -> u16 {
    let mut eflags = NBD_FLAG_HAS_FLAGS;
    if info.can_multi_conn {
        eflags |= NBD_FLAG_CAN_MULTI_CONN;
    }
    if info.can_flush {
        eflags |= NBD_FLAG_SEND_FLUSH;
    }
    if info.writable {
        if info.can_fua {
            eflags |= NBD_FLAG_SEND_FUA;
        }
        if info.can_zero {
            eflags |= NBD_FLAG_SEND_WRITE_ZEROES;
        }
        if info.can_fast_zero {
            eflags |= NBD_FLAG_SEND_FAST_ZERO;
        }
    } else {
        eflags |= NBD_FLAG_READ_ONLY;
    }
    if structured_replies {
        eflags |= NBD_FLAG_SEND_DF;
    }
    eflags
}

fn io_flags_from_nbd(flags: u16) -> IoFlags {
    let mut out = IoFlags(0);
    if (flags & NBD_CMD_FLAG_FUA) != 0 {
        out.insert(IoFlags::FUA);
    }
    if (flags & NBD_CMD_FLAG_FAST_ZERO) != 0 {
        out.insert(IoFlags::FAST_ZERO);
    }
    if (flags & NBD_CMD_FLAG_NO_HOLE) != 0 {
        out.insert(IoFlags::NO_HOLE);
    }
    if (flags & NBD_CMD_FLAG_REQ_ONE) != 0 {
        out.insert(IoFlags::REQ_ONE);
    }
    out
}

fn open_export(
    backend: &dyn Backend,
    name: &str,
    readonly: bool,
) -> crate::core::Result<Arc<dyn Session>> {
    backend.open(name, readonly)
}

fn nbd_open_reply_error(errno: i32) -> u32 {
    match errno {
        libc::ENOENT => NBD_REP_ERR_UNKNOWN,
        libc::EACCES | libc::EPERM | libc::EROFS => NBD_REP_ERR_POLICY,
        libc::EINVAL => NBD_REP_ERR_INVALID,
        libc::ENOTSUP => NBD_REP_ERR_UNSUP,
        _ => NBD_REP_ERR_PLATFORM,
    }
}

fn validate_export_name_bytes(data: &[u8]) -> Result<&str, &'static str> {
    if data.len() > NBD_MAX_STRING {
        return Err("export name too long");
    }
    if data.contains(&0) {
        return Err("export name contains NUL byte");
    }
    std::str::from_utf8(data).map_err(|_| "export name is not valid UTF-8")
}

fn send_meta_context<W: Write>(
    w: &mut W,
    option: u32,
    context_id: u32,
    name: &str,
) -> io::Result<()> {
    let nbytes = name.as_bytes();
    let mut body = Vec::with_capacity(4 + nbytes.len());
    body.extend_from_slice(&context_id.to_be_bytes());
    body.extend_from_slice(nbytes);
    send_option_reply(w, option, NBD_REP_META_CONTEXT, &body)
}

pub fn negotiate_newstyle<S: Read + Write>(
    stream: &mut S,
    backend: &dyn Backend,
    server_readonly: bool,
) -> io::Result<Option<NegotiatedExport>> {
    negotiate_newstyle_with_max_io(stream, backend, server_readonly, None)
}

pub fn negotiate_newstyle_with_max_io<S: Read + Write>(
    stream: &mut S,
    backend: &dyn Backend,
    server_readonly: bool,
    max_io_size: Option<u32>,
) -> io::Result<Option<NegotiatedExport>> {
    let gflags = NBD_FLAG_FIXED_NEWSTYLE | NBD_FLAG_NO_ZEROES;
    let mut init = [0u8; 18];
    init[0..8].copy_from_slice(&NBD_MAGIC.to_be_bytes());
    init[8..16].copy_from_slice(&NBD_NEW_VERSION.to_be_bytes());
    init[16..18].copy_from_slice(&gflags.to_be_bytes());
    write_all_intr(stream, &init)?;

    let mut cflags_buf = [0u8; 4];
    if !read_msg_or_eof(stream, &mut cflags_buf)? {
        return Ok(None);
    }
    let cflags = u32::from_be_bytes(cflags_buf);
    if (cflags & !(gflags as u32)) != 0 {
        return Err(io::Error::new(
            io::ErrorKind::InvalidData,
            format!("unexpected client flags {cflags:#x}"),
        ));
    }

    let mut structured_replies = false;
    let mut meta_context_base_allocation = false;
    let mut meta_export_name: Option<String> = None;
    let mut already_listed = false;
    let mut remaining_options = MAX_NR_OPTIONS;
    let mut data_buf: Vec<u8> = Vec::new();

    while remaining_options > 0 {
        remaining_options -= 1;

        let mut opt_hdr = [0u8; 16];
        if !read_msg_or_eof(stream, &mut opt_hdr)? {
            return Ok(None);
        }
        let version = u64::from_be_bytes([
            opt_hdr[0], opt_hdr[1], opt_hdr[2], opt_hdr[3], opt_hdr[4], opt_hdr[5], opt_hdr[6],
            opt_hdr[7],
        ]);
        if version != NBD_NEW_VERSION {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("bad option version {version:#x}"),
            ));
        }
        let option = u32::from_be_bytes([opt_hdr[8], opt_hdr[9], opt_hdr[10], opt_hdr[11]]);
        let optlen =
            u32::from_be_bytes([opt_hdr[12], opt_hdr[13], opt_hdr[14], opt_hdr[15]]) as usize;
        if optlen > MAX_OPTION_LEN {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("option payload too large ({optlen})"),
            ));
        }

        if optlen == 0 {
            data_buf.clear();
        } else {
            data_buf.resize(optlen, 0);
            if !read_msg_or_eof(stream, &mut data_buf)? {
                return Ok(None);
            }
        }
        let data = data_buf.as_slice();

        if (cflags & NBD_FLAG_C_FIXED_NEWSTYLE) == 0 && option != NBD_OPT_EXPORT_NAME {
            send_option_err(
                stream,
                option,
                NBD_REP_ERR_INVALID,
                "fixed newstyle flag was not negotiated",
            )?;
            continue;
        }

        match option {
            NBD_OPT_EXPORT_NAME => {
                let name = validate_export_name_bytes(&data)
                    .map_err(|m| io::Error::new(io::ErrorKind::InvalidInput, m))?;
                if meta_export_name.as_deref() != Some(name) {
                    meta_context_base_allocation = false;
                }
                let session = open_export(backend, name, server_readonly)
                    .map_err(|e| io::Error::other(e.message))?;
                let info = session.info();
                let size = info.virtual_size;
                let eflags = build_eflags(&info, structured_replies);

                let mut rep = [0u8; 10];
                rep[0..8].copy_from_slice(&size.to_be_bytes());
                rep[8..10].copy_from_slice(&eflags.to_be_bytes());
                write_all_intr(stream, &rep)?;
                if (cflags & NBD_FLAG_C_NO_ZEROES) == 0 {
                    write_all_intr(stream, &[0u8; 124])?;
                }
                return Ok(Some(NegotiatedExport {
                    name: name.to_string(),
                    session,
                    size,
                    eflags,
                    structured_replies,
                    meta_context_base_allocation,
                    max_io_size,
                }));
            }

            NBD_OPT_ABORT => {
                let _ = send_option_reply(stream, option, NBD_REP_ACK, &[]);
                return Ok(None);
            }

            NBD_OPT_LIST => {
                if optlen != 0 {
                    send_option_err(stream, option, NBD_REP_ERR_INVALID, "unexpected payload")?;
                    continue;
                }
                if already_listed {
                    send_option_err(
                        stream,
                        option,
                        NBD_REP_ERR_INVALID,
                        "exports already listed",
                    )?;
                    continue;
                }
                match backend.list_exports() {
                    Ok(exports) => {
                        already_listed = true;
                        let extra = exports.len().saturating_mul(MAX_OPTIONS_PER_LISTED_EXPORT);
                        remaining_options = remaining_options.saturating_add(extra);
                        for name in exports {
                            let nbytes = name.as_bytes();
                            let mut body = Vec::with_capacity(4 + nbytes.len());
                            body.extend_from_slice(&(nbytes.len() as u32).to_be_bytes());
                            body.extend_from_slice(nbytes);
                            send_option_reply(stream, option, NBD_REP_SERVER, &body)?;
                        }
                        send_option_reply(stream, option, NBD_REP_ACK, &[])?;
                    }
                    Err(e) => {
                        send_option_err(stream, option, NBD_REP_ERR_PLATFORM, &e.message)?;
                    }
                }
            }

            NBD_OPT_INFO | NBD_OPT_GO => {
                if data.len() < 6 {
                    send_option_err(stream, option, NBD_REP_ERR_INVALID, "option too short")?;
                    continue;
                }
                let name_len = u32::from_be_bytes([data[0], data[1], data[2], data[3]]) as usize;
                if name_len > data.len() - 6 {
                    send_option_err(
                        stream,
                        option,
                        NBD_REP_ERR_INVALID,
                        "export name length out of range",
                    )?;
                    continue;
                }
                let nr_infos =
                    u16::from_be_bytes([data[4 + name_len], data[5 + name_len]]) as usize;
                if data.len() != 6 + name_len + 2 * nr_infos {
                    send_option_err(
                        stream,
                        option,
                        NBD_REP_ERR_INVALID,
                        "incorrect info request count",
                    )?;
                    continue;
                }
                let name = match validate_export_name_bytes(&data[4..4 + name_len]) {
                    Ok(s) => s,
                    Err(msg) => {
                        send_option_err(stream, option, NBD_REP_ERR_INVALID, msg)?;
                        continue;
                    }
                };
                if option == NBD_OPT_GO {
                    if let Some(prev) = meta_export_name.as_deref() {
                        if prev != name {
                            meta_context_base_allocation = false;
                        }
                    }
                }

                let session = match open_export(backend, name, server_readonly) {
                    Ok(s) => s,
                    Err(e) => {
                        send_option_err(stream, option, nbd_open_reply_error(e.errno), &e.message)?;
                        continue;
                    }
                };
                let info = session.info();
                let size = info.virtual_size;
                let eflags = build_eflags(&info, structured_replies);
                let preferred = info.preferred_block;

                let mut exp_info = [0u8; 12];
                exp_info[0..2].copy_from_slice(&NBD_INFO_EXPORT.to_be_bytes());
                exp_info[2..10].copy_from_slice(&size.to_be_bytes());
                exp_info[10..12].copy_from_slice(&eflags.to_be_bytes());
                send_option_reply(stream, option, NBD_REP_INFO, &exp_info)?;

                for i in 0..nr_infos {
                    let off = 6 + name_len + 2 * i;
                    let info = u16::from_be_bytes([data[off], data[off + 1]]);
                    match info {
                        NBD_INFO_NAME => {
                            let nbytes = name.as_bytes();
                            let mut body = Vec::with_capacity(2 + nbytes.len());
                            body.extend_from_slice(&NBD_INFO_NAME.to_be_bytes());
                            body.extend_from_slice(nbytes);
                            send_option_reply(stream, option, NBD_REP_INFO, &body)?;
                        }
                        NBD_INFO_BLOCK_SIZE => {
                            let max_block = max_io_size.unwrap_or(u32::MAX);
                            let pref_block = preferred.min(max_block).max(512);
                            let mut body = [0u8; 14];
                            body[0..2].copy_from_slice(&NBD_INFO_BLOCK_SIZE.to_be_bytes());
                            body[2..6].copy_from_slice(&512u32.to_be_bytes());
                            body[6..10].copy_from_slice(&pref_block.to_be_bytes());
                            body[10..14].copy_from_slice(&max_block.to_be_bytes());
                            send_option_reply(stream, option, NBD_REP_INFO, &body)?;
                        }
                        // NBD_INFO_EXPORT is already sent above; NBD_INFO_DESCRIPTION and
                        // any other info requests are ignored.
                        _ => {}
                    }
                }

                send_option_reply(stream, option, NBD_REP_ACK, &[])?;

                if option == NBD_OPT_GO {
                    return Ok(Some(NegotiatedExport {
                        name: name.to_string(),
                        session,
                        size,
                        eflags,
                        structured_replies,
                        meta_context_base_allocation,
                        max_io_size,
                    }));
                }
            }

            NBD_OPT_STRUCTURED_REPLY => {
                if optlen != 0 || structured_replies {
                    send_option_err(
                        stream,
                        option,
                        NBD_REP_ERR_INVALID,
                        "invalid structured reply",
                    )?;
                    continue;
                }
                send_option_reply(stream, option, NBD_REP_ACK, &[])?;
                structured_replies = true;
            }

            NBD_OPT_LIST_META_CONTEXT | NBD_OPT_SET_META_CONTEXT => {
                if option == NBD_OPT_SET_META_CONTEXT && !structured_replies {
                    send_option_err(
                        stream,
                        option,
                        NBD_REP_ERR_INVALID,
                        "structured replies not negotiated",
                    )?;
                    continue;
                }
                if data.len() < 8 {
                    send_option_err(stream, option, NBD_REP_ERR_INVALID, "option too short")?;
                    continue;
                }
                let name_len = u32::from_be_bytes([data[0], data[1], data[2], data[3]]) as usize;
                if name_len > data.len() - 8 {
                    send_option_err(stream, option, NBD_REP_ERR_INVALID, "export name too long")?;
                    continue;
                }
                let name = match validate_export_name_bytes(&data[4..4 + name_len]) {
                    Ok(s) => s,
                    Err(msg) => {
                        send_option_err(stream, option, NBD_REP_ERR_INVALID, msg)?;
                        continue;
                    }
                };
                if option == NBD_OPT_SET_META_CONTEXT {
                    meta_export_name = Some(name.to_string());
                    meta_context_base_allocation = false;
                }

                let mut pos = 4 + name_len;
                let nr_queries =
                    u32::from_be_bytes([data[pos], data[pos + 1], data[pos + 2], data[pos + 3]]);
                pos += 4;

                if nr_queries == 0 {
                    if option == NBD_OPT_LIST_META_CONTEXT {
                        send_meta_context(stream, option, 0, "base:allocation")?;
                    }
                    send_option_reply(stream, option, NBD_REP_ACK, &[])?;
                    continue;
                }

                let mut bad = false;
                for _ in 0..nr_queries {
                    if pos + 4 > data.len() {
                        bad = true;
                        break;
                    }
                    let qlen = u32::from_be_bytes([
                        data[pos],
                        data[pos + 1],
                        data[pos + 2],
                        data[pos + 3],
                    ]) as usize;
                    pos += 4;
                    if qlen > NBD_MAX_STRING || pos + qlen > data.len() {
                        bad = true;
                        break;
                    }
                    let q = match std::str::from_utf8(&data[pos..pos + qlen]) {
                        Ok(s) if !s.as_bytes().contains(&0) => s,
                        _ => {
                            bad = true;
                            break;
                        }
                    };
                    pos += qlen;

                    if option == NBD_OPT_LIST_META_CONTEXT && q == "base:" {
                        send_meta_context(stream, option, 0, "base:allocation")?;
                    } else if q == "base:allocation" {
                        let id = if option == NBD_OPT_SET_META_CONTEXT {
                            meta_context_base_allocation = true;
                            BASE_ALLOCATION_ID
                        } else {
                            0
                        };
                        send_meta_context(stream, option, id, "base:allocation")?;
                    }
                }
                if bad || pos != data.len() {
                    if option == NBD_OPT_SET_META_CONTEXT {
                        meta_context_base_allocation = false;
                    }
                    send_option_err(stream, option, NBD_REP_ERR_INVALID, "invalid meta query")?;
                    continue;
                }
                send_option_reply(stream, option, NBD_REP_ACK, &[])?;
            }

            _ => {
                send_option_reply(stream, option, NBD_REP_ERR_UNSUP, &[])?;
            }
        }
    }

    Err(io::Error::new(
        io::ErrorKind::InvalidData,
        "client exceeded maximum negotiation options",
    ))
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ReadRequestOutcome {
    Request,
    ClientDone,
    Dead,
}

#[derive(Clone, Copy, Debug)]
pub struct ParsedRequest {
    pub cookie: [u8; 8],
    pub cmd: u16,
    pub flags: u16,
    pub offset: u64,
    pub count: u32,
    pub pre_error: i32,
}

/// `Done(true)` means the connection should be closed.
/// `Wait` means the reply is not sent yet; retry the same request later.
pub enum FinishStatus {
    Done(bool),
    Wait(std::time::Duration),
}

pub struct TransmissionState {
    pub name: String,
    pub session: Arc<dyn Session>,
    pub size: u64,
    pub eflags: u16,
    pub structured_replies: bool,
    pub meta_context_base_allocation: bool,
    pub max_io_size: Option<u32>,
    pub read_lock: Mutex<()>,
    pub write_lock: Mutex<()>,
    pub dead: AtomicBool,
    pub client_done: AtomicBool,
}

impl TransmissionState {
    pub fn new(neg: NegotiatedExport) -> Self {
        Self {
            name: neg.name,
            session: neg.session,
            size: neg.size,
            eflags: neg.eflags,
            structured_replies: neg.structured_replies,
            meta_context_base_allocation: neg.meta_context_base_allocation,
            max_io_size: neg.max_io_size,
            read_lock: Mutex::new(()),
            write_lock: Mutex::new(()),
            dead: AtomicBool::new(false),
            client_done: AtomicBool::new(false),
        }
    }

    #[inline]
    pub fn is_dead(&self) -> bool {
        self.dead.load(Ordering::Acquire)
    }

    #[inline]
    pub fn mark_dead(&self) {
        self.dead.store(true, Ordering::Release);
    }

    #[inline]
    fn valid_range(&self, offset: u64, count: u32) -> bool {
        count > 0
            && offset
                .checked_add(count as u64)
                .is_some_and(|e| e <= self.size)
    }

    fn validate_request(&self, cmd: u16, flags: u16, offset: u64, count: u32) -> i32 {
        if (self.eflags & NBD_FLAG_READ_ONLY) != 0
            && matches!(cmd, NBD_CMD_WRITE | NBD_CMD_WRITE_ZEROES)
        {
            return libc::EROFS;
        }

        match cmd {
            NBD_CMD_READ | NBD_CMD_CACHE | NBD_CMD_WRITE | NBD_CMD_WRITE_ZEROES
            | NBD_CMD_BLOCK_STATUS => {
                if !self.valid_range(offset, count) {
                    return if count > 0 && (cmd == NBD_CMD_WRITE || cmd == NBD_CMD_WRITE_ZEROES) {
                        libc::ENOSPC
                    } else {
                        libc::EINVAL
                    };
                }
            }
            NBD_CMD_FLUSH => {
                if offset != 0 || count != 0 {
                    return libc::EINVAL;
                }
            }
            _ => return libc::EINVAL,
        }

        if (flags & !KNOWN_CMD_FLAGS) != 0 {
            return libc::EINVAL;
        }
        if (flags & NBD_CMD_FLAG_NO_HOLE) != 0 && cmd != NBD_CMD_WRITE_ZEROES {
            return libc::EINVAL;
        }
        if (flags & NBD_CMD_FLAG_FAST_ZERO) != 0 && cmd != NBD_CMD_WRITE_ZEROES {
            return libc::EINVAL;
        }
        if (flags & NBD_CMD_FLAG_DF) != 0 && (cmd != NBD_CMD_READ || !self.structured_replies) {
            return libc::EINVAL;
        }
        if (flags & NBD_CMD_FLAG_REQ_ONE) != 0 && cmd != NBD_CMD_BLOCK_STATUS {
            return libc::EINVAL;
        }
        if (flags & NBD_CMD_FLAG_FUA) != 0 && (self.eflags & NBD_FLAG_SEND_FUA) == 0 {
            return libc::EINVAL;
        }
        if cmd == NBD_CMD_WRITE || cmd == NBD_CMD_READ {
            if let Some(limit) = self.max_io_size {
                if count > limit {
                    return libc::EINVAL;
                }
            }
            if count as usize > MAX_REQUEST_SIZE {
                return libc::ENOMEM;
            }
        }
        if cmd == NBD_CMD_FLUSH && (self.eflags & NBD_FLAG_SEND_FLUSH) == 0 {
            return libc::EINVAL;
        }
        if cmd == NBD_CMD_WRITE_ZEROES && (self.eflags & NBD_FLAG_SEND_WRITE_ZEROES) == 0 {
            return libc::EINVAL;
        }
        if cmd == NBD_CMD_CACHE {
            return libc::ENOTSUP;
        }
        if cmd == NBD_CMD_BLOCK_STATUS
            && (!self.structured_replies || !self.meta_context_base_allocation)
        {
            return libc::EINVAL;
        }
        0
    }
}

fn skip_write_payload<R: Read>(r: &mut R, mut count: usize) -> bool {
    if count > MAX_REQUEST_SIZE * 2 {
        return false;
    }
    let mut junk = [0u8; 8192];
    while count > 0 {
        let n = count.min(junk.len());
        match read_msg_or_eof(r, &mut junk[..n]) {
            Ok(true) => count -= n,
            _ => return false,
        }
    }
    true
}

fn lock_conn<'a>(mutex: &'a Mutex<()>, state: &TransmissionState) -> Option<MutexGuard<'a, ()>> {
    match mutex.lock() {
        Ok(guard) => Some(guard),
        Err(_) => {
            state.mark_dead();
            None
        }
    }
}

pub fn read_request<R: Read>(
    state: &TransmissionState,
    reader: &mut R,
    scratch: &mut Vec<u8>,
) -> (ReadRequestOutcome, Option<ParsedRequest>) {
    read_request_into(state, reader, |needed| {
        if scratch.len() < needed {
            scratch.try_reserve(needed - scratch.len()).ok()?;
            scratch.resize(needed, 0);
        }
        Some(&mut scratch[..needed])
    })
}

/// The worker supplies aligned storage; keep the public Vec-based entry point.
pub(super) fn read_request_into<'a, R: Read>(
    state: &TransmissionState,
    reader: &mut R,
    scratch: impl FnOnce(usize) -> Option<&'a mut [u8]>,
) -> (ReadRequestOutcome, Option<ParsedRequest>) {
    let Some(_guard) = lock_conn(&state.read_lock, state) else {
        return (ReadRequestOutcome::Dead, None);
    };
    if state.is_dead() || state.client_done.load(Ordering::Acquire) {
        return (ReadRequestOutcome::ClientDone, None);
    }

    let mut req_buf = [0u8; 28];
    match read_msg_or_eof(reader, &mut req_buf) {
        Ok(true) => {}
        Ok(false) => {
            state.client_done.store(true, Ordering::Release);
            return (ReadRequestOutcome::ClientDone, None);
        }
        Err(_) => {
            state.mark_dead();
            return (ReadRequestOutcome::Dead, None);
        }
    }

    let magic = u32::from_be_bytes([req_buf[0], req_buf[1], req_buf[2], req_buf[3]]);
    if magic != NBD_REQUEST_MAGIC {
        state.mark_dead();
        return (ReadRequestOutcome::Dead, None);
    }

    let flags = u16::from_be_bytes([req_buf[4], req_buf[5]]);
    let cmd = u16::from_be_bytes([req_buf[6], req_buf[7]]);
    let mut cookie = [0u8; 8];
    cookie.copy_from_slice(&req_buf[8..16]);
    let offset = u64::from_be_bytes([
        req_buf[16],
        req_buf[17],
        req_buf[18],
        req_buf[19],
        req_buf[20],
        req_buf[21],
        req_buf[22],
        req_buf[23],
    ]);
    let count = u32::from_be_bytes([req_buf[24], req_buf[25], req_buf[26], req_buf[27]]);

    if cmd == NBD_CMD_DISC {
        state.client_done.store(true, Ordering::Release);
        return (ReadRequestOutcome::ClientDone, None);
    }

    let mut pre_error = state.validate_request(cmd, flags, offset, count);
    if pre_error == 0 && matches!(cmd, NBD_CMD_READ | NBD_CMD_WRITE) {
        match scratch(count as usize) {
            Some(buf) => {
                if cmd == NBD_CMD_WRITE && !matches!(read_msg_or_eof(reader, buf), Ok(true)) {
                    state.mark_dead();
                    return (ReadRequestOutcome::Dead, None);
                }
            }
            None => pre_error = libc::ENOMEM,
        }
    }
    if pre_error != 0 && cmd == NBD_CMD_WRITE && !skip_write_payload(reader, count as usize) {
        state.mark_dead();
        return (ReadRequestOutcome::Dead, None);
    }

    (
        ReadRequestOutcome::Request,
        Some(ParsedRequest {
            cookie,
            cmd,
            flags,
            offset,
            count,
            pre_error,
        }),
    )
}

#[inline]
fn nbd_errno(errno: i32, flags: u16) -> u32 {
    match errno {
        0 => NBD_SUCCESS,
        libc::EROFS | libc::EPERM | libc::EACCES => NBD_EPERM,
        libc::EIO | libc::EBADF | libc::ENOTCONN | libc::ESTALE => NBD_EIO,
        libc::ENOMEM => NBD_ENOMEM,
        libc::EDQUOT | libc::EFBIG | libc::ENOSPC => NBD_ENOSPC,
        libc::ESHUTDOWN => NBD_ESHUTDOWN,
        x if x == libc::ENOTSUP || x == libc::EOPNOTSUPP => NBD_ENOTSUP,
        libc::EOVERFLOW => {
            if (flags & NBD_CMD_FLAG_DF) != 0 {
                NBD_EOVERFLOW
            } else {
                NBD_EINVAL
            }
        }
        _ => NBD_EINVAL,
    }
}

#[inline]
fn send_simple_reply<W: Write>(
    state: &TransmissionState,
    writer: &mut W,
    req: &ParsedRequest,
    buf: &[u8],
    errno: i32,
) -> bool {
    let Some(_guard) = lock_conn(&state.write_lock, state) else {
        return true;
    };
    if state.is_dead() {
        return true;
    }

    let mut hdr = [0u8; 16];
    hdr[0..4].copy_from_slice(&NBD_SIMPLE_REPLY_MAGIC.to_be_bytes());
    hdr[4..8].copy_from_slice(&nbd_errno(errno, req.flags).to_be_bytes());
    hdr[8..16].copy_from_slice(&req.cookie);

    let res = if req.cmd == NBD_CMD_READ && errno == 0 && !buf.is_empty() {
        let mut iov = [IoSlice::new(&hdr), IoSlice::new(buf)];
        write_vectored_all(writer, &mut iov)
    } else {
        write_all_intr(writer, &hdr)
    };
    if res.is_err() {
        state.mark_dead();
        return true;
    }
    false
}

fn send_structured_error<W: Write>(
    state: &TransmissionState,
    writer: &mut W,
    req: &ParsedRequest,
    errno: i32,
) -> bool {
    let Some(_guard) = lock_conn(&state.write_lock, state) else {
        return true;
    };
    if state.is_dead() {
        return true;
    }
    let mut pkt = [0u8; 26];
    pkt[0..4].copy_from_slice(&NBD_STRUCTURED_REPLY_MAGIC.to_be_bytes());
    pkt[4..6].copy_from_slice(&NBD_REPLY_FLAG_DONE.to_be_bytes());
    pkt[6..8].copy_from_slice(&NBD_REPLY_TYPE_ERROR.to_be_bytes());
    pkt[8..16].copy_from_slice(&req.cookie);
    pkt[16..20].copy_from_slice(&6u32.to_be_bytes());
    pkt[20..24].copy_from_slice(&nbd_errno(errno, req.flags).to_be_bytes());
    pkt[24..26].copy_from_slice(&0u16.to_be_bytes());

    if write_all_intr(writer, &pkt).is_err() {
        state.mark_dead();
        return true;
    }
    false
}

fn send_structured_read<W: Write>(
    state: &TransmissionState,
    writer: &mut W,
    req: &ParsedRequest,
    buf: &[u8],
) -> bool {
    let Some(_guard) = lock_conn(&state.write_lock, state) else {
        return true;
    };
    if state.is_dead() {
        return true;
    }
    let mut hdr = [0u8; 28];
    hdr[0..4].copy_from_slice(&NBD_STRUCTURED_REPLY_MAGIC.to_be_bytes());
    hdr[4..6].copy_from_slice(&NBD_REPLY_FLAG_DONE.to_be_bytes());
    hdr[6..8].copy_from_slice(&NBD_REPLY_TYPE_OFFSET_DATA.to_be_bytes());
    hdr[8..16].copy_from_slice(&req.cookie);
    hdr[16..20].copy_from_slice(&((buf.len() + 8) as u32).to_be_bytes());
    hdr[20..28].copy_from_slice(&req.offset.to_be_bytes());

    let mut iov = [IoSlice::new(&hdr), IoSlice::new(buf)];
    if write_vectored_all(writer, &mut iov).is_err() {
        state.mark_dead();
        return true;
    }
    false
}

fn send_structured_block_status<W: Write>(
    state: &TransmissionState,
    writer: &mut W,
    req: &ParsedRequest,
    descriptors: &[Extent],
) -> bool {
    if descriptors.is_empty() {
        return send_structured_error(state, writer, req, libc::EIO);
    }
    let body_len = 4 + descriptors.len() * 8;
    let mut payload = Vec::with_capacity(20 + body_len);
    payload.extend_from_slice(&NBD_STRUCTURED_REPLY_MAGIC.to_be_bytes());
    payload.extend_from_slice(&NBD_REPLY_FLAG_DONE.to_be_bytes());
    payload.extend_from_slice(&NBD_REPLY_TYPE_BLOCK_STATUS.to_be_bytes());
    payload.extend_from_slice(&req.cookie);
    payload.extend_from_slice(&(body_len as u32).to_be_bytes());
    payload.extend_from_slice(&BASE_ALLOCATION_ID.to_be_bytes());
    for ext in descriptors {
        payload.extend_from_slice(&ext.length.to_be_bytes());
        payload.extend_from_slice(&ext.flags.to_be_bytes());
    }

    let Some(_guard) = lock_conn(&state.write_lock, state) else {
        return true;
    };
    if state.is_dead() {
        return true;
    }
    if write_all_intr(writer, &payload).is_err() {
        state.mark_dead();
        return true;
    }
    false
}

pub fn finish_request<W: Write>(
    state: &TransmissionState,
    writer: &mut W,
    req: &ParsedRequest,
    scratch: &mut [u8],
    extents_buf: &mut Vec<Extent>,
    shutting_down: bool,
) -> FinishStatus {
    let started = observe::metrics_enabled().then(Instant::now);
    let mut errno = req.pre_error;
    let mut cache = None;

    if errno == 0 {
        if shutting_down {
            errno = libc::ESHUTDOWN;
        } else {
            let flags = io_flags_from_nbd(req.flags);
            let res = match req.cmd {
                NBD_CMD_READ => state
                    .session
                    .pread_for_reply(&mut scratch[..req.count as usize], req.offset, flags)
                    .map(|fill| cache = fill),
                NBD_CMD_WRITE => {
                    state
                        .session
                        .pwrite(&scratch[..req.count as usize], req.offset, flags)
                }
                // Metadata is already in the local file page cache through the
                // shared mapping. Flush also runs the ordered durable sync:
                // dirty metadata is written, then the local file is fdatasync'd.
                NBD_CMD_FLUSH => state.session.flush(),
                NBD_CMD_WRITE_ZEROES => state.session.write_zeroes(req.offset, req.count, flags),
                NBD_CMD_BLOCK_STATUS => {
                    extents_buf.clear();
                    state
                        .session
                        .extents(req.offset, req.count, flags, extents_buf)
                }
                _ => Err(crate::core::Error::einval("unsupported command")),
            };
            if let Err(e) = res {
                if let Some(wait) = e.throttle_wait() {
                    return FinishStatus::Wait(wait);
                }
                errno = e.errno;
            }
        }
    }

    if req.pre_error != 0 {
        observe::info(format_args!(
            "invalid nbd {} export {} offset {} len {} errno {errno}",
            observe::nbd_op(req.cmd),
            state.name,
            req.offset,
            req.count
        ));
    }
    if let Some(started) = started {
        observe::record_nbd(
            state.session.volume_stats(),
            req.cmd,
            req.offset,
            req.count,
            started.elapsed(),
            errno,
        );
    }

    if state.is_dead() {
        return FinishStatus::Done(true);
    }

    let dead = {
        let _proto = crate::perf::enter_stage(crate::perf::Stage::Proto);
        if !state.structured_replies || (req.cmd != NBD_CMD_READ && req.cmd != NBD_CMD_BLOCK_STATUS)
        {
            let slice = if req.cmd == NBD_CMD_READ && errno == 0 {
                &scratch[..req.count as usize]
            } else {
                &[]
            };
            send_simple_reply(state, writer, req, slice, errno)
        } else if errno != 0 {
            send_structured_error(state, writer, req, errno)
        } else if req.cmd == NBD_CMD_READ {
            send_structured_read(state, writer, req, &scratch[..req.count as usize])
        } else {
            send_structured_block_status(state, writer, req, extents_buf)
        }
    };
    if !dead {
        if let Some(fill) = cache {
            state
                .session
                .finish_read_cache(fill, &scratch[..req.count as usize]);
        }
    }
    FinishStatus::Done(dead)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stale_fd_errors_map_to_eio() {
        assert_eq!(nbd_errno(libc::EBADF, 0), NBD_EIO);
        assert_eq!(nbd_errno(libc::ENOTCONN, 0), NBD_EIO);
        assert_eq!(nbd_errno(libc::ESTALE, 0), NBD_EIO);
        assert_eq!(nbd_errno(libc::EIO, 0), NBD_EIO);
        assert_eq!(nbd_errno(libc::EINVAL, 0), NBD_EINVAL);
    }

    #[test]
    fn open_export_errors_map_by_errno_instead_of_always_unknown() {
        assert_eq!(nbd_open_reply_error(libc::ENOENT), NBD_REP_ERR_UNKNOWN);
        assert_eq!(nbd_open_reply_error(libc::EACCES), NBD_REP_ERR_POLICY);
        assert_eq!(nbd_open_reply_error(libc::EPERM), NBD_REP_ERR_POLICY);
        assert_eq!(nbd_open_reply_error(libc::EROFS), NBD_REP_ERR_POLICY);
        assert_eq!(nbd_open_reply_error(libc::EINVAL), NBD_REP_ERR_INVALID);
        assert_eq!(nbd_open_reply_error(libc::ENOTSUP), NBD_REP_ERR_UNSUP);
        assert_eq!(nbd_open_reply_error(libc::EIO), NBD_REP_ERR_PLATFORM);
        assert_eq!(nbd_open_reply_error(libc::EBUSY), NBD_REP_ERR_PLATFORM);
    }

    struct MemStream {
        input: io::Cursor<Vec<u8>>,
        output: Vec<u8>,
    }

    impl MemStream {
        fn new(input: Vec<u8>) -> Self {
            Self {
                input: io::Cursor::new(input),
                output: Vec::new(),
            }
        }
    }

    impl Read for MemStream {
        fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
            self.input.read(buf)
        }
    }

    impl Write for MemStream {
        fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
            self.output.extend_from_slice(buf);
            Ok(buf.len())
        }

        fn flush(&mut self) -> io::Result<()> {
            Ok(())
        }
    }

    struct MockSession {
        stats: Arc<crate::stats::VolumeStats>,
        size: u64,
    }

    impl Session for MockSession {
        fn info(&self) -> SessionInfo {
            SessionInfo {
                virtual_size: self.size,
                min_block: 512,
                preferred_block: 4096,
                max_block: 1024 * 1024,
                writable: true,
                can_flush: true,
                can_fua: true,
                can_zero: true,
                can_fast_zero: false,
                can_extents: true,
                can_multi_conn: true,
            }
        }

        fn volume_stats(&self) -> &crate::stats::VolumeStats {
            &self.stats
        }

        fn pread(&self, _buf: &mut [u8], _offset: u64, _flags: IoFlags) -> crate::core::Result<()> {
            Ok(())
        }

        fn pwrite(&self, _buf: &[u8], _offset: u64, _flags: IoFlags) -> crate::core::Result<()> {
            Ok(())
        }

        fn flush(&self) -> crate::core::Result<()> {
            Ok(())
        }

        fn flush_cache(&self) -> crate::core::Result<()> {
            Ok(())
        }

        fn write_zeroes(
            &self,
            _offset: u64,
            _len: u32,
            _flags: IoFlags,
        ) -> crate::core::Result<()> {
            Ok(())
        }

        fn extents(
            &self,
            _offset: u64,
            _len: u32,
            _flags: IoFlags,
            _out: &mut Vec<Extent>,
        ) -> crate::core::Result<()> {
            Ok(())
        }
    }

    struct MockBackend {
        exports: Vec<String>,
        list_calls: std::sync::atomic::AtomicUsize,
        fail_first_list_calls: usize,
        open_calls: std::sync::atomic::AtomicUsize,
    }

    impl MockBackend {
        fn new(exports: Vec<String>) -> Self {
            Self {
                exports,
                list_calls: std::sync::atomic::AtomicUsize::new(0),
                fail_first_list_calls: 0,
                open_calls: std::sync::atomic::AtomicUsize::new(0),
            }
        }

        fn with_transient_list_failures(
            exports: Vec<String>,
            fail_first_list_calls: usize,
        ) -> Self {
            Self {
                exports,
                list_calls: std::sync::atomic::AtomicUsize::new(0),
                fail_first_list_calls,
                open_calls: std::sync::atomic::AtomicUsize::new(0),
            }
        }
    }

    impl Backend for MockBackend {
        fn name(&self) -> &'static str {
            "mock"
        }

        fn list_exports(&self) -> crate::core::Result<Vec<String>> {
            let call = self.list_calls.fetch_add(1, Ordering::Relaxed);
            if call < self.fail_first_list_calls {
                return Err(crate::core::Error::new(
                    libc::EIO,
                    "transient list_exports error",
                ));
            }
            Ok(self.exports.clone())
        }

        fn open(
            &self,
            export_name: &str,
            _force_readonly: bool,
        ) -> crate::core::Result<Arc<dyn Session>> {
            self.open_calls.fetch_add(1, Ordering::Relaxed);
            if self.exports.iter().any(|e| e == export_name) {
                Ok(Arc::new(MockSession {
                    stats: crate::stats::volume_stats(export_name),
                    size: 1024 * 1024,
                }))
            } else {
                Err(crate::core::Error::new(
                    libc::ENOENT,
                    format!("export {export_name} not found"),
                ))
            }
        }

        fn shutdown(&self) {}
    }

    fn push_option(buf: &mut Vec<u8>, option: u32, payload: &[u8]) {
        buf.extend_from_slice(&NBD_NEW_VERSION.to_be_bytes());
        buf.extend_from_slice(&option.to_be_bytes());
        buf.extend_from_slice(&(payload.len() as u32).to_be_bytes());
        buf.extend_from_slice(payload);
    }

    fn push_option_raw_len(buf: &mut Vec<u8>, option: u32, optlen: u32) {
        buf.extend_from_slice(&NBD_NEW_VERSION.to_be_bytes());
        buf.extend_from_slice(&option.to_be_bytes());
        buf.extend_from_slice(&optlen.to_be_bytes());
    }

    fn encode_info_or_go_payload(name: &str, infos: &[u16]) -> Vec<u8> {
        let mut p = Vec::new();
        p.extend_from_slice(&(name.len() as u32).to_be_bytes());
        p.extend_from_slice(name.as_bytes());
        p.extend_from_slice(&(infos.len() as u16).to_be_bytes());
        for info in infos {
            p.extend_from_slice(&info.to_be_bytes());
        }
        p
    }

    fn encode_meta_context_payload(name: &str, queries: &[&str]) -> Vec<u8> {
        let mut p = Vec::new();
        p.extend_from_slice(&(name.len() as u32).to_be_bytes());
        p.extend_from_slice(name.as_bytes());
        p.extend_from_slice(&(queries.len() as u32).to_be_bytes());
        for q in queries {
            p.extend_from_slice(&(q.len() as u32).to_be_bytes());
            p.extend_from_slice(q.as_bytes());
        }
        p
    }

    fn parse_option_replies(raw: &[u8]) -> Vec<(u32, u32, Vec<u8>)> {
        assert!(raw.len() >= 18);
        assert_eq!(u64::from_be_bytes(raw[0..8].try_into().unwrap()), NBD_MAGIC);
        let mut pos = 18;
        let mut out = Vec::new();
        while pos < raw.len() {
            assert!(pos + 20 <= raw.len());
            assert_eq!(
                u64::from_be_bytes(raw[pos..pos + 8].try_into().unwrap()),
                NBD_REP_MAGIC
            );
            let opt = u32::from_be_bytes(raw[pos + 8..pos + 12].try_into().unwrap());
            let rep = u32::from_be_bytes(raw[pos + 12..pos + 16].try_into().unwrap());
            let len = u32::from_be_bytes(raw[pos + 16..pos + 20].try_into().unwrap()) as usize;
            pos += 20;
            assert!(pos + len <= raw.len());
            out.push((opt, rep, raw[pos..pos + len].to_vec()));
            pos += len;
        }
        out
    }

    #[test]
    fn oversized_optlen_rejected_before_reading_payload() {
        let backend = MockBackend::new(vec!["disk".to_string()]);
        let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;

        for bad_len in [MAX_OPTION_LEN as u32 + 1, MAX_REQUEST_SIZE as u32] {
            let mut input = Vec::new();
            input.extend_from_slice(&cflags.to_be_bytes());
            // Only the 16-byte option header with no payload bytes: must fail with
            // InvalidData immediately instead of allocating or hitting UnexpectedEof.
            push_option_raw_len(&mut input, NBD_OPT_GO, bad_len);

            let mut stream = MemStream::new(input);
            let err = match negotiate_newstyle_with_max_io(&mut stream, &backend, false, None) {
                Ok(_) => panic!("expected oversized optlen {bad_len} to fail"),
                Err(e) => e,
            };
            assert_eq!(err.kind(), io::ErrorKind::InvalidData);
            assert!(err.to_string().contains("option payload too large"));
        }
    }

    #[test]
    fn duplicate_opt_list_rejected_and_option_quota_bounded() {
        let backend = MockBackend::new(vec!["disk1".to_string(), "disk2".to_string()]);
        let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
        let max_total = MAX_NR_OPTIONS + 2 * MAX_OPTIONS_PER_LISTED_EXPORT;

        let mut input = Vec::new();
        input.extend_from_slice(&cflags.to_be_bytes());
        // First NBD_OPT_LIST succeeds and grants a bounded one-time allowance.
        push_option(&mut input, NBD_OPT_LIST, &[]);
        // Duplicate NBD_OPT_LIST must be rejected without rescanning backend or adding quota.
        push_option(&mut input, NBD_OPT_LIST, &[]);
        // Fill remaining quota up to max_total.
        let info_payload = encode_info_or_go_payload("disk1", &[]);
        for _ in 2..max_total {
            push_option(&mut input, NBD_OPT_INFO, &info_payload);
        }

        let mut stream = MemStream::new(input);
        let err = match negotiate_newstyle_with_max_io(&mut stream, &backend, false, None) {
            Ok(_) => panic!("expected option quota exhaustion"),
            Err(e) => e,
        };
        assert_eq!(err.kind(), io::ErrorKind::InvalidData);
        assert!(err
            .to_string()
            .contains("exceeded maximum negotiation options"));
        assert_eq!(backend.list_calls.load(Ordering::Relaxed), 1);

        let replies = parse_option_replies(&stream.output);
        // First NBD_OPT_LIST: 2 NBD_REP_SERVER + 1 NBD_REP_ACK.
        assert_eq!(replies[0].0, NBD_OPT_LIST);
        assert_eq!(replies[0].1, NBD_REP_SERVER);
        assert_eq!(replies[1].0, NBD_OPT_LIST);
        assert_eq!(replies[1].1, NBD_REP_SERVER);
        assert_eq!(replies[2].0, NBD_OPT_LIST);
        assert_eq!(replies[2].1, NBD_REP_ACK);
        // Second NBD_OPT_LIST: NBD_REP_ERR_INVALID.
        assert_eq!(replies[3].0, NBD_OPT_LIST);
        assert_eq!(replies[3].1, NBD_REP_ERR_INVALID);
    }

    #[test]
    fn opt_list_transient_error_allows_retry_until_success() {
        let backend = MockBackend::with_transient_list_failures(vec!["disk".to_string()], 1);
        let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;

        let mut input = Vec::new();
        input.extend_from_slice(&cflags.to_be_bytes());
        // First NBD_OPT_LIST hits a transient backend error.
        push_option(&mut input, NBD_OPT_LIST, &[]);
        // Retry on the same connection succeeds and marks already_listed = true.
        push_option(&mut input, NBD_OPT_LIST, &[]);
        // Third NBD_OPT_LIST is rejected without calling backend.list_exports() again.
        push_option(&mut input, NBD_OPT_LIST, &[]);
        push_option(&mut input, NBD_OPT_ABORT, &[]);

        let mut stream = MemStream::new(input);
        let res = negotiate_newstyle_with_max_io(&mut stream, &backend, false, None).unwrap();
        assert!(res.is_none());
        assert_eq!(backend.list_calls.load(Ordering::Relaxed), 2);

        let replies = parse_option_replies(&stream.output);
        assert_eq!(replies[0].0, NBD_OPT_LIST);
        assert_eq!(replies[0].1, NBD_REP_ERR_PLATFORM);
        assert_eq!(replies[1].0, NBD_OPT_LIST);
        assert_eq!(replies[1].1, NBD_REP_SERVER);
        assert_eq!(replies[2].0, NBD_OPT_LIST);
        assert_eq!(replies[2].1, NBD_REP_ACK);
        assert_eq!(replies[3].0, NBD_OPT_LIST);
        assert_eq!(replies[3].1, NBD_REP_ERR_INVALID);
        assert_eq!(replies[4].0, NBD_OPT_ABORT);
        assert_eq!(replies[4].1, NBD_REP_ACK);
    }

    #[test]
    fn opt_list_supports_nbdinfo_large_export_inspection() {
        let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;

        // 300 exports: nbdinfo --list sends NBD_OPT_LIST + 2 options per export + ABORT (602
        // options total, exceeding the old 544 cap).
        let exports_300: Vec<String> = (0..300).map(|i| format!("vol-{i}")).collect();
        let backend_300 = MockBackend::new(exports_300.clone());
        let mut input = Vec::new();
        input.extend_from_slice(&cflags.to_be_bytes());
        push_option(&mut input, NBD_OPT_LIST, &[]);
        for name in &exports_300 {
            push_option(
                &mut input,
                NBD_OPT_INFO,
                &encode_info_or_go_payload(name, &[]),
            );
            push_option(
                &mut input,
                NBD_OPT_LIST_META_CONTEXT,
                &encode_meta_context_payload(name, &["base:"]),
            );
        }
        push_option(&mut input, NBD_OPT_ABORT, &[]);

        let mut stream = MemStream::new(input);
        let res = negotiate_newstyle_with_max_io(&mut stream, &backend_300, false, None).unwrap();
        assert!(res.is_none());
        assert_eq!(backend_300.list_calls.load(Ordering::Relaxed), 1);

        // Exceeding MAX_NR_OPTIONS + 300 * MAX_OPTIONS_PER_LISTED_EXPORT still fails.
        let mut cap_input = Vec::new();
        cap_input.extend_from_slice(&cflags.to_be_bytes());
        push_option(&mut cap_input, NBD_OPT_LIST, &[]);
        let info_payload = encode_info_or_go_payload("vol-0", &[]);
        let extra = exports_300
            .len()
            .saturating_mul(MAX_OPTIONS_PER_LISTED_EXPORT);
        for _ in 1..(MAX_NR_OPTIONS + extra) {
            push_option(&mut cap_input, NBD_OPT_INFO, &info_payload);
        }

        let mut cap_stream = MemStream::new(cap_input);
        let err = match negotiate_newstyle_with_max_io(&mut cap_stream, &backend_300, false, None) {
            Ok(_) => panic!("expected option quota exhaustion"),
            Err(e) => e,
        };
        assert_eq!(err.kind(), io::ErrorKind::InvalidData);
        assert!(err
            .to_string()
            .contains("exceeded maximum negotiation options"));
    }

    #[test]
    fn small_invalid_and_unsupported_options_preserve_framing() {
        let backend = MockBackend::new(vec!["disk".to_string()]);
        let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;

        let mut input = Vec::new();
        input.extend_from_slice(&cflags.to_be_bytes());
        // NBD_OPT_LIST with small non-zero payload must drain payload, reply INVALID,
        // and not consume the one-time list allowance.
        push_option(&mut input, NBD_OPT_LIST, &[1, 2, 3, 4]);
        // Unknown option with bounded payload must drain payload and reply UNSUP.
        push_option(&mut input, 9999, &[0xaa; 16]);
        // Valid NBD_OPT_LIST still succeeds afterwards.
        push_option(&mut input, NBD_OPT_LIST, &[]);
        push_option(&mut input, NBD_OPT_ABORT, &[]);

        let mut stream = MemStream::new(input);
        let res = negotiate_newstyle_with_max_io(&mut stream, &backend, false, None).unwrap();
        assert!(res.is_none());
        assert_eq!(backend.list_calls.load(Ordering::Relaxed), 1);

        let replies = parse_option_replies(&stream.output);
        assert_eq!(replies[0].0, NBD_OPT_LIST);
        assert_eq!(replies[0].1, NBD_REP_ERR_INVALID);
        assert_eq!(replies[1].0, 9999);
        assert_eq!(replies[1].1, NBD_REP_ERR_UNSUP);
        assert_eq!(replies[2].0, NBD_OPT_LIST);
        assert_eq!(replies[2].1, NBD_REP_SERVER);
        assert_eq!(replies[3].0, NBD_OPT_LIST);
        assert_eq!(replies[3].1, NBD_REP_ACK);
        assert_eq!(replies[4].0, NBD_OPT_ABORT);
        assert_eq!(replies[4].1, NBD_REP_ACK);
    }

    #[test]
    fn normal_newstyle_handshake_flow_succeeds() {
        let backend = MockBackend::new(vec!["disk".to_string()]);
        let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;

        let mut input = Vec::new();
        input.extend_from_slice(&cflags.to_be_bytes());
        push_option(&mut input, NBD_OPT_LIST, &[]);
        push_option(&mut input, NBD_OPT_STRUCTURED_REPLY, &[]);
        push_option(
            &mut input,
            NBD_OPT_LIST_META_CONTEXT,
            &encode_meta_context_payload("disk", &["base:"]),
        );
        push_option(
            &mut input,
            NBD_OPT_SET_META_CONTEXT,
            &encode_meta_context_payload("disk", &["base:allocation"]),
        );
        push_option(
            &mut input,
            NBD_OPT_INFO,
            &encode_info_or_go_payload("disk", &[NBD_INFO_NAME, NBD_INFO_BLOCK_SIZE]),
        );
        push_option(
            &mut input,
            NBD_OPT_GO,
            &encode_info_or_go_payload("disk", &[NBD_INFO_BLOCK_SIZE]),
        );

        let mut stream = MemStream::new(input);
        let neg = negotiate_newstyle_with_max_io(&mut stream, &backend, false, Some(256 * 1024))
            .unwrap()
            .expect("expected negotiated export");
        assert_eq!(neg.name, "disk");
        assert_eq!(neg.size, 1024 * 1024);
        assert!(neg.structured_replies);
        assert!(neg.meta_context_base_allocation);
        assert_eq!(neg.max_io_size, Some(256 * 1024));
        assert_eq!(backend.list_calls.load(Ordering::Relaxed), 1);
        assert_eq!(backend.open_calls.load(Ordering::Relaxed), 2);
    }
}
