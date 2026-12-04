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

//! Pure-Rust user-space NBD protocol client for fast, rootless protocol & backend testing.

use std::io::{Read, Write};
use std::net::TcpStream;
use std::time::Duration;

use cubestor::frontend::nbd::protocol::*;
const NBD_REPLY_TYPE_OFFSET_HOLE: u16 = 2;

pub struct NbdClient {
    pub sock: TcpStream,
    pub size: u64,
    pub eflags: u16,
    pub structured: bool,
    pub meta_context_id: Option<u32>,
    next_cookie: u64,
}

impl NbdClient {
    pub fn list_exports(addr: &str) -> Result<Vec<String>, String> {
        let mut sock = TcpStream::connect(addr).map_err(|e| format!("connect {addr}: {e}"))?;
        sock.set_read_timeout(Some(Duration::from_secs(10))).ok();
        Self::handshake_fixed_newstyle(&mut sock)?;

        Self::send_opt(&mut sock, NBD_OPT_LIST, &[])?;
        let mut names = Vec::new();
        loop {
            let (rep, body) = Self::recv_opt(&mut sock)?;
            if rep == NBD_REP_ACK {
                break;
            }
            if rep == NBD_REP_SERVER {
                if body.len() < 4 {
                    return Err("short NBD_REP_SERVER".into());
                }
                let nlen = u32::from_be_bytes(body[0..4].try_into().unwrap()) as usize;
                if body.len() < 4 + nlen {
                    return Err("truncated export name in NBD_REP_SERVER".into());
                }
                names.push(String::from_utf8_lossy(&body[4..4 + nlen]).into_owned());
            } else if (rep & 0x8000_0000) != 0 {
                return Err(format!("NBD_OPT_LIST error {rep:#x}"));
            }
        }
        let _ = Self::send_opt(&mut sock, NBD_OPT_ABORT, &[]);
        Ok(names)
    }

    pub fn connect(addr: &str, export: &str, structured: bool) -> Result<Self, String> {
        let mut sock = TcpStream::connect(addr).map_err(|e| format!("connect {addr}: {e}"))?;
        sock.set_read_timeout(Some(Duration::from_secs(15))).ok();
        sock.set_write_timeout(Some(Duration::from_secs(15))).ok();
        Self::handshake_fixed_newstyle(&mut sock)?;

        let mut meta_context_id = None;
        if structured {
            Self::send_opt(&mut sock, NBD_OPT_STRUCTURED_REPLY, &[])?;
            let (rep, _) = Self::recv_opt(&mut sock)?;
            if rep != NBD_REP_ACK {
                return Err(format!("STRUCTURED_REPLY rejected: {rep:#x}"));
            }

            let ctx = b"base:allocation";
            let nb = export.as_bytes();
            let mut m = Vec::new();
            m.extend_from_slice(&(nb.len() as u32).to_be_bytes());
            m.extend_from_slice(nb);
            m.extend_from_slice(&1u32.to_be_bytes());
            m.extend_from_slice(&(ctx.len() as u32).to_be_bytes());
            m.extend_from_slice(ctx);
            Self::send_opt(&mut sock, NBD_OPT_SET_META_CONTEXT, &m)?;
            loop {
                let (r, body) = Self::recv_opt(&mut sock)?;
                if r == NBD_REP_ACK {
                    break;
                }
                if r == NBD_REP_META_CONTEXT && body.len() >= 4 {
                    meta_context_id = Some(u32::from_be_bytes(body[0..4].try_into().unwrap()));
                } else if (r & 0x8000_0000) != 0 {
                    return Err(format!("SET_META_CONTEXT failed: {r:#x}"));
                }
            }
        }

        let nb = export.as_bytes();
        let mut go = Vec::new();
        go.extend_from_slice(&(nb.len() as u32).to_be_bytes());
        go.extend_from_slice(nb);
        go.extend_from_slice(&0u16.to_be_bytes());
        Self::send_opt(&mut sock, NBD_OPT_GO, &go)?;

        let mut size = 0u64;
        let mut eflags = 0u16;
        loop {
            let (rep, body) = Self::recv_opt(&mut sock)?;
            if rep == NBD_REP_ACK {
                break;
            }
            if (rep & 0x8000_0000) != 0 {
                return Err(format!("NBD_OPT_GO rejected with {rep:#x}"));
            }
            if rep == NBD_REP_INFO && body.len() >= 12 {
                let info = u16::from_be_bytes([body[0], body[1]]);
                if info == NBD_INFO_EXPORT {
                    size = u64::from_be_bytes(body[2..10].try_into().unwrap());
                    eflags = u16::from_be_bytes([body[10], body[11]]);
                }
            }
        }

        Ok(Self {
            sock,
            size,
            eflags,
            structured,
            meta_context_id,
            next_cookie: 1,
        })
    }

    fn handshake_fixed_newstyle(sock: &mut TcpStream) -> Result<(), String> {
        let mut init = [0u8; 18];
        sock.read_exact(&mut init)
            .map_err(|e| format!("read init: {e}"))?;
        let magic = u64::from_be_bytes(init[0..8].try_into().unwrap());
        if magic != NBD_MAGIC {
            return Err(format!("bad NBD_MAGIC {magic:#x}"));
        }
        let cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES;
        sock.write_all(&cflags.to_be_bytes())
            .map_err(|e| format!("write cflags: {e}"))
    }

    pub fn send_opt(sock: &mut TcpStream, opt: u32, data: &[u8]) -> Result<(), String> {
        let mut hdr = [0u8; 16];
        hdr[0..8].copy_from_slice(&NBD_NEW_VERSION.to_be_bytes());
        hdr[8..12].copy_from_slice(&opt.to_be_bytes());
        hdr[12..16].copy_from_slice(&(data.len() as u32).to_be_bytes());
        sock.write_all(&hdr).map_err(|e| e.to_string())?;
        if !data.is_empty() {
            sock.write_all(data).map_err(|e| e.to_string())?;
        }
        Ok(())
    }

    pub fn recv_opt(sock: &mut TcpStream) -> Result<(u32, Vec<u8>), String> {
        let mut hdr = [0u8; 20];
        sock.read_exact(&mut hdr).map_err(|e| e.to_string())?;
        let magic = u64::from_be_bytes(hdr[0..8].try_into().unwrap());
        if magic != NBD_REP_MAGIC {
            return Err(format!("bad NBD_REP_MAGIC {magic:#x}"));
        }
        let rep = u32::from_be_bytes(hdr[12..16].try_into().unwrap());
        let len = u32::from_be_bytes(hdr[16..20].try_into().unwrap()) as usize;
        let mut body = vec![0u8; len];
        if len > 0 {
            sock.read_exact(&mut body).map_err(|e| e.to_string())?;
        }
        Ok((rep, body))
    }

    fn alloc_cookie(&mut self) -> u64 {
        let c = self.next_cookie;
        self.next_cookie += 1;
        c
    }

    pub fn pwrite(&mut self, offset: u64, data: &[u8], flags: u16) -> Result<u32, String> {
        let cookie = self.alloc_cookie();
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[4..6].copy_from_slice(&flags.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_WRITE.to_be_bytes());
        req[8..16].copy_from_slice(&cookie.to_be_bytes());
        req[16..24].copy_from_slice(&offset.to_be_bytes());
        req[24..28].copy_from_slice(&(data.len() as u32).to_be_bytes());
        self.sock.write_all(&req).map_err(|e| e.to_string())?;
        self.sock.write_all(data).map_err(|e| e.to_string())?;
        self.recv_status_reply(cookie)
    }

    pub fn pread(&mut self, offset: u64, count: u32) -> Result<Result<Vec<u8>, u32>, String> {
        let cookie = self.alloc_cookie();
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[4..6].copy_from_slice(&0u16.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_READ.to_be_bytes());
        req[8..16].copy_from_slice(&cookie.to_be_bytes());
        req[16..24].copy_from_slice(&offset.to_be_bytes());
        req[24..28].copy_from_slice(&count.to_be_bytes());
        self.sock.write_all(&req).map_err(|e| e.to_string())?;

        if !self.structured {
            let err = self.recv_simple_err(cookie)?;
            if err != 0 {
                return Ok(Err(err));
            }
            let mut buf = vec![0u8; count as usize];
            self.sock.read_exact(&mut buf).map_err(|e| e.to_string())?;
            Ok(Ok(buf))
        } else {
            let mut out = vec![0u8; count as usize];
            let mut err_code: Option<u32> = None;
            loop {
                let (rflags, rtype, body) = self.recv_structured_chunk(cookie)?;
                if (rtype & 0x8000) != 0 {
                    if body.len() >= 4 {
                        err_code = Some(u32::from_be_bytes(body[0..4].try_into().unwrap()));
                    } else {
                        err_code = Some(NBD_EIO);
                    }
                } else if rtype == NBD_REPLY_TYPE_OFFSET_DATA {
                    if body.len() < 8 {
                        return Err("short OFFSET_DATA chunk".into());
                    }
                    let at = u64::from_be_bytes(body[0..8].try_into().unwrap());
                    let rel = (at - offset) as usize;
                    let data = &body[8..];
                    out[rel..rel + data.len()].copy_from_slice(data);
                } else if rtype == NBD_REPLY_TYPE_OFFSET_HOLE {
                    if body.len() < 12 {
                        return Err("short OFFSET_HOLE chunk".into());
                    }
                    let at = u64::from_be_bytes(body[0..8].try_into().unwrap());
                    let hlen = u32::from_be_bytes(body[8..12].try_into().unwrap()) as usize;
                    let rel = (at - offset) as usize;
                    out[rel..rel + hlen].fill(0);
                }
                if (rflags & NBD_REPLY_FLAG_DONE) != 0 {
                    break;
                }
            }
            if let Some(code) = err_code {
                Ok(Err(code))
            } else {
                Ok(Ok(out))
            }
        }
    }

    pub fn flush(&mut self) -> Result<u32, String> {
        self.cmd_nodata(NBD_CMD_FLUSH, 0, 0, 0)
    }

    pub fn write_zeroes(&mut self, offset: u64, count: u32, flags: u16) -> Result<u32, String> {
        self.cmd_nodata(NBD_CMD_WRITE_ZEROES, offset, count, flags)
    }

    pub fn block_status(
        &mut self,
        offset: u64,
        count: u32,
        flags: u16,
    ) -> Result<Result<Vec<(u32, u32)>, u32>, String> {
        if !self.structured {
            return Err("block_status requires structured replies".into());
        }
        let cookie = self.alloc_cookie();
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[4..6].copy_from_slice(&flags.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_BLOCK_STATUS.to_be_bytes());
        req[8..16].copy_from_slice(&cookie.to_be_bytes());
        req[16..24].copy_from_slice(&offset.to_be_bytes());
        req[24..28].copy_from_slice(&count.to_be_bytes());
        self.sock.write_all(&req).map_err(|e| e.to_string())?;

        let mut extents = Vec::new();
        let mut err_code = None;
        loop {
            let (rflags, rtype, body) = self.recv_structured_chunk(cookie)?;
            if (rtype & 0x8000) != 0 {
                err_code = Some(if body.len() >= 4 {
                    u32::from_be_bytes(body[0..4].try_into().unwrap())
                } else {
                    NBD_EIO
                });
            } else if rtype == NBD_REPLY_TYPE_BLOCK_STATUS {
                if body.len() < 4 || (body.len() - 4) % 8 != 0 {
                    return Err(format!("malformed BLOCK_STATUS body len={}", body.len()));
                }
                let mut pos = 4usize;
                while pos + 8 <= body.len() {
                    let elen = u32::from_be_bytes(body[pos..pos + 4].try_into().unwrap());
                    let eflags = u32::from_be_bytes(body[pos + 4..pos + 8].try_into().unwrap());
                    extents.push((elen, eflags));
                    pos += 8;
                }
            }
            if (rflags & NBD_REPLY_FLAG_DONE) != 0 {
                break;
            }
        }
        if let Some(code) = err_code {
            Ok(Err(code))
        } else {
            Ok(Ok(extents))
        }
    }

    pub fn cmd_nodata(
        &mut self,
        cmd: u16,
        offset: u64,
        count: u32,
        flags: u16,
    ) -> Result<u32, String> {
        let cookie = self.alloc_cookie();
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[4..6].copy_from_slice(&flags.to_be_bytes());
        req[6..8].copy_from_slice(&cmd.to_be_bytes());
        req[8..16].copy_from_slice(&cookie.to_be_bytes());
        req[16..24].copy_from_slice(&offset.to_be_bytes());
        req[24..28].copy_from_slice(&count.to_be_bytes());
        self.sock.write_all(&req).map_err(|e| e.to_string())?;
        self.recv_status_reply(cookie)
    }

    fn recv_status_reply(&mut self, want_cookie: u64) -> Result<u32, String> {
        let mut peek4 = [0u8; 4];
        self.sock
            .read_exact(&mut peek4)
            .map_err(|e| e.to_string())?;
        let magic = u32::from_be_bytes(peek4);
        if magic == NBD_SIMPLE_REPLY_MAGIC {
            let mut rest = [0u8; 12];
            self.sock.read_exact(&mut rest).map_err(|e| e.to_string())?;
            let err = u32::from_be_bytes(rest[0..4].try_into().unwrap());
            let cookie = u64::from_be_bytes(rest[4..12].try_into().unwrap());
            if cookie != want_cookie {
                return Err(format!("cookie mismatch: got {cookie}, want {want_cookie}"));
            }
            Ok(err)
        } else if magic == NBD_STRUCTURED_REPLY_MAGIC {
            let mut rest = [0u8; 16];
            self.sock.read_exact(&mut rest).map_err(|e| e.to_string())?;
            let mut rflags = u16::from_be_bytes([rest[0], rest[1]]);
            let mut rtype = u16::from_be_bytes([rest[2], rest[3]]);
            let cookie = u64::from_be_bytes(rest[4..12].try_into().unwrap());
            if cookie != want_cookie {
                return Err(format!("cookie mismatch: got {cookie}, want {want_cookie}"));
            }
            let len = u32::from_be_bytes(rest[12..16].try_into().unwrap()) as usize;
            let mut body = vec![0u8; len];
            if len > 0 {
                self.sock.read_exact(&mut body).map_err(|e| e.to_string())?;
            }
            let mut err_code = 0u32;
            loop {
                if (rtype & 0x8000) != 0 && body.len() >= 4 {
                    err_code = u32::from_be_bytes(body[0..4].try_into().unwrap());
                }
                if (rflags & NBD_REPLY_FLAG_DONE) != 0 {
                    break;
                }
                let next = self.recv_structured_chunk(want_cookie)?;
                rflags = next.0;
                rtype = next.1;
                body = next.2;
            }
            Ok(err_code)
        } else {
            Err(format!("unknown reply magic {magic:#x}"))
        }
    }

    fn recv_simple_err(&mut self, want_cookie: u64) -> Result<u32, String> {
        let mut rep = [0u8; 16];
        self.sock.read_exact(&mut rep).map_err(|e| e.to_string())?;
        let magic = u32::from_be_bytes(rep[0..4].try_into().unwrap());
        if magic != NBD_SIMPLE_REPLY_MAGIC {
            return Err(format!("bad simple magic {magic:#x}"));
        }
        let err = u32::from_be_bytes(rep[4..8].try_into().unwrap());
        let cookie = u64::from_be_bytes(rep[8..16].try_into().unwrap());
        if cookie != want_cookie {
            return Err(format!("cookie mismatch: got {cookie}, want {want_cookie}"));
        }
        Ok(err)
    }

    fn recv_structured_chunk(&mut self, want_cookie: u64) -> Result<(u16, u16, Vec<u8>), String> {
        let mut sh = [0u8; 20];
        self.sock.read_exact(&mut sh).map_err(|e| e.to_string())?;
        let magic = u32::from_be_bytes(sh[0..4].try_into().unwrap());
        if magic != NBD_STRUCTURED_REPLY_MAGIC {
            return Err(format!("bad structured magic {magic:#x}"));
        }
        let rflags = u16::from_be_bytes([sh[4], sh[5]]);
        let rtype = u16::from_be_bytes([sh[6], sh[7]]);
        let cookie = u64::from_be_bytes(sh[8..16].try_into().unwrap());
        if cookie != want_cookie {
            return Err(format!(
                "structured cookie mismatch: got {cookie}, want {want_cookie}"
            ));
        }
        let len = u32::from_be_bytes(sh[16..20].try_into().unwrap()) as usize;
        let mut body = vec![0u8; len];
        if len > 0 {
            self.sock.read_exact(&mut body).map_err(|e| e.to_string())?;
        }
        Ok((rflags, rtype, body))
    }

    pub fn disconnect(mut self) {
        let mut req = [0u8; 28];
        req[0..4].copy_from_slice(&NBD_REQUEST_MAGIC.to_be_bytes());
        req[6..8].copy_from_slice(&NBD_CMD_DISC.to_be_bytes());
        let _ = self.sock.write_all(&req);
    }
}
